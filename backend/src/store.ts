import { EventEmitter } from 'events';
import { RecordedRequest, RecordSummary, MergedContent, RecordState, RequestListFilter, ApiEndpoint, ApiType } from './types';
import { AppDataSource } from './db';
import { RawResponse } from './entity/RawResponse';
import { RequestEntity } from './entity/RequestEntity';
import { ToolCall } from './entity/ToolCall';
import { Not, IsNull, Repository, FindManyOptions, FindOptionsWhere } from 'typeorm';
import { resolveRecordIdentity, isPassthroughEndpoint } from './record-identity';
import { findLatestMessage } from './protocol-content';
import { parseUsageSummary } from './api-usage';
import { getLogger, serializeError } from './logger';
import { credentialIdentity } from './credential-hash';
import { CredentialAlias } from './entity/CredentialAlias';

const logger = getLogger('store');

const emitter = new EventEmitter();
emitter.setMaxListeners(500);

// ---- 流式文本缓冲（内存 Map，临时存放流式进行中的 raw text） ----
const streamBuf = new Map<string, string>();

// ---- repository 懒加载 ----

let _reqRepo: Repository<RequestEntity> | null = null;
let _toolRepo: Repository<ToolCall> | null = null;
function reqRepo() { return _reqRepo ?? (_reqRepo = AppDataSource.getRepository(RequestEntity)); }
function toolRepo() { return _toolRepo ?? (_toolRepo = AppDataSource.getRepository(ToolCall)); }

// ---- 内部 helper ----

function toSummary(r: RecordedRequest): RecordSummary {
  // 优先取请求体 model（请求模型与返回模型 ID 可能不同，列表以请求模型为准）
  const model = ((r.requestBody as unknown as Record<string, unknown>)?.model as string)
    ?? ((r.responseContent as unknown as Record<string, unknown>)?.model as string)
    ?? 'unknown';

  const preview = buildPreview(r);

  return {
    id: r.id,
    timestamp: r.timestamp,
    method: r.method,
    model,
    status: r.responseStatus,
    preview: preview.slice(0, 80),
    streaming: r.streaming,
    durationMs: r.durationMs,
    state: r.state,
    apiType: r.apiType,
    apiEndpoint: r.apiEndpoint,
    path: r.path,
    streamText: r.streamText,
    ...buildTokenSummary(r.apiEndpoint, r.apiUsage),
    responseChars: r.responseChars,
    requestSentMs: r.requestSentMs,
    firstChunkMs: r.firstChunkMs,
    responseStartMs: r.responseStartMs,
    dnsMs: r.dnsMs,
    connectMs: r.connectMs,
    tlsMs: r.tlsMs,
    connectionReused: r.connectionReused ?? undefined,
    requestBytes: r.requestBytes,
    responseBytes: r.responseBytes,
    responseChunkCount: r.responseChunkCount,
    responseDecodedBytes: r.responseDecodedBytes,
    sessionId: r.sessionId,
    sessionIdKey: r.sessionIdKey,
    credentialHash: r.credentialHash,
  };
}

function buildPreview(record: RecordedRequest): string {
  if (isPassthroughEndpoint(record.apiEndpoint)) {
    return `${record.method} ${record.path}`;
  }
  const body = isRecord(record.requestBody) ? record.requestBody : undefined;
  const message = findLatestMessage(body, record.apiEndpoint);
  if (message) return message;
  return record.error ?? '';
}

/** 仅发布流式内存快照，不访问 SQLite。数据库由开始/完成记录负责持久化。 */
export function publishStreamingRecord(r: RecordedRequest): void {
  if (r.state !== 'streaming') {
    throw new Error(`publishStreamingRecord 只接受 streaming 状态: id=${r.id}, state=${r.state}`);
  }
  if (r.streamText != null) streamBuf.set(r.id, r.streamText);
  emitter.emit('update', toSummary(r));
}

function buildTokenSummary(endpoint: ApiEndpoint, apiUsage?: string | null): Pick<RecordSummary, 'cacheRead' | 'apiReportedInput' | 'outputTokens'> {
  if (isPassthroughEndpoint(endpoint)) return {};
  try {
    const usage = parseUsageSummary(apiUsage, endpoint);
    return {
      cacheRead: usage.cacheRead,
      apiReportedInput: usage.inputTokens,
      outputTokens: usage.outputTokens,
    };
  } catch (err) {
    logger.warn({ endpoint, err: serializeError(err) }, 'API usage parsing failed');
    return {};
  }
}

