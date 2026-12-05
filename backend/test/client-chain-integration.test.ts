/** 启动真实 Go 客户端和 SSEInspector，验证 HTTP/WS 转发与指标关联。 */
import assert from 'node:assert/strict';
import { spawn } from 'node:child_process';
import { once } from 'node:events';
import fs from 'node:fs/promises';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import { WebSocketServer } from 'ws';
import Database from 'better-sqlite3';

async function listen(server: http.Server): Promise<number> {
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  return (server.address() as { port: number }).port;
}
async function freePort(): Promise<number> {
  const server = http.createServer();
  const port = await listen(server);
  await new Promise<void>(resolve => server.close(() => resolve()));
  return port;
}

async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-client-chain-'));
  const observations: Array<{ protocol: string; model: string; clientToken?: string; extensions?: string; authorization?: string }> = [];
  const upstream = http.createServer((req, res) => {
    const parts: Buffer[] = [];
    req.on('data', chunk => parts.push(Buffer.from(chunk)));
    req.on('end', () => {
      const payload = JSON.parse(Buffer.concat(parts).toString()) as { model: string };
      observations.push({ protocol: 'http', model: payload.model, clientToken: req.headers['x-ssei-client-token'] as string | undefined,
        authorization: req.headers.authorization });
      res.setHeader('content-type', 'application/json');
      res.end(JSON.stringify({ id: 'http-test', object: 'response', status: 'completed', model: 'actual-version', output: [] }));
    });
  });
  const wss = new WebSocketServer({ noServer: true, perMessageDeflate: { threshold: 0 } });
  upstream.on('upgrade', (req, socket, head) => {
    wss.handleUpgrade(req, socket, head, conn => {
      conn.on('error', () => {});
      conn.on('message', data => {
        const payload = JSON.parse(data.toString()) as { model: string };
        observations.push({ protocol: 'websocket', model: payload.model, clientToken: req.headers['x-ssei-client-token'] as string | undefined,
          extensions: req.headers['sec-websocket-extensions'] as string | undefined, authorization: req.headers.authorization });
        conn.send(JSON.stringify({ type: 'response.completed', response: { id: 'ws-test', status: 'completed', model: 'actual-version', output: [] } }));
      });
    });
  });
  const upstreamPort = await listen(upstream);
  const proxyPort = await freePort();
  let webPort = await freePort();
  while (webPort === proxyPort) webPort = await freePort();
  await fs.writeFile(path.join(dir, 'routing.json'), JSON.stringify({ defaultUpstream: null,
    defaultCompression: { request: null, response: [], returnCompressed: false, websocket: true }, routes: [] }));
  const server = spawn(process.execPath, ['bin/sse-inspector.js', '--dev', '--upstream', `http://127.0.0.1:${upstreamPort}`,
    '--db-path', path.join(dir, 'data.db'), '--host', '127.0.0.1', '--port', String(proxyPort),
    '--web-host', '127.0.0.1', '--web-port', String(webPort), '--web-password', 'integration-password'],
  { cwd: process.cwd(), stdio: ['ignore', 'pipe', 'pipe'] });
  let serverOutput = '';
  server.stdout.on('data', chunk => { serverOutput += chunk; });
  server.stderr.on('data', chunk => { serverOutput += chunk; });
  const web = `http://127.0.0.1:${webPort}`;
  const proxy = `http://127.0.0.1:${proxyPort}`;
  try {
    let ready = false;
    for (let attempt = 0; attempt < 150; attempt++) {
      if (server.exitCode !== null) throw new Error(`SSEInspector 提前退出: ${server.exitCode}`);
      try { if ((await fetch(`${web}/api/auth/status`)).ok) { ready = true; break; } } catch { /* 启动期间尚未监听 */ }
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    assert.ok(ready, 'SSEInspector 未就绪');
    const login = await fetch(`${web}/api/auth/login`, { method: 'POST', headers: {
      Origin: web, 'content-type': 'application/json', 'X-Inspector-Request': '1',
    }, body: JSON.stringify({ password: 'integration-password' }) });
    assert.equal(login.status, 200);
    const cookie = (login.headers.get('set-cookie') ?? '').split(';')[0];
    const { csrfToken } = await login.json() as { csrfToken: string };
    const createdResponse = await fetch(`${web}/api/client-sync/clients`, { method: 'POST', headers: {
      Cookie: cookie, Origin: web, 'content-type': 'application/json', 'X-Inspector-CSRF': csrfToken,
    }, body: JSON.stringify({ name: 'integration' }) });
    assert.equal(createdResponse.status, 201);
    const created = await createdResponse.json() as { client: { id: string }; token: string };
    const go = spawn('go', ['test', '-tags', 'libsqlite3', './test/integration', '-run', '^TestFullClientChain$', '-count=1', '-timeout=60s'], {
      cwd: path.join(process.cwd(), 'client'), env: { ...process.env, SSEI_CHAIN_PROXY: proxy, SSEI_CHAIN_TOKEN: created.token,
        CGO_CFLAGS: process.env.SSEI_TEST_CGO_CFLAGS, CGO_LDFLAGS: process.env.SSEI_TEST_CGO_LDFLAGS, PATH: process.env.SSEI_TEST_PATH ?? process.env.PATH },
      stdio: ['ignore', 'pipe', 'pipe'],
    });
    let output = '';
    go.stdout.on('data', chunk => { output += chunk; });
    go.stderr.on('data', chunk => { output += chunk; });
    const [exit] = await once(go, 'exit');
    assert.equal(exit, 0, output);
    assert.deepEqual(observations.map(value => [value.protocol, value.clientToken]), [
      ['http', undefined], ['websocket', undefined], ['websocket', undefined],
    ]);
    assert.ok(observations[1].extensions?.includes('permessage-deflate'));
    // 物化完成后按服务端记录核对：HTTP 与两轮 Responses WS 关联到服务端记录，普通 WS 保留完整客户端记录。
    interface ChainRow { trace_id: string; record_id: string; method: string }
    interface PlainRow { id: string; method: string; request_bytes: number | null; response_bytes: number | null; duration_ms: number }
    let chainRows: ChainRow[] = [];
    let plainRows: PlainRow[] = [];
    for (let attempt = 0; attempt < 200; attempt++) {
      if (server.exitCode !== null) throw new Error(`SSEInspector 提前退出: ${server.exitCode}`);
      const db = new Database(path.join(dir, 'data.db'), { readonly: true });
      try {
        chainRows = db.prepare(`SELECT c.trace_id, c.record_id, r.method FROM client_sync_chain_records c
          JOIN requests r ON r.id = c.record_id
          JOIN client_sync_chain_metrics m ON m.trace_id = c.trace_id ORDER BY r.method, c.trace_id`).all() as ChainRow[];
        // 普通 WS 完整记录是带链路标识但没有链路指标的握手记录；路径为 /v1/messages。
        plainRows = db.prepare(`SELECT r.id, r.method, r.request_bytes, r.response_bytes, r.duration_ms FROM requests r
          WHERE r.path = '/v1/messages' AND r.id NOT IN
          (SELECT c.record_id FROM client_sync_chain_records c JOIN client_sync_chain_metrics m ON m.trace_id = c.trace_id)`).all() as PlainRow[];
      } finally {
        db.close();
      }
      if (chainRows.length >= 3 && plainRows.length >= 1) break;
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    let diagnostics = '';
    if (chainRows.length !== 3) {
      const db = new Database(path.join(dir, 'data.db'), { readonly: true });
      try {
        diagnostics = JSON.stringify({ records: db.prepare('SELECT trace_id, record_id FROM client_sync_chain_records').all(),
          metrics: db.prepare('SELECT client_id, trace_id, request_id, hop FROM client_sync_chain_metrics').all(),
          materializations: db.prepare('SELECT client_id, request_id, record_id, state, error FROM client_sync_materializations').all(),
          events: db.prepare("SELECT request_id, sequence, kind, metadata FROM client_sync_events WHERE request_id IN (SELECT request_id FROM client_sync_materializations WHERE state = 'failed') ORDER BY request_id, sequence").all() });
      } finally { db.close(); }
    }
    assert.equal(chainRows.length, 3, `链路记录数量不符: ${JSON.stringify(chainRows)} 诊断: ${diagnostics}`);
    assert.deepEqual(chainRows.map(row => row.method), ['POST', 'WS', 'WS'], 'HTTP 与两轮 WS 应各关联一条服务端记录');
    assert.equal(new Set(chainRows.map(row => row.trace_id)).size, 3, '每段链路标识应独立');
    for (const row of chainRows) {
      const result = await fetch(`${web}/api/requests/${encodeURIComponent(row.record_id)}`, { headers: { Cookie: cookie } });
      assert.equal(result.status, 200, `读取 ${row.record_id} 失败`);
      const record = await result.json() as { clientTimings?: Array<{ hop: number; totalMs: number; requestBytes?: number; responseBytes?: number }> };
      assert.equal(record.clientTimings?.length, 1, `${row.record_id} 缺少链路耗时`);
      const timing = record.clientTimings![0];
      assert.ok(timing.totalMs > 0, `${row.record_id} 链路耗时应大于 0`);
      assert.ok((timing.requestBytes ?? 0) > 0 && (timing.responseBytes ?? 0) > 0, `${row.record_id} 链路字节数不完整`);
    }
    // 上游未声明链路节点时，客户端保留完整记录，耗时与字节数应随记录落库。
    if (plainRows.length !== 1) {
      const db = new Database(path.join(dir, 'data.db'), { readonly: true });
      try {
        const all = db.prepare('SELECT id, method, request_bytes, response_bytes, duration_ms, request_body IS NOT NULL AS has_body FROM requests ORDER BY timestamp').all();
        const mats = db.prepare('SELECT client_id, request_id, record_id, state, error FROM client_sync_materializations').all();
        throw new Error(`普通 WebSocket 完整记录数量不符: ${JSON.stringify(plainRows)}; all=${JSON.stringify(all)}; mats=${JSON.stringify(mats)}`);
      } finally { db.close(); }
    }
    assert.ok((plainRows[0].request_bytes ?? 0) > 0 && (plainRows[0].response_bytes ?? 0) > 0, '普通 WebSocket 记录缺少字节数');
    assert.ok(plainRows[0].duration_ms > 0, '普通 WebSocket 记录缺少耗时');
    // 第二轮省略 model 时按 Responses 语义原样转发，由上游沿用连接上下文。
    assert.deepEqual(observations.map(value => [value.protocol, value.model]), [
      ['http', 'actual'], ['websocket', 'actual'], ['websocket', undefined],
    ]);
    process.stdout.write('client chain integration passed\n');
  } finally {
    if (server.exitCode === null) { server.kill(); await once(server, 'exit'); }
    await new Promise<void>(resolve => wss.close(() => resolve()));
    await new Promise<void>(resolve => upstream.close(() => resolve()));
    await fs.rm(dir, { recursive: true, force: true, maxRetries: 5, retryDelay: 100 });
  }
}

void run().catch(error => { process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`); process.exitCode = 1; });
