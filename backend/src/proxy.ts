import { Request, Response } from 'express';
import crypto from 'crypto';
import type { IncomingHttpHeaders, IncomingMessage, ServerResponse } from 'http';
import type { ProxyServer } from 'httpxy' with { 'resolution-mode': 'import' };
import { Transform } from 'stream';
import { pipeline } from 'node:stream';
import { createZstdCompress } from 'node:zlib';
import { EndpointDefinition } from './endpoints';
import { formatErrorChain, getLogger, serializeError } from './logger';
import { resolveUpstream } from './routing';
import {
  beginCapture,
  beginCaptureResponse,
  captureRequestChunk,
  captureResponseChunk,
  closeCapture,
  completeCapture,
  endCaptureRequest,
  failCapture,
} from './recorder/client';
import { ApiEndpoint, ApiType } from './types';
import { removeWebSessionCookie } from './web-auth-cookie';
import { extractSessionId, filterHeaders, flattenHeaders } from './proxy-headers';
import { createContentDecoder, createEncoder, preferredEncoding, rejectsIdentity } from './proxy-compression';
import type { CompressionAlgorithm, CompressionOptions } from './routing';

export { extractSessionId, filterHeaders, flattenHeaders } from './proxy-headers';

interface ProxyContext {
  id: string;
  startedAt: number;
  label: 'proxy' | 'passthrough';
  targetLog: string;
  responseStatus: number;
  responseStarted: boolean;
  downstreamClosed: boolean;
  finalized: boolean;
  requestTap?: Transform;
  requestEncoder?: Transform;
  decompressForClient: boolean;
  forceCompression: boolean;
  compression?: CompressionOptions;
  clientAcceptEncoding?: string;
  responseTransformAllowed: boolean;
}

/** 错误响应发出后，等待客户端结束上传的宽限期。 */
const UPLOAD_DRAIN_GRACE_MS = 5000;

let proxyServerPromise: Promise<ProxyServer> | null = null;
const proxyContexts = new WeakMap<IncomingMessage, ProxyContext>();

export async function handlePassthrough(req: Request, res: Response): Promise<void> {
  await forward(req, res);
}

export async function handleProxy(req: Request, res: Response, endpointDefinition: EndpointDefinition): Promise<void> {
  await forward(req, res, endpointDefinition);
}

export async function initializeProxy(): Promise<void> {
  await getProxyServer();
}

