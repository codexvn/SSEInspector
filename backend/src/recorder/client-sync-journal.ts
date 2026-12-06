import { createHash } from 'node:crypto';
import type { DataSource, EntityManager } from 'typeorm';

/** 数据已接收但内容损坏，不能与可重试的数据库连接故障混淆。 */
export class ClientSyncIntegrityError extends Error {
  readonly name = 'ClientSyncIntegrityError';
}

/** 已通过接入端身份认证的客户端事件；正文按接收顺序分别存储。 */
export interface ClientSyncEvent {
  epoch: string;
  requestId: string;
  sequence: number;
  eventId: string;
  kind: string;
  metadata: string;
  payload: Uint8Array;
  payloadSha256: string;
}

export interface ClientSyncReceipt {
  epoch: string;
  requestId: string;
  committedThrough: number;
  missing: Array<{ from: number; to: number }>;
}

/** 在线判定只依据服务端最近一次收到心跳或上报的时间；空闲超过该时长即视为离线。 */
export const CLIENT_SYNC_ONLINE_WINDOW_MS = 90_000;

export interface ClientSyncFailure {
  requestId: string;
  error: string;
  failedAt: number;
}

/** 统计已接收请求的处理状态，不包含正文或认证信息。 */
export async function clientSyncStatus(db: DataSource): Promise<Array<{
  clientId: string; pending: number; completed: number; failed: number; lastSeenAt: number | null;
}>> {
  // 先按客户端聚合请求状态，再与在线信息合并；两者按 client_id 一对一，不会放大计数。
  // 以心跳表补上尚未上报过请求的客户端：在线状态独立于请求记录，不能因为请求被清理就消失。
  return db.query(`SELECT c.client_id AS clientId,
    COALESCE(s.pending, 0) AS pending, COALESCE(s.completed, 0) AS completed, COALESCE(s.failed, 0) AS failed,
    p.last_seen_at AS lastSeenAt
    FROM (SELECT client_id FROM client_sync_requests UNION SELECT client_id FROM client_sync_presence) c
    LEFT JOIN (SELECT r.client_id,
    SUM(CASE WHEN m.state IS NULL OR m.state IN ('retry', 'pending') THEN 1 ELSE 0 END) AS pending,
    SUM(CASE WHEN m.state = 'completed' THEN 1 ELSE 0 END) AS completed,
    SUM(CASE WHEN m.state = 'failed' THEN 1 ELSE 0 END) AS failed
    FROM client_sync_requests r LEFT JOIN client_sync_materializations m USING (client_id, epoch, request_id)
    GROUP BY r.client_id) s ON s.client_id = c.client_id
    LEFT JOIN client_sync_presence p ON p.client_id = c.client_id`);
}

/**
 * 记录客户端最近一次联系。心跳不进入事件日志，也不产生确认序号；
 * 调用方必须已通过令牌认证，clientId 不能来自请求体。
 */
export async function touchClientSyncPresence(db: DataSource, clientId: string, at: number): Promise<void> {
  await db.query(`INSERT INTO client_sync_presence (client_id, last_seen_at) VALUES (?, ?)
    ON CONFLICT (client_id) DO UPDATE SET last_seen_at = excluded.last_seen_at`, [clientId, at]);
}

/** 按客户端列出当前失败记录及服务端记录的原因；原因文本不含正文或凭据。 */
export async function clientSyncFailures(db: DataSource, clientId: string): Promise<ClientSyncFailure[]> {
  return db.query(`SELECT request_id AS requestId, error, failed_at AS failedAt FROM client_sync_materializations
    WHERE client_id = ? AND state = 'failed' ORDER BY failed_at DESC, request_id`, [clientId]);
}

/** 保留接收日志和标记，将处理失败的请求重新交给恢复流程。 */
export async function retryClientSyncFailures(db: DataSource, clientId: string): Promise<number> {
  await db.query("UPDATE client_sync_materializations SET state = 'retry', error = NULL, failed_at = NULL WHERE client_id = ? AND state = 'failed'", [clientId]);
  const rows: Array<{ count: number }> = await db.query('SELECT changes() AS count');
  return rows[0].count;
}

