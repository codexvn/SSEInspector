import { parentPort, workerData } from 'worker_threads';
import { TextDecoder } from 'util';
import fs from 'node:fs';
import path from 'node:path';
import { ResponseDecoder } from './response-decoder';
import { config, setConfig } from '../config';
import { isPassthroughEndpoint } from '../record-identity';
import { MainToRecorderMessage, RecorderRpcMethod, RecorderToMainMessage, CaptureMetadata } from './protocol';
import { createWsConnectionCapture, type WsConnectionCapture } from './ws-capture';
import { RecordedRequest, MergedContent } from '../types';
import { formatErrorChain, getLogger, serializeError } from '../logger';

if (!parentPort) throw new Error('Recorder Worker 缺少 parentPort');
setConfig(workerData.config);
const logger = getLogger('recorder-worker');

interface CaptureState {
  metadata: CaptureMetadata;
  requestChunks: Buffer[];
  responseDecoder: TextDecoder;
  responseText: string;
  requestBody?: unknown;
  requestDecodeError?: string;
  requestEnded: boolean;
  responseHeaders?: Record<string, string>;
  responseStatus?: number;
  streaming: boolean;
  record?: RecordedRequest;
  lastPublishedAt: number;
  /** WebSocket turn 专属：原始信封 NDJSON 累积，持久化时优先作为 response_body；HTTP 路径恒为空 */
  rawResponseText?: string;
  /** 分段耗时打点（epoch ms，主线程在事件发生时刻携带）：请求体发送完成 / 响应头到达 / 首个响应 chunk 到达 */
  requestEndAt?: number;
  responseStartAt?: number;
  firstChunkAt?: number;
  /** 网络层累计字节数（线上原始字节，压缩体按实际传输字节计）：请求方向 / 响应方向 */
  requestBytes: number;
  responseBytes: number;
  /** 响应侧流式统计：chunk 计数 */
  chunkCount: number;
  /** chunk 时间线：四元组 [距首 chunk 偏移 ms, 原始字节, 解码后起始字符, 解码后结束字符]，
   *  供详情页时间线可视化与按区间切出单个 chunk 的内容；设上限防止异常流撑爆内存与库 */
  chunkTimeline: Array<[number, number, number, number]>;
  /** 已解码响应文本的累计字符数（chunk 字符区间的游标） */
  decodedChars: number;
  /** 保留线上压缩字节，解压文本另行用于展示和协议解析。 */
  responseRawChunks?: Buffer[];
  responseEncoding?: string;
  responseDecompressor?: ResponseDecoder;
  responseDecodeError?: string;
  responseFinished?: boolean;
}

/** chunk 时间线记录上限：超出后统计照常，仅不再逐 chunk 记录（防御异常超大流） */
const CHUNK_TIMELINE_LIMIT = 10_000;

const captures = new Map<string, CaptureState>();
/** WS 连接级 capture 状态（lane 管理器持有 turn 明细，与 HTTP 的 captures 分离） */
const wsConnections = new Map<string, WsConnectionCapture>();
const activeUiStates = new Map<string, RecordedRequest['state']>();
let shuttingDown = false;
let messageChain = Promise.resolve();

void initialize().catch(error => {
  const detail = formatErrorChain(error);
  logger.fatal({ err: serializeError(error) }, 'Recorder Worker initialization failed');
  send({ type: 'fatal', error: detail });
  process.exitCode = 1;
});

async function initialize(): Promise<void> {
  const db = require('../db') as typeof import('../db');
  const store = require('../store') as typeof import('../store');
  await db.initDb();
  store.onUpdate(summary => {
    const previousState = activeUiStates.get(summary.id);
    const structural = previousState === undefined || previousState !== summary.state;
    if (summary.state === 'streaming') activeUiStates.set(summary.id, summary.state);
    else activeUiStates.delete(summary.id);
    send({
      type: 'ui.event',
      event: {
        recordId: summary.id,
        structural,
        payload: `data: ${JSON.stringify({ type: 'update', record: summary })}\n\n`,
      },
    });
  });
  parentPort!.on('message', enqueueMessage);
  send({ type: 'ready' });
}

/**
 * 把消息追加到串行处理链尾部。真实消息（parentPort）与 WS lane 管理器合成的
 * capture.* 消息走同一条链，保证合成消息与 ws_close 等真实消息的相对顺序。
 */