async function forward(req: Request, res: Response, endpointDefinition?: EndpointDefinition): Promise<void> {
  removeWebSessionCookie(req);
  const label = endpointDefinition ? 'proxy' : 'passthrough';
  const id = crypto.randomUUID();
  // 分流解析：规则命中或默认上游二选一；两者皆无时明确拒绝（请求未离开本机，
  // 不产生录制记录），由调用语义保证客户端拿到可理解的错误而不是超时
  const resolved = resolveUpstream(req.path);
  if (!resolved) {
    getLogger(label).warn({ requestId: id, method: req.method, path: req.path }, 'no upstream resolved, rejecting request');
    res.status(503).json({ error: '未匹配任何分流规则且未配置默认上游' });
    return;
  }
  const proxy = await getProxyServer();

  const requestEncoding = firstHeader(req.headers['content-encoding'])?.trim().toLowerCase();
  const requestAlgorithm = resolved.compression?.request;
  const responseTransformAllowed = req.method !== 'HEAD'
    && !['range', 'if-range', 'if-match', 'if-none-match', 'if-modified-since', 'if-unmodified-since'].some(name => req.headers[name] !== undefined)
    && !/\bno-transform\b/i.test(firstHeader(req.headers['cache-control']) ?? '');
  const hasRequestBody = req.headers['transfer-encoding'] !== undefined && requestAlgorithm && (!requestEncoding || requestEncoding === 'identity')
    ? await hasChunkedRequestBody(req)
    : req.headers['content-length'] !== undefined && req.headers['content-length'] !== '0';
  const compressRequest = Boolean(requestAlgorithm && hasRequestBody && (!requestEncoding || requestEncoding === 'identity'));
  if (compressRequest && (/\bno-transform\b/i.test(firstHeader(req.headers['cache-control']) ?? '')
    || /^AWS4-HMAC-SHA256\b/i.test(firstHeader(req.headers.authorization) ?? '')
    || ['content-md5', 'digest', 'content-digest', 'repr-digest', 'signature', 'signature-input'].some(name => req.headers[name] !== undefined))) {
    res.status(409).json({ error: '请求包含禁止转换的声明或正文校验信息，无法压缩转发' });
    return;
  }
  if (((compressRequest && requestAlgorithm === 'zstd')
    || (responseTransformAllowed && req.headers['accept-encoding'] === undefined && resolved.compression?.response.includes('zstd'))
    || (responseTransformAllowed && resolved.compression?.compressIdentity && preferredEncoding(firstHeader(req.headers['accept-encoding']), resolved.compression.response) === 'zstd'))
    && typeof createZstdCompress !== 'function') {
    res.status(503).json({ error: '当前 Node.js 运行时不支持 zstd，请升级后重试' });
    return;
  }

  // 规则命中时剥离被匹配的前缀（挂载点语义）：/easytier/v1/models → 上游收到
  // /v1/models；需在上游保留前缀的场景把前缀写进规则上游地址的路径即可组合
  // 还原。根前缀 / 无可剥离；query 串原样保留。默认上游不剥离。
  let outgoingUrl = req.originalUrl;
  if (resolved.source === 'route' && resolved.prefix && resolved.prefix !== '/') {
    const searchIndex = req.originalUrl.indexOf('?');
    const search = searchIndex >= 0 ? req.originalUrl.slice(searchIndex) : '';
    const stripped = req.path === resolved.prefix ? '/' : req.path.slice(resolved.prefix.length);
    outgoingUrl = stripped + search;
  }
  const targetUrl = resolved.upstream.replace(/\/$/, '') + outgoingUrl;
  const target = new URL(targetUrl);
  const targetLog = `${target.origin}${target.pathname}`;
  // 所有经 forward 的代理流量都记录（含未注册 path 的透传）
  const startedAt = Date.now();
  getLogger(label).info({
    requestId: id,
    method: req.method,
    path: req.path,
    target: targetLog,
  }, 'proxy request started');
  const session = extractSessionId(req);
  const contentEncoding = firstHeader(req.headers['content-encoding']);
  beginCapture({
    id,
    startedAt,
    timestamp: new Date().toISOString(),
    method: req.method,
    path: req.path,
    upstreamUrl: targetUrl,
    requestHeaders: flattenHeaders(filterHeaders(req.headers)),
    contentEncoding,
    upstreamRequestEncoding: compressRequest ? requestAlgorithm! : (requestEncoding || 'identity'),
    apiType: endpointDefinition?.provider ?? ApiType.Passthrough,
    apiEndpoint: endpointDefinition?.endpoint ?? ApiEndpoint.Passthrough,
    sessionId: session?.value,
    sessionIdKey: session?.key,
  });

  const context: ProxyContext = {
    id,
    startedAt,
    label,
    targetLog,
    responseStatus: 502,
    responseStarted: false,
    downstreamClosed: false,
    finalized: false,
    decompressForClient: false,
    forceCompression: false,
    compression: resolved.compression,
    clientAcceptEncoding: firstHeader(req.headers['accept-encoding']),
    responseTransformAllowed,
  };
  // 客户端已指定内容编码时保留原值；条件请求和范围请求依赖原始表示的校验信息。
  const responseAlgorithms = resolved.compression?.response ?? (resolved.upstreamCompression ? ['gzip'] : []);
  const forceCompression = responseAlgorithms.length > 0 && context.responseTransformAllowed
    && req.headers['accept-encoding'] === undefined;
  context.decompressForClient = (forceCompression && !resolved.compression?.returnCompressed)
    || Boolean(context.responseTransformAllowed && resolved.compression?.compressIdentity && context.clientAcceptEncoding !== undefined);
  context.forceCompression = forceCompression;
  proxyContexts.set(req, context);

  const requestTap = createRequestCaptureTap(id, context);
  context.requestTap = requestTap;
  req.pipe(requestTap);
  let requestStream: Transform = requestTap;
  if (compressRequest && requestAlgorithm) {
    const encoder = createEncoder(requestAlgorithm);
    context.requestEncoder = encoder;
    encoder.once('error', error => {
      finalizeFailure(context, error, 'upstream_error');
      if (!res.headersSent) res.status(502).json({ error: '请求压缩失败' });
      else res.destroy(error);
      rejectRemainingUpload(req, res);
    });
    requestTap.pipe(encoder);
    requestStream = encoder;
    delete req.headers['content-length'];
    delete req.headers['transfer-encoding'];
    req.headers['content-encoding'] = requestAlgorithm;
  }

  // httpxy 以 req.url 作为出网路径：命中规则时改写为剥离前缀后的路径。
  // capture 快照已取原始 req.path，记录不受影响；upstreamUrl 元数据与
  // 实际出网路径一致
  if (resolved.source === 'route' && resolved.prefix && resolved.prefix !== '/') {
    req.url = outgoingUrl;
  }

  req.once('aborted', () => {
    finalizeClosed(context, 499, 'request_aborted');
  });
  res.once('close', () => {
    if (res.writableFinished || context.finalized) return;
    context.downstreamClosed = true;
    finalizeClosed(context, context.responseStarted ? context.responseStatus : 499, 'downstream_closed');
  });

  await proxy.web(req, res, {
    target: resolved.upstream,
    changeOrigin: true,
    xfwd: false,
    followRedirects: false,
    selfHandleResponse: context.decompressForClient,
    proxyTimeout: 0,
    buffer: requestStream,
    ...(forceCompression ? { headers: { 'accept-encoding': responseAlgorithms.join(', ') } } : {}),
  });
}