/**
 * 仅由 Recorder Worker 初始化和调用；表结构独立于现有请求记录。
 * 保留事件和确认位置使进程重启后能够继续去重及重放。
 */
export async function initializeClientSyncJournal(db: DataSource): Promise<void> {
  // 先检查暂存机制，避免不支持文件暂存的环境产生部分初始化结果。
  const temporary: Array<{ temp_store: number }> = await db.query('PRAGMA temp_store');
  const options: Array<{ file_only: number; memory_only: number; memory_default: number }> = await db.query(
    "SELECT sqlite_compileoption_used('TEMP_STORE=0') AS file_only, sqlite_compileoption_used('TEMP_STORE=3') AS memory_only, sqlite_compileoption_used('TEMP_STORE=2') AS memory_default",
  );
  if (options[0].memory_only || (!options[0].file_only && (temporary[0].temp_store === 2 ||
      (temporary[0].temp_store === 0 && options[0].memory_default)))) {
    throw new Error('SQLite 临时数据库配置仅支持内存，无法接收流式事件');
  }
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_requests (
    client_id TEXT NOT NULL, epoch TEXT NOT NULL, request_id TEXT NOT NULL,
    committed_through INTEGER NOT NULL DEFAULT -1,
    PRIMARY KEY (client_id, epoch, request_id)
  )`);
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_events (
    client_id TEXT NOT NULL, epoch TEXT NOT NULL, request_id TEXT NOT NULL,
    sequence INTEGER NOT NULL, event_id TEXT NOT NULL, kind TEXT NOT NULL,
    metadata TEXT NOT NULL, payload BLOB NOT NULL, payload_sha256 TEXT NOT NULL,
    event_sha256 TEXT NOT NULL, received_at INTEGER NOT NULL DEFAULT 0,
    PRIMARY KEY (client_id, epoch, request_id, sequence)
  )`);
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_event_payload_parts (
    client_id TEXT NOT NULL, epoch TEXT NOT NULL, request_id TEXT NOT NULL,
    sequence INTEGER NOT NULL, part INTEGER NOT NULL, payload BLOB NOT NULL,
    PRIMARY KEY (client_id, epoch, request_id, sequence, part),
    FOREIGN KEY (client_id, epoch, request_id, sequence)
      REFERENCES client_sync_events (client_id, epoch, request_id, sequence) ON DELETE CASCADE
  )`);
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_materializations (
    client_id TEXT NOT NULL, epoch TEXT NOT NULL, request_id TEXT NOT NULL,
    record_id TEXT, state TEXT NOT NULL, error TEXT, applied_through INTEGER NOT NULL DEFAULT -1,
    PRIMARY KEY (client_id, epoch, request_id)
  )`);
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_presence (
    client_id TEXT PRIMARY KEY, last_seen_at INTEGER NOT NULL
  )`);
  const materializationColumns: Array<{ name: string }> = await db.query("PRAGMA table_info(client_sync_materializations)");
  if (!materializationColumns.some(column => column.name === 'failed_at')) {
    await db.query('ALTER TABLE client_sync_materializations ADD COLUMN failed_at INTEGER');
  }
  if (!materializationColumns.some(column => column.name === 'applied_through')) {
    await db.query('ALTER TABLE client_sync_materializations ADD COLUMN applied_through INTEGER NOT NULL DEFAULT -1');
  }
  // 在途请求按 committed_through 与 applied_through 的差值选取，索引避免全表扫描。
  await db.query('CREATE INDEX IF NOT EXISTS idx_client_sync_materializations_state ON client_sync_materializations (state)');
  const eventColumns: Array<{ name: string }> = await db.query("PRAGMA table_info(client_sync_events)");
  if (!eventColumns.some(column => column.name === 'received_at')) {
    await db.query('ALTER TABLE client_sync_events ADD COLUMN received_at INTEGER NOT NULL DEFAULT 0');
  }
  // 客户端与服务端各自使用单调时钟，指标按记录关联，不直接相减。
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_linked_metrics (
    record_id TEXT PRIMARY KEY, metrics TEXT NOT NULL
  )`);
  // 每段客户端独立上报，按链路标识与已认证的客户端身份保留指标，避免后到的一段覆盖前一段。
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_chain_metrics (
    trace_id TEXT NOT NULL, client_id TEXT NOT NULL, epoch TEXT NOT NULL,
    request_id TEXT NOT NULL, hop INTEGER NOT NULL, metrics TEXT NOT NULL,
    PRIMARY KEY (client_id, epoch, request_id)
  )`);
  await db.query('CREATE INDEX IF NOT EXISTS idx_client_sync_chain_metrics_trace ON client_sync_chain_metrics (trace_id, hop)');
  // 链路记录可能晚于指标到达，因此映射与分段指标分开持久化。
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_chain_records (
    trace_id TEXT PRIMARY KEY, record_id TEXT NOT NULL UNIQUE,
    FOREIGN KEY (record_id) REFERENCES requests(id) ON DELETE CASCADE
  )`);
  // 空文件名的附加库仅属于当前连接，关闭时自动清理；不改动连接的 temp_store。
  const attached: Array<{ name: string }> = await db.query('PRAGMA database_list');
  if (!attached.some(database => database.name === 'client_sync_stage')) {
    await db.query("ATTACH DATABASE '' AS client_sync_stage");
  }
  // 暂存内容尚未确认，崩溃后由客户端重传；主库仍使用 FULL 保证确认边界。
  await db.query('PRAGMA client_sync_stage.synchronous = OFF');
  await db.query(`CREATE TABLE IF NOT EXISTS client_sync_stage.client_sync_upload_parts (
    upload_id TEXT NOT NULL, part INTEGER NOT NULL, payload BLOB NOT NULL,
    PRIMARY KEY (upload_id, part)
  )`);
}