/** 从 DB 行解析身份：必须以 api_endpoint 列为事实源，禁止 path 反推。 */
function identityFromRow(row: RequestEntity) {
  if (row.api_endpoint == null || row.api_endpoint === '') {
    throw new Error(`request row missing api_endpoint: id=${row.id}, path=${row.path}`);
  }
  return resolveRecordIdentity({
    path: row.path,
    apiType: row.api_type as ApiType,
    apiEndpoint: row.api_endpoint as ApiEndpoint,
  });
}

function entityToRecord(row: RequestEntity): RecordedRequest {
  const identity = identityFromRow(row);
  return {
    id: row.id,
    timestamp: row.timestamp,
    method: row.method,
    path: row.path,
    upstreamUrl: row.upstream_url,
    apiType: identity.provider,
    apiEndpoint: identity.endpoint,
    requestHeaders: (safeJsonParse(row.request_headers ?? null) as Record<string, string>) ?? {},
    upstreamRequestEncoding: row.upstream_request_encoding ?? undefined,
    clientResponseEncoding: row.client_response_encoding ?? undefined,
    // requestBody 可达 MB 级 ——透传 raw string，前端按需 parse
    requestBody: row.request_body ?? null,
    responseHeaders: safeJsonParse(row.response_headers ?? null) as Record<string, string> | undefined,
    responseContent: safeJsonParse(row.response_content ?? null) as MergedContent | null,
    // responseBody 可达 MB 级 ——透传 raw string，前端直接显示
    responseBody: row.response_body ?? undefined,
    streaming: row.streaming === 1,
    state: deriveState(row.finished, row.error ?? null, row.status),
    streamText: streamBuf.get(row.id),
    responseStatus: row.status,
    durationMs: row.duration_ms,
    error: row.error ?? undefined,
    finished: row.finished,
    apiUsage: row.api_usage ?? undefined,
    outputTokens: buildTokenSummary(identity.endpoint, row.api_usage).outputTokens,
    responseChars: row.response_chars ?? undefined,
    requestSentMs: row.request_sent_ms ?? undefined,
    firstChunkMs: row.first_chunk_ms ?? undefined,
    responseStartMs: row.response_start_ms ?? undefined,
    dnsMs: row.dns_ms ?? undefined,
    connectMs: row.connect_ms ?? undefined,
    tlsMs: row.tls_ms ?? undefined,
    connectionReused: row.connection_reused == null ? undefined : row.connection_reused === 1,
    requestBytes: row.request_bytes ?? undefined,
    responseBytes: row.response_bytes ?? undefined,
    responseChunkCount: row.response_chunk_count ?? undefined,
    // chunk 时间线仅随详情接口返回，列表 summary 不带（体积考虑）
    responseChunkTimeline: (safeJsonParse(row.response_chunk_timeline ?? null) as Array<[number, number, number, number]> | null) ?? undefined,
    responseDecodedBytes: row.response_decoded_bytes ?? undefined,
    sessionId: row.session_id ?? undefined,
    sessionIdKey: row.session_id_key ?? undefined,
    credentialHash: row.credential_hash || undefined,
    streamId: row.stream_id ?? undefined,
    credentialHint: row.credential_hint || undefined,
  };
}

function entityToSummary(row: RequestEntity): RecordSummary {
  const identity = identityFromRow(row);
  return {
    id: row.id,
    timestamp: row.timestamp,
    method: row.method,
    model: row.model,
    status: row.status,
    preview: row.preview ?? '',
    streaming: row.streaming === 1,
    durationMs: row.duration_ms,
    state: deriveState(row.finished, row.error ?? null, row.status),
    apiType: identity.provider,
    apiEndpoint: identity.endpoint,
    path: row.path,
    streamText: streamBuf.get(row.id),
    ...buildTokenSummary(identity.endpoint, row.api_usage),
    responseChars: row.response_chars ?? undefined,
    requestSentMs: row.request_sent_ms ?? undefined,
    firstChunkMs: row.first_chunk_ms ?? undefined,
    responseStartMs: row.response_start_ms ?? undefined,
    dnsMs: row.dns_ms ?? undefined,
    connectMs: row.connect_ms ?? undefined,
    tlsMs: row.tls_ms ?? undefined,
    connectionReused: row.connection_reused == null ? undefined : row.connection_reused === 1,
    requestBytes: row.request_bytes ?? undefined,
    responseBytes: row.response_bytes ?? undefined,
    responseChunkCount: row.response_chunk_count ?? undefined,
    responseDecodedBytes: row.response_decoded_bytes ?? undefined,
    sessionId: row.session_id ?? undefined,
    sessionIdKey: row.session_id_key ?? undefined,
    credentialHash: row.credential_hash || undefined,
    credentialHint: row.credential_hint || undefined,
  };
}

