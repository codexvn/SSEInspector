import { randomUUID } from 'node:crypto';
import { TextDecoder } from 'node:util';
import type { DataSource } from 'typeorm';
import { redactCredentialHeaders } from '../credential-redact';
import { decompressBuffer } from '../body-decode';
import { ENDPOINT_DEFINITIONS } from '../endpoints';
import { serializeApiUsage } from '../api-usage';
import { extractToolCalls, extractToolOutputs } from '../tool-calls';
import { isPassthroughEndpoint } from '../record-identity';
import { extractSessionId } from '../proxy-headers';
import { mergeChunks, parseSSE } from '../sse-merger';
import { failClientSyncRecord, insertClientSyncRecord, publishClientSyncRecord, upsertClientSyncStreamingRecord } from '../store';
import { ApiEndpoint, ApiType, type MergedContent, type RecordedRequest } from '../types';
import { ClientSyncIntegrityError, readClientSyncPayload } from './client-sync-journal';
import { ResponseDecoder } from './response-decoder';
import { getLogger, serializeError } from '../logger';

const logger = getLogger('client-sync-materializer');

interface Identity { client_id: string; epoch: string; request_id: string }
interface Event { sequence: number; kind: string; metadata: string; receivedAt?: number }

class InvalidSyncEvent extends Error {
  readonly name = 'InvalidSyncEvent';
}

function object(value: unknown): Record<string, unknown> {
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new InvalidSyncEvent('同步事件字段无效');
  return value as Record<string, unknown>;
}

function parseMetadata(value: string): Record<string, unknown> {
  try { return object(JSON.parse(value)); } catch { throw new InvalidSyncEvent('同步事件元数据无效'); }
}

function headers(value: unknown): Record<string, string> {
  const result: Record<string, string> = {};
  for (const [name, raw] of Object.entries(object(value))) {
    const values = typeof raw === 'string' ? [raw] : raw;
    if (!Array.isArray(values) || !values.every(item => typeof item === 'string' && !/[\r\n]/.test(item))) {
      throw new InvalidSyncEvent('同步事件请求头无效');
    }
    result[name.toLowerCase()] = values.join(', ');
  }
  return result;
}

function milliseconds(value: unknown): number | undefined {
  return typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value / 1_000_000 : undefined;
}

/** 校验分块顺序，不能将残缺或伪造的生命周期当作完整响应。 */
function validateLifecycle(events: Event[]): void {
  let requestEnded = false;
  let responseStarted = false;
  let responseEnded = false;
  let incomplete = false;
  let failed = false;
  for (let i = 0; i < events.length; i++) {
    const kind = events[i].kind;
    if (events[i].sequence !== i) throw new InvalidSyncEvent('同步事件序号不连续');
    switch (kind) {
      case 'request.started':
        if (i !== 0) throw new InvalidSyncEvent('同步请求开始事件重复');
        break;
      case 'request.body_chunk':
        if (requestEnded) throw new InvalidSyncEvent('同步请求正文顺序无效');
        break;
      case 'request.body_completed':
        if (requestEnded) throw new InvalidSyncEvent('同步请求结束事件重复');
        requestEnded = true;
        break;
      case 'response.started':
        if (responseStarted || failed) throw new InvalidSyncEvent('同步响应开始事件无效');
        responseStarted = true;
        break;
      case 'response.body_chunk':
        if (!responseStarted || responseEnded) throw new InvalidSyncEvent('同步响应正文顺序无效');
        break;
      case 'response.completed':
        if (!responseStarted || responseEnded || incomplete || failed) throw new InvalidSyncEvent('同步响应结束事件无效');
        responseEnded = true;
        break;
      case 'capture.incomplete':
        if (incomplete || responseEnded) throw new InvalidSyncEvent('同步采集状态无效');
        incomplete = true;
        break;
      case 'request.failed':
        if (failed || responseStarted) throw new InvalidSyncEvent('同步失败状态无效');
        failed = true;
        break;
      case 'metrics.completed':
        if (i !== events.length - 1) throw new InvalidSyncEvent('同步指标事件顺序无效');
        break;
      default:
        throw new InvalidSyncEvent('同步事件类型无效');
    }
  }
  if (!incomplete && !failed && (!requestEnded || !responseEnded)) throw new InvalidSyncEvent('同步事件生命周期不完整');
}

