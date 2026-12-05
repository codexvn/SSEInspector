import { Request, Response } from 'express';
import crypto from 'crypto';
import type { IncomingHttpHeaders, IncomingMessage, ServerResponse } from 'http';
import type { ProxyServer } from 'httpxy' with { 'resolution-mode': 'import' };
import { Duplex, Readable, Transform } from 'stream';
import { pipeline } from 'node:stream';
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
  recorderAvailable,
} from './recorder/client';
import { CHAIN_NODE_HEADER, CHAIN_VERSION, CHAIN_VERSION_HEADER, parseChainRequest, removeChainHeaders } from './chain-protocol';
import { ApiEndpoint, ApiType } from './types';
import { removeWebSessionCookie } from './web-auth-cookie';
import { redactCredentialHeaders } from './credential-redact';
import { extractSessionId, filterHeaders, flattenHeaders } from './proxy-headers';
import { createContentDecoder, createEncoder, planResponseEncoding } from './proxy-compression';
import type { ResponseEncodingPlan } from './proxy-compression';
import type { CompressionOptions } from './routing';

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
  negotiateUpstream: boolean;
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
  const chainRequest = parseChainRequest(req.rawHeaders);
  // 内部链路信息只用于本服务关联，不交给模型服务或保存为业务请求头。
  removeChainHeaders(req.headers);
  const label = endpointDefinition ? 'proxy' : 'passthrough';
  const clientRequestId = firstHeader(req.headers['x-ssei-client-request-id']);
  delete req.headers['x-ssei-client-request-id'];
  // 仅认证客户端可以指定关联标识；客户端身份前缀防止不同客户端互相覆盖。
  const id = typeof res.locals.sseiClientId === 'string' && clientRequestId
    ? `client:${res.locals.sseiClientId}:${clientRequestId}` : crypto.randomUUID();
  // 分流解析：规则命中或默认上游二选一；两者皆无时明确拒绝（请求未离开本机，
  // 不产生录制记录），由调用语义保证客户端拿到可理解的错误而不是超时
  const resolved = resolveUpstream(req.path);
  if (!resolved) {
    getLogger(label).warn({ requestId: id, method: req.method, path: req.path }, 'no upstream resolved, rejecting request');
    res.status(503).json({ error: '未匹配任何分流规则且未配置默认上游' });
    return;
  }
  const proxy = await getProxyServer();

  const transportEncoding = firstHeader(req.headers['x-ssei-transport-encoding'])?.trim().toLowerCase();
  const transportToken = firstHeader(req.headers['x-ssei-client-token']);
  delete req.headers['x-ssei-transport-encoding'];
  delete req.headers['x-ssei-client-token'];
  if (transportEncoding !== undefined && (!transportToken || !['gzip', 'deflate', 'br', 'zstd'].includes(transportEncoding))) {
    // 中间件已经认证令牌；此处再次校验组合，避免单独伪造传输编码进入解析路径。
    res.status(400).json({ error: '客户端传输编码无效' });
    return;
  }
  const transportRequest = transportEncoding !== undefined;
  if (transportRequest && firstHeader(req.headers['content-encoding'])?.trim().toLowerCase() !== transportEncoding) {
    res.status(400).json({ error: '客户端传输编码与请求头不一致' });
    return;
  }
  // 外层传输编码只减少客户端到服务端的流量，记录和上游看到的是调用方原始正文。
  const requestEncoding = transportRequest ? undefined : firstHeader(req.headers['content-encoding'])?.trim().toLowerCase();
  if (transportRequest) {
    delete req.headers['content-encoding'];
    delete req.headers['content-length'];
  }
  const requestAlgorithm = resolved.compression?.request;
  const configuredResponseAlgorithms = resolved.compression?.response ?? (resolved.upstreamCompression ? ['gzip'] : []);
  const clientAcceptEncoding = firstHeader(req.headers['accept-encoding']);
  const responseAlgorithms = configuredResponseAlgorithms;
  const upstreamAcceptEncoding = responseAlgorithms.join(', ');
  const responseTransformAllowed = !['range', 'if-range', 'if-match', 'if-none-match', 'if-modified-since', 'if-unmodified-since'].some(name => req.headers[name] !== undefined)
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
  if (responseTransformAllowed && configuredResponseAlgorithms.length > 0 && responseAlgorithms.length === 0) {
    res.status(503).json({ error: '未选择任何可用的响应编码' });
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
  const redacted = redactCredentialHeaders(flattenHeaders(filterHeaders(req.headers)));
  beginCapture({
    id,
    startedAt,
    timestamp: new Date().toISOString(),
    method: req.method,
    path: req.path,
    upstreamUrl: targetUrl,
    requestHeaders: redacted.headers,
    credential: redacted.identity,
    chainTraceId: chainRequest?.traceId,
    contentEncoding,
    upstreamRequestEncoding: compressRequest ? requestAlgorithm! : (requestEncoding || 'identity'),
    apiType: endpointDefinition?.provider ?? ApiType.Passthrough,
    apiEndpoint: endpointDefinition?.endpoint ?? ApiEndpoint.Passthrough,
    sessionId: session?.value,
    sessionIdKey: session?.key,
  });
  // 只有录制器可用时才声明服务端能记录，避免让客户端误以为该请求已被采集。
  if (chainRequest && recorderAvailable()) {
    res.setHeader(CHAIN_VERSION_HEADER, CHAIN_VERSION);
    res.setHeader(CHAIN_NODE_HEADER, 'server');
  }

  const context: ProxyContext = {
    id,
    startedAt,
    label,
    targetLog,
    responseStatus: 502,
    responseStarted: false,
    downstreamClosed: false,
    finalized: false,
    negotiateUpstream: responseTransformAllowed && responseAlgorithms.length > 0,
    compression: resolved.compression,
    clientAcceptEncoding,
    responseTransformAllowed,
  };
  // 范围、条件及禁止转换的请求保留原始协商；其他请求分别处理上游和客户端的编码。
  proxyContexts.set(req, context);

  const requestTap = createRequestCaptureTap(id, context);
  context.requestTap = requestTap;
  let requestSource: Readable = req;
  let transportDecoder: Duplex | undefined;
  if (transportRequest) {
    transportDecoder = createContentDecoder(transportEncoding);
    if (!transportDecoder) {
      res.status(400).json({ error: '客户端传输编码无效' });
      return;
    }
    transportDecoder.once('error', error => {
      finalizeFailure(context, error, 'client_transport_error');
      if (!res.headersSent) res.status(400).json({ error: '客户端请求压缩数据无效' });
      else res.destroy(error);
      rejectRemainingUpload(req, res);
    });
    req.pipe(transportDecoder);
    requestSource = transportDecoder;
  }
  requestSource.pipe(requestTap);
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
    selfHandleResponse: true,
    proxyTimeout: 0,
    buffer: requestStream,
    ...(context.negotiateUpstream ? { headers: { 'accept-encoding': upstreamAcceptEncoding } } : {}),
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
    // 上游不能伪造本服务的链路响应头；版本标识由本服务自行生成。
    removeChainHeaders(proxyRes.headers);
    const responseHeaders = filterHeaders(proxyRes.headers as IncomingHttpHeaders);
    const contentType = firstHeader(proxyRes.headers['content-type']) ?? '';
    const streaming = contentType.toLowerCase().includes('text/event-stream');
    const responseEncoding = (firstHeader(proxyRes.headers['content-encoding']) ?? '').trim().toLowerCase() || 'identity';
    const responseHasBody = ![204, 205, 304].includes(context.responseStatus);
    const transformBlocked = !context.responseTransformAllowed || /\bno-transform\b/i.test(firstHeader(proxyRes.headers['cache-control']) ?? '')
      || context.responseStatus === 206 || Boolean(proxyRes.headers['content-range']);
    // 客户端要求保留原始表示时，不对未声明编码的请求应用解压设置。
    const returnCompressed = !context.responseTransformAllowed || (context.compression?.returnCompressed ?? false);
    const plan: ResponseEncodingPlan = responseHasBody
      ? planResponseEncoding(context.clientAcceptEncoding, responseEncoding, returnCompressed, transformBlocked)
      : { kind: 'passthrough', encoding: responseEncoding };
    const clientEncoding = responseHasBody && plan.kind !== 'reject' ? plan.encoding : undefined;
    beginCaptureResponse(context.id, context.responseStatus, flattenHeaders(responseHeaders), streaming, clientEncoding);
    if (context.responseTransformAllowed && responseHasBody) {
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
    if (plan.kind === 'reject') {
      finalizeFailure(context, new Error(plan.message), plan.status === 406 ? 'not_acceptable' : 'upstream_error', plan.status);
      res.writeHead(plan.status, { 'content-type': 'application/json; charset=utf-8', vary: 'Accept-Encoding' });
      res.end(JSON.stringify({ error: plan.message }));
      proxyRes.destroy();
    } else {
      forwardResponse(proxyRes, res, context, plan, streaming, req.method === 'HEAD');
    }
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

/** 按客户端协商流式转换响应；录制始终读取上游原始字节。 */
function forwardResponse(
  proxyRes: IncomingMessage,
  res: ServerResponse,
  context: ProxyContext,
  plan: Exclude<ResponseEncodingPlan, { kind: 'reject' }>,
  streaming: boolean,
  metadataOnly: boolean,
): void {
  let decoder: Duplex | undefined;
  let encoder: Transform | undefined;
  try {
    // HEAD 只需要与 GET 一致的表示元信息，不能把空响应送入编解码器。
    decoder = !metadataOnly && plan.kind === 'transform' && plan.decode ? createContentDecoder(plan.decode) : undefined;
    encoder = !metadataOnly && plan.kind === 'transform' && plan.encode ? createEncoder(plan.encode, streaming) : undefined;
  } catch (error) {
    decoder?.destroy();
    finalizeFailure(context, error, 'upstream_error', 502);
    res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ error: '无法创建响应编码转换器' }));
    proxyRes.destroy();
    return;
  }
  if (!metadataOnly && plan.kind === 'transform' && plan.decode && !decoder) {
    encoder?.destroy();
    finalizeFailure(context, new Error('上游返回了无法解码的内容编码'), 'upstream_error', 502);
    res.writeHead(502, { 'content-type': 'application/json; charset=utf-8' });
    res.end(JSON.stringify({ error: '上游返回了无法解码的内容编码' }));
    proxyRes.destroy();
    return;
  }
  const headers = filterHeaders(proxyRes.headers as IncomingHttpHeaders);
  const chainVersion = res.getHeader(CHAIN_VERSION_HEADER);
  const chainNode = res.getHeader(CHAIN_NODE_HEADER);
  if (typeof chainVersion === 'string') headers[CHAIN_VERSION_HEADER] = chainVersion;
  if (typeof chainNode === 'string') headers[CHAIN_NODE_HEADER] = chainNode;
  if (plan.kind === 'transform') {
    // 原始表示的长度和校验值不再适用于转换后的字节。
    for (const name of ['content-encoding', 'content-length', 'content-md5', 'digest', 'content-digest', 'repr-digest', 'etag', 'accept-ranges']) delete headers[name];
    if (plan.encode) headers['content-encoding'] = plan.encode;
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
  // 在 pipeline 关闭客户端连接之前记录转换错误，避免误判为客户端主动关闭。
  decoder?.once('error', error => finalizeFailure(context, error, 'upstream_error'));
  encoder?.once('error', error => finalizeFailure(context, error, 'upstream_error'));
  if (decoder && encoder) pipeline(proxyRes, decoder, encoder, res, complete);
  else if (decoder) pipeline(proxyRes, decoder, res, complete);
  else if (encoder) pipeline(proxyRes, encoder, res, complete);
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
  reason: 'upstream_aborted' | 'upstream_error' | 'not_acceptable' | 'client_transport_error',
  responseStatus = context.responseStatus,
): void {
  if (context.finalized) return;
  context.finalized = true;
  context.requestTap?.destroy();
  context.requestEncoder?.destroy();
  const detail = `${reason}: ${formatErrorChain(error)}`;
  // 406 源于客户端的协商条件，上游响应正常，按 warn 记录而不是 error。
  const logger = getLogger(context.label);
  const fields = {
    ...contextLogFields(context, responseStatus),
    reason,
    err: serializeError(error),
  };
  if (reason === 'not_acceptable') logger.warn(fields, 'proxy request failed');
  else logger.error(fields, 'proxy request failed');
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