function safeJsonParse(s: string | null): unknown {
  if (!s) return null;
  try {
    return JSON.parse(s);
  } catch (err) {
    logger.warn({ err: serializeError(err) }, 'stored JSON parsing failed');
    return null;
  }
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null;
}

/**
 * 读取侧派生记录状态（DB 无 state 列）：error 优先；finished 非 pending 为
 * done；仍在 pending 时按响应头是否到达二分——status=0 是请求已发出、上游
 * 尚未响应（worker 在 request_end 即入库），status>0 则响应已开始。
 */
function deriveState(finished: string, error: string | null, status: number): RecordState {
  if (error) return 'error';
  if (finished !== 'pending') return 'done';
  return status > 0 ? 'streaming' : 'pending';
}

function buildSummaryWhere(
  filter: RequestListFilter,
  sessionId?: string,
  hash?: string,
): FindOptionsWhere<RequestEntity> | undefined {
  let where: FindOptionsWhere<RequestEntity> | undefined;
  switch (filter) {
    case 'openai':
      where = { api_type: 'openai' };
      break;
    case 'anthropic':
      where = { api_type: 'anthropic' };
      break;
    case 'passthrough':
      where = { api_type: 'passthrough' };
      break;
    case 'streaming':
      where = { finished: 'pending' };
      break;
    case 'error':
      where = { error: Not(IsNull()) };
      break;
    case 'all':
    default:
      where = undefined;
      break;
  }
  // 会话维度：与类别 filter 正交，取交集
  if (sessionId) {
    where = { ...where, session_id: sessionId };
  }
  if (hash) where = { ...where, credential_hash: hash };
  return where;
}

// 列表查询的 select 列（跳过 blob，保证分页性能）
const SUMMARY_SELECT = {
  id: true, timestamp: true, method: true, model: true, status: true, preview: true,
  streaming: true, duration_ms: true, finished: true, error: true, api_type: true,
  api_endpoint: true, response_chars: true,
  request_sent_ms: true, first_chunk_ms: true, response_start_ms: true,
  request_bytes: true, response_bytes: true,
  response_chunk_count: true, response_decoded_bytes: true, response_chunk_timeline: true,
  session_id: true, session_id_key: true, credential_hash: true,
  path: true, api_usage: true,
};

type ListCounts = {
  openai: number;
  anthropic: number;
  passthrough: number;
  streaming: number;
  error: number;
};

async function countListBuckets(repo: Repository<RequestEntity>): Promise<ListCounts> {
  const [openai, anthropic, passthrough, streaming, error] = await Promise.all([
    repo.count({ where: { api_type: 'openai' } }),
    repo.count({ where: { api_type: 'anthropic' } }),
    repo.count({ where: { api_type: 'passthrough' } }),
    repo.count({ where: { finished: 'pending' } }),
    repo.count({ where: { error: Not(IsNull()) } }),
  ]);
  return { openai, anthropic, passthrough, streaming, error };
}

// ---- 公开 API ----

/** 将记录映射为持久化字段，供代理录制与同步重放使用。 */
function recordRow(r: RecordedRequest, summary: RecordSummary) {
  const identity = resolveRecordIdentity({ path: r.path, apiType: r.apiType, apiEndpoint: r.apiEndpoint });
  return {
    id: r.id, timestamp: r.timestamp, model: summary.model, method: r.method, path: r.path,
    upstream_url: r.upstreamUrl, api_type: identity.provider, api_endpoint: identity.endpoint,
    status: r.responseStatus, streaming: r.streaming ? 1 : 0,
    finished: r.finished ?? (r.state === 'done' || r.state === 'error' ? 'ok' : 'pending'),
    error: r.error ?? undefined, duration_ms: r.durationMs, preview: summary.preview || null,
    request_headers: r.requestHeaders ? JSON.stringify(r.requestHeaders) : undefined,
    credential_hash: r.credentialHash ?? credentialIdentity(r.requestHeaders)?.hash ?? '',
    credential_hint: r.credentialHint ?? credentialIdentity(r.requestHeaders)?.hint ?? '',
    upstream_request_encoding: r.upstreamRequestEncoding ?? null,
    client_response_encoding: r.clientResponseEncoding ?? null,
    request_body: r.requestBody == null ? undefined : JSON.stringify(r.requestBody),
    response_headers: r.responseHeaders ? JSON.stringify(r.responseHeaders) : undefined,
    response_content: r.responseContent ? JSON.stringify(r.responseContent) : undefined,
    response_body: r.responseBody ?? undefined, response_chars: r.responseChars ?? null,
    request_sent_ms: r.requestSentMs ?? null, first_chunk_ms: r.firstChunkMs ?? null,
    response_start_ms: r.responseStartMs ?? null, request_bytes: r.requestBytes ?? null,
    dns_ms: r.dnsMs ?? null, connect_ms: r.connectMs ?? null, tls_ms: r.tlsMs ?? null,
    connection_reused: r.connectionReused == null ? null : r.connectionReused ? 1 : 0,
    response_bytes: r.responseBytes ?? null, response_chunk_count: r.responseChunkCount ?? null,
    response_chunk_timeline: r.responseChunkTimeline ? JSON.stringify(r.responseChunkTimeline) : null,
    response_decoded_bytes: r.responseDecodedBytes ?? null, api_usage: r.apiUsage ?? null,
    session_id: r.sessionId ?? null, session_id_key: r.sessionIdKey ?? null, stream_id: r.streamId ?? null,
  };
}

