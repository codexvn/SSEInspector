/**
 * WebSocket 升级接管与透明桥接（主线程数据面）。
 *
 * 职责边界：本模块只做传输层工作——升级请求路由、WebSocket 两侧压缩协商、
 * 建立双向管道、把两个方向的原始字节被动
 * tee 给 Recorder（与 HTTP 数据面的 body tee 完全对称）。帧解析、信封
 * 拆解与 lane 记录全部在 Recorder Worker 内完成（见 ws-capture.ts），
 * 主线程不解析任何 JSON/SSE（AGENTS.md 代理数据面红线第 3 条）。
 *
 * 与 Vite HMR 的共存：开发模式下 Vite 会在同一 http.Server 上监听
 * 'upgrade'（只处理 vite-hmr / vite-ping 子协议且路径等于 base），因此
 * 未命中注册表的 WebSocket 升级必须原样让位（直接 return，不碰 socket）；
 * 生产模式没有其他监听者，而 Node 在存在任意 upgrade 监听后不再自动
 * 销毁连接，必须显式 destroy 以维持默认行为。
 *
 * 非 WebSocket 升级的优雅拒绝：Node 只要有 upgrade 监听，任何带
 * Connection: Upgrade 的请求都会被 divert 进 upgrade 事件而不再走普通
 * 请求管线。JDK HttpClient（默认 HTTP/2）对明文 http:// 地址的每个新连接
 * 都会先发 h2c 升级尝试（Connection: Upgrade + Upgrade: h2c + HTTP2-Settings），
 * 若在此直接销毁，客户端的每个请求都会收到零字节重置。因此带升级语义
 * 但不是 WebSocket 的请求按 RFC 语义拒绝升级：剥除升级头后重建请求字节，
 * 重新走普通 HTTP/1.1 管线，客户端收到普通响应并继续在原连接上使用 1.1。
 */
import crypto from 'node:crypto';
import type { IncomingMessage, Server } from 'node:http';
import type { Socket } from 'node:net';
import type { Duplex } from 'node:stream';
import { findWsEndpointDefinition, type EndpointDefinition } from './endpoints';
import { resolveUpstream } from './routing';
import { beginWsCapture, endWsCapture, recorderAvailable, wsCaptureChunk } from './recorder/client';
import type { WsCaptureCloseReason } from './recorder/protocol';
import { extractSessionId, filterHeaders, flattenHeaders } from './proxy-headers';
import { redactCredentialHeaders } from './credential-redact';
import { CHAIN_NODE_HEADER, parseChainRequest, removeChainHeaders } from './chain-protocol';
import { getLogger, serializeError } from './logger';

import { removeWebSessionCookie } from './web-auth-cookie';
import { bridgeCompressedWebSocket } from './ws-compression-bridge';

const logger = getLogger('ws-proxy');

export interface UpgradeHandlerOptions {
  /** 开发模式下存在 Vite HMR 的 upgrade 监听，未命中路径必须让位 */
  isDev: boolean;
  /** 挂载本处理器的 http.Server：非 WebSocket 升级需要桥接回普通请求管线 */
  server: Server;
  /** 同步令牌仅用于关联客户端测得的每轮指标。 */
  authenticateClient?: (token: string) => string | null;
}

/** 判定是否为真正的 WebSocket 升级：Upgrade 令牌含 websocket 且携带握手密钥 */
function isWebSocketUpgrade(req: IncomingMessage): boolean {
  const hasToken = String(req.headers.upgrade ?? '')
    .split(',')
    .some(token => token.trim().toLowerCase() === 'websocket');
  return hasToken && req.headers['sec-websocket-key'] !== undefined;
}

/**
 * 拒绝非 WebSocket 升级并桥接回普通请求管线。
 *
 * 重建规则：请求行原样；Upgrade / HTTP2-Settings 头整体删除；Connection
 * 头剥除 upgrade / http2-settings 令牌。这三者都是逐跳头，filterHeaders
 * 转发上游时本就会剥除，因此上游收到的请求不变，仅记录中的请求头展示
 * 与原始字节有此差异。
 *
 * 同一连接可重复桥接：JDK HttpClient 对明文 http:// 的行为是每个请求都
 * 重试 h2c 升级（并非首请求一次），连接复用时后续请求会再次进入本函数，
 * 每次都需剥离重放。次数上限只防剥离逻辑失效导致的解析循环（重建字节
 * 再次触发 upgrade 事件会形成自旋耗尽内存），正常流量远达不到上限。
 */
