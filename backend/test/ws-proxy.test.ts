/**
 * ws-proxy 升级桥接集成测试。
 *
 * 骨架复用 proxy-data-plane.test.ts：require.cache 注入 recorder mock、
 * 真实 httpxy 数据面。mock 上游为裸 http.Server 的 'upgrade' 处理器
 * （手写 101 回写 + 帧解析器读客户端帧 + 按脚本写未掩码信封帧）；
 * 客户端用 http.request 的 upgrade 事件手工对话（帧构造见 ws-helpers），
 * 以便精确携带 sec-websocket-extensions 头验证协商透传。
 *
 * 场景顺序说明：轻场景（开发模式让位、生产模式销毁、h2c 拒绝桥接）放在
 * 进程状态干净的最前面执行；完整桥接场景放在最后，收尾立即清理并显式退出——
 * Node 24 / Windows 上 socket 拆除后的空闲窗口存在偶发的进程级竞态，
 * 避免「重拆除残留 + 长空闲」的组合可以稳定测试。
 */
import assert from 'node:assert/strict';
import { createRequire } from 'node:module';
import fs from 'node:fs';
import http from 'node:http';
import net from 'node:net';
import os from 'node:os';
import path from 'node:path';
import { constants, deflateRawSync } from 'node:zlib';
import type { IncomingHttpHeaders } from 'node:http';
import type { CaptureMetadata } from '../src/recorder/protocol';
import { createWebSocketFrameParser, WS_OPCODE_TEXT } from '../src/recorder/ws-frames';
import { buildFrame, clientJsonFrame, serverJsonFrame, OP_TEXT } from './ws-helpers';

interface WsObservation {
  opens: CaptureMetadata[];
  chunks: Array<{ id: string; dir: 'request' | 'response'; chunk: Buffer }>;
  closes: Array<{ id: string; reason: string; error?: string }>;
}

const require = createRequire(__filename);
const clientPath = require.resolve('../src/recorder/client');

const observation: WsObservation = { opens: [], chunks: [], closes: [] };

/** 场景 E：h2c 拒绝桥接后经普通 request 管线收到的请求 */
const httpEvents: Array<{ method?: string; url?: string; upgradeHeader?: string; body: string }> = [];

function compressedJsonFrame(value: unknown, mask: boolean): Buffer {
  const payload = deflateRawSync(Buffer.from(JSON.stringify(value)), {
    flush: constants.Z_SYNC_FLUSH, finishFlush: constants.Z_SYNC_FLUSH,
  }).subarray(0, -4);
  const frame = buildFrame(OP_TEXT, payload, { mask });
  frame[0] |= 0x40;
  return frame;
}

const recorderMock = {
  beginWsCapture: (metadata: CaptureMetadata) => observation.opens.push(metadata),
  wsCaptureChunk: (id: string, dir: 'request' | 'response', chunk: Uint8Array) =>
    observation.chunks.push({ id, dir, chunk: Buffer.from(chunk) }),
  endWsCapture: (id: string, reason: string, error?: string) => observation.closes.push({ id, reason, error }),
  beginCapture: () => {},
  captureRequestChunk: () => {},
  endCaptureRequest: () => {},
  beginCaptureResponse: () => {},
  captureResponseChunk: () => {},
  completeCapture: () => {},
  closeCapture: () => {},
  failCapture: () => {},
  startRecorder: async () => {},
  stopRecorder: async () => {},
  recorderAvailable: () => true,
  onRecorderUiEvent: () => () => {},
  recorderRpc: async () => {},
};

// tsx 导出 getter 只读，必须在加载 ws-proxy / proxy 前注入 mock 模块
for (const key of Object.keys(require.cache)) {
  if (key.includes(`${path.sep}recorder${path.sep}client`) || /[\\/]proxy\.(ts|js)$/.test(key) || /[\\/]ws-proxy\.(ts|js)$/.test(key)) {
    delete require.cache[key];
  }
}
require.cache[clientPath] = {
  id: clientPath,
  filename: clientPath,
  loaded: true,
  exports: recorderMock,
} as NodeModule;

const { setConfig } = require('../src/config') as typeof import('../src/config');
const { initRouting, replaceRoutingConfig } = require('../src/routing') as typeof import('../src/routing');
const { createUpgradeHandler } = require('../src/ws-proxy') as typeof import('../src/ws-proxy');

