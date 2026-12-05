/** WebSocket 两端独立协商压缩；录制器仍接收进入代理的原始帧字节。 */
import type { IncomingMessage } from 'node:http';
import type { Duplex } from 'node:stream';
import WebSocket, { WebSocketServer, type RawData } from 'ws';
import type { WsCaptureCloseReason } from './recorder/protocol';
import { filterHeaders } from './proxy-headers';

interface BridgeOptions {
  req: IncomingMessage;
  socket: Duplex;
  head: Buffer;
  target: string;
  onRequestChunk(chunk: Buffer): void;
  onResponseChunk(chunk: Buffer): void;
  finish(reason: WsCaptureCloseReason, error?: string): void;
  /** 相邻客户端可通过链路头识别本节点；握手成功后写回节点声明。 */
  chainResponse?: boolean;
}

const chainHeaderNames = new Set(['x-ssei-protocol', 'x-ssei-trace', 'x-ssei-hop', 'x-ssei-node']);

function removeChainHeaderLines(headers: string[]): void {
  for (let index = headers.length - 2; index >= 0; index -= 2) {
    if (chainHeaderNames.has(headers[index].toLowerCase())) headers.splice(index, 2);
  }
}

/** 先验证上游握手，再向客户端确认升级；两侧的压缩与子协议分别由 ws 管理。 */
export function bridgeCompressedWebSocket(options: BridgeOptions): void {
  const { req, socket, head, onRequestChunk, onResponseChunk, finish, chainResponse } = options;
  const upstreamHeaders = filterHeaders(req.headers);
  for (const value of String(req.headers.connection ?? '').split(',')) delete upstreamHeaders[value.trim().toLowerCase()];
  for (const name of ['host', 'sec-websocket-key', 'sec-websocket-version', 'sec-websocket-protocol', 'sec-websocket-extensions']) delete upstreamHeaders[name];
  const protocols = String(req.headers['sec-websocket-protocol'] ?? '').split(',').map(value => value.trim()).filter(Boolean);
  const target = new URL(options.target);
  target.protocol = target.protocol === 'https:' ? 'wss:' : 'ws:';
  // ws 的默认消息大小与分片数量限制不符合本产品的转发语义。
  const common = { maxPayload: 0, maxFragments: 0, maxBufferedChunks: 0, autoPong: false,
    perMessageDeflate: { threshold: 0, concurrencyLimit: Infinity } };
  let downstream: WebSocket | undefined;
  let upstreamHeadersReceived: IncomingMessage | undefined;
  let closed = false;
  const upstream = new WebSocket(target, protocols, { ...common, headers: upstreamHeaders });

  function end(reason: WsCaptureCloseReason, error?: string): void {
    if (closed) return;
    closed = true;
    finish(reason, error);
  }

  upstream.on('upgrade', response => {
    upstreamHeadersReceived = response;
    // ws 在发出 upgrade 后才向 socket 放回 head，因此监听能覆盖同包首帧。
    // ws 的接收器可能原地修改 Buffer；队列异步消费，因此入队前必须复制。
    response.socket.on('data', chunk => onResponseChunk(Buffer.from(chunk)));
  });

  upstream.on('unexpected-response', (_request, response) => {
    // 握手失败时保留上游的 HTTP 状态和响应，供客户端判断是否重试。
    const lines = [`HTTP/${response.httpVersion} ${response.statusCode ?? 502} ${response.statusMessage ?? ''}`];
    for (let index = 0; index < response.rawHeaders.length; index += 2) {
      const name = response.rawHeaders[index];
      const value = response.rawHeaders[index + 1];
      if (name && value !== undefined && !['connection', 'transfer-encoding'].includes(name.toLowerCase())) lines.push(`${name}: ${value}`);
    }
    socket.write(`${lines.join('\r\n')}\r\nConnection: close\r\n\r\n`);
    response.pipe(socket);
    end('upstream_error', '上游拒绝 WebSocket 升级');
  });

  upstream.on('open', () => {
    if (socket.destroyed) { upstream.terminate(); return; }
    const server = new WebSocketServer({ ...common, noServer: true, clientTracking: false,
      handleProtocols: () => upstream.protocol || false });
    // 复制业务响应头，不复制由本次客户端握手生成的协议头。
    server.on('headers', headers => {
      const raw = upstreamHeadersReceived?.rawHeaders ?? [];
      for (let index = 0; index < raw.length; index += 2) {
        const name = raw[index];
        const value = raw[index + 1];
        if (!name || value === undefined || ['connection', 'upgrade', 'sec-websocket-accept', 'sec-websocket-protocol', 'sec-websocket-extensions'].includes(name.toLowerCase())) continue;
        headers.push(`${name}: ${value}`);
      }
      // 上游可能伪造链路私有头；节点声明只能由本进程写入。
      removeChainHeaderLines(headers);
      if (chainResponse) {
        headers.push('X-Ssei-Protocol: 1', 'X-Ssei-Node: server');
      }
    });
    socket.pause();
    socket.on('data', chunk => onRequestChunk(Buffer.from(chunk)));
    server.handleUpgrade(req, socket, head, client => {
      downstream = client;
      relay(client, upstream);
      relay(upstream, client);
      client.resume();
    });
  });

  function relay(source: WebSocket, destination: WebSocket): void {
    source.on('message', (data: RawData, isBinary: boolean) => {
      if (destination.readyState !== WebSocket.OPEN) return;
      // 暂停读取直至另一端写入，避免慢客户端造成无界发送队列。
      source.pause();
      destination.send(data, { binary: isBinary }, error => {
        if (error) { destination.terminate(); source.terminate(); }
        else if (source.readyState === WebSocket.OPEN) source.resume();
      });
    });
    source.on('ping', data => { if (destination.readyState === WebSocket.OPEN) destination.ping(data); });
    source.on('pong', data => { if (destination.readyState === WebSocket.OPEN) destination.pong(data); });
    source.on('close', (code, reason) => {
      if (destination.readyState === WebSocket.OPEN) {
        if (code === 1005 || code === 1006 || code === 1015) destination.close();
        else destination.close(code, reason);
      }
      end(source === upstream ? 'upstream_closed' : 'downstream_closed');
    });
    source.on('error', () => {
      end(source === upstream ? 'upstream_error' : 'downstream_closed', 'WebSocket 连接异常');
      destination.terminate();
    });
  }

  upstream.on('error', () => {
    end('upstream_error', 'WebSocket 上游连接异常');
    if (downstream) downstream.terminate();
    else if (!socket.destroyed) socket.end('HTTP/1.1 502 Bad Gateway\r\nConnection: close\r\n\r\n');
  });
  socket.once('close', () => { if (upstream.readyState !== WebSocket.CLOSED) upstream.terminate(); });
}