function enqueueMessage(message: MainToRecorderMessage): void {
  messageChain = messageChain
    .then(() => handleMessage(message))
    .catch(error => {
      const detail = formatErrorChain(error);
      logger.fatal({ err: serializeError(error) }, 'Recorder Worker message handling failed');
      send({ type: 'fatal', error: detail });
      process.exit(1);
    });
}

async function handleMessage(message: MainToRecorderMessage): Promise<void> {
  switch (message.type) {
    case 'capture.start':
      captures.set(message.metadata.id, {
        metadata: message.metadata,
        requestChunks: [],
        requestEnded: false,
        responseDecoder: new TextDecoder('utf-8'),
        responseText: '',
        streaming: false,
        lastPublishedAt: 0,
        requestBytes: 0,
        responseBytes: 0,
        chunkCount: 0,
        chunkTimeline: [],
        decodedChars: 0,
      });
      return;
    case 'capture.request_chunk': {
      const state = captures.get(message.id);
      if (state) {
        const chunk = Buffer.from(message.chunk);
        state.requestChunks.push(chunk);
        state.requestBytes += chunk.length;
      }
      send({ type: 'ack', id: message.id, bytes: message.chunk.byteLength });
      return;
    }
    case 'capture.request_end': {
      const state = requireCapture(message.id);
      if (Number.isFinite(message.at)) state.requestEndAt ??= message.at;
      state.requestEnded = true;
      await finishRequestCapture(state);
      // 请求体接收完成即入库（status=0，读取侧派生为 pending/等待响应）：
      // 列表在首包到达前就能看到记录，不必等上游响应。上游可能早于请求体
      // 结束就回包（早响应场景），此时响应阶段已接管落库，跳过避免状态回退
      if (!state.streaming && state.responseStatus === undefined) {
        state.record = buildRecord(state, 'pending');
        const { upsertRecord } = require('../store') as typeof import('../store');
        await upsertRecord(state.record);
      }
      return;
    }
    case 'capture.response_start':
      await startResponseCapture(requireCapture(message.id), message.status, message.headers, message.streaming, message.at);
      return;
    case 'capture.response_chunk': {
      const state = requireCapture(message.id);
      const chunk = Buffer.from(message.chunk);
      state.responseBytes += chunk.length;
      state.firstChunkAt ??= message.at;
      if (state.responseRawChunks) state.responseRawChunks.push(chunk);
      // chunk 时间线随解码同步记录：偏移、字节与解码后字符区间（带上限）
      state.chunkCount += 1;
      const charStart = state.decodedChars;
      const decoded = state.responseDecompressor ? await state.responseDecompressor.write(chunk) : state.responseRawChunks ? Buffer.alloc(0) : chunk;
      state.responseText += state.responseDecoder.decode(decoded, { stream: true });
      state.decodedChars = state.responseText.length;
      if (state.chunkTimeline.length < CHUNK_TIMELINE_LIMIT) {
        state.chunkTimeline.push([
          state.firstChunkAt != null && Number.isFinite(message.at)
            ? Math.max(0, message.at - state.firstChunkAt)
            : 0,
          chunk.length,
          charStart,
          state.decodedChars,
        ]);
      }
      // 首字耗时、累计字节与 chunk 数即时进入流式快照，列表在传输中就能看到
      if (state.record && Number.isFinite(message.at)) {
        if (state.record.firstChunkMs === undefined) {
          state.record.firstChunkMs = Math.max(0, message.at - state.metadata.startedAt);
        }
        state.record.responseBytes = state.responseBytes;
        state.record.responseChunkCount = state.chunkCount;
      }
      await publishLiveSnapshot(state);
      send({ type: 'ack', id: message.id, bytes: message.chunk.byteLength });
      return;
    }
    case 'capture.complete':
      await completeCapture(requireCapture(message.id), message.at);
      captures.delete(message.id);
      return;
    case 'capture.closed':
      await closeCapture(requireCapture(message.id), message.status, message.reason, message.at);
      captures.delete(message.id);
      return;
    case 'capture.failed':
      await failCapture(requireCapture(message.id), message.status, message.error, message.at);
      captures.delete(message.id);
      return;
    case 'capture.ws_open':
      wsConnections.set(message.metadata.id, createWsConnectionCapture(message.metadata, {
        dispatch: enqueueMessage,
        appendRawResponseText(turnId, line) {
          const state = captures.get(turnId);
          if (state) state.rawResponseText = (state.rawResponseText ?? '') + line;
        },
        warn: (event, text) => logger.warn(event, text),
      }));
      return;
    case 'capture.ws_chunk': {
      const connection = wsConnections.get(message.id);
      if (connection) {
        connection.feed(message.dir, message.chunk, message.at);
      } else {
        // ws_close 后仍可能到达的迟到 chunk 属预期竞态；debug 留痕便于排查录制缺尾
        logger.debug({ id: message.id, dir: message.dir, bytes: message.chunk.byteLength }, 'ws chunk for unknown connection dropped');
      }
      send({ type: 'ack', id: message.id, bytes: message.chunk.byteLength });
      return;
    }
    case 'capture.ws_close': {
      const connection = wsConnections.get(message.id);
      if (connection) {
        connection.close(message.reason, message.error, message.at);
        wsConnections.delete(message.id);
      }
      return;
    }
    case 'rpc':
      await handleRpc(message.correlationId, message.method, message.args);
      return;
    case 'shutdown':
      shuttingDown = true;
      await shutdown();
      return;
  }
}