/** 分块请求可能没有正文；只探查首字节并放回流中，不缓存整个上传。 */
function hasChunkedRequestBody(req: IncomingMessage): Promise<boolean> {
  return new Promise((resolve, reject) => {
    const cleanup = () => {
      req.off('readable', inspect);
      req.off('end', onEnd);
      req.off('aborted', onAborted);
      req.off('error', onError);
    };
    const onEnd = () => { cleanup(); resolve(false); };
    const onAborted = () => { cleanup(); reject(new Error('请求上传中断')); };
    const onError = (error: Error) => { cleanup(); reject(error); };
    const inspect = () => {
      const chunk = req.read(1) as Buffer | null;
      if (chunk) {
        req.unshift(chunk);
        cleanup();
        resolve(true);
      } else if (req.readableEnded) onEnd();
    };
    req.on('readable', inspect);
    req.once('end', onEnd);
    req.once('aborted', onAborted);
    req.once('error', onError);
    inspect();
  });
}

function createRequestCaptureTap(id: string, context: ProxyContext): Transform {
  const tap = new Transform({
    transform(value: Buffer | string, _encoding, callback) {
      const chunk = typeof value === 'string' ? Buffer.from(value) : value;
      if (!context.finalized) captureRequestChunk(id, chunk);
      callback(null, chunk);
    },
  });
  tap.once('finish', () => {
    if (!context.finalized) endCaptureRequest(id);
  });
  return tap;
}

async function getProxyServer(): Promise<ProxyServer> {
  proxyServerPromise ??= import('httpxy').then(({ createProxyServer }) => {
    const proxy = createProxyServer({
      changeOrigin: true,
      xfwd: false,
      followRedirects: false,
      proxyTimeout: 0,
    });
    registerProxyEvents(proxy);
    return proxy;
  });
  return proxyServerPromise;
}

