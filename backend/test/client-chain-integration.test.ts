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
  const observations: Array<{ protocol: string; model: string; clientToken?: string; extensions?: string }> = [];
  const upstream = http.createServer((req, res) => {
    const parts: Buffer[] = [];
    req.on('data', chunk => parts.push(Buffer.from(chunk)));
    req.on('end', () => {
      const payload = JSON.parse(Buffer.concat(parts).toString()) as { model: string };
      observations.push({ protocol: 'http', model: payload.model, clientToken: req.headers['x-ssei-client-token'] as string | undefined });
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
          extensions: req.headers['sec-websocket-extensions'] as string | undefined });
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
      cwd: path.join(process.cwd(), 'client'), env: { ...process.env, SSEI_CHAIN_PROXY: proxy, SSEI_CHAIN_TOKEN: created.token },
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
    const ids = [
      `client:${created.client.id}:00000000000000000000000000000001`,
      `client:${created.client.id}:00000000000000000000000000000002:1`,
      `client:${created.client.id}:00000000000000000000000000000002:2`,
    ];
    for (const id of ids) {
      let record: { clientTiming?: { totalMs: number; requestBytes?: number; responseBytes?: number }; method?: string } | undefined;
      for (let attempt = 0; attempt < 100; attempt++) {
        const result = await fetch(`${web}/api/requests/${encodeURIComponent(id)}`, { headers: { Cookie: cookie } });
        if (result.ok) {
          record = await result.json() as typeof record;
          if (record?.clientTiming) break;
        }
        await new Promise(resolve => setTimeout(resolve, 50));
      }
      if (!record?.clientTiming || record.clientTiming.totalMs <= 0) {
        const db = new Database(path.join(dir, 'data.db'), { readonly: true });
        try {
          const requests = db.prepare("SELECT id, method, finished FROM requests WHERE id LIKE 'client:%'").all();
          const mappings = db.prepare('SELECT request_id, record_id, state, error FROM client_sync_materializations').all();
          const events = db.prepare('SELECT request_id, sequence, kind FROM client_sync_events ORDER BY request_id, sequence').all();
          assert.fail(`${id} 缺少客户端耗时；记录=${JSON.stringify(requests)}，关联=${JSON.stringify(mappings)}，事件=${JSON.stringify(events)}；服务日志=${serverOutput}`);
        } finally { db.close(); }
      }
      assert.equal(record.method, id.endsWith(':1') || id.endsWith(':2') ? 'WS' : 'POST');
      assert.ok((record.clientTiming.requestBytes ?? 0) > 0, `${id} 缺少请求字节数`);
      assert.ok((record.clientTiming.responseBytes ?? 0) > 0, `${id} 缺少响应字节数`);
    }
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