/** 新增或更新请求记录 */
export async function upsertRecord(r: RecordedRequest): Promise<void> {
  // 即使只是轻量流式更新，也必须校验协议身份。
  resolveRecordIdentity({ path: r.path, apiType: r.apiType, apiEndpoint: r.apiEndpoint });
  // 流式文本缓冲
  if (r.state === 'streaming' && r.streamText != null) {
    streamBuf.set(r.id, r.streamText);
  } else if (r.state !== 'streaming') {
    streamBuf.delete(r.id);
  }

  const summary = toSummary(r);
  const repo = reqRepo();

  // 流式中间更新 vs 全量写入
  const existing = await repo.findOneBy({ id: r.id });
  if (existing && r.state === 'streaming') {
    // 流式进行中：仅更新轻量列，不重写 blob（避免每 200ms 重写 MB 级 JSON）
    await repo.update({ id: r.id }, streamingColumns(r, summary, false));
  } else {
    // 全量写入（流式开始 / 流式完成 / 非流式 / 错误）
    const row = recordRow(r, summary);
    if (r.responseRawBody !== undefined) {
      // 记录与压缩原文必须一起提交，避免页面显示成功但原始字节丢失。
      await AppDataSource.transaction(async manager => {
        await manager.getRepository(RequestEntity).save(row);
        await manager.getRepository(RawResponse).save({ request_id: r.id, body: r.responseRawBody });
      });
    } else {
      await repo.save(row);
    }
  }

  emitter.emit('update', summary);
}

/**
 * 流式进行中允许更新的轻量列；正文只保留在内存快照，避免按块重写大字段。
 * 客户端上报的请求额外同步字节数与分段时间，本地录制由终态物化一次性补齐。
 */
function streamingColumns(
  r: RecordedRequest, summary: RecordSummary, withMetrics: boolean, extra: Record<string, unknown> = {},
): Record<string, unknown> {
  const columns: Record<string, unknown> = {
    duration_ms: r.durationMs,
    status: r.responseStatus,
    model: summary.model,
    preview: summary.preview || null,
    ...extra,
  };
  if (!withMetrics) return columns;
  return {
    ...columns,
    response_bytes: r.responseBytes ?? null,
    response_chars: r.responseChars ?? null,
    request_bytes: r.requestBytes ?? null,
    request_sent_ms: r.requestSentMs ?? null,
    response_start_ms: r.responseStartMs ?? null,
    first_chunk_ms: r.firstChunkMs ?? null,
    response_chunk_count: r.responseChunkCount ?? null,
  };
}

/**
 * 客户端上报的在途请求：先写入记录行，页面即可在请求结束前看到条目与增长中的正文。
 * 只更新轻量列，正文以内存快照经 SSE 推送，终态物化时再一次性写入完整字段。
 */
export async function upsertClientSyncStreamingRecord(
  r: RecordedRequest, manager?: import('typeorm').EntityManager,
): Promise<void> {
  resolveRecordIdentity({ path: r.path, apiType: r.apiType, apiEndpoint: r.apiEndpoint });
  if (r.streamText != null) streamBuf.set(r.id, r.streamText);
  const summary = toSummary(r);
  const repo = manager ? manager.getRepository(RequestEntity) : reqRepo();
  const existing = await repo.findOneBy({ id: r.id });
  if (existing) {
    await repo.update({ id: r.id }, streamingColumns(r, summary, true, { finished: 'pending' }));
  } else {
    await repo.insert(recordRow(r, summary));
  }
  emitter.emit('update', summary);
}