/**
 * 采集中断原因写在客户端 capture.incomplete 事件的元数据里。
 * 旧客户端没有 reason 字段时保留通用文案；未知原因同样回落到通用文案。
 */
function incompleteText(events: Event[]): string {
  const event = events.find(item => item.kind === 'capture.incomplete');
  if (!event) return '客户端采集不完整';
  let reason: unknown;
  try {
    reason = object(JSON.parse(event.metadata)).reason;
  } catch {
    return '客户端采集不完整';
  }
  switch (reason) {
    case 'client_closed':
      return '调用方在响应完成前断开';
    case 'upstream_interrupted':
      return '上游响应在终止事件前中断';
    case 'request_incomplete':
      return '请求正文未采集完整';
    case 'proxy_panic':
      return '代理处理响应时异常中断';
    case 'client_restart':
      return '客户端在处理请求时重启';
    case 'websocket_incomplete':
      return 'WebSocket 连接在结束前中断';
    default:
      return '客户端采集不完整';
  }
}
function decodeRequest(bytes: Buffer, encoding: string | undefined): { parsed?: unknown; error?: string } {
  if (!bytes.length) return {};
  const normalized = (encoding ?? '').trim().toLowerCase();
  if (!/^[a-z0-9_-]*$/.test(normalized)) return { error: '请求编码无效' };
  const decoded = decompressBuffer(bytes, normalized);
  if (!decoded.ok) return { error: '请求解码失败' };
  let text: string;
  try { text = new TextDecoder('utf-8', { fatal: true }).decode(decoded.buffer); }
  catch { return { error: '请求不是 UTF-8 文本' }; }
  try { return { parsed: JSON.parse(text) }; } catch { return { parsed: text }; }
}

