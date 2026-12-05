import { randomUUID } from 'node:crypto';
import type { DataSource } from 'typeorm';
import { redactCredentialHeaders } from '../credential-redact';
import { decompressBuffer } from '../body-decode';
import { ENDPOINT_DEFINITIONS } from '../endpoints';
import { serializeApiUsage } from '../api-usage';
import { extractToolCalls, extractToolOutputs } from '../tool-calls';
import { isPassthroughEndpoint } from '../record-identity';
import { extractSessionId } from '../proxy-headers';
import { mergeChunks, parseSSE } from '../sse-merger';
import { insertClientSyncRecord, publishClientSyncRecord } from '../store';
import { ApiEndpoint, ApiType, type MergedContent, type RecordedRequest } from '../types';
import { ClientSyncIntegrityError, readClientSyncPayload } from './client-sync-journal';
import { getLogger, serializeError } from '../logger';

const logger = getLogger('client-sync-materializer');

interface Identity { client_id: string; epoch: string; request_id: string }
interface Event { sequence: number; kind: string; metadata: string }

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
async function buildRecord(db: DataSource, identity: Identity): Promise<{ record: RecordedRequest; entries: ReturnType<typeof extractToolCalls>; updates: ReturnType<typeof extractToolOutputs> }> {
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
    id: randomUUID(), timestamp: initial.timestamp, method: initial.method, path,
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

/** 完整请求只物化一次；记录、关联表与物化标记处于同一事务。 */
export async function materializeNextClientSyncRequest(db: DataSource): Promise<boolean> {
  const candidates: Identity[] = await db.query(`SELECT e.client_id, e.epoch, e.request_id
    FROM client_sync_events e JOIN client_sync_requests r USING (client_id, epoch, request_id)
    LEFT JOIN client_sync_materializations m USING (client_id, epoch, request_id)
    WHERE e.kind = 'metrics.completed' AND e.sequence <= r.committed_through AND (m.state IS NULL OR m.state = 'retry')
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
    const { record, entries, updates } = await buildRecord(db, identity);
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
  } catch (error) {
    if (!(error instanceof InvalidSyncEvent) && !(error instanceof ClientSyncIntegrityError)) throw error;
    logger.error({ clientId: identity.client_id, err: serializeError(error) }, 'client sync materialization failed');
    // 只保存代码内定义的原因文本；正文解析异常的消息可能包含片段，不写入状态列。
    const reason = error instanceof InvalidSyncEvent || error instanceof ClientSyncIntegrityError ? error.message : '同步记录处理失败';
    await db.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, state, error, failed_at)
      VALUES (?, ?, ?, 'failed', ?, ?) ON CONFLICT (client_id, epoch, request_id)
      DO UPDATE SET record_id = NULL, state = excluded.state, error = excluded.error, failed_at = excluded.failed_at`,
    [...keys, reason, Date.now()]);
  }
  return true;
}