/**
 * 在途记录的处理失败：保留记录行并置为失败终态，避免列表里留下永久「进行中」的孤立条目。
 * 只修改已存在且仍处于 pending 的行，不覆盖终态记录。
 */
export async function failClientSyncRecord(
  manager: import('typeorm').EntityManager, id: string, reason: string,
): Promise<void> {
  streamBuf.delete(id);
  const repo = manager.getRepository(RequestEntity);
  const existing = await repo.findOneBy({ id });
  if (!existing || existing.finished !== 'pending') return;
  await repo.update({ id, finished: 'pending' }, { finished: 'error', error: reason });
  const updated = await repo.findOneBy({ id });
  if (updated) emitter.emit('update', entityToSummary(updated));
}

/** 同步重放的记录、原始响应与工具调用必须由调用方的事务一起提交。 */
export async function insertClientSyncRecord(
  manager: import('typeorm').EntityManager, r: RecordedRequest, entries: ToolCallEntry[],
  updates: Array<{ tool_call_id: string; result: string }>, source: { clientId: string; epoch: string },
): Promise<void> {
  // 在途阶段可能已经插入同一 ID 的行，终态改用 upsert 原地补齐。
  await manager.getRepository(RequestEntity).save(recordRow(r, toSummary(r)));
  if (r.responseRawBody !== undefined) {
    await manager.getRepository(RawResponse).save({ request_id: r.id, body: r.responseRawBody });
  }
  // 重试可能重复写入工具调用；先清理本记录的旧行再插入。
  await manager.getRepository(ToolCall).delete({ request_id: r.id });
  if (entries.length) {
    const createdAt = new Date().toISOString();
    await manager.getRepository(ToolCall).insert(entries.map(entry => ({
      request_id: r.id, tool_call_id: entry.tool_call_id, tool_name: entry.tool_name,
      arguments: entry.arguments, result: entry.result, created_at: createdAt,
    })));
  }
  for (const update of updates) {
    // 上报客户端不能通过伪造工具 ID 修改其他来源的记录。
    await manager.query(`UPDATE tool_calls SET result = ? WHERE tool_call_id = ? AND result IS NULL
      AND request_id IN (SELECT record_id FROM client_sync_materializations WHERE client_id = ? AND epoch = ?)`,
    [update.result, update.tool_call_id, source.clientId, source.epoch]);
  }
}

/** 仅在重放事务提交之后向页面发布记录，并释放该记录的内存流式快照。 */
export function publishClientSyncRecord(r: RecordedRequest): void {
  streamBuf.delete(r.id);
  emitter.emit('update', toSummary(r));
}

/** 分页列表 */
export async function getAll(page?: number, pageSize?: number, filter: RequestListFilter = 'all', sessionId?: string, hash?: string): Promise<RecordSummary[] | { items: RecordSummary[]; total: number; page: number; pageSize: number; counts?: ListCounts }> {
  const repo = reqRepo();
  const where = buildSummaryWhere(filter, sessionId, hash);
  if (page && pageSize) {
    const options: FindManyOptions<RequestEntity> = {
      select: SUMMARY_SELECT,
      order: { timestamp: 'DESC' },
      skip: (page - 1) * pageSize,
      take: pageSize,
    };
    if (where) options.where = where;
    // 分开 find 与 count：findAndCount 的计数会生成 COUNT(DISTINCT(所有 select 列拼接))，
    // 在大库上每次要秒级；裸 count(主键) 走同一 where 且结果等价
    const [rows, total] = await Promise.all([
      repo.find(options),
      repo.count({ where }),
    ]);
    // 全量统计（不受分页影响）
    const counts = await countListBuckets(repo);
    return { items: rows.map(entityToSummary), total, page, pageSize, counts };
  }
  const options: FindManyOptions<RequestEntity> = {
    select: SUMMARY_SELECT,
    order: { timestamp: 'DESC' },
  };
  if (where) options.where = where;
  const rows = await repo.find(options);
  return rows.map(entityToSummary);
}

/** 聚合已有凭据与别名，只向管理页面返回哈希和经过截断的密钥。 */
export async function listCredentials(): Promise<Array<{ hash: string; hint: string; alias: string }>> {
  // 优先使用脱敏前保存的简写；旧记录的简写由启动时的回填写入。
  const rows: Array<{ hash: string; hint: string | null }> = await AppDataSource.query(
    "SELECT credential_hash AS hash, MIN(NULLIF(credential_hint, '')) AS hint FROM requests WHERE credential_hash IS NOT NULL AND credential_hash <> '' GROUP BY credential_hash",
  );
  const aliases = await AppDataSource.getRepository(CredentialAlias).find();
  const items = new Map(aliases.map(({ hash, alias }) => [hash, { hash, hint: '', alias }]));
  for (const row of rows) {
    const existing = items.get(row.hash);
    items.set(row.hash, { hash: row.hash, hint: row.hint ?? '', alias: existing?.alias ?? '' });
  }
  return [...items.values()].sort((a, b) => (a.alias || a.hash).localeCompare(b.alias || b.hash));
}