/** 在 Recorder Worker 串行队列中读取原始事件；调用方负责保证读取期间不删除日志。 */
async function buildRecord(db: DataSource, identity: Identity, recordId: string): Promise<{ record: RecordedRequest; entries: ReturnType<typeof extractToolCalls>; updates: ReturnType<typeof extractToolOutputs> }> {
  const keys = [identity.client_id, identity.epoch, identity.request_id];
  const events: Event[] = await db.query(`SELECT sequence, kind, metadata FROM client_sync_events
    WHERE client_id = ? AND epoch = ? AND request_id = ? ORDER BY sequence`, keys);
  validateLifecycle(events);
  const start = events.find(event => event.kind === 'request.started');
  const responseStart = events.find(event => event.kind === 'response.started');
  const final = events.find(event => event.kind === 'metrics.completed');
  if (!start || start.sequence !== 0 || !final || final !== events.at(-1)) throw new InvalidSyncEvent('同步事件生命周期不完整');
  const initial = parseMetadata(start.metadata);
  const metrics = parseMetadata(final.metadata);
  const durationMs = milliseconds(metrics.total_ns);
  if (durationMs === undefined) throw new InvalidSyncEvent('同步请求耗时无效');
  if (initial.mode !== 'direct_report' || typeof initial.method !== 'string' || typeof initial.path !== 'string' ||
      !initial.path.startsWith('/') || typeof initial.timestamp !== 'string' || !Number.isFinite(Date.parse(initial.timestamp)) ||
      typeof initial.upstream !== 'string') throw new InvalidSyncEvent('同步请求信息无效');
  const requestHeaders = headers(initial.headers);
  const session = extractSessionId({ headers: requestHeaders });
  // 凭据身份用上报的原始值计算，落库的请求头只保留开头和结尾。
  const redacted = redactCredentialHeaders(requestHeaders);
  const path = initial.path.split('?', 1)[0];
  const definitions = ENDPOINT_DEFINITIONS.filter(definition => definition.routePattern.test(path));
  const endpoint = definitions.length === 1 ? definitions[0] : undefined;
  const requestParts: Buffer[] = [];
  const responseParts: Buffer[] = [];
  for (const event of events) {
    if (event.kind !== 'request.body_chunk' && event.kind !== 'response.body_chunk') continue;
    const destination = event.kind === 'request.body_chunk' ? requestParts : responseParts;
    for await (const chunk of readClientSyncPayload(db.manager, ...keys as [string, string, string], event.sequence)) destination.push(chunk);
  }
  const requestBytes = Buffer.concat(requestParts);
  const responseBytes = Buffer.concat(responseParts);
  const request = decodeRequest(requestBytes, requestHeaders['content-encoding']);
  const response = responseStart ? parseMetadata(responseStart.metadata) : {};
  const responseHeaders = responseStart ? headers(response.headers) : {};
  const status = typeof response.status === 'number' && Number.isInteger(response.status) && response.status >= 100 && response.status <= 599 ? response.status : 0;
  const encoding = (responseHeaders['content-encoding'] ?? '').trim().toLowerCase();
  const decoded = !responseBytes.length ? { ok: true as const, buffer: Buffer.alloc(0) }
    : /^[a-z0-9_-]*$/.test(encoding) ? decompressBuffer(responseBytes, encoding)
      : { ok: false as const, error: '响应编码无效' };
  const responseText = decoded.ok ? decoded.buffer.toString('utf8') : '';
  const websocket = initial.protocol === 'websocket';
  const streaming = websocket || (responseHeaders['content-type'] ?? '').toLowerCase().includes('text/event-stream');
  let content: MergedContent | null = null;
  try {
    if (streaming && endpoint) {
      // WebSocket 上报保留原始 JSON 消息；只在合并展示时转为 SSE 数据行。
      const text = websocket ? responseText.split('\n').filter(Boolean).map(line => {
        const frame = JSON.parse(line) as { type?: string; message?: unknown };
        return `data: ${JSON.stringify(frame.type === 'message' && frame.message ? frame.message : frame)}\n\n`;
      }).join('') : responseText;
      content = mergeChunks(parseSSE(text), endpoint.endpoint);
    }
    else if (!streaming && responseText) content = JSON.parse(responseText) as MergedContent;
  } catch {
    logger.warn({ clientId: identity.client_id }, 'client sync response parsing failed');
  }
  const incomplete = events.some(event => event.kind === 'capture.incomplete');
  const failed = events.some(event => event.kind === 'request.failed');
  if (!incomplete && !failed && (!responseStart || !status || !events.some(event => event.kind === 'response.completed'))) {
    throw new InvalidSyncEvent('同步响应状态不完整');
  }
  const error = incomplete ? incompleteText(events) : failed ? '上游请求失败' : !decoded.ok ? '响应解压失败' : request.error ? '请求解码失败' : undefined;
  const apiEndpoint = endpoint?.endpoint ?? ApiEndpoint.Passthrough;
  const record: RecordedRequest = {
    id: recordId, timestamp: initial.timestamp, method: initial.method, path,
    upstreamUrl: initial.upstream, apiType: endpoint?.provider ?? ApiType.Passthrough, apiEndpoint,
    requestHeaders: redacted.headers, credentialHash: redacted.identity?.hash, credentialHint: redacted.identity?.hint,
    requestBody: request.parsed ?? null, responseHeaders, responseStatus: status,
    responseBody: responseText, responseContent: content, streaming, durationMs,
    state: error ? 'error' : 'done', finished: error ? 'error' : 'ok', error,
    requestBytes: requestBytes.length, responseBytes: responseBytes.length,
    responseChunkCount: events.filter(event => event.kind === 'response.body_chunk').length,
    requestSentMs: milliseconds(metrics.request_sent_ns), firstChunkMs: milliseconds(metrics.first_byte_ns),
    dnsMs: milliseconds(metrics.dns_ns), connectMs: milliseconds(metrics.connect_ns), tlsMs: milliseconds(metrics.tls_ns),
    connectionReused: typeof metrics.connection_reused === 'boolean' ? metrics.connection_reused : undefined,
    responseChars: responseText.length,
    sessionId: session?.value, sessionIdKey: session?.key,
    // 二进制响应可能不是 UTF-8；原始字节不能由展示文本反推。
    responseRawBody: responseBytes,
    ...(!isPassthroughEndpoint(apiEndpoint) ? { apiUsage: serializeApiUsage(content) } : {}),
  };
  return {
    record,
    entries: isPassthroughEndpoint(apiEndpoint) ? [] : extractToolCalls(content, apiEndpoint),
    updates: isPassthroughEndpoint(apiEndpoint) ? [] : extractToolOutputs(request.parsed, apiEndpoint),
  };
}