async function finishRequestCapture(state: CaptureState): Promise<void> {
  if (!state.requestEnded) return;
  if (state.requestBody !== undefined || state.requestDecodeError) return;
  const { decodeRequestBody } = require('../body-decode') as typeof import('../body-decode');
  const rawBody = Buffer.concat(state.requestChunks);
  const decoded = decodeRequestBody(rawBody, state.metadata.contentEncoding);
  state.requestBody = decoded.parsed;
  state.requestDecodeError = decoded.error;
  if (decoded.error) {
    logger.warn({ requestId: state.metadata.id, detail: decoded.error }, 'captured request body decoding failed');
  }
  if (
    decoded.parsed !== undefined
    && !isPassthroughEndpoint(state.metadata.apiEndpoint)
  ) {
    await backfillToolResults(decoded.parsed, state.metadata.apiEndpoint);
  }
}

async function startResponseCapture(
  state: CaptureState,
  status: number,
  headers: Record<string, string>,
  streaming: boolean,
  responseStartAt: number,
): Promise<void> {
  await finishRequestCapture(state);
  if (Number.isFinite(responseStartAt)) state.responseStartAt ??= responseStartAt;
  state.responseStatus = status;
  state.responseHeaders = headers;
  state.streaming = streaming;
  // 原始压缩字节保留供持久化；展示及协议解析只使用增量解压后的副本。
  const encoding = String(headers['content-encoding'] ?? '').trim().toLowerCase();
  if (encoding && encoding !== 'identity') {
    state.responseEncoding = encoding;
    state.responseRawChunks = [];
    try {
      state.responseDecompressor = new ResponseDecoder(encoding);
    } catch (error) {
      state.responseDecodeError = '不支持的响应内容编码';
      logger.warn({ requestId: state.metadata.id, encoding, err: serializeError(error) }, 'response decompression initialization failed');
    }
  }
  state.record = buildRecord(state, 'streaming');
  const { upsertRecord } = require('../store') as typeof import('../store');
  await upsertRecord(state.record);
}

async function publishLiveSnapshot(state: CaptureState): Promise<void> {
  if (!state.streaming || !state.record) return;
  const now = Date.now();
  if (now - state.lastPublishedAt < 200) return;
  state.record.streamText = state.responseText;
  state.record.durationMs = now - state.metadata.startedAt;
  const { publishStreamingRecord } = require('../store') as typeof import('../store');
  publishStreamingRecord(state.record);
  state.lastPublishedAt = now;
}

async function completeCapture(state: CaptureState, endedAt: number): Promise<void> {
  await persistCompletedCapture(state, 'ok', endedAt);
}

async function closeCapture(
  state: CaptureState,
  status: number,
  reason: 'downstream_closed' | 'request_aborted',
  endedAt: number,
): Promise<void> {
  state.responseStatus ??= status;
  if (reason === 'request_aborted') {
    await persistAbortedCapture(state, status, endedAt);
    return;
  }

  await finishResponseText(state);
  if (isPassthroughEndpoint(state.metadata.apiEndpoint)) {
    // 透传不做 terminal SSE 判断；有 response_start 则记为完成，否则 partial
    if (state.record) {
      await persistCompletedCapture(state, 'client_close', endedAt);
      return;
    }
    await persistPartialCapture(state, status, '客户端在响应完成前断开', endedAt);
    return;
  }

  if (state.streaming && isTerminalCapture(state)) {
    await persistCompletedCapture(state, 'client_close', endedAt);
    return;
  }

  await persistPartialCapture(state, status, '客户端在响应完成前断开', endedAt);
}