/** 空别名表示删除映射，不影响关联的请求记录。 */
export async function setCredentialAlias(hash: string, alias: string): Promise<void> {
  const repo = AppDataSource.getRepository(CredentialAlias);
  if (alias) await repo.save({ hash, alias });
  else await repo.delete({ hash });
}

/** 详情查询 */
export async function getById(id: string): Promise<RecordedRequest | undefined> {
  const row = await reqRepo().findOneBy({ id });
  if (!row) return undefined;
  const record = entityToRecord(row);
  if (id.startsWith('client:')) {
    const items: Array<{ metrics: string }> = await AppDataSource.query('SELECT metrics FROM client_sync_linked_metrics WHERE record_id = ?', [id]);
    if (items.length) {
      const data = JSON.parse(items[0].metrics) as Record<string, unknown>;
      const ms = (value: unknown): number | undefined => typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value / 1_000_000 : undefined;
      const totalMs = ms(data.total_ns);
      if (totalMs !== undefined) record.clientTiming = {
        totalMs, dnsMs: ms(data.dns_ns), connectMs: ms(data.connect_ns), tlsMs: ms(data.tls_ns),
        requestSentMs: ms(data.request_sent_ns), firstByteMs: ms(data.first_byte_ns),
        requestBytes: typeof data.request_bytes === 'number' ? data.request_bytes : undefined,
        responseBytes: typeof data.response_bytes === 'number' ? data.response_bytes : undefined,
        connectionReused: typeof data.connection_reused === 'boolean' ? data.connection_reused : undefined,
      };
    }
  }
  // 以记录关联的链路标识查询各客户端独立上报的结果，不依赖事件到达顺序。
  // 同步日志按需初始化，新数据库可能尚未建立链路表。
  const chainTable: Array<{ name: string }> = await AppDataSource.query("SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'client_sync_chain_records'");
  const chain: Array<{ client_id: string; hop: number; metrics: string }> = chainTable.length ? await AppDataSource.query(`
    SELECT m.client_id, m.hop, m.metrics FROM client_sync_chain_records c
    JOIN client_sync_chain_metrics m ON m.trace_id = c.trace_id
    WHERE c.record_id = ? ORDER BY m.hop, m.client_id`, [id]) : [];
  if (chain.length) {
    const ms = (value: unknown): number | undefined => typeof value === 'number' && Number.isFinite(value) && value >= 0 ? value / 1_000_000 : undefined;
    // 同一段可能因重传或历史数据出现多条指标，按客户端与段号保留最后一条，避免详情页重复渲染。
    const bySegment = new Map<string, NonNullable<typeof record.clientTimings>[number]>();
    for (const { client_id, hop, metrics } of chain) {
      const data = JSON.parse(metrics) as Record<string, unknown>;
      const totalMs = ms(data.total_ns);
      if (totalMs === undefined) continue;
      bySegment.set(`${client_id}:${hop}`, { clientId: client_id, hop, totalMs, dnsMs: ms(data.dns_ns), connectMs: ms(data.connect_ns), tlsMs: ms(data.tls_ns),
        requestSentMs: ms(data.request_sent_ns), firstByteMs: ms(data.first_byte_ns),
        requestBytes: typeof data.request_bytes === 'number' ? data.request_bytes : undefined,
        responseBytes: typeof data.response_bytes === 'number' ? data.response_bytes : undefined,
        connectionReused: typeof data.connection_reused === 'boolean' ? data.connection_reused : undefined });
    }
    record.clientTimings = [...bySegment.values()].sort((a, b) => a.hop - b.hop || a.clientId.localeCompare(b.clientId));
  }
  return record;
}

/** 查询同一会话中指定请求的上一条请求（不限定完成状态，实时反映流式中的相邻请求） */
export async function getPrevInSession(id: string, sessionId: string): Promise<RecordedRequest | undefined> {
  const repo = reqRepo();
  const row = await repo
    .createQueryBuilder('r')
    .where('r.session_id = :sid', { sid: sessionId })
    .andWhere('r.timestamp < (SELECT timestamp FROM requests WHERE id = :id)', { id })
    .orderBy('r.timestamp', 'DESC')
    .limit(1)
    .getOne();
  return row ? entityToRecord(row) : undefined;
}