/**
 * 在途请求的增量状态。Recorder Worker 串行处理消息，状态只服务同一进程内的连续应用；
 * 进程重启后从头重放已确认事件即可重建，不依赖该状态持久化。
 */
interface PartialState {
  recordId: string;
  through: number;
  start?: Record<string, unknown>;
  requestHeaders?: Record<string, string>;
  requestParts: Buffer[];
  requestBody?: unknown;
  requestEnded: boolean;
  responseStarted: boolean;
  websocket: boolean;
  responseHeaders: Record<string, string>;
  status: number;
  streaming: boolean;
  decoder?: ResponseDecoder;
  decoderDone: boolean;
  text: string;
  textDecoder?: TextDecoder;
  responseBytes: number;
  chunkCount: number;
  startReceivedAt?: number;
  requestEndedAt?: number;
  responseStartedAt?: number;
  firstChunkAt?: number;
  lastReceivedAt?: number;
  lastWriteAt: number;
  dirty: boolean;
}

/** 同一请求的连续分块在该窗口内合并为一次记录行写入，避免逐块 fsync。 */
const PARTIAL_WRITE_INTERVAL_MS = 200;

const partialStates = new Map<string, PartialState>();

function appendText(state: PartialState, chunk: Buffer): void {
  if (!chunk.length) return;
  // 分块可能切断多字节字符，使用流式解码器保留未完成字节。
  state.textDecoder ??= new TextDecoder('utf-8');
  state.text += state.textDecoder.decode(chunk, { stream: true });
}

/** 响应结束时冲掉解压器与文本解码器的尾字节。 */
async function flushDecoders(state: PartialState): Promise<void> {
  if (state.decoder && !state.decoderDone) {
    state.decoderDone = true;
    appendText(state, await state.decoder.finish());
  }
  if (state.textDecoder) state.text += state.textDecoder.decode();
}

/** 升级前写入的事件没有接收时间，0 值不能参与耗时计算。 */
function receivedAt(event: Event): number | undefined {
  return typeof event.receivedAt === 'number' && event.receivedAt > 0 ? event.receivedAt : undefined;
}

async function applyPartialEvent(db: DataSource, keys: string[], state: PartialState, event: Event): Promise<void> {
  const at = receivedAt(event);
  if (at !== undefined) state.lastReceivedAt = at;
  switch (event.kind) {
    case 'request.started': {
      const initial = parseMetadata(event.metadata);
      if (initial.mode !== 'direct_report') return;
      state.start = initial;
      state.requestHeaders = headers(initial.headers);
      state.websocket = initial.protocol === 'websocket';
      state.startReceivedAt = at;
      return;
    }
    case 'request.body_chunk':
      for await (const chunk of readClientSyncPayload(db.manager, keys[0], keys[1], keys[2], event.sequence)) {
        state.requestParts.push(chunk);
      }
      return;
    case 'request.body_completed': {
      state.requestEnded = true;
      state.requestEndedAt = at;
      const decoded = decodeRequest(Buffer.concat(state.requestParts), state.requestHeaders?.['content-encoding']);
      if (decoded.parsed !== undefined) state.requestBody = decoded.parsed;
      // 正文已解码，原始分块不再需要；终态物化会重新读取事件。
      state.requestParts.length = 0;
      return;
    }
    case 'response.started': {
      const response = parseMetadata(event.metadata);
      state.responseStarted = true;
      state.responseStartedAt = at;
      if (typeof response.status === 'number' && Number.isInteger(response.status) &&
          response.status >= 100 && response.status <= 599) state.status = response.status;
      state.responseHeaders = headers(response.headers);
      const contentType = (state.responseHeaders['content-type'] ?? '').toLowerCase();
      state.streaming = state.websocket || contentType.includes('text/event-stream');
      const encoding = (state.responseHeaders['content-encoding'] ?? '').trim().toLowerCase();
      if (encoding && encoding !== 'identity') {
        try {
          state.decoder = new ResponseDecoder(encoding);
        } catch {
          // 未知编码的正文无法增量展示；终态会按原始字节重新处理。
          state.decoder = undefined;
        }
      }
      return;
    }
    case 'response.body_chunk': {
      for await (const chunk of readClientSyncPayload(db.manager, keys[0], keys[1], keys[2], event.sequence)) {
        state.responseBytes += chunk.length;
        state.chunkCount += 1;
        if (state.firstChunkAt === undefined) state.firstChunkAt = at;
        const decoded = state.decoder ? await state.decoder.write(chunk) : chunk;
        appendText(state, decoded);
      }
      return;
    }
    case 'response.completed':
      await flushDecoders(state);
      return;
    default:
      return;
  }
}

