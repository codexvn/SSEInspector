/** 验证 SSEInspector 的分流配置、压缩桥接和客户端身份关联。 */
import assert from 'node:assert/strict';
import { once } from 'node:events';
import { createRequire } from 'node:module';
import fs from 'node:fs';
import http from 'node:http';
import os from 'node:os';
import path from 'node:path';
import WebSocket, { WebSocketServer } from 'ws';
import type { CaptureMetadata, MainToRecorderMessage } from '../src/recorder/protocol';
import { createWsConnectionCapture } from '../src/recorder/ws-capture';

const require = createRequire(__filename);
const clientPath = require.resolve('../src/recorder/client');
const opens: CaptureMetadata[] = [];
const chunks: Array<{ id: string; dir: 'request' | 'response'; chunk: Buffer }> = [];
require.cache[clientPath] = {
  id: clientPath, filename: clientPath, loaded: true, exports: {
    beginWsCapture: (metadata: CaptureMetadata) => opens.push(metadata),
    wsCaptureChunk: (id: string, dir: 'request' | 'response', chunk: Uint8Array) => chunks.push({ id, dir, chunk: Buffer.from(chunk) }),
    endWsCapture: () => {},
  },
} as NodeModule;
const { setConfig } = require('../src/config') as typeof import('../src/config');
const { initRouting, replaceRoutingConfig } = require('../src/routing') as typeof import('../src/routing');
const { createUpgradeHandler } = require('../src/ws-proxy') as typeof import('../src/ws-proxy');

async function listen(server: http.Server): Promise<number> {
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  return (server.address() as { port: number }).port;
}

async function run(): Promise<void> {
  const dir = fs.mkdtempSync(path.join(os.tmpdir(), 'ssei-ws-compression-'));
  const upstream = http.createServer();
  const wss = new WebSocketServer({ noServer: true, perMessageDeflate: { threshold: 0 } });
  let upstreamHeaders: http.IncomingHttpHeaders = {};
  upstream.on('upgrade', (req, socket, head) => {
    upstreamHeaders = req.headers;
    assert.equal(req.url, '/base/v1/responses?example=1');
    wss.handleUpgrade(req, socket, head, connection => {
      connection.on('error', () => {});
      connection.on('message', () => connection.send(JSON.stringify({ type: 'response.completed', response: { id: 'test', model: 'actual' } })));
    });
  });
  const upstreamPort = await listen(upstream);
  setConfig({ upstreamUrl: `http://127.0.0.1:${upstreamPort}/base`, port: 0, dbPath: path.join(dir, 'data.db'), configured: true });
  initRouting({ cliUpstream: `http://127.0.0.1:${upstreamPort}/base`, filePath: path.join(dir, 'routing.json') });
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { request: null, response: [], returnCompressed: false, websocket: true }, routes: [] });
  const proxy = http.createServer();
  proxy.on('upgrade', createUpgradeHandler({ isDev: false, server: proxy,
    authenticateClient: token => token === 'valid-test-token' ? 'test-client' : null }));
  const proxyPort = await listen(proxy);
  try {
    const connId = '1234567890abcdef1234567890abcdef';
    const client = new WebSocket(`ws://127.0.0.1:${proxyPort}/v1/responses?example=1`, { perMessageDeflate: false,
      headers: { 'X-SSEI-Client-Token': 'valid-test-token', 'X-SSEI-Client-Connection-ID': connId } });
    client.on('error', () => {});
    await once(client, 'open');
    assert.equal(client.extensions, '', '客户端未声明压缩时不能擅自启用');
    assert.ok(String(upstreamHeaders['sec-websocket-extensions']).includes('permessage-deflate'));
    assert.equal(upstreamHeaders['x-ssei-client-token'], undefined);
    assert.equal(upstreamHeaders['x-ssei-client-connection-id'], undefined);
    const received = once(client, 'message');
    client.send(JSON.stringify({ type: 'response.create', model: 'alias' }));
    const [response] = await received;
    assert.equal(JSON.parse(response.toString()).response.id, 'test');
    const metadata = opens[0];
    assert.equal(metadata.id, `client:test-client:${connId}`);
    assert.equal(metadata.requestHeaders['x-ssei-client-token'], undefined);
    const messages: MainToRecorderMessage[] = [];
    const capture = createWsConnectionCapture(metadata, { dispatch: message => messages.push(message), appendRawResponseText: () => {}, warn: (_event, message) => { throw new Error(message); } });
    for (const chunk of chunks.filter(value => value.id === metadata.id)) capture.feed(chunk.dir, chunk.chunk, Date.now());
    const start = messages.find(message => message.type === 'capture.start');
    assert.ok(start?.type === 'capture.start');
    assert.equal(start.metadata.id, `client:test-client:${connId}:1`);
    assert.ok(messages.some(message => message.type === 'capture.complete'));
    // 同一连接的第二轮必须生成独立记录，不能被第一轮的终态吞掉。
    messages.length = 0;
    const secondChunkOffset = chunks.length;
    const second = once(client, 'message');
    client.send(JSON.stringify({ type: 'response.create', model: 'alias' }));
    await second;
    for (const chunk of chunks.slice(secondChunkOffset)) capture.feed(chunk.dir, chunk.chunk, Date.now());
    const secondStart = messages.filter(message => message.type === 'capture.start');
    assert.equal(secondStart.length, 1);
    assert.ok(secondStart[0].type === 'capture.start');
    assert.equal(secondStart[0].metadata.id, `client:test-client:${connId}:2`);
    const closed = once(client, 'close');
    client.close();
    await closed;
    const rejected = new WebSocket(`ws://127.0.0.1:${proxyPort}/v1/responses`, { headers: {
      'X-SSEI-Client-Token': 'bad-token', 'X-SSEI-Client-Connection-ID': connId,
    } });
    rejected.on('error', () => {});
    const [, rejection] = await once(rejected, 'unexpected-response') as [http.ClientRequest, http.IncomingMessage];
    assert.equal(rejection.statusCode, 400);
    rejection.resume();
    rejected.terminate();

    // 关闭 WebSocket 压缩后走透传桥：扩展头原样到达上游，由两端直接协商。
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { request: null, response: [], returnCompressed: false, websocket: false }, routes: [] });
    const plain = new WebSocket(`ws://127.0.0.1:${proxyPort}/v1/responses?example=1`, { perMessageDeflate: { threshold: 0 } });
    plain.on('error', () => {});
    await once(plain, 'open');
    assert.ok(String(plain.extensions).includes('permessage-deflate'), '客户端主动协商时透传桥应保留压缩');
    assert.ok(String(upstreamHeaders['sec-websocket-extensions']).includes('permessage-deflate'));
    const plainReceived = once(plain, 'message');
    plain.send(JSON.stringify({ type: 'response.create', model: 'alias' }));
    await plainReceived;
    const plainClosed = once(plain, 'close');
    plain.close();
    await plainClosed;
  } finally {
    await new Promise<void>(resolve => wss.close(() => resolve()));
    await new Promise<void>(resolve => proxy.close(() => resolve()));
    await new Promise<void>(resolve => upstream.close(() => resolve()));
    fs.rmSync(dir, { recursive: true, force: true });
  }
}

void run().catch(error => { process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`); process.exitCode = 1; });