function required(value: unknown): value is string {
  return typeof value === 'string' && value.length > 0;
}

const eventKinds = new Set([
  'request.started', 'request.body_chunk', 'request.body_completed',
  'response.started', 'response.body_chunk', 'response.completed',
  'request.failed', 'metrics.completed', 'capture.incomplete',
]);

/** 对事件身份和原始字节共同计算摘要，避免重传时元数据被悄悄替换。 */
function eventDigest(event: Omit<ClientSyncEvent, 'payload'>): string {
  const hash = createHash('sha256');
  for (const part of [event.eventId, event.kind, event.metadata, event.payloadSha256]) {
    const value = Buffer.from(part);
    const length = Buffer.allocUnsafe(8);
    length.writeBigUInt64BE(BigInt(value.length));
    hash.update(length).update(value);
  }
  return hash.digest('hex');
}

function validateMetadata(event: Omit<ClientSyncEvent, 'payload'>): void {
  if (!event || typeof event !== 'object' ||
      !required(event.epoch) || !required(event.requestId) || !required(event.eventId) ||
      !eventKinds.has(event.kind) || typeof event.metadata !== 'string' ||
      !Number.isSafeInteger(event.sequence) || event.sequence < 0 ||
      !/^[a-f0-9]{64}$/.test(event.payloadSha256)) {
    throw new Error('同步事件格式无效');
  }
  let metadata: unknown;
  try {
    metadata = JSON.parse(event.metadata);
  } catch (error) {
    // JSON 解析异常可能包含正文片段，不能将其原文写入 RPC 日志。
    throw new Error('同步事件元数据格式无效', {
      cause: new Error(error instanceof SyntaxError ? 'JSON 语法错误' : 'JSON 解析失败'),
    });
  }
  if (!metadata || typeof metadata !== 'object' || Array.isArray(metadata)) {
    throw new Error('同步事件元数据格式无效');
  }
}