/** 校验并写入在途记录；同一请求复用首次分配的记录 ID，终态沿用。 */
async function writePartialRecord(db: DataSource, keys: string[], state: PartialState, committedThrough: number): Promise<void> {
  const initial = state.start!;
  if (typeof initial.method !== 'string' || typeof initial.path !== 'string' ||
      !initial.path.startsWith('/') || typeof initial.timestamp !== 'string' ||
      !Number.isFinite(Date.parse(initial.timestamp)) || typeof initial.upstream !== 'string') {
    throw new InvalidSyncEvent('同步请求信息无效');
  }
  const requestHeaders = state.requestHeaders ?? {};
  const redacted = redactCredentialHeaders(requestHeaders);
  const path = initial.path.split('?', 1)[0];
  const definitions = ENDPOINT_DEFINITIONS.filter(definition => definition.routePattern.test(path));
  const endpoint = definitions.length === 1 ? definitions[0] : undefined;
  const session = extractSessionId({ headers: requestHeaders });
  const requestBytes = state.requestParts.reduce((total, part) => total + part.length, 0);
  const elapsed = state.startReceivedAt === undefined ? 0
    : Math.max(0, (state.lastReceivedAt ?? Date.now()) - state.startReceivedAt);
  const record: RecordedRequest = {
    id: state.recordId, timestamp: initial.timestamp, method: initial.method, path,
    upstreamUrl: initial.upstream, apiType: endpoint?.provider ?? ApiType.Passthrough,
    apiEndpoint: endpoint?.endpoint ?? ApiEndpoint.Passthrough,
    requestHeaders: redacted.headers, credentialHash: redacted.identity?.hash, credentialHint: redacted.identity?.hint,
    requestBody: state.requestBody ?? null, responseHeaders: state.responseHeaders,
    responseStatus: state.status, responseContent: null, streaming: state.streaming,
    durationMs: elapsed, state: 'streaming', finished: 'pending',
    requestBytes, responseBytes: state.responseBytes, responseChunkCount: state.chunkCount,
    requestSentMs: state.startReceivedAt === undefined || state.requestEndedAt === undefined ? undefined
      : Math.max(0, state.requestEndedAt - state.startReceivedAt),
    responseStartMs: state.startReceivedAt === undefined || state.responseStartedAt === undefined ? undefined
      : Math.max(0, state.responseStartedAt - state.startReceivedAt),
    firstChunkMs: state.startReceivedAt === undefined || state.firstChunkAt === undefined ? undefined
      : Math.max(0, state.firstChunkAt - state.startReceivedAt),
    responseChars: state.text.length,
    sessionId: session?.value, sessionIdKey: session?.key,
    streamText: state.text,
  };
  // 记录行与物化标记必须一起提交：分开写入中断会留下没有标记的孤立记录。
  await db.transaction(async manager => {
    await upsertClientSyncStreamingRecord(record, manager);
    await manager.query(`INSERT INTO client_sync_materializations
      (client_id, epoch, request_id, record_id, state, applied_through)
      VALUES (?, ?, ?, ?, 'pending', ?) ON CONFLICT (client_id, epoch, request_id)
      DO UPDATE SET record_id = excluded.record_id, applied_through = excluded.applied_through, state = 'pending'`,
    [...keys, state.recordId, committedThrough]);
  });
  state.lastWriteAt = Date.now();
  state.dirty = false;
}

/** 判断合并窗口是否已到期，到期后才允许再写一次记录行。 */
function writeWindowElapsed(state: PartialState): boolean {
  return Date.now() - state.lastWriteAt >= PARTIAL_WRITE_INTERVAL_MS;
}

/** 供 Worker 判断是否需要为合并窗口设置定时补写。 */
export function hasDeferredClientSyncPartial(): boolean {
  for (const state of partialStates.values()) if (state.dirty) return true;
  return false;
}