interface ClientConnection {
  socket: import('node:net').Socket;
  messages: unknown[];
  send(payload: Buffer): void;
  headers?: IncomingHttpHeaders;
}

/** 手工 WebSocket 客户端：http.request 发起升级，升级成功后可收发原始帧 */
function dial(port: number, requestPath: string, extraHeaders: Record<string, string> = {}): Promise<ClientConnection> {
  return new Promise((resolve, reject) => {
    const req = http.request({
      host: '127.0.0.1',
      port,
      path: requestPath,
      headers: {
        connection: 'Upgrade',
        upgrade: 'websocket',
        'sec-websocket-key': Buffer.from('0123456789abcdef').toString('base64'),
        'sec-websocket-version': '13',
        authorization: 'Bearer test-token',
        ...extraHeaders,
      },
    });
    req.on('upgrade', (res, socket) => {
      const connection: ClientConnection = {
        socket,
        messages: [],
        send: payload => socket.write(payload),
        headers: res.headers,
      };
      const parser = createWebSocketFrameParser({ allowCompression: true });
      socket.on('data', chunk => {
        for (const frame of parser.push(chunk)) {
          if (frame.opcode === WS_OPCODE_TEXT) {
            connection.messages.push(JSON.parse(frame.payload.toString('utf8')));
          }
        }
      });
      resolve(connection);
    });
    req.on('response', res => reject(new Error(`意外收到普通响应: ${res.statusCode}`)));
    req.on('error', reject);
    req.end();
  });
}

async function waitFor<T>(probe: () => T | undefined, timeoutMs = 4000): Promise<T> {
  const deadline = Date.now() + timeoutMs;
  for (;;) {
    const value = probe();
    if (value !== undefined) return value;
    if (Date.now() > deadline) throw new Error('waitFor 超时');
    await new Promise(resolve => setTimeout(resolve, 20));
  }
}

function listen(server: http.Server): Promise<number> {
  return new Promise(resolve => {
    server.listen(0, '127.0.0.1', () => resolve((server.address() as { port: number }).port));
  });
}

function concatDir(dir: 'request' | 'response'): Buffer {
  return Buffer.concat(observation.chunks.filter(c => c.dir === dir).map(c => c.chunk));
}

/** 把一个方向的 tee 字节解析回文本帧 JSON（验证录制的是完整可解析的原始字节流） */
function parseTextEvents(bytes: Buffer): unknown[] {
  const parser = createWebSocketFrameParser({ allowCompression: true });
  return parser
    .push(bytes)
    .filter(frame => frame.opcode === WS_OPCODE_TEXT)
    .map(frame => JSON.parse(frame.payload.toString('utf8')));
}