function validate(event: ClientSyncEvent): void {
  validateMetadata(event);
  if (!(event.payload instanceof Uint8Array) || createHash('sha256').update(event.payload).digest('hex') !== event.payloadSha256) {
    throw new Error('同步事件载荷摘要不匹配');
  }
}

async function commitEvent(manager: EntityManager, clientId: string, event: ClientSyncEvent): Promise<void> {
  const identity = [clientId, event.epoch, event.requestId, event.sequence];
  const digest = eventDigest(event);
  await rejectLateEvent(manager, identity);
  await manager.query(
    'INSERT OR IGNORE INTO client_sync_requests (client_id, epoch, request_id) VALUES (?, ?, ?)',
    identity.slice(0, 3),
  );
  await manager.query(
    `INSERT OR IGNORE INTO client_sync_events
      (client_id, epoch, request_id, sequence, event_id, kind, metadata, payload, payload_sha256, event_sha256, received_at)
      VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
    [...identity, event.eventId, event.kind, event.metadata, Buffer.from(event.payload), event.payloadSha256, digest, Date.now()],
  );
  const rows: Array<{ event_sha256: string }> = await manager.query(
    'SELECT event_sha256 FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence = ?',
    identity,
  );
  if (rows[0]?.event_sha256 !== digest) throw new Error('同步事件序号冲突');
}

/** 已物化或失败的请求不再接收新事件；在途（pending）记录继续接收增量。 */
async function rejectLateEvent(manager: EntityManager, identity: Array<string | number>): Promise<void> {
  const materialized: Array<{ state: string }> = await manager.query(
    'SELECT state FROM client_sync_materializations WHERE client_id = ? AND epoch = ? AND request_id = ?', identity.slice(0, 3),
  );
  if (!materialized.length || (materialized[0].state !== 'completed' && materialized[0].state !== 'failed')) return;
  const existing: Array<{ present: number }> = await manager.query(
    'SELECT 1 AS present FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence = ?', identity,
  );
  if (!existing.length) throw new Error('同步事件序号冲突');
}

async function receipt(manager: EntityManager, clientId: string, event: Omit<ClientSyncEvent, 'payload'>): Promise<ClientSyncReceipt> {
  const identity = [clientId, event.epoch, event.requestId];
  const state: Array<{ committed_through: number }> = await manager.query(
    'SELECT committed_through FROM client_sync_requests WHERE client_id = ? AND epoch = ? AND request_id = ?',
    identity,
  );
  let through = state[0].committed_through;
  const rows: Array<{ sequence: number }> = await manager.query(
    'SELECT sequence FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence > ? ORDER BY sequence',
    [...identity, through],
  );
  const missing: ClientSyncReceipt['missing'] = [];
  let expected = through + 1;
  for (const row of rows) {
    if (row.sequence > expected) missing.push({ from: expected, to: row.sequence - 1 });
    if (missing.length === 0) through = row.sequence;
    expected = row.sequence + 1;
  }
  await manager.query(
    'UPDATE client_sync_requests SET committed_through = ? WHERE client_id = ? AND epoch = ? AND request_id = ?',
    [through, ...identity],
  );
  return { epoch: event.epoch, requestId: event.requestId, committedThrough: through, missing };
}

/** 校验摘要后以单一事务发布事件和全部分块，重复事件不会覆盖已提交内容。 */
export async function commitStagedClientSyncEvent(
  db: DataSource, clientId: string, uploadId: string,
  event: Omit<ClientSyncEvent, 'payload'>, payloadSha256: string,
): Promise<ClientSyncReceipt[]> {
  if (!required(clientId) || !required(uploadId)) throw new Error('缺少已认证的客户端身份');
  validateMetadata(event);
  if (payloadSha256 !== event.payloadSha256) throw new Error('同步事件载荷摘要不匹配');
  return db.transaction(async manager => {
    const identity = [clientId, event.epoch, event.requestId, event.sequence];
    const digest = eventDigest(event);
    await rejectLateEvent(manager, identity);
    const existing: Array<{ event_sha256: string }> = await manager.query(
      'SELECT event_sha256 FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence = ?', identity,
    );
    if (existing.length) {
      if (existing[0].event_sha256 !== digest) throw new Error('同步事件序号冲突');
    } else {
      await manager.query('INSERT OR IGNORE INTO client_sync_requests (client_id, epoch, request_id) VALUES (?, ?, ?)', identity.slice(0, 3));
      await manager.query(`INSERT INTO client_sync_events
        (client_id, epoch, request_id, sequence, event_id, kind, metadata, payload, payload_sha256, event_sha256, received_at)
        VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
      [...identity, event.eventId, event.kind, event.metadata, Buffer.alloc(0), event.payloadSha256, digest, Date.now()]);
      await manager.query(`INSERT INTO client_sync_event_payload_parts (client_id, epoch, request_id, sequence, part, payload)
        SELECT ?, ?, ?, ?, part, payload FROM client_sync_stage.client_sync_upload_parts WHERE upload_id = ? ORDER BY part`,
      [...identity, uploadId]);
    }
    return [await receipt(manager, clientId, event)];
  });
}