/**
 * 分段耗时、网络字节与总耗时统一在这里结算：endedAt 是主线程在事件发生
 * 时刻打的点，用它替代处理时刻的 Date.now()，排除投递队列延迟对耗时的扭曲。
 */
function applyTimingFields(state: CaptureState, record: RecordedRequest, endedAt: number): void {
  // endedAt 非有限值（防御异常路径）时退回处理时刻，保证落库耗时恒为数字
  const end = Number.isFinite(endedAt) ? endedAt : Date.now();
  record.durationMs = Math.max(0, end - state.metadata.startedAt);
  if (state.requestEndAt != null && Number.isFinite(state.requestEndAt)) {
    record.requestSentMs = Math.max(0, state.requestEndAt - state.metadata.startedAt);
  }
  if (state.responseStartAt != null && Number.isFinite(state.responseStartAt)) {
    record.responseStartMs = Math.max(0, state.responseStartAt - state.metadata.startedAt);
  }
  const firstAt = state.firstChunkAt ?? state.responseStartAt;
  if (firstAt != null && Number.isFinite(firstAt)) {
    record.firstChunkMs = Math.max(0, firstAt - state.metadata.startedAt);
  }
  record.requestBytes = state.requestBytes;
  record.responseBytes = state.responseBytes;
  record.responseChunkCount = state.chunkCount;
  if (state.chunkTimeline.length > 0) record.responseChunkTimeline = state.chunkTimeline;
  if (state.responseDecompressor && !state.responseDecodeError) record.responseDecodedBytes = state.responseDecompressor.decodedBytes;
  if (state.responseRawChunks) record.responseRawBody = Buffer.concat(state.responseRawChunks);
}

async function persistCompletedCapture(state: CaptureState, finished: 'ok' | 'client_close', endedAt: number): Promise<void> {
  await finishRequestCapture(state);
  await finishResponseText(state);
  if (!state.record) throw new Error(`响应完成前缺少 response_start: id=${state.metadata.id}`);
  const responseContent = await buildResponseContent(state);
  state.record.responseContent = responseContent;
  state.record.responseBody = state.rawResponseText ?? state.responseText;
  // 响应字符数：速度兜底指标（usage 输出 token 缺失时按字符/秒估算）
  state.record.responseChars = (state.rawResponseText ?? state.responseText).length;
  state.record.responseHeaders = state.responseHeaders;
  state.record.responseStatus = state.responseStatus ?? 0;
  applyTimingFields(state, state.record, endedAt);
  state.record.streaming = state.streaming;
  state.record.state = 'done';
  if (state.responseDecodeError) {
    state.record.state = 'error';
    state.record.error = state.responseDecodeError;
  }
  state.record.finished = finished;
  delete state.record.streamText;

  if (isPassthroughEndpoint(state.metadata.apiEndpoint)) {
    state.record.apiUsage = undefined;
    const { upsertRecord } = require('../store') as typeof import('../store');
    await upsertRecord(state.record);
    return;
  }

  const { serializeApiUsage } = require('../api-usage') as typeof import('../api-usage');
  state.record.apiUsage = serializeApiUsage(responseContent);

  const { upsertRecord, writeToolCalls } = require('../store') as typeof import('../store');
  await writeToolCalls(state.metadata.id, await extractToolCallEntries(responseContent, state.metadata.apiEndpoint));
  await upsertRecord(state.record);
}