let partialStopped = false;

/** Worker 退出时停止继续处理，避免关闭数据库后仍有写入。 */
export function stopClientSyncPartial(): void {
  partialStopped = true;
  for (const state of partialStates.values()) state.decoder?.close();
  partialStates.clear();
}

/**
 * 应用已确认的增量事件。每次处理一批候选请求，返回 true 表示本轮有进展、可以继续。
 * 只读取 committed_through 以内的事件，未确认内容不会提前出现在页面。
 * 遇到序号缺口的请求跳过并保留在队列中，不能阻塞其他请求的增量。
 */
export async function applyNextClientSyncPartial(db: DataSource): Promise<boolean> {
  if (partialStopped) return false;
  const candidates: Array<{
    clientId: string; epoch: string; requestId: string; appliedThrough: number; committedThrough: number;
  }> = await db.query(`SELECT r.client_id AS clientId, r.epoch, r.request_id AS requestId,
      COALESCE(m.applied_through, -1) AS appliedThrough, r.committed_through AS committedThrough
    FROM client_sync_requests r
    LEFT JOIN client_sync_materializations m USING (client_id, epoch, request_id)
    WHERE r.committed_through > COALESCE(m.applied_through, -1) AND (m.state IS NULL OR m.state = 'pending')
    ORDER BY r.rowid LIMIT 25`);
  let progressed = false;
  for (const candidate of candidates) {
    if (partialStopped) break;
    if (!(await applyCandidatePartial(db, candidate))) continue;
    progressed = true;
  }
  return progressed;
}

/** 处理单个候选请求；返回 true 表示本轮有可见进展。 */
async function applyCandidatePartial(db: DataSource, candidate: {
  clientId: string; epoch: string; requestId: string; appliedThrough: number; committedThrough: number;
}): Promise<boolean> {
  const keys = [candidate.clientId, candidate.epoch, candidate.requestId];
  const stateKey = keys.join('\u0000');
  let state = partialStates.get(stateKey);
  if (!state) {
    const existing: Array<{ record_id: string | null }> = await db.query(
      'SELECT record_id FROM client_sync_materializations WHERE client_id = ? AND epoch = ? AND request_id = ?', keys,
    );
    state = {
      // 内存状态不持久化：进程重启后从已确认事件的第一条重放，重建完整正文。
      recordId: existing[0]?.record_id ?? randomUUID(), through: -1,
      requestParts: [], requestEnded: false, responseStarted: false, websocket: false,
      responseHeaders: {}, status: 0, streaming: false, decoderDone: false,
      text: '', responseBytes: 0, chunkCount: 0, lastWriteAt: 0, dirty: false,
    };
    partialStates.set(stateKey, state);
  }
  try {
    const events: Event[] = await db.query(`SELECT sequence, kind, metadata, received_at AS receivedAt
      FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ?
        AND sequence > ? AND sequence <= ? ORDER BY sequence`,
    [...keys, state.through, candidate.committedThrough]);
    let applied = state.through;
    for (const event of events) {
      if (event.sequence !== applied + 1) break;
      applied = event.sequence;
      await applyPartialEvent(db, keys, state, event);
    }
    if (applied === state.through) {
      // 序号缺口或暂无新事件：合并窗口到期时补写已应用的内容，否则跳过该请求。
      if (state.dirty && state.start && writeWindowElapsed(state)) {
        await writePartialRecord(db, keys, state, applied);
        return true;
      }
      return false;
    }
    state.through = applied;
    if (!state.start) {
      // 链路指标与经 SSEInspector 转发的数据不在本机物化，标记已应用避免反复选中。
      await db.query(`INSERT INTO client_sync_materializations
        (client_id, epoch, request_id, state, applied_through) VALUES (?, ?, ?, 'pending', ?)
        ON CONFLICT (client_id, epoch, request_id)
        DO UPDATE SET applied_through = excluded.applied_through`, [...keys, applied]);
      return true;
    }
    state.dirty = true;
    if (!writeWindowElapsed(state)) return false;
    await writePartialRecord(db, keys, state, applied);
    return true;
  } catch (error) {
    if (!(error instanceof InvalidSyncEvent) && !(error instanceof ClientSyncIntegrityError)) throw error;
    // 在途解析失败不提前判死：终态材料化会给出固定原因。
    logger.warn(
      { clientId: candidate.clientId, requestId: candidate.requestId, err: serializeError(error) },
      'client sync partial apply skipped',
    );
    await db.query(`INSERT INTO client_sync_materializations
      (client_id, epoch, request_id, state, applied_through) VALUES (?, ?, ?, 'pending', ?)
      ON CONFLICT (client_id, epoch, request_id)
      DO UPDATE SET applied_through = excluded.applied_through`, [...keys, candidate.committedThrough]);
    return true;
  }
}