const MAX_UPGRADE_DECLINES_PER_SOCKET = 64;

function declineUpgrade(
  server: Server,
  req: IncomingMessage,
  socket: Duplex,
  head: Buffer,
  bridgeCounts: WeakMap<Duplex, number>,
): void {
  const count = (bridgeCounts.get(socket) ?? 0) + 1;
  if (count > MAX_UPGRADE_DECLINES_PER_SOCKET) {
    logger.warn({ path: req.url, count }, 'bridged socket exceeded decline limit, destroying');
    socket.destroy();
    return;
  }
  bridgeCounts.set(socket, count);
  const lines = [`${req.method} ${req.url} HTTP/1.1`];
  for (let i = 0; i < req.rawHeaders.length; i += 2) {
    const name = req.rawHeaders[i];
    const value = req.rawHeaders[i + 1];
    if (name === undefined || value === undefined) continue;
    const lower = name.toLowerCase();
    if (lower === 'upgrade' || lower === 'http2-settings') continue;
    if (lower === 'connection') {
      const kept = value.split(',').map(token => token.trim()).filter(token => {
        const normalized = token.toLowerCase();
        return normalized !== 'upgrade' && normalized !== 'http2-settings';
      });
      if (kept.length === 0) continue;
      lines.push(`${name}: ${kept.join(', ')}`);
      continue;
    }
    lines.push(`${name}: ${value}`);
  }
  const rebuiltHead = Buffer.from(`${lines.join('\r\n')}\r\n\r\n`);
  socket.unshift(Buffer.concat([rebuiltHead, head]));
  server.emit('connection', socket as unknown as Socket);
  logger.debug(
    { path: req.url, upgrade: req.headers.upgrade, count },
    'non-websocket upgrade declined, bridged to http pipeline',
  );
}

/** 创建 http.Server 'upgrade' 事件处理器；WebSocket 升级按注册表桥接，其余升级拒绝后走普通请求管线 */
export function createUpgradeHandler(options: UpgradeHandlerOptions) {
  const bridgeCounts = new WeakMap<Duplex, number>();
  return function handleUpgrade(req: IncomingMessage, socket: Duplex, head: Buffer): void {
    if (!isWebSocketUpgrade(req)) {
      // h2c 等非 WebSocket 升级：优雅拒绝，请求继续按普通 HTTP/1.1 处理
      declineUpgrade(options.server, req, socket, head, bridgeCounts);
      return;
    }
    removeWebSessionCookie(req);
    let pathname = '/';
    let search = '';
    try {
      const parsed = new URL(req.url ?? '/', 'http://localhost');
      pathname = parsed.pathname;
      search = parsed.search;
    } catch (error) {
      // 解析失败按未注册路径处理（销毁/让位分支），debug 留痕便于排查畸形升级请求
      logger.debug({ url: req.url, err: serializeError(error) }, 'upgrade request url parse failed');
    }
    // 分流解析先于路径注册表（与 HTTP 数据面同一规则表）：命中规则先剥离
    // 前缀再做协议判定（/easytier/v1/responses → /v1/responses 命中注册表的
    // wsRoutePattern），出网路径同步改写 req.url（proxyUpgrade 以 req.url 建连）
    const resolved = resolveUpstream(pathname);
    let effectivePathname = pathname;
    if (resolved?.source === 'route' && resolved.prefix && resolved.prefix !== '/') {
      effectivePathname = pathname === resolved.prefix ? '/' : pathname.slice(resolved.prefix.length);
      req.url = effectivePathname + search;
    }
    const definition = findWsEndpointDefinition(effectivePathname);
    if (!definition) {
      if (!options.isDev) socket.destroy();
      return;
    }
    const internalNames = ['x-ssei-client-token', 'x-ssei-client-connection-id'];
    const counts = internalNames.map(name => req.rawHeaders.filter((value, index) => index % 2 === 0 && value.toLowerCase() === name).length);
    const token = req.headers['x-ssei-client-token'];
    const connectionId = req.headers['x-ssei-client-connection-id'];
    delete req.headers['x-ssei-client-token'];
    delete req.headers['x-ssei-client-connection-id'];
    delete req.headers['x-ssei-client-request-id'];
    delete req.headers['x-ssei-transport-encoding'];
    let captureId: string | undefined;
    if (counts.some(Boolean)) {
      const clientId = typeof token === 'string' && counts[0] === 1 ? options.authenticateClient?.(token) : null;
      if (!clientId || counts[1] !== 1 || typeof connectionId !== 'string' || !/^[a-f0-9]{32}$/.test(connectionId)) {
        socket.end('HTTP/1.1 400 Bad Request\r\nConnection: close\r\n\r\n');
        return;
      }
      captureId = `client:${clientId}:${connectionId}`;
    }
    // 链路标识与客户端身份不同：它只负责记录归属，不能替代令牌认证。
    const chainRequest = parseChainRequest(req.rawHeaders);
    removeChainHeaders(req.headers);
    bridge(definition, req, socket, head, pathname, effectivePathname, resolved, captureId, chainRequest?.traceId).catch(error => {
      logger.error({ path: pathname, err: serializeError(error) }, 'ws bridge failed');
      // 拨号失败时 httpxy 可能已回写错误响应；兜底销毁避免悬挂半开连接
      socket.destroy();
    });
  };
}