async function persistPartialCapture(state: CaptureState, status: number, error: string, endedAt: number): Promise<void> {
  await finishRequestCapture(state);
  await finishResponseText(state);
  const record = state.record ?? buildRecord(state, 'streaming');
  const responseContent = await buildResponseContent(state);
  record.responseStatus = status;
  record.responseHeaders = state.responseHeaders;
  record.responseBody = (state.rawResponseText ?? state.responseText) || undefined;
  record.responseChars = (state.rawResponseText ?? state.responseText).length;
  record.responseContent = responseContent;
  applyTimingFields(state, record, endedAt);
  record.state = 'error';
  record.finished = 'client_close';
  record.error = error;
  if (!isPassthroughEndpoint(state.metadata.apiEndpoint)) {
    logger.warn({
      requestId: state.metadata.id,
      status,
      durationMs: record.durationMs,
      reason: 'downstream_closed',
    }, 'captured response is incomplete');
  }
  delete record.streamText;
  if (isPassthroughEndpoint(state.metadata.apiEndpoint)) {
    record.apiUsage = undefined;
    const { upsertRecord } = require('../store') as typeof import('../store');
    await upsertRecord(record);
    return;
  }
  const { serializeApiUsage } = require('../api-usage') as typeof import('../api-usage');
  record.apiUsage = serializeApiUsage(responseContent);
  const { upsertRecord, writeToolCalls } = require('../store') as typeof import('../store');
  await writeToolCalls(state.metadata.id, await extractToolCallEntries(responseContent, state.metadata.apiEndpoint));
  await upsertRecord(record);
}

async function persistAbortedCapture(state: CaptureState, status: number, endedAt: number): Promise<void> {
  await finishResponseText(state);
  const record = state.record ?? buildRecord(state, 'streaming');
  record.responseStatus = status;
  record.responseHeaders = state.responseHeaders;
  record.responseBody = (state.rawResponseText ?? state.responseText) || undefined;
  record.responseChars = (state.rawResponseText ?? state.responseText).length;
  record.responseContent = null;
  applyTimingFields(state, record, endedAt);
  record.state = 'error';
  record.finished = 'client_close';
  record.error = '客户端在请求上传完成前断开';
  delete record.streamText;
  const { upsertRecord } = require('../store') as typeof import('../store');
  await upsertRecord(record);
}

async function failCapture(state: CaptureState, status: number, error: string, endedAt: number): Promise<void> {
  await finishRequestCapture(state);
  await finishResponseText(state);
  const record = state.record ?? buildRecord(state, 'streaming');
  record.responseStatus = status;
  record.responseHeaders = state.responseHeaders;
  record.responseBody = (state.rawResponseText ?? state.responseText) || undefined;
  record.responseChars = (state.rawResponseText ?? state.responseText).length;
  applyTimingFields(state, record, endedAt);
  record.state = 'error';
  record.finished = 'error';
  record.error = error;
  delete record.streamText;
  const { upsertRecord } = require('../store') as typeof import('../store');
  await upsertRecord(record);
}

async function finishResponseText(state: CaptureState): Promise<void> {
  if (state.responseFinished) return;
  state.responseFinished = true;
  if (state.responseDecompressor) {
    // HEAD、204 和 304 可以携带内容编码头但没有响应体。
    const decoded = state.responseBytes === 0 ? Buffer.alloc(0) : await state.responseDecompressor.finish();
    if (state.responseBytes === 0) state.responseDecompressor.close();
    state.responseText += state.responseDecoder.decode(decoded, { stream: true });
    const error = state.responseDecompressor.error;
    if (error) {
      state.responseDecodeError = '响应解压失败，内容可能不完整';
      logger.warn({ requestId: state.metadata.id, encoding: state.responseEncoding, err: serializeError(error) }, 'response decompression failed');
    }
  }
  state.responseText += state.responseDecoder.decode();
  // 超出时间线上限后，尾部字符不能归到已经记录的最后一个片段。
  if (state.chunkTimeline.length > 0 && state.chunkCount === state.chunkTimeline.length) {
    state.chunkTimeline[state.chunkTimeline.length - 1][3] = state.responseText.length;
  }
}

function isTerminalCapture(state: CaptureState): boolean {
  const { isTerminalSSE, parseSSEWithMetadata } = require('../sse-merger') as typeof import('../sse-merger');
  return isTerminalSSE(parseSSEWithMetadata(state.responseText), state.metadata.apiEndpoint);
}

/**
 * 从 capture 状态构造持久化记录。stateName 为落库时的生命周期标记：
 * pending（请求已发出待响应）/ streaming（响应已开始）/ done（完成）。
 * DB 无 state 列，读取侧由 deriveState 按 finished+error+status 派生。
 */