/**
 * 按顺序读取已确认事件的原始正文；调用方必须读至末尾并在校验成功后提交处理结果。
 * 调用方应在 Recorder Worker 串行队列或读取事务中使用，避免读取期间并发删除。
 */
export async function* readClientSyncPayload(
  manager: EntityManager, clientId: string, epoch: string, requestId: string, sequence: number,
): AsyncGenerator<Buffer> {
  const identity = [clientId, epoch, requestId, sequence];
  const events: Array<{ payload: Buffer; payload_sha256: string }> = await manager.query(
    'SELECT payload, payload_sha256 FROM client_sync_events WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence = ?', identity,
  );
  if (!events.length) throw new ClientSyncIntegrityError('同步事件不存在');
  const digest = createHash('sha256');
  let nextPart = 0;
  for (;;) {
    // 每次读取一批分块以控制工作集；批大小不限制事件或正文总大小。
    const parts: Array<{ part: number; payload: Buffer }> = await manager.query(
      `SELECT part, payload FROM client_sync_event_payload_parts
       WHERE client_id = ? AND epoch = ? AND request_id = ? AND sequence = ? AND part >= ? ORDER BY part LIMIT 32`,
      [...identity, nextPart],
    );
    if (!parts.length) break;
    if (events[0].payload.length) throw new ClientSyncIntegrityError('同步事件正文存储冲突');
    for (const part of parts) {
      if (part.part !== nextPart++) throw new ClientSyncIntegrityError('同步事件正文分块缺失');
      digest.update(part.payload);
      yield part.payload;
    }
  }
  if (!nextPart && events[0].payload.length) {
    digest.update(events[0].payload);
    yield events[0].payload;
  }
  if (digest.digest('hex') !== events[0].payload_sha256) throw new ClientSyncIntegrityError('同步事件正文完整性校验失败');
}

/**
 * 在一个事务中保存整个批次，只有事务提交后才返回连续确认位置。
 * clientId 必须由调用方的认证结果提供，不能来自事件本身。
 */
export async function commitClientSyncEvents(
  db: DataSource,
  clientId: string,
  events: ClientSyncEvent[],
): Promise<ClientSyncReceipt[]> {
  if (!required(clientId)) throw new Error('缺少已认证的客户端身份');
  for (const event of events) validate(event);
  return db.transaction(async manager => {
    const touched = new Map<string, ClientSyncEvent>();
    for (const event of events) {
      await commitEvent(manager, clientId, event);
      touched.set(JSON.stringify([event.epoch, event.requestId]), event);
    }
    const result: ClientSyncReceipt[] = [];
    for (const event of touched.values()) result.push(await receipt(manager, clientId, event));
    return result;
  });
}
