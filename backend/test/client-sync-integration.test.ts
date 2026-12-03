import assert from 'node:assert/strict';
import { spawn, execFileSync } from 'node:child_process';
import fs from 'node:fs/promises';
import https from 'node:https';
import os from 'node:os';
import path from 'node:path';
import { Worker } from 'node:worker_threads';
import express from 'express';
import http from 'node:http';
import { ClientSyncRegistry } from '../src/client-sync-auth';
import { installClientSyncRoutes } from '../src/client-sync-routes';
import { setConfig } from '../src/config';
import { initRouting } from '../src/routing';
import { handlePassthrough } from '../src/proxy';
import type { RecorderToMainMessage } from '../src/recorder/protocol';

/** 验证真实 Go 发送器、TLS、zstd 和 Recorder Worker 的完整接收路径。 */
async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-sync-integration-'));
  const rootDir = process.cwd();
  const dbPath = path.join(dir, 'server.sqlite');
  const key = path.join(dir, 'test-key.pem');
  const cert = path.join(dir, 'test-cert.pem');
  let worker: Worker | undefined;
  let server: https.Server | undefined;
  let echo: http.Server | undefined;
  try {
    const opensslConfig = path.join(dir, 'openssl.cnf');
    await fs.writeFile(opensslConfig, '[req]\ndistinguished_name=dn\n[dn]\n');
    execFileSync('openssl', ['req', '-config', opensslConfig, '-x509', '-newkey', 'rsa:2048', '-nodes', '-days', '1',
      '-subj', '/CN=127.0.0.1', '-addext', 'subjectAltName=IP:127.0.0.1', '-keyout', key, '-out', cert],
    { stdio: 'ignore' });
    worker = new Worker(path.join(rootDir, 'bin', 'recorder-worker.js'), {
      workerData: { dev: false, rootDir, config: { upstreamUrl: 'http://127.0.0.1:1', port: 0, dbPath, configured: true } },
    });
    await new Promise<void>((resolve, reject) => {
      worker!.on('message', (message: RecorderToMainMessage) => {
        if (message.type === 'ready') resolve();
        else if (message.type === 'fatal') reject(new Error(message.error));
      });
      worker!.once('error', reject);
    });
    let nextId = 0;
    const pending = new Map<number, { resolve: (value: unknown) => void; reject: (error: Error) => void }>();
    worker.on('message', (message: RecorderToMainMessage) => {
      if (message.type !== 'rpc.result') return;
      const item = pending.get(message.correlationId);
      if (!item) return;
      pending.delete(message.correlationId);
      if (message.ok) item.resolve(message.value);
      else item.reject(new Error(message.error));
    });
    const rpc = ((method: string, ...args: unknown[]) => new Promise((resolve, reject) => {
      const correlationId = ++nextId;
      pending.set(correlationId, { resolve, reject });
      worker!.postMessage({ type: 'rpc', correlationId, method, args });
    })) as Parameters<typeof installClientSyncRoutes>[3];
    const registry = new ClientSyncRegistry(path.join(dir, 'clients.json'));
    const { token } = registry.create('integration-test');
    // 回显上游用于验证中转解压：代理入口还原的正文必须与 Go 客户端发出的原始字节一致。
    echo = http.createServer((req, res) => {
      const chunks: Buffer[] = [];
      req.on('data', chunk => chunks.push(chunk));
      req.on('end', () => { res.writeHead(200, { 'content-type': req.headers['content-type'] ?? 'application/octet-stream' }); res.end(Buffer.concat(chunks)); });
    });
    await new Promise<void>(resolve => echo.listen(0, '127.0.0.1', resolve));
    const echoPort = (echo.address() as { port: number }).port;
    setConfig({ upstreamUrl: `http://127.0.0.1:${echoPort}`, port: 0, dbPath, configured: true });
    initRouting({ cliUpstream: `http://127.0.0.1:${echoPort}`, filePath: path.join(dir, 'routing.json') });
    const proxy = express();
    installClientSyncRoutes(express(), proxy, registry, rpc);
    proxy.use((req, res) => { void handlePassthrough(req, res); });
    server = https.createServer({ key: await fs.readFile(key), cert: await fs.readFile(cert) }, proxy);
    await new Promise<void>(resolve => server!.listen(0, '127.0.0.1', resolve));
    const address = server.address();
    if (!address || typeof address === 'string') throw new Error('测试服务地址无效');
    const go = spawn('go', ['test', '-tags', 'libsqlite3', './test/integration', '-run', '^TestNode(Direct|Through)?Receiver$', '-count=1'], {
      cwd: path.join(rootDir, 'client'),
      env: { ...process.env, SSEI_TEST_ENDPOINT: `https://127.0.0.1:${address.port}`, SSEI_TEST_PROXY: `https://127.0.0.1:${address.port}`,
        SSEI_TEST_CERT: cert, SSEI_TEST_TOKEN: token },
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let output = '';
    go.stdout.on('data', chunk => { output += chunk; });
    go.stderr.on('data', chunk => { output += chunk; });
    const exit = await new Promise<number | null>((resolve, reject) => { go.once('error', reject); go.once('exit', resolve); });
    assert.equal(exit, 0, output);
    let completed = false;
    for (let attempt = 0; attempt < 100; attempt++) {
      const status = await rpc('client-sync.status') as Array<{ completed: number; pending: number }>;
      if (status.some(item => item.completed === 1 && item.pending === 1)) { completed = true; break; }
      await new Promise(resolve => setTimeout(resolve, 20));
    }
    assert.ok(completed, '服务端状态应区分已处理和未完成的请求');
    await new Promise<void>((resolve, reject) => { worker!.once('exit', code => code === 0 ? resolve() : reject(new Error(`Worker 退出码 ${code}`))); worker!.postMessage({ type: 'shutdown' }); });
    worker = undefined;
    const Database = require('better-sqlite3') as typeof import('better-sqlite3');
    const db = new Database(dbPath, { readonly: true });
    try {
      const rows = db.prepare("SELECT sequence, metadata FROM client_sync_events WHERE request_id = 'integration-request' ORDER BY sequence").all() as Array<{ sequence: number; metadata: string }>;
      const chunks = db.prepare("SELECT sequence, payload FROM client_sync_event_payload_parts WHERE request_id = 'integration-request' ORDER BY sequence, part").all() as Array<{ sequence: number; payload: Buffer }>;
      assert.deepEqual(rows.map(row => row.sequence), [0, 1]);
      assert.deepEqual([0, 1].map(sequence => Buffer.concat(chunks.filter(chunk => chunk.sequence === sequence).map(chunk => chunk.payload)).toString()), ['test-request-bytes', 'test-response-bytes']);
      assert.equal(rows[0].metadata, '{"count":9007199254740993,"ratio":1.0}');
      const direct = db.prepare(`SELECT e.kind, p.payload FROM client_sync_events e
        JOIN client_sync_event_payload_parts p USING (client_id, epoch, request_id, sequence)
        WHERE e.request_id = 'integration-direct' ORDER BY e.sequence, p.part`).all() as Array<{ kind: string; payload: Buffer }>;
      assert.equal(Buffer.concat(direct.filter(row => row.kind === 'request.body_chunk').map(row => row.payload)).toString(), 'direct-request');
      assert.equal(Buffer.concat(direct.filter(row => row.kind === 'response.body_chunk').map(row => row.payload)).toString(), 'direct-response');
      const kinds = db.prepare("SELECT kind FROM client_sync_events WHERE request_id = 'integration-direct' ORDER BY sequence").all() as Array<{ kind: string }>;
      assert.equal(kinds[0].kind, 'request.started');
      assert.equal(kinds.at(-1)?.kind, 'metrics.completed');
      assert.ok(!kinds.some(row => row.kind === 'capture.incomplete'));
      const materialized = db.prepare(`SELECT r.path, r.request_body, r.response_body, r.finished, r.api_endpoint
        FROM client_sync_materializations m JOIN requests r ON r.id = m.record_id
        WHERE m.request_id = 'integration-direct' AND m.state = 'completed'`).get() as
        { path: string; request_body: string; response_body: string; finished: string; api_endpoint: string } | undefined;
      assert.ok(materialized, '已确认的直连请求应进入请求表');
      assert.equal(materialized.path, '/v1/messages');
      assert.equal(JSON.parse(materialized.request_body), 'direct-request');
      assert.equal(materialized.response_body, 'direct-response');
      assert.equal(materialized.finished, 'ok');
      assert.equal(materialized.api_endpoint, 'anthropic-messages');
      const raw = db.prepare(`SELECT b.body FROM raw_responses b JOIN client_sync_materializations m ON m.record_id = b.request_id
        WHERE m.request_id = 'integration-direct'`).get() as { body: Buffer };
      assert.equal(raw.body.toString(), 'direct-response');
    } finally { db.close(); }
    process.stdout.write('client sync Go/Node integration passed\n');
  } finally {
    if (server) await new Promise<void>(resolve => server!.close(() => resolve()));
    echo?.close();
    if (worker) await worker.terminate();
    await fs.rm(dir, { recursive: true, force: true });
  }
}

void run().catch(error => { process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`); process.exitCode = 1; });