/** 丢弃某个请求的内存增量状态并释放解码器，终态物化后调用。 */
function forgetPartialState(keys: string[]): void {
  const key = keys.join('\u0000');
  const state = partialStates.get(key);
  state?.decoder?.close();
  partialStates.delete(key);
}

/** 完整请求只物化一次；记录、关联表与物化标记处于同一事务。 */
export async function materializeNextClientSyncRequest(db: DataSource): Promise<boolean> {
  const candidates: Identity[] = await db.query(`SELECT e.client_id, e.epoch, e.request_id
    FROM client_sync_events e JOIN client_sync_requests r USING (client_id, epoch, request_id)
    LEFT JOIN client_sync_materializations m USING (client_id, epoch, request_id)
    WHERE e.kind = 'metrics.completed' AND e.sequence <= r.committed_through
      AND (m.state IS NULL OR m.state = 'retry' OR m.state = 'pending')
    ORDER BY e.rowid LIMIT 1`);
  const identity = candidates[0];
  if (!identity) return false;
  const keys = [identity.client_id, identity.epoch, identity.request_id];
  try {
    const summary: Event[] = await db.query(`SELECT sequence, kind, metadata FROM client_sync_events
      WHERE client_id = ? AND epoch = ? AND request_id = ? ORDER BY sequence`, keys);
    const initial = summary[0] && parseMetadata(summary[0].metadata);
    if (initial?.mode === 'chain_metrics') {
      // 连接中断恢复产生的 incomplete 事件保留状态，但没有完整耗时时不伪造指标。
      const recovered = summary.length === 3 && summary[1].kind === 'capture.incomplete';
      if (typeof initial.trace_id !== 'string' || !/^[a-f0-9]{32}(?::[1-9][0-9]*)?$/.test(initial.trace_id) ||
          typeof initial.hop !== 'number' || !Number.isSafeInteger(initial.hop) || initial.hop < 0 ||
          (summary.length !== 2 && !recovered) || summary[0].kind !== 'request.started' ||
          summary.some((event, index) => event.sequence !== index) || summary.at(-1)?.kind !== 'metrics.completed') {
        throw new InvalidSyncEvent('客户端链路指标事件无效');
      }
      const metrics = parseMetadata(summary.at(-1)!.metadata);
      if (!recovered && milliseconds(metrics.total_ns) === undefined) throw new InvalidSyncEvent('客户端链路耗时无效');
      await db.transaction(async manager => {
        if (!recovered) await manager.query(`INSERT INTO client_sync_chain_metrics (trace_id, client_id, epoch, request_id, hop, metrics)
          VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (client_id, epoch, request_id)
          DO UPDATE SET trace_id = excluded.trace_id, hop = excluded.hop, metrics = excluded.metrics`,
        [initial.trace_id, ...keys, initial.hop, JSON.stringify(metrics)]);
        await manager.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, state)
          VALUES (?, ?, ?, 'completed') ON CONFLICT (client_id, epoch, request_id)
          DO UPDATE SET state = excluded.state, error = NULL`, keys);
      });
      return true;
    }
    if (initial?.mode === 'through_sseinspector') {
      const recovered = summary.length === 3 && summary[1].kind === 'capture.incomplete';
      // HTTP 使用单个请求标识；WebSocket 以连接标识和该连接内的轮次关联。
      if (!/^[a-f0-9]{32}(?::[1-9][0-9]*)?$/.test(identity.request_id) || (summary.length !== 2 && !recovered) ||
          summary[0].sequence !== 0 || summary[0].kind !== 'request.started' ||
          summary.some((event, index) => event.sequence !== index) || summary.at(-1)?.kind !== 'metrics.completed') {
        throw new InvalidSyncEvent('客户端链路指标事件无效');
      }
      const metrics = parseMetadata(summary.at(-1)!.metadata);
      if (milliseconds(metrics.total_ns) === undefined) throw new InvalidSyncEvent('客户端链路耗时无效');
      const recordId = `client:${identity.client_id}:${identity.request_id}`;
      await db.transaction(async manager => {
        if (!recovered) await manager.query('INSERT OR REPLACE INTO client_sync_linked_metrics (record_id, metrics) VALUES (?, ?)', [recordId, JSON.stringify(metrics)]);
        await manager.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, record_id, state)
          VALUES (?, ?, ?, ?, 'completed') ON CONFLICT (client_id, epoch, request_id)
          DO UPDATE SET record_id = excluded.record_id, state = excluded.state, error = NULL`, [...keys, recordId]);
      });
      return true;
    }
    // 在途阶段已经分配过记录 ID，终态沿用同一行，列表中的条目原地补齐。
    const materialized: Array<{ record_id: string | null }> = await db.query(
      'SELECT record_id FROM client_sync_materializations WHERE client_id = ? AND epoch = ? AND request_id = ?', keys,
    );
    const { record, entries, updates } = await buildRecord(db, identity, materialized[0]?.record_id ?? randomUUID());
    const traceId = initial?.trace_id;
    if (traceId !== undefined && (typeof traceId !== 'string' || !/^[a-f0-9]{32}(?::[1-9][0-9]*)?$/.test(traceId))) {
      throw new InvalidSyncEvent('客户端链路标识无效');
    }
    await db.transaction(async manager => {
      await insertClientSyncRecord(manager, record, entries.map(entry => ({
        tool_call_id: entry.callId, tool_name: entry.name, arguments: entry.arguments,
      })), updates.map(update => ({ tool_call_id: update.callId, result: update.result })),
      { clientId: identity.client_id, epoch: identity.epoch });
      if (typeof traceId === 'string') {
        const existing: Array<{ record_id: string }> = await manager.query('SELECT record_id FROM client_sync_chain_records WHERE trace_id = ?', [traceId]);
        if (existing.length && existing[0].record_id !== record.id) throw new InvalidSyncEvent('客户端链路标识已关联其他记录');
        await manager.query('INSERT INTO client_sync_chain_records (trace_id, record_id) VALUES (?, ?)', [traceId, record.id]);
      }
      await manager.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, record_id, state)
        VALUES (?, ?, ?, ?, 'completed') ON CONFLICT (client_id, epoch, request_id)
        DO UPDATE SET record_id = excluded.record_id, state = excluded.state, error = NULL`, [...keys, record.id]);
    });
    publishClientSyncRecord(record);
    forgetPartialState(keys);
  } catch (error) {
    if (!(error instanceof InvalidSyncEvent) && !(error instanceof ClientSyncIntegrityError)) throw error;
    logger.error({ clientId: identity.client_id, err: serializeError(error) }, 'client sync materialization failed');
    // 只保存代码内定义的原因文本；正文解析异常的消息可能包含片段，不写入状态列。
    const reason = error instanceof InvalidSyncEvent || error instanceof ClientSyncIntegrityError ? error.message : '同步记录处理失败';
    forgetPartialState(keys);
    // 保留在途阶段分配的记录 ID：失败的重试需要覆盖同一行，不能留下重复记录。
    const materialized: Array<{ record_id: string | null }> = await db.query(
      'SELECT record_id FROM client_sync_materializations WHERE client_id = ? AND epoch = ? AND request_id = ?', keys,
    );
    const recordId = materialized[0]?.record_id ?? null;
    await db.transaction(async manager => {
      if (recordId) await failClientSyncRecord(manager, recordId, reason);
      await manager.query(`INSERT INTO client_sync_materializations
        (client_id, epoch, request_id, record_id, state, error, failed_at)
        VALUES (?, ?, ?, ?, 'failed', ?, ?) ON CONFLICT (client_id, epoch, request_id)
        DO UPDATE SET record_id = COALESCE(excluded.record_id, client_sync_materializations.record_id),
          state = excluded.state, error = excluded.error, failed_at = excluded.failed_at`,
      [...keys, recordId, reason, Date.now()]);
    });
  }
  return true;
}