async function main(): Promise<void> {
  // ---- mock 上游：升级握手 + 收到 response.create 后回放两帧信封 ----
  let upstreamHeaders: IncomingHttpHeaders | null = null;
  let upstreamUrlSeen = '';
  const upstreamSockets: import('node:net').Socket[] = [];
  const upstream = http.createServer();
  upstream.on('upgrade', (req, socket) => {
    upstreamHeaders = req.headers;
    upstreamUrlSeen = req.url ?? '';
    const compressed = (req.headers['sec-websocket-extensions'] ?? '').includes('permessage-deflate');
    socket.write(
      'HTTP/1.1 101 Switching Protocols\r\n'
      + 'Upgrade: websocket\r\nConnection: Upgrade\r\n'
      + `Sec-WebSocket-Accept: ${String(req.headers['sec-websocket-key'] ?? '')}\r\n`
      + (compressed ? 'Sec-WebSocket-Extensions: permessage-deflate; server_no_context_takeover; client_no_context_takeover\r\n' : '') + '\r\n',
    );
    const parser = createWebSocketFrameParser({ allowCompression: compressed });
    socket.on('data', chunk => {
      for (const frame of parser.push(chunk)) {
        if (frame.opcode !== WS_OPCODE_TEXT) continue;
        const event = JSON.parse(frame.payload.toString('utf8')) as { type: string; stream_id?: string };
        if (event.type === 'response.create') {
          const created = {
            type: 'message',
            stream_id: event.stream_id,
            message: { type: 'response.created', response: { id: 'resp_ws_1' } },
          };
          const completed = {
            type: 'message',
            stream_id: event.stream_id,
            message: { type: 'response.completed', response: { id: 'resp_ws_1', usage: { total_tokens: 3 } } },
          };
          socket.write(compressed ? compressedJsonFrame(created, false) : serverJsonFrame(created));
          socket.write(compressed ? compressedJsonFrame(completed, false) : serverJsonFrame(completed));
        }
      }
    });
    upstreamSockets.push(socket);
  });
  const upstreamPort = await listen(upstream);
  setConfig({ upstreamUrl: `http://127.0.0.1:${upstreamPort}` });

  const proxyServer = http.createServer((req, res) => {
    // 场景 E：非 WebSocket 升级被拒绝后经 'connection' 重放进普通请求管线
    const chunks: Buffer[] = [];
    req.on('data', chunk => chunks.push(chunk));
    req.on('end', () => {
      httpEvents.push({
        method: req.method,
        url: req.url,
        upgradeHeader: req.headers.upgrade,
        body: Buffer.concat(chunks).toString(),
      });
      const markers: Record<string, string> = {
        '/v1/chat/completions': 'r1-done',
        '/v1/models': 'r2-done',
        '/v1/other': 'r3-done',
      };
      const payload = markers[req.url ?? ''] ?? 'ok-done';
      res.writeHead(200, { 'content-length': String(payload.length) });
      res.end(payload);
    });
  });
  proxyServer.on('upgrade', createUpgradeHandler({ isDev: false, server: proxyServer }));
  const proxyPort = await listen(proxyServer);

  // ---- 场景 A：开发模式未注册路径让位（不销毁、不响应、不录制） ----
  const devServer = http.createServer();
  devServer.on('upgrade', createUpgradeHandler({ isDev: true, server: devServer }));
  const devPort = await listen(devServer);
  let devOutcome: 'handled' | 'silent' = 'silent';
  const devReq = http.request({
    host: '127.0.0.1',
    port: devPort,
    path: '/v1/other',
    headers: { connection: 'Upgrade', upgrade: 'websocket', 'sec-websocket-key': 'AAAAAAAAAAAAAAAAAAAAAA==', 'sec-websocket-version': '13' },
  });
  // 让位的语义是「什么都不发生」：静默期满 300ms 即通过；被销毁/被响应都算失败
  devReq.on('upgrade', () => { devOutcome = 'handled'; });
  devReq.on('response', () => { devOutcome = 'handled'; });
  devReq.on('error', () => { devOutcome = 'handled'; });
  devReq.end();
  await new Promise(resolve => setTimeout(resolve, 300));
  assert.equal(devOutcome, 'silent', '开发模式未注册路径不应被销毁或响应');
  devReq.destroy();

  // ---- 场景 B：生产模式未注册路径被销毁 ----
  const unregistered = await new Promise<boolean>((resolve, reject) => {
    const req = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: '/v1/other',
      headers: { connection: 'Upgrade', upgrade: 'websocket', 'sec-websocket-key': 'AAAAAAAAAAAAAAAAAAAAAA==', 'sec-websocket-version': '13' },
    });
    req.on('upgrade', () => resolve(false));
    req.on('response', () => resolve(false));
    req.on('error', () => resolve(true));
    req.end();
    setTimeout(() => reject(new Error('未注册路径既未销毁也未响应')), 4000);
  });
  assert.ok(unregistered, '生产模式未注册升级路径应被销毁');

  // ---- 场景 E：非 WebSocket 升级（h2c）被优雅拒绝并桥接回普通请求管线 ----
  // JDK HttpClient（默认 HTTP/2）对明文 http:// 的每个请求都会携带 h2c 升级头
  //（连接复用时反复重试），因此同一连接上必须可重复桥接：首请求 h2c、第二
  // 请求再次 h2c、第三请求纯 HTTP/1.1，三者都应正常处理且连接可复用
  const H2C_EXTRA_HEADERS =
    'Connection: Upgrade, HTTP2-Settings\r\n'
    + 'HTTP2-Settings: AAEAAEAAAAIAAAAAAAMAAAAAAAQBAAAAAAUAAEAAAAYABgAA\r\n'
    + 'Upgrade: h2c\r\n';
  function rawRequest(path: string, withH2c: boolean): string {
    const body = 'hello';
    return `POST ${path} HTTP/1.1\r\nHost: x\r\nContent-Length: ${body.length}\r\n`
      + (withH2c ? H2C_EXTRA_HEADERS : '')
      + `\r\n${body}`;
  }
  const h2cFlow = await new Promise<string>((resolve, reject) => {
    const s = net.connect(proxyPort, '127.0.0.1', () => {
      s.write(rawRequest('/v1/chat/completions', true));
    });
    let raw = '';
    let step = 1;
    s.on('data', chunk => {
      raw += chunk.toString();
      if (step === 1 && raw.includes('r1-done')) {
        step = 2;
        s.write(rawRequest('/v1/models', true));
      } else if (step === 2 && raw.includes('r2-done')) {
        step = 3;
        s.write(rawRequest('/v1/other', false));
      } else if (step === 3 && raw.includes('r3-done')) {
        s.end();
        resolve(raw);
      }
    });
    s.on('error', reject);
    setTimeout(() => reject(new Error(`h2c bridge timeout at step ${step}, raw=${raw.slice(0, 160)}`)), 4000);
  });
  // 三个请求都收到正常 HTTP/1.1 应答（非 101、非重置）
  assert.equal((h2cFlow.match(/HTTP\/1.1 200 OK/g) ?? []).length, 3, '同连接三个请求都应返回 200');
  // 桥接后的请求：升级头已被剥离、请求体完整送达
  assert.equal(httpEvents.length, 3);
  assert.deepEqual(
    { ...httpEvents[0], upgradeHeader: httpEvents[0].upgradeHeader ?? 'stripped' },
    { method: 'POST', url: '/v1/chat/completions', upgradeHeader: 'stripped', body: 'hello' },
  );
  // 第二次 h2c（连接复用时的重试）同样被桥接成功
  assert.equal(httpEvents[1].url, '/v1/models');
  assert.equal(httpEvents[1].upgradeHeader ?? 'stripped', 'stripped');
  // 第三次纯 HTTP/1.1 请求直接走正常管线
  assert.equal(httpEvents[2].url, '/v1/other');
  assert.equal(httpEvents[2].upgradeHeader ?? 'none', 'none');
  // h2c 桥接不产生任何 WS 录制
  assert.equal(observation.opens.length, 0);

  // ---- 场景 F：WS 升级按分流规则走第二上游（默认路径不受影响）----
  const upstreamBUrls: string[] = [];
  const upstreamB = http.createServer();
  upstreamB.on('upgrade', (req, socket) => {
    upstreamBUrls.push(req.url ?? '');
    socket.write('HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\n');
    socket.destroy();
  });
  const upstreamBPort = await listen(upstreamB);
  const routingFile = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'sse-ws-routing-')), 'routing.json');
  initRouting({ cliUpstream: `http://127.0.0.1:${upstreamPort}`, filePath: routingFile });
  replaceRoutingConfig({
    defaultUpstream: `http://127.0.0.1:${upstreamPort}`,
    defaultCompression: { request: null, response: [], returnCompressed: false, websocket: false },
    routes: [
      { id: 'ws-b', name: '第二上游', enabled: true, prefix: '/other', upstream: `http://127.0.0.1:${upstreamBPort}` },
    ],
  });
  const routedClient = await dial(proxyPort, '/other/responses?x=1');
  const routedOpen = await waitFor(() => observation.opens.find(open => open.upstreamUrl.includes(`:${upstreamBPort}`)));
  assert.equal(routedOpen.path, '/other/responses');
  routedClient.socket.destroy();

  // 场景 F2：带前缀的注册表路径（/other/v1/responses）——分流先于注册表判定，
  // 出网路径剥离前缀（上游收到 /v1/responses），录制保留客户端原始路径
  const prefixedClient = await dial(proxyPort, '/other/v1/responses?x=1');
  const prefixedOpen = await waitFor(() => observation.opens.find(open => open.path === '/other/v1/responses'));
  assert.ok(prefixedOpen.upstreamUrl.endsWith('/v1/responses'), '录制目标应为剥离前缀后的真实出网路径');
  assert.equal(prefixedOpen.apiEndpoint, 'openai-responses', '剥离后的路径应命中 Responses WS 注册表');
  await waitFor(() => upstreamBUrls.includes('/v1/responses?x=1'));
  prefixedClient.socket.destroy();

  // ---- 场景 C：完整桥接与录制 ----
  const client = await dial(proxyPort, '/v1/responses?x=1', {
    'sec-websocket-extensions': 'permessage-deflate; client_max_window_bits',
    'x-ssei-protocol': '1',
    'x-ssei-trace': '0123456789abcdef0123456789abcdef',
    'x-ssei-hop': '0',
    cookie: 'first=1; X-Inspector-Session-3001=secret; second=2',
  });
  client.send(compressedJsonFrame({ type: 'response.create', stream_id: 't1', model: 'gpt-test' }, true));

  const messages = await waitFor(() => (client.messages.length >= 2 ? client.messages : undefined));
  assert.deepEqual(messages, [
    { type: 'message', stream_id: 't1', message: { type: 'response.created', response: { id: 'resp_ws_1' } } },
    { type: 'message', stream_id: 't1', message: { type: 'response.completed', response: { id: 'resp_ws_1', usage: { total_tokens: 3 } } } },
  ]);

  // 上游看到的请求：路径含查询串、鉴权头及压缩协商透传。
  assert.ok(upstreamHeaders);
  assert.equal(upstreamUrlSeen, '/v1/responses?x=1');
  assert.equal(upstreamHeaders.authorization, 'Bearer test-token');
  assert.equal(upstreamHeaders.cookie, 'first=1; second=2');
  assert.equal(upstreamHeaders['sec-websocket-extensions'], 'permessage-deflate; client_max_window_bits');
  assert.equal(upstreamHeaders['x-ssei-protocol'], undefined, '链路私有头不能透传给上游');
  assert.equal(client.headers?.['x-ssei-node'], 'server', '透传桥应在 101 响应声明节点身份');

  // 录制：连接级 ws_open 元数据正确（按路径排除场景 F 的分流连接）
  assert.equal(observation.opens.filter(open => open.path === '/v1/responses').length, 1);
  const open = observation.opens.find(o => o.path === '/v1/responses')!;
  assert.equal(open.wsCompressionOffered, true);
  assert.equal(open.requestHeaders.cookie, 'first=1; second=2');
  assert.equal(open.method, 'WS');
  assert.equal(open.path, '/v1/responses');
  assert.equal(open.apiType, 'openai');
  assert.equal(open.apiEndpoint, 'openai-responses');
  assert.equal(open.requestHeaders.authorization, 'Bearer …');

  // 录制：两个方向的 tee 字节都能完整解析回帧
  await waitFor(() => (parseTextEvents(concatDir('response')).length >= 2 ? true : undefined));
  const requestEvents = parseTextEvents(concatDir('request')).filter(e => (e as { type: string }).type === 'response.create');
  assert.equal(requestEvents.length, 1);
  assert.deepEqual(requestEvents[0], { type: 'response.create', stream_id: 't1', model: 'gpt-test' });
  const responseEvents = parseTextEvents(concatDir('response'));
  assert.equal(responseEvents.length, 2);

  // ---- 场景 D：下游断开 → downstream_closed（destroy 模拟客户端突然断开；
  //      TCP 半关闭 end() 只结束可读侧，mock 上游不回关会让双方半开悬挂） ----
  client.socket.destroy();
  const close = await waitFor(() => observation.closes.find(c => c.reason === 'downstream_closed'));
  assert.equal(close.reason, 'downstream_closed');

  // 让位与销毁场景不产生录制；场景 F/F2 与场景 C 各产生一条 open/close
  assert.equal(observation.opens.length, 3);
  assert.equal(observation.closes.length, 3);

  // ---- 清理：升级连接可能半关闭导致 server.close() 永久等待，强制断开全部连接 ----
  client.socket.destroy();
  routedClient.socket.destroy();
  prefixedClient.socket.destroy();
  for (const socket of upstreamSockets) socket.destroy();
  proxyServer.close();
  proxyServer.closeAllConnections();
  devServer.close();
  devServer.closeAllConnections();
  upstream.close();
  upstream.closeAllConnections();
  upstreamB.close();
  upstreamB.closeAllConnections();
  // 清理分流配置的临时目录（句柄已随连接销毁，失败仅提示）
  try {
    fs.rmSync(path.dirname(routingFile), { recursive: true, force: true });
  } catch (error) {
    console.warn(`[ws-proxy-test] 临时目录清理失败: ${path.dirname(routingFile)}`, error);
  }
  console.log('ws-proxy tests passed');
  // Node 24 / Windows 在 socket 拆除后的空闲窗口存在偶发进程竞态，测试完成后立即退出
  process.exit(0);
}

void main().catch(error => {
  console.error(error);
  process.exit(1);
});