function registerProxyEvents(proxy: ProxyServer): void {
  proxy.on('proxyRes', (proxyRes, req, res) => {
    const context = proxyContexts.get(req);
    if (!context || context.finalized) return;
    context.responseStarted = true;
    context.responseStatus = proxyRes.statusCode ?? 502;
    const responseHeaders = filterHeaders(proxyRes.headers as IncomingHttpHeaders);
    const contentType = firstHeader(proxyRes.headers['content-type']) ?? '';
    const streaming = contentType.toLowerCase().includes('text/event-stream');
    const responseEncoding = (firstHeader(proxyRes.headers['content-encoding']) ?? '').trim().toLowerCase() || 'identity';
    const responseHasBody = ![204, 205, 304].includes(context.responseStatus);
    const transformBlocked = /\bno-transform\b/i.test(firstHeader(proxyRes.headers['cache-control']) ?? '')
      || context.responseStatus === 206 || Boolean(proxyRes.headers['content-range']);
    let clientEncoding: string | undefined = responseHasBody ? responseEncoding : undefined;
    if (context.decompressForClient && responseHasBody) {
      if (context.forceCompression && !context.compression?.returnCompressed && responseEncoding !== 'identity') {
        clientEncoding = !transformBlocked && ['gzip', 'x-gzip', 'deflate', 'br', 'zstd'].includes(responseEncoding) ? 'identity' : undefined;
      } else if (responseEncoding === 'identity' && !transformBlocked && context.compression?.compressIdentity) {
        clientEncoding = preferredEncoding(context.clientAcceptEncoding, context.compression.response) ?? 'identity';
      }
    }
    beginCaptureResponse(context.id, context.responseStatus, flattenHeaders(responseHeaders), streaming, clientEncoding);
    if (context.forceCompression) {
      const vary = firstHeader(proxyRes.headers.vary);
      if (!vary) proxyRes.headers.vary = 'Accept-Encoding';
      else if (!vary.split(',').some(value => ['*', 'accept-encoding'].includes(value.trim().toLowerCase()))) proxyRes.headers.vary = `${vary}, Accept-Encoding`;
    }
    proxyRes.on('data', (value: Buffer | string) => {
      if (context.finalized) return;
      captureResponseChunk(context.id, typeof value === 'string' ? Buffer.from(value) : value);
    });
    proxyRes.once('aborted', () => {
      if (!context.downstreamClosed) finalizeFailure(context, new Error('上游响应异常中断'), 'upstream_aborted');
    });
    proxyRes.once('close', () => {
      if (!proxyRes.complete && !context.downstreamClosed) {
        finalizeFailure(context, new Error('上游响应在完成前关闭'), 'upstream_aborted');
      }
    });
    if (context.decompressForClient) forwardDecodedResponse(proxyRes, res, context);
  });
  proxy.on('end', (req) => {
    const context = proxyContexts.get(req);
    // 接管响应时，上游结束早于解压管道结束，最终状态由管道回调决定。
    if (!context || context.decompressForClient) return;
    finalizeComplete(context);
  });
  proxy.on('econnreset', (_error, req) => {
    const context = proxyContexts.get(req);
    if (!context || context.finalized) return;
    context.downstreamClosed = true;
    finalizeClosed(context, context.responseStarted ? context.responseStatus : 499, 'downstream_closed');
  });
  proxy.on('error', (error, req, res) => {
    const context = req ? proxyContexts.get(req) : undefined;
    if (context?.downstreamClosed) return;
    if (context) finalizeFailure(context, error, 'upstream_error');
    if (res && 'headersSent' in res && !res.headersSent) {
      res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' });
      res.end(JSON.stringify({ error: 'Upstream unreachable' }));
    } else if (res && 'destroyed' in res && !res.destroyed) {
      res.destroy(error);
    }
    // WebSocket 升级失败时 httpxy 传入的是 socket，没有可结束的 HTTP 响应
    if (res && 'headersSent' in res) rejectRemainingUpload(req, res);
  });
}

/**
 * 错误响应发出后客户端可能仍在继续上传。代理已不再读取请求体，写缓冲填满后
 * 客户端会一直等待 drain；这里让连接在错误响应发完后关闭，使客户端及时中断上传。
 * 错误响应尚未写出时只停止读取，避免客户端把连接重置误认为没有收到响应。
 */
