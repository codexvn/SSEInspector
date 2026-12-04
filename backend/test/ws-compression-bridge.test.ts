/** 验证 WebSocket 双端独立协商、原始帧录制和握手错误转发。 */
import assert from 'node:assert/strict';
import { once } from 'node:events';
import http from 'node:http';
import WebSocket, { WebSocketServer } from 'ws';
import { bridgeCompressedWebSocket } from '../src/ws-compression-bridge';
import { createWebSocketFrameParser, WS_OPCODE_TEXT } from '../src/recorder/ws-frames';

async function listen(server: http.Server): Promise<number> {
  await new Promise<void>(resolve => server.listen(0, '127.0.0.1', resolve));
  return (server.address() as { port: number }).port;
}

async function run(): Promise<void> {
  const upstreamServer = http.createServer();
  const upstreamWs = new WebSocketServer({ noServer: true, perMessageDeflate: { threshold: 0 }, maxPayload: 0 });
  let upstreamOffer = '';
  upstreamServer.on('upgrade', (req, socket, head) => {
    if (req.url === '/reject') {
      socket.end('HTTP/1.1 401 Unauthorized\r\nContent-Length: 6\r\n\r\ndenied');
      return;
    }
    assert.equal(req.url, '/base/v1/responses?test=1');
    assert.equal(req.headers['x-test'], 'value');
    upstreamOffer = String(req.headers['sec-websocket-extensions'] ?? '');
    upstreamWs.handleUpgrade(req, socket, head, conn => {
      conn.on('message', (data, binary) => conn.send(data, { binary }));
      conn.on('error', () => {});
    });
  });
  const upstreamPort = await listen(upstreamServer);
  const requestChunks: Buffer[] = [];
  const responseChunks: Buffer[] = [];
  const gateway = http.createServer();
  gateway.on('upgrade', (req, socket, head) => {
    bridgeCompressedWebSocket({ req, socket, head,
      target: `http://127.0.0.1:${upstreamPort}${req.url === '/reject' ? '/reject' : '/base/v1/responses?test=1'}`,
      // 模拟录制队列延迟读取，捕获层必须在 ws 原地解掩码前保留副本。
      onRequestChunk: chunk => requestChunks.push(chunk),
      onResponseChunk: chunk => responseChunks.push(chunk), finish: () => {},
    });
  });
  const gatewayPort = await listen(gateway);
  try {
    for (const enabled of [false, true]) {
      requestChunks.length = 0;
      responseChunks.length = 0;
      const conn = new WebSocket(`ws://127.0.0.1:${gatewayPort}/v1/responses`, {
        headers: { 'x-test': 'value' }, perMessageDeflate: enabled ? { threshold: 0 } : false,
      });
      conn.on('error', () => {});
      await once(conn, 'open');
      assert.equal(conn.extensions.includes('permessage-deflate'), enabled);
      assert.ok(upstreamOffer.includes('permessage-deflate'), '即使客户端没有协商压缩，代理也应向上游协商');
      const content = JSON.stringify({ type: 'response.create', model: 'test', text: 'abcdefgh'.repeat(4000) });
      const message = once(conn, 'message');
      conn.send(content);
      const [reply, binary] = await message;
      assert.equal(binary, false);
      assert.equal(reply.toString(), content);
      const requestFrames = createWebSocketFrameParser({ allowCompression: true }).push(Buffer.concat(requestChunks));
      const responseFrames = createWebSocketFrameParser({ allowCompression: true }).push(Buffer.concat(responseChunks));
      assert.equal(requestFrames.find(frame => frame.opcode === WS_OPCODE_TEXT)?.payload.toString(), content);
      assert.equal(responseFrames.find(frame => frame.opcode === WS_OPCODE_TEXT)?.payload.toString(), content);
      assert.ok(Buffer.concat(responseChunks).length < content.length, '上游响应应在 SSEInspector 到上游之间压缩');
      if (enabled) assert.ok(Buffer.concat(requestChunks).length < content.length, '客户端协商后请求帧应压缩');
      const pong = once(conn, 'pong');
      conn.ping('test');
      const [payload] = await pong;
      assert.equal(payload.toString(), 'test');
      const close = once(conn, 'close');
      conn.close(1000, 'done');
      await close;
    }
    const rejected = new WebSocket(`ws://127.0.0.1:${gatewayPort}/reject`);
    rejected.on('error', () => {});
    const [, response] = await once(rejected, 'unexpected-response') as [http.ClientRequest, http.IncomingMessage];
    assert.equal(response.statusCode, 401);
    const body: Buffer[] = [];
    for await (const chunk of response) body.push(Buffer.from(chunk));
    assert.equal(Buffer.concat(body).toString(), 'denied');
    rejected.terminate();
  } finally {
    await new Promise<void>(resolve => upstreamWs.close(() => resolve()));
    await new Promise<void>(resolve => gateway.close(() => resolve()));
    await new Promise<void>(resolve => upstreamServer.close(() => resolve()));
  }
}

void run().catch(error => { process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`); process.exitCode = 1; });