/** 查询同一会话中指定请求的下一条请求 */
export async function getNextInSession(id: string, sessionId: string): Promise<RecordedRequest | undefined> {
  const repo = reqRepo();
  const row = await repo
    .createQueryBuilder('r')
    .where('r.session_id = :sid', { sid: sessionId })
    .andWhere('r.timestamp > (SELECT timestamp FROM requests WHERE id = :id)', { id })
    .orderBy('r.timestamp', 'ASC')
    .limit(1)
    .getOne();
  return row ? entityToRecord(row) : undefined;
}

/** 全量统计（实时查询 DB，供列表页顶部统计直接刷新） */
export async function getStats(): Promise<{ total: number } & ListCounts> {
  const repo = reqRepo();
  const total = await repo.count();
  const counts = await countListBuckets(repo);
  return { total, ...counts };
}

/** 仅取总条数的轻量查询：轮转探查每分钟一次，无需附带分桶统计 */
export async function countRequests(): Promise<number> {
  return reqRepo().count();
}

// ---- 数据轮转（retention.run RPC 专用）----

/** 只选择已经结束的请求，避免删除仍在录制的会话。 */
export async function getArchiveRequestIds(count: number): Promise<string[]> {
  const rows = await reqRepo().createQueryBuilder('r')
    .select('r.id', 'id')
    .where('r.finished != :pending', { pending: 'pending' })
    .orderBy('r.timestamp', 'ASC')
    .addOrderBy('r.id', 'ASC')
    .take(count)
    .getRawMany<{ id: string }>();
  return rows.map(row => row.id);
}

/** 验证归档成功后在事务内分批删除，任一批数量不符时整体回滚。 */
export async function deleteArchivedRequests(ids: string[], beforeDelete?: (manager: import('typeorm').EntityManager) => Promise<void>): Promise<number> {
  return AppDataSource.transaction(async manager => {
    if (beforeDelete) {
      // 提前取得 SQLite 写锁，确保外部连接不能在校验和删除之间修改记录。
      await manager.query('UPDATE requests SET id = id WHERE 0');
      await beforeDelete(manager);
    }
    let deleted = 0;
    for (let offset = 0; offset < ids.length; offset += 400) {
      const batch = ids.slice(offset, offset + 400);
      const result = await manager.getRepository(RequestEntity).createQueryBuilder()
        .delete().where('id IN (:...ids)', { ids: batch })
        .andWhere('finished != :pending', { pending: 'pending' }).execute();
      if (result.affected !== batch.length) throw new Error('归档记录的状态或数量发生变化，已取消删除');
      deleted += result.affected;
    }
    return deleted;
  });
}

/**
 * 轮转导出：按时间正序取最老 count 条完整记录行与关联 tool_calls。
 * 导出原始列（JSON TEXT 列保持字符串形态），保证归档与库内存储逐字段一致。
 */
export async function getOldestRequests(count: number): Promise<{ requests: RequestEntity[]; toolCalls: ToolCall[] }> {
  const requests = await reqRepo().createQueryBuilder('r')
    .orderBy('r.timestamp', 'ASC')
    .take(count)
    .getMany();
  const ids = requests.map(row => row.id);
  const toolCalls = ids.length === 0
    ? []
    : await toolRepo().createQueryBuilder('t')
      .where('t.request_id IN (:...ids)', { ids })
      .getMany();
  return { requests, toolCalls };
}

/** 归档时分块读取压缩原文，避免整批 BLOB 和 Base64 副本同时驻留内存。 */
export async function* iterateRawResponses(ids: string[]): AsyncGenerator<{ request_id: string; bodyChunks: AsyncIterable<Buffer> }> {
  if (ids.length === 0) return;
  const metadata: Array<{ request_id: string; size: number }> = await AppDataSource.getRepository(RawResponse)
    .createQueryBuilder('raw').select('raw.request_id', 'request_id').addSelect('length(raw.body)', 'size')
    .where('raw.request_id IN (:...ids)', { ids }).getRawMany();
  for (const { request_id, size } of metadata) {
    async function* readChunks(): AsyncGenerator<Buffer> {
      const chunkSize = 192 * 1024;
      for (let offset = 0; offset < size; offset += chunkSize) {
        const rows: Array<{ chunk: Buffer }> = await AppDataSource.query(
          'SELECT substr(body, ?, ?) AS chunk FROM raw_responses WHERE request_id = ?',
          [offset + 1, chunkSize, request_id],
        );
        if (!rows[0]?.chunk || rows[0].chunk.length !== Math.min(chunkSize, size - offset)) {
          throw new Error(`归档压缩响应时数据缺失: requestId=${request_id}`);
        }
        yield rows[0].chunk;
      }
    }
    yield { request_id, bodyChunks: readChunks() };
  }
}