function rejectRemainingUpload(req: IncomingMessage | undefined, res: ServerResponse | undefined): void {
  if (!req || !res) return;
  // 持续读取并丢弃剩余正文，避免客户端写缓冲填满后停在等待 drain。
  // 响应发完后不立即重置连接：客户端可能仍在发送，RST 会让它丢弃已到达的错误响应。
  // 改为给出宽限期，客户端仍未结束时再关闭连接，防止异常客户端长期占用连接。
  req.resume();
  res.once('finish', () => {
    if (req.readableEnded) return;
    const timer = setTimeout(() => req.destroy(), UPLOAD_DRAIN_GRACE_MS);
    timer.unref();
    req.once('end', () => clearTimeout(timer));
    req.once('close', () => clearTimeout(timer));
  });
}

/** 按客户端协商处理响应；录制始终读取上游原始字节。 */
function forwardDecodedResponse(proxyRes: IncomingMessage, res: ServerResponse, context: ProxyContext): void {
  const encoding = (firstHeader(proxyRes.headers['content-encoding']) ?? '').trim().toLowerCase();
  const hasBody = ![204, 205, 304].includes(proxyRes.statusCode ?? 502);
  // 代理已经承诺向客户端返回压缩内容时，客户端必须接受至少一种结果。它既拒绝未压缩、
  // 又不接受上游所用或代理可用的编码，说明没有任何表示能满足这个请求（RFC 9110 第 12.5.3 节），
  // 按第 15.5.7 节返回 406，而不是交付一个客户端有权拒绝的表示。
  // 仅当代理承诺返回压缩内容时才做这项检查；协商后解压的模式下，代理交付的是未压缩表示，
  // 客户端对编码的取舍已随原请求转交给上游，不在这里拦截。
  if (hasBody && context.compression?.returnCompressed && context.clientAcceptEncoding !== undefined && rejectsIdentity(context.clientAcceptEncoding)) {
    const acceptable = preferredEncoding(context.clientAcceptEncoding, context.compression?.response ?? []);
    const upstreamAccepted = encoding && encoding !== 'identity' && preferredEncoding(context.clientAcceptEncoding, [encoding as CompressionAlgorithm]);
    if (!upstreamAccepted && !(encoding === 'identity' && acceptable)) {
      finalizeFailure(context, new Error('客户端不接受任何可用的内容编码'), 'not_acceptable', 406);
      res.writeHead(406, { 'content-type': 'application/json; charset=utf-8', vary: 'Accept-Encoding' });
      res.end(JSON.stringify({ error: '客户端不接受未压缩内容，也不接受任何可用的内容编码' }));
      proxyRes.destroy();
      return;
    }
  }
  const needsDecode = hasBody && context.forceCompression && !context.compression?.returnCompressed && Boolean(encoding && encoding !== 'identity');
  const decoder = needsDecode ? createContentDecoder(encoding) : undefined;
  if (needsDecode && !decoder) {
    finalizeFailure(context, new Error('上游返回了无法向客户端转发的内容编码'), 'upstream_error');
    res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ error: '上游返回了无法向客户端转发的内容编码' }));
    proxyRes.destroy();
    return;
  }
  const compressed = Boolean(decoder && hasBody);
  // 能走到这里说明请求没有 Range，206 只可能来自上游主动返回。只解码其中一段会得到
  // 无法校验的残缺正文，no-transform 同样禁止改写，两种情况都拒绝而不是交付不完整的表示。
  const blockedTransform = /\bno-transform\b/i.test(firstHeader(proxyRes.headers['cache-control']) ?? '') || proxyRes.statusCode === 206 || Boolean(proxyRes.headers['content-range']);
  if (compressed && blockedTransform) {
    decoder?.destroy();
    finalizeFailure(context, new Error('上游禁止转换或返回了部分压缩内容'), 'upstream_error');
    res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ error: '上游禁止转换或返回了部分压缩内容' }));
    proxyRes.destroy();
    return;
  }
  const headers = filterHeaders(proxyRes.headers as IncomingHttpHeaders);
  const outputEncoding = !compressed && (!encoding || encoding === 'identity') && hasBody && !blockedTransform && context.compression?.compressIdentity
    ? preferredEncoding(context.clientAcceptEncoding, context.compression.response) : undefined;
  const encoder = outputEncoding ? createEncoder(outputEncoding, (firstHeader(proxyRes.headers['content-type']) ?? '').toLowerCase().includes('text/event-stream')) : undefined;
  if (compressed || encoder) {
    // 原始表示的长度和校验值不再适用于解压后的字节。
    for (const name of ['content-encoding', 'content-length', 'content-md5', 'digest', 'content-digest', 'repr-digest', 'etag', 'accept-ranges']) delete headers[name];
    if (outputEncoding) headers['content-encoding'] = outputEncoding;
    const vary = firstHeader(headers.vary);
    if (!vary) headers.vary = 'Accept-Encoding';
    else if (!vary.split(',').some(value => ['*', 'accept-encoding'].includes(value.trim().toLowerCase()))) headers.vary = `${vary}, Accept-Encoding`;
  }
  if (proxyRes.statusMessage) res.writeHead(proxyRes.statusCode ?? 502, proxyRes.statusMessage, headers);
  else res.writeHead(proxyRes.statusCode ?? 502, headers);
  // httpxy 与 pipeline 都监听响应关闭；仅提高此响应对象的监听数上限。
  const listenerLimit = res.getMaxListeners();
  if (listenerLimit > 0) {
    res.setMaxListeners(listenerLimit + 6);
    res.once('close', () => res.setMaxListeners(listenerLimit));
  }
  const complete = (error: NodeJS.ErrnoException | null) => {
    if (error) {
      if (!context.downstreamClosed) finalizeFailure(context, error, 'upstream_error');
    } else finalizeComplete(context);
  };
  if (compressed && decoder) {
    // 在 pipeline 关闭客户端连接之前记录解压错误，避免误判为客户端主动关闭。
    decoder.once('error', error => finalizeFailure(context, error, 'upstream_error'));
    pipeline(proxyRes, decoder, res, complete);
  }
  else if (encoder) {
    encoder.once('error', error => finalizeFailure(context, error, 'upstream_error'));
    pipeline(proxyRes, encoder, res, complete);
  }
  else pipeline(proxyRes, res, complete);
}