function buildRecord(state: CaptureState, stateName: 'pending' | 'streaming' | 'done'): RecordedRequest {
  const metadata = state.metadata;
  return {
    id: metadata.id,
    timestamp: metadata.timestamp,
    method: metadata.method,
    path: metadata.path,
    upstreamUrl: metadata.upstreamUrl,
    requestHeaders: metadata.requestHeaders,
    requestBody: state.requestBody ?? null,
    responseHeaders: state.responseHeaders,
    responseStatus: state.responseStatus ?? 0,
    responseContent: null,
    streaming: state.streaming,
    durationMs: Date.now() - metadata.startedAt,
    apiType: metadata.apiType,
    apiEndpoint: metadata.apiEndpoint,
    state: stateName,
    finished: stateName === 'done' ? 'ok' : 'pending',
    sessionId: metadata.sessionId,
    sessionIdKey: metadata.sessionIdKey,
    streamId: metadata.streamId,
    // 已知即带上分段耗时与网络字节（pending 记录可显示发送耗时，streaming 可显示首字）
    requestSentMs: state.requestEndAt != null && Number.isFinite(state.requestEndAt)
      ? Math.max(0, state.requestEndAt - metadata.startedAt)
      : undefined,
    responseStartMs: state.responseStartAt != null && Number.isFinite(state.responseStartAt)
      ? Math.max(0, state.responseStartAt - metadata.startedAt)
      : undefined,
    firstChunkMs: state.firstChunkAt != null && Number.isFinite(state.firstChunkAt)
      ? Math.max(0, state.firstChunkAt - metadata.startedAt)
      : state.responseStartAt != null && Number.isFinite(state.responseStartAt)
        ? Math.max(0, state.responseStartAt - metadata.startedAt)
        : undefined,
    requestBytes: state.requestBytes,
    responseBytes: state.responseBytes,
    responseChunkCount: state.chunkCount,
  };
}

async function buildResponseContent(state: CaptureState): Promise<MergedContent | null> {
  if (isPassthroughEndpoint(state.metadata.apiEndpoint)) {
    if (state.streaming) return null;
    try {
      return JSON.parse(state.responseText) as MergedContent;
    } catch {
      return null;
    }
  }
  if (state.streaming) {
    const { parseSSE, mergeChunks } = require('../sse-merger') as typeof import('../sse-merger');
    return mergeChunks(parseSSE(state.responseText), state.metadata.apiEndpoint);
  }
  try {
    return JSON.parse(state.responseText) as MergedContent;
  } catch (error) {
    logger.warn({ requestId: state.metadata.id, err: serializeError(error) }, 'non-streaming response JSON parsing failed');
    return null;
  }
}

async function backfillToolResults(requestBody: unknown, endpoint: CaptureMetadata['apiEndpoint']): Promise<void> {
  const { extractToolOutputs } = require('../tool-calls') as typeof import('../tool-calls');
  const { updateToolCallResults } = require('../store') as typeof import('../store');
  const updates = extractToolOutputs(requestBody, endpoint)
    .map(output => ({ tool_call_id: output.callId, result: output.result }));
  if (updates.length > 0) await updateToolCallResults(updates);
}

async function extractToolCallEntries(response: MergedContent | null, endpoint: CaptureMetadata['apiEndpoint']) {
  const { extractToolCalls } = require('../tool-calls') as typeof import('../tool-calls');
  return extractToolCalls(response, endpoint).map(candidate => ({
    tool_call_id: candidate.callId,
    tool_name: candidate.name,
    arguments: candidate.arguments,
  }));
}