async function bridge(
  definition: EndpointDefinition,
  req: IncomingMessage,
  socket: Duplex,
  head: Buffer,
  /** 客户端原始路径（录制记录保留），可能与出网路径不同（规则命中剥离前缀） */
  clientPathname: string,
  effectivePathname: string,
  resolved: ReturnType<typeof resolveUpstream>,
  captureId?: string,
  chainTraceId?: string,
): Promise<void> {
  // 无上游可用时以 503 明确拒绝握手，让 WS 客户端拿到状态码而非裸重置。
  // 出网路径已由调用方按分流规则改写进 req.url；此处 origin 建连、req.url 带出
  if (!resolved) {
    logger.warn({ path: clientPathname }, 'no upstream resolved, rejecting websocket upgrade');
    socket.end('HTTP/1.1 503 Service Unavailable\r\nConnection: close\r\n\r\n');
    return;
  }
  const origin = new URL(resolved.upstream).origin;
  const id = captureId ?? crypto.randomUUID();
  const startedAt = Date.now();
  const upstreamBase = new URL(resolved.upstream).pathname.replace(/\/$/, '');
  const targetPath = `${upstreamBase}${effectivePathname}`;
  const target = `${origin}${targetPath}`;
  const session = extractSessionId(req);
  // 保留客户端的扩展协商，上游确认后两端可直接使用 permessage-deflate。
  const wsCompressionOffered = /(?:^|,)\s*permessage-deflate(?:\s*;|\s*(?:,|$))/i
    .test(req.headers['sec-websocket-extensions'] ?? '');

  logger.info({ requestId: id, method: 'WS', path: clientPathname, target }, 'ws connection started');
  const redacted = redactCredentialHeaders(flattenHeaders(filterHeaders(req.headers)));
  beginWsCapture({
    id,
    startedAt,
    timestamp: new Date().toISOString(),
    method: 'WS',
    path: clientPathname,
    upstreamUrl: target,
    requestHeaders: redacted.headers,
    credential: redacted.identity,
    apiType: definition.provider,
    apiEndpoint: definition.endpoint,
    sessionId: session?.value,
    sessionIdKey: session?.key,
    chainTraceId,
    wsCompressionOffered: wsCompressionOffered || resolved.compression?.websocket === true,
  });

  let finished = false;
  const finish = (reason: WsCaptureCloseReason, error?: string): void => {
    if (finished) return;
    finished = true;
    endWsCapture(id, reason, error);
    const fields = { requestId: id, status: 101, durationMs: Date.now() - startedAt, reason };
    if (reason === 'downstream_closed') logger.info(fields, 'ws connection ended');
    else logger.warn({ ...fields, err: error }, 'ws connection ended');
  };

  // 生命周期监听先挂（不触发数据流动）。WS 是全双工协议，不存在合法半关闭：
  // 收到 FIN（end）或 RST（close/error）都视为该侧离开，先到者定原因。
  // 字节 tee 必须等 proxyUpgrade resolve 之后再挂——此前两个 socket 都没有
  // 消费者、处于暂停态，早期字节安全缓存在流内部，pipe 建立后与 tee 同步
  // 流出。反之，若在拨号前就挂 data 监听，会立刻把流切到 flowing 模式：
  // pipe 建立前到达的帧被 tee 独占消费，转发路径将永久丢失这些字节。
  socket.once('close', () => finish('downstream_closed'));
  socket.once('end', () => finish('downstream_closed'));
  socket.once('error', error => finish('downstream_closed', error.message));

  if (resolved.compression?.websocket) {
    bridgeCompressedWebSocket({ req, socket, head, target: `${target}${new URL(req.url ?? '/', 'http://localhost').search}`,
      onRequestChunk: chunk => wsCaptureChunk(id, 'request', chunk),
      onResponseChunk: chunk => wsCaptureChunk(id, 'response', chunk), finish, chainResponse: chainTraceId !== undefined && recorderAvailable() });
    return;
  }

  // httpxy 只接收 origin；目标地址自带的路径需显式拼到请求路径之前。
  req.url = targetPath + new URL(req.url ?? '/', 'http://localhost').search;
  // 链路响应头不属于业务协议；上游返回后立即移除，成功握手时替换为本节点声明。
  delete req.headers[CHAIN_NODE_HEADER];
  const { proxyUpgrade } = await import('httpxy');
  const originalWrite = socket.write.bind(socket);
  const announceChain = chainTraceId !== undefined && recorderAvailable();
  // httpxy 把上游 101 头原样写给客户端；链路私有头必须在写入前移除并替换为本节点声明。
  socket.write = function patchedWrite(this: Socket, chunk: unknown, encoding?: unknown, callback?: unknown) {
    if (typeof chunk !== 'string' && !Buffer.isBuffer(chunk) && !(chunk instanceof Uint8Array)) {
      return originalWrite(chunk as never, encoding as never, callback as never);
    }
    const header = typeof chunk === 'string' ? Buffer.from(chunk) : Buffer.from(chunk as Uint8Array);
    const end = header.indexOf('\r\n\r\n');
    if (end >= 0) {
      const lines = header.subarray(0, end).toString('utf8').split('\r\n');
      const status = lines[0] ?? '';
      const kept = lines.slice(1).filter(line => {
        const name = line.slice(0, line.indexOf(':')).trim().toLowerCase();
        return name !== 'x-ssei-protocol' && name !== 'x-ssei-trace' && name !== 'x-ssei-hop' && name !== 'x-ssei-node';
      });
      if (announceChain) kept.push('X-Ssei-Protocol: 1', 'X-Ssei-Node: server');
      const rebuilt = Buffer.from(`${[status, ...kept].join('\r\n')}\r\n\r\n`);
      const rest = header.subarray(end + 4);
      const replacement = Buffer.concat([rebuilt, rest]);
      if (typeof encoding === 'function') return originalWrite(replacement, encoding as (error?: Error | null) => void);
      return originalWrite(replacement, encoding as never, callback as never);
    }
    return originalWrite(chunk as never, encoding as never, callback as never);
  } as never;
  const proxySocket = await proxyUpgrade(origin, req, socket, head, { changeOrigin: true, xfwd: false });
  socket.on('data', chunk => wsCaptureChunk(id, 'request', chunk));
  proxySocket.on('data', chunk => wsCaptureChunk(id, 'response', chunk));
  proxySocket.once('close', () => finish('upstream_closed'));
  proxySocket.once('end', () => finish('upstream_closed'));
  proxySocket.once('error', error => finish('upstream_error', error.message));
}