function finalizeComplete(context: ProxyContext): void {
  if (context.finalized) return;
  context.finalized = true;
  getLogger(context.label).info({ ...contextLogFields(context), reason: 'upstream_complete' }, 'proxy request ended');
  completeCapture(context.id);
}

function finalizeClosed(
  context: ProxyContext,
  status: number,
  reason: 'downstream_closed' | 'request_aborted',
): void {
  if (context.finalized) return;
  context.downstreamClosed = true;
  context.finalized = true;
  context.requestTap?.destroy();
  context.requestEncoder?.destroy();
  closeCapture(context.id, status, reason);
  const logger = getLogger(context.label);
  const fields = { ...contextLogFields(context, status), reason };
  if (reason === 'request_aborted') logger.warn(fields, 'proxy request aborted');
  else logger.info(fields, 'proxy request ended');
}

function finalizeFailure(
  context: ProxyContext,
  error: unknown,
  reason: 'upstream_aborted' | 'upstream_error' | 'not_acceptable',
  responseStatus = context.responseStatus,
): void {
  if (context.finalized) return;
  context.finalized = true;
  context.requestTap?.destroy();
  context.requestEncoder?.destroy();
  const detail = `${reason}: ${formatErrorChain(error)}`;
  // 406 源于客户端的协商条件，上游响应正常，按 warn 记录而不是 error。
  const log = reason === 'not_acceptable' ? getLogger(context.label).warn : getLogger(context.label).error;
  log({
    ...contextLogFields(context),
    reason,
    err: serializeError(error),
  }, 'proxy request failed');
  failCapture(context.id, responseStatus, detail);
}

function contextLogFields(context: ProxyContext, status = context.responseStatus) {
  return {
    requestId: context.id,
    status,
    durationMs: Date.now() - context.startedAt,
    target: context.targetLog,
  };
}

function firstHeader(value: string | string[] | undefined): string | undefined {
  return Array.isArray(value) ? value[0] : value;
}