async function handleRpc(correlationId: number, method: RecorderRpcMethod, args: unknown[]): Promise<void> {
  try {
    const store = require('../store') as typeof import('../store');
    let value: unknown;
    switch (method) {
      case 'web-auth.configure': {
        const auth = require('./web-auth-store') as typeof import('./web-auth-store');
        await auth.configureWebAuth(args[0] as string | null);
        break;
      }
      case 'web-auth.get': {
        const auth = require('./web-auth-store') as typeof import('./web-auth-store');
        value = await auth.getWebSession(String(args[0]));
        break;
      }
      case 'web-auth.set': {
        const auth = require('./web-auth-store') as typeof import('./web-auth-store');
        await auth.setWebSession(String(args[0]), String(args[1]), Number(args[2]));
        break;
      }
      case 'web-auth.touch': {
        const auth = require('./web-auth-store') as typeof import('./web-auth-store');
        await auth.touchWebSession(String(args[0]), Number(args[1]));
        break;
      }
      case 'web-auth.destroy': {
        const auth = require('./web-auth-store') as typeof import('./web-auth-store');
        await auth.deleteWebSession(String(args[0]));
        break;
      }
      case 'requests.list':
        value = await store.getAll(
          args[0] as number | undefined,
          args[1] as number | undefined,
          args[2] as Parameters<typeof store.getAll>[2],
          args[3] as string | undefined,
        );
        break;
      case 'requests.detail':
        value = await store.getById(String(args[0]));
        break;
      case 'requests.prev': {
        const current = await store.getById(String(args[0]));
        value = current?.sessionId
          ? await store.getPrevInSession(current.id, current.sessionId)
          : null;
        break;
      }
      case 'requests.next': {
        const current = await store.getById(String(args[0]));
        value = current?.sessionId
          ? await store.getNextInSession(current.id, current.sessionId)
          : null;
        break;
      }
      case 'requests.stats':
        value = await store.getStats();
        break;
      case 'retention.run': {
        // 配置由主线程保存，执行前强制重读文件，避免用到启动时的旧值。
        // 单次最多处理 RETENTION_ROTATE_BATCH_LIMIT 条：大批量首次清理
        // 分多轮探查消化，归档用流式 gzip 逐行写出，避免单串内存峰值与
        // 长时间阻塞 Worker 消息链
        const { getRetentionConfigFresh, shouldRotate, RETENTION_ROTATE_BATCH_LIMIT, retentionArchiveDir, buildArchiveFileName, writeArchiveFile } =
          require('../retention') as typeof import('../retention');
        const conf = getRetentionConfigFresh();
        const total = await store.countRequests();
        const decision = shouldRotate(total, conf);
        if (!decision.rotate || decision.toDelete <= 0) {
          value = { rotated: false, enabled: conf.enabled, total };
          break;
        }
        const toDelete = Math.min(decision.toDelete, RETENTION_ROTATE_BATCH_LIMIT);
        const { requests: oldest, toolCalls } = await store.getOldestRequests(toDelete);
        const archiveDir = retentionArchiveDir();
        fs.mkdirSync(archiveDir, { recursive: true });
        const fileName = buildArchiveFileName(new Date());
        await writeArchiveFile(path.join(archiveDir, fileName), {
          triggerCount: conf.triggerCount,
          keepCount: conf.keepCount,
          requests: oldest,
          toolCalls,
          rawResponses: store.iterateRawResponses(oldest.map(row => row.id)),
        });
        const deleted = await store.deleteRequests(oldest.map(row => row.id));
        logger.info({ deleted, archivedFile: fileName, total: total - deleted }, 'retention rotated');
        value = { rotated: true, deleted, archivedFile: fileName, total: total - deleted };
        break;
      }
      case 'retention.archives': {
        const { retentionArchiveDir, ARCHIVE_FILE_PATTERN } = require('../retention') as typeof import('../retention');
        const archiveDir = retentionArchiveDir();
        value = fs.existsSync(archiveDir)
          ? fs.readdirSync(archiveDir)
            .filter(name => ARCHIVE_FILE_PATTERN.test(name))
            .map(name => {
              const stat = fs.statSync(path.join(archiveDir, name));
              return { name, size: stat.size, modifiedAt: stat.mtime.toISOString() };
            })
            .sort((a, b) => b.name.localeCompare(a.name))
          : [];
        break;
      }
      case 'requests.neighbors':
        value = await store.getGlobalNeighbors(String(args[0]));
        break;
      case 'tools.list':
        value = { toolCalls: await store.getToolCalls(String(args[0])) };
        break;
      case 'tools.pair':
        value = await store.getToolCallPair(String(args[0]), String(args[1]));
        break;
    }
    send({ type: 'rpc.result', correlationId, ok: true, value });
  } catch (error) {
    const detail = formatErrorChain(error);
    logger.error({ method, err: serializeError(error) }, 'Recorder Worker RPC failed');
    send({ type: 'rpc.result', correlationId, ok: false, error: detail });
  }
}

async function shutdown(): Promise<void> {
  if (!shuttingDown) return;
  for (const state of captures.values()) state.responseDecompressor?.close();
  const { AppDataSource } = require('../db') as typeof import('../db');
  if (AppDataSource.isInitialized) await AppDataSource.destroy();
  parentPort!.close();
}

function requireCapture(id: string): CaptureState {
  const state = captures.get(id);
  if (!state) throw new Error(`Recorder capture 不存在: id=${id}`);
  return state;
}

function send(message: RecorderToMainMessage): void {
  parentPort!.postMessage(message);
}