/** 按主键批量删除记录。tool_calls 依赖数据库外键级联（PRAGMA foreign_keys=ON，ToolCall onDelete CASCADE）随主记录删除，返回删除的记录条数 */
export async function deleteRequests(ids: string[]): Promise<number> {
  if (ids.length === 0) return 0;
  const result = await reqRepo().delete(ids);
  return result.affected ?? 0;
}

/** 全局相邻与序号（按时间降序）：供详情页全局导航直接查接口刷新 */
export async function getGlobalNeighbors(id: string): Promise<{ prevId: string | null; nextId: string | null; index: number; total: number }> {
  const repo = reqRepo();
  const total = await repo.count();
  // 上一条（时间更早，降序排在后面）
  const prevRow = await repo
    .createQueryBuilder('r')
    .select('r.id', 'id')
    .where('r.timestamp < (SELECT timestamp FROM requests WHERE id = :id)', { id })
    .orderBy('r.timestamp', 'DESC')
    .limit(1)
    .getRawOne<{ id: string }>();
  // 下一条（时间更晚，降序排在前面的）
  const nextRow = await repo
    .createQueryBuilder('r')
    .select('r.id', 'id')
    .where('r.timestamp > (SELECT timestamp FROM requests WHERE id = :id)', { id })
    .orderBy('r.timestamp', 'ASC')
    .limit(1)
    .getRawOne<{ id: string }>();
  // 序号：时间更晚的条数 + 1（降序中第几个）
  const later = await repo
    .createQueryBuilder('r')
    .select('COUNT(*)', 'cnt')
    .where('r.timestamp > (SELECT timestamp FROM requests WHERE id = :id)', { id })
    .getRawOne<{ cnt: string }>();
  const index = Number(later?.cnt ?? 0) + 1;
  return { prevId: prevRow?.id ?? null, nextId: nextRow?.id ?? null, index, total };
}

/** 写入工具调用 */
export interface ToolCallEntry {
  tool_call_id: string;
  tool_name: string;
  arguments?: string;
  result?: string;
}

export async function writeToolCalls(requestId: string, entries: ToolCallEntry[]): Promise<void> {
  if (entries.length === 0) return;
  const now = new Date().toISOString();
  await toolRepo().save(entries.map(e => ({
    request_id: requestId,
    tool_call_id: e.tool_call_id,
    tool_name: e.tool_name,
    arguments: e.arguments ?? undefined,
    result: e.result ?? undefined,
    created_at: now,
  })));
}

/** 回填 tool_calls 的 result 列（工具返回结果在下一轮请求的 requestBody 中携带） */
export async function updateToolCallResults(updates: { tool_call_id: string; result: string }[]): Promise<void> {
  if (updates.length === 0) return;
  const repo = toolRepo();
  for (const u of updates) {
    await repo.update(
      { tool_call_id: u.tool_call_id, result: IsNull() },
      { result: u.result },
    );
  }
}

/** 查询某次请求的全部工具调用 */
export async function getToolCalls(requestId: string): Promise<ToolCallEntry[]> {
  const rows = await toolRepo().find({ where: { request_id: requestId } });
  return rows.map(r => ({
    tool_call_id: r.tool_call_id,
    tool_name: r.tool_name,
    arguments: r.arguments ?? undefined,
    result: r.result ?? undefined,
  }));
}

/** 工具调用配对查询 */
export async function getToolCallPair(
  toolName: string, toolCallId: string,
): Promise<{ prevResult?: string; nextRequest?: string }> {
  const callRow = await toolRepo().findOne({
    where: { tool_name: toolName, tool_call_id: toolCallId, arguments: Not(IsNull()) },
    select: { arguments: true },
    order: { id: 'ASC' },
  });
  const resultRow = await toolRepo().findOne({
    where: { tool_name: toolName, tool_call_id: toolCallId, result: Not(IsNull()) },
    select: { result: true },
    order: { id: 'ASC' },
  });

  return {
    nextRequest: callRow?.arguments ?? undefined,
    prevResult: resultRow?.result ?? undefined,
  };
}

/** SSE 实时推送 */
export function onUpdate(cb: (summary: RecordSummary) => void): () => void {
  emitter.on('update', cb);
  return () => emitter.off('update', cb);
}

// ---- 暴露流式缓冲，供 SSE 使用 ----
export { streamBuf };
