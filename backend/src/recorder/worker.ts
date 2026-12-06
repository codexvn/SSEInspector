import { parentPort, workerData, Worker } from 'worker_threads';
import { TextDecoder } from 'util';
import fs from 'node:fs';
import path from 'node:path';
import os from 'node:os';
import { randomUUID } from 'node:crypto';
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
  clientResponseEncoding?: string;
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
  /** 链路映射在记录首次持久化后写入，避免引用尚不存在的请求。 */
  chainLinked?: boolean;
}

/** chunk 时间线记录上限：超出后统计照常，仅不再逐 chunk 记录（防御异常超大流） */
const CHUNK_TIMELINE_LIMIT = 10_000;

const captures = new Map<string, CaptureState>();
/** WS 连接级 capture 状态（lane 管理器持有 turn 明细，与 HTTP 的 captures 分离） */
const wsConnections = new Map<string, WsConnectionCapture>();
const activeUiStates = new Map<string, RecordedRequest['state']>();
let shuttingDown = false;
let messageChain = Promise.resolve();
/** 同步接收日志按需初始化，避免未启用接入时修改现有数据库。 */
let clientSyncJournalReady = false;
let clientSyncIngress: import('./client-sync-ingress').ClientSyncIngress | null = null;
let clientSyncMaterializeScheduled = false;
let clientSyncMaterializeRetry: NodeJS.Timeout | null = null;
let clientSyncPartialScheduled = false;
let clientSyncPartialTimer: NodeJS.Timeout | null = null;
let activeArchive: { worker: Worker; waiters: number[]; stagedPath: string; tempDir: string; finalPath: string; fileName: string; keepCount: number; progressPath: string; dataVersion: number; finished: boolean } | null = null;
let archiveStatus: { state: 'idle' | 'running' | 'completed' | 'failed'; deleted?: number; archivedFile?: string; total?: number; error?: string } = { state: 'idle' };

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
  const existing: Array<{ name: string }> = await db.AppDataSource.query(
    "SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'client_sync_events'",
  );
  if (existing.length) {
    const journal = require('./client-sync-journal') as typeof import('./client-sync-journal');
    await db.AppDataSource.query('PRAGMA synchronous = FULL');
    await journal.initializeClientSyncJournal(db.AppDataSource);
    clientSyncJournalReady = true;
  }
  parentPort!.on('message', enqueueMessage);
  send({ type: 'ready' });
  if (clientSyncJournalReady) {
    scheduleClientSyncMaterialization();
    scheduleClientSyncPartial();
  }
}

/** 每次只恢复一个请求，让已经排队的录制消息有机会先执行。 */
function scheduleClientSyncMaterialization(): void {
  if (shuttingDown || clientSyncMaterializeScheduled) return;
  clientSyncMaterializeScheduled = true;
  enqueueMessage({ type: 'client-sync.materialize' });
}

/**
 * 在途增量按时间片批量处理，避免同步队列积压时饿死本地录制消息。
 * 传入 delay 用于合并窗口到期后的补写；期间不重复排队。
 */
function scheduleClientSyncPartial(delay = 0): void {
  if (shuttingDown || clientSyncPartialScheduled || clientSyncPartialTimer) return;
  if (delay > 0) {
    clientSyncPartialTimer = setTimeout(() => {
      clientSyncPartialTimer = null;
      scheduleClientSyncPartial();
    }, delay);
    return;
  }
  clientSyncPartialScheduled = true;
  enqueueMessage({ type: 'client-sync.partial' });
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

/** 归档查询与录制消息共用串行队列，但不等待后台压缩和文件校验。 */
function enqueueArchiveTask(task: () => Promise<void>): void {
  messageChain = messageChain.then(task).catch(error => {
    logger.error({ err: serializeError(error) }, 'background archive coordination failed');
  if (activeArchive) failArchive(activeArchive, error);
  });
}

async function clearArchiveTracking(): Promise<void> {
  const { AppDataSource } = require('../db') as typeof import('../db');
  for (const table of ['requests', 'tool_calls', 'raw_responses']) {
    for (const operation of ['insert', 'update', 'delete']) {
      await AppDataSource.query(`DROP TRIGGER IF EXISTS temp.archive_${table}_${operation}`);
    }
  }
  await AppDataSource.query('DROP TABLE IF EXISTS temp.archive_selected');
  await AppDataSource.query('DROP TABLE IF EXISTS temp.archive_dirty');
}

/** 临时触发器只追踪本批候选记录，覆盖请求和关联表的所有写入路径。 */
async function trackArchiveChanges(ids: string[]): Promise<void> {
  const { AppDataSource } = require('../db') as typeof import('../db');
  await clearArchiveTracking();
  await AppDataSource.query('CREATE TEMP TABLE archive_selected (id TEXT PRIMARY KEY)');
  await AppDataSource.query('CREATE TEMP TABLE archive_dirty (id TEXT PRIMARY KEY)');
  for (let offset = 0; offset < ids.length; offset += 400) {
    const batch = ids.slice(offset, offset + 400);
    await AppDataSource.query(`INSERT INTO archive_selected VALUES ${batch.map(() => '(?)').join(', ')}`, batch);
  }
  for (const table of ['requests', 'tool_calls', 'raw_responses']) {
    const column = table === 'requests' ? 'id' : 'request_id';
    for (const operation of ['insert', 'update', 'delete']) {
      const sides = operation === 'insert' ? ['NEW'] : operation === 'delete' ? ['OLD'] : ['OLD', 'NEW'];
      const statements = sides.map(side => `INSERT OR IGNORE INTO archive_dirty SELECT ${side}.${column} WHERE EXISTS (SELECT 1 FROM archive_selected WHERE id = ${side}.${column});`).join(' ');
      await AppDataSource.query(`CREATE TEMP TRIGGER archive_${table}_${operation} AFTER ${operation.toUpperCase()} ON main.${table} BEGIN ${statements} END`);
    }
  }
}

function failArchive(job: NonNullable<typeof activeArchive>, error: unknown): void {
  if (job.finished) return;
  job.finished = true;
  archiveStatus = { state: 'failed', error: formatErrorChain(error) };
  logger.error({ err: serializeError(error) }, 'background archive failed');
  enqueueArchiveTask(async () => {
    try { await clearArchiveTracking(); } catch (cleanupError) { logger.error({ err: serializeError(cleanupError) }, 'archive tracking cleanup failed'); }
    for (const file of [job.stagedPath, `${job.stagedPath}.tmp`]) {
      try { fs.rmSync(file, { force: true }); } catch (cleanupError) { logger.error({ err: serializeError(cleanupError) }, 'archive staging cleanup failed'); }
    }
    try { removeArchiveTempDir(job.tempDir); } catch (cleanupError) { logger.error({ err: serializeError(cleanupError) }, 'archive temporary directory cleanup failed'); }
    if (activeArchive === job) activeArchive = null;
    for (const correlationId of job.waiters) send({ type: 'rpc.result', correlationId, ok: false, error: formatErrorChain(error) });
  });
}

function removeArchiveTempDir(directory: string): void {
  if (!fs.existsSync(directory)) return;
  const root = fs.realpathSync(os.tmpdir());
  const resolved = fs.realpathSync(directory);
  if (path.dirname(resolved) !== root || !path.basename(resolved).startsWith('sseinspector-parquet-')) throw new Error('归档临时目录不在预期位置');
  fs.rmSync(resolved, { recursive: true, force: true });
}

function startArchiveWorker(filePath: string, ids: string[], conf: { triggerCount: number; keepCount: number }, progressPath: string, dataVersion: number, correlationId?: number): void {
  const dev = __filename.endsWith('.ts');
  const rootDir = dev ? path.resolve(__dirname, '..', '..', '..') : path.resolve(__dirname, '..', '..');
  const stagedPath = `${filePath}.pending`;
  const tempDir = fs.mkdtempSync(path.join(fs.realpathSync(os.tmpdir()), 'sseinspector-parquet-'));
  let worker: Worker;
  try {
    worker = new Worker(path.join(rootDir, 'bin', 'recorder-worker.js'), {
      workerData: { dev, rootDir, archive: true, filePath: stagedPath, tempDir, ids, config: conf },
    });
  } catch (error) {
    removeArchiveTempDir(tempDir);
    throw error;
  }
  const job = { worker, waiters: correlationId === undefined ? [] : [correlationId], stagedPath, tempDir, finalPath: filePath, fileName: path.basename(filePath), keepCount: conf.keepCount, progressPath, dataVersion, finished: false };
  activeArchive = job;
  archiveStatus = { state: 'running' };
  let reported = false;
  worker.on('message', (message: { type: string; id?: number; sql?: string; parameters?: unknown[]; ids?: string[]; error?: string }) => {
    if (job.finished || shuttingDown) return;
    if (message.type === 'query') {
      enqueueArchiveTask(async () => {
        if (job.finished || shuttingDown) return;
        try {
          const { AppDataSource } = require('../db') as typeof import('../db');
          const rows = await AppDataSource.query(message.sql!, message.parameters);
          worker.postMessage({ id: message.id, rows });
        } catch (error) {
          logger.error({ err: serializeError(error) }, 'archive source query failed');
          worker.postMessage({ id: message.id, error: formatErrorChain(error) });
        }
      });
    } else if (message.type === 'done') {
      reported = true;
      enqueueArchiveTask(async () => {
        if (job.finished || shuttingDown) return;
        const store = require('../store') as typeof import('../store');
        const deleted = await store.deleteArchivedRequests(message.ids!, async manager => {
          const dirty: Array<{ id: string }> = await manager.query('SELECT id FROM archive_dirty LIMIT 1');
          const version: Array<{ data_version: number }> = await manager.query('PRAGMA data_version');
          if (dirty.length || version[0].data_version !== job.dataVersion) throw new Error('归档期间记录发生变化，已保留原始数据并等待重试');
          // 先发布已校验的文件再删除；中断时可能产生重复归档，但不会丢失原记录。
          fs.linkSync(job.stagedPath, job.finalPath);
          fs.unlinkSync(job.stagedPath);
        });
        const total = await store.countRequests();
        if (total <= job.keepCount && fs.existsSync(job.progressPath)) {
          try { fs.unlinkSync(job.progressPath); } catch (error) { logger.error({ err: serializeError(error) }, 'retention progress cleanup failed'); }
        }
        try { await clearArchiveTracking(); } catch (error) { logger.error({ err: serializeError(error) }, 'archive tracking cleanup failed after deletion'); }
        job.finished = true;
        activeArchive = null;
        const value = { rotated: true, deleted, archivedFile: job.fileName, total };
        archiveStatus = { state: 'completed', deleted, archivedFile: job.fileName, total };
        logger.info(value, 'retention rotated');
        for (const id of job.waiters) send({ type: 'rpc.result', correlationId: id, ok: true, value });
      });
    } else if (message.type === 'failed') { reported = true; failArchive(job, new Error(message.error || '归档 Worker 失败')); }
  });
  worker.on('error', error => { if (!shuttingDown) failArchive(job, error); });
  worker.on('exit', code => { if (!reported && !job.finished && !shuttingDown) failArchive(job, new Error(`归档 Worker 异常退出: ${code}`)); });
}

async function handleMessage(message: MainToRecorderMessage): Promise<void> {
  switch (message.type) {
    case 'client-sync.materialize': {
      clientSyncMaterializeScheduled = false;
      try {
        const { AppDataSource } = require('../db') as typeof import('../db');
        const { materializeNextClientSyncRequest } = require('./client-sync-materializer') as typeof import('./client-sync-materializer');
        if (await materializeNextClientSyncRequest(AppDataSource)) scheduleClientSyncMaterialization();
      } catch (error) {
        logger.error({ err: serializeError(error) }, 'client sync recovery failed');
        if (!shuttingDown && !clientSyncMaterializeRetry) {
          clientSyncMaterializeRetry = setTimeout(() => {
            clientSyncMaterializeRetry = null;
            scheduleClientSyncMaterialization();
          }, 1000);
        }
      }
      return;
    }
    case 'client-sync.partial': {
      clientSyncPartialScheduled = false;
      const { AppDataSource } = require('../db') as typeof import('../db');
      const materializer = require('./client-sync-materializer') as typeof import('./client-sync-materializer');
      const deadline = Date.now() + 25;
      let more = true;
      try {
        while (more && Date.now() < deadline && !shuttingDown) more = await materializer.applyNextClientSyncPartial(AppDataSource);
      } catch (error) {
        logger.error({ err: serializeError(error) }, 'client sync partial apply failed');
      }
      // 超过时间片仍有积压时重新排队，让录制与查询消息插队执行。
      if (more) scheduleClientSyncPartial();
      // 已应用但处于合并窗口内的内容由定时补写负责落库。
      else if (materializer.hasDeferredClientSyncPartial()) scheduleClientSyncPartial(200);
      return;
    }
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
        await upsertCapturedRecord(state, state.record);
      }
      return;
    }
    case 'capture.response_start':
      requireCapture(message.id).clientResponseEncoding = message.clientEncoding;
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
      if (clientSyncMaterializeRetry) clearTimeout(clientSyncMaterializeRetry);
      if (clientSyncPartialTimer) clearTimeout(clientSyncPartialTimer);
      const materializer = require('./client-sync-materializer') as typeof import('./client-sync-materializer');
      materializer.stopClientSyncPartial();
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

/** 在 Recorder Worker 中关联链路，确保代理主线程不直接访问 SQLite。 */
async function upsertCapturedRecord(state: CaptureState, record: RecordedRequest): Promise<void> {
  const { upsertRecord } = require('../store') as typeof import('../store');
  await upsertRecord(record);
  const traceId = state.metadata.chainTraceId;
  if (!traceId || state.chainLinked) return;
  const { AppDataSource } = require('../db') as typeof import('../db');
  const journal = require('./client-sync-journal') as typeof import('./client-sync-journal');
  if (!clientSyncJournalReady) {
    await AppDataSource.query('PRAGMA synchronous = FULL');
    await journal.initializeClientSyncJournal(AppDataSource);
    clientSyncJournalReady = true;
  }
  // 不允许后到的请求覆盖已有链路归属，异常情况下保留两条原始记录。
  await AppDataSource.query('INSERT OR IGNORE INTO client_sync_chain_records (trace_id, record_id) VALUES (?, ?)', [traceId, record.id]);
  const rows: Array<{ record_id: string }> = await AppDataSource.query('SELECT record_id FROM client_sync_chain_records WHERE trace_id = ?', [traceId]);
  if (rows[0]?.record_id !== record.id) {
    logger.warn({ requestId: record.id }, 'client chain trace already belongs to another record');
    return;
  }
  state.chainLinked = true;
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
  await upsertCapturedRecord(state, state.record);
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
    await upsertCapturedRecord(state, state.record);
    return;
  }

  const { serializeApiUsage } = require('../api-usage') as typeof import('../api-usage');
  state.record.apiUsage = serializeApiUsage(responseContent);

  const { writeToolCalls } = require('../store') as typeof import('../store');
  await writeToolCalls(state.metadata.id, await extractToolCallEntries(responseContent, state.metadata.apiEndpoint));
  await upsertCapturedRecord(state, state.record);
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
    await upsertCapturedRecord(state, record);
    return;
  }
  const { serializeApiUsage } = require('../api-usage') as typeof import('../api-usage');
  record.apiUsage = serializeApiUsage(responseContent);
  const { writeToolCalls } = require('../store') as typeof import('../store');
  await writeToolCalls(state.metadata.id, await extractToolCallEntries(responseContent, state.metadata.apiEndpoint));
  await upsertCapturedRecord(state, record);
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
  await upsertCapturedRecord(state, record);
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
  await upsertCapturedRecord(state, record);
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
    credentialHash: metadata.credential?.hash,
    credentialHint: metadata.credential?.hint,
    upstreamRequestEncoding: metadata.upstreamRequestEncoding,
    clientResponseEncoding: state.clientResponseEncoding,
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
      case 'client-sync.retry-failed': {
        if (!clientSyncJournalReady) {
          value = 0;
          break;
        }
        const { AppDataSource } = require('../db') as typeof import('../db');
        const { retryClientSyncFailures } = require('./client-sync-journal') as typeof import('./client-sync-journal');
        value = await retryClientSyncFailures(AppDataSource, String(args[0]));
        if (value) scheduleClientSyncMaterialization();
        break;
      }
      case 'client-sync.status': {
        if (!clientSyncJournalReady) {
          value = [];
          break;
        }
        const { AppDataSource } = require('../db') as typeof import('../db');
        const { clientSyncStatus } = require('./client-sync-journal') as typeof import('./client-sync-journal');
        value = await clientSyncStatus(AppDataSource);
        break;
      }
      case 'client-sync.heartbeat': {
        const { AppDataSource } = require('../db') as typeof import('../db');
        const journal = require('./client-sync-journal') as typeof import('./client-sync-journal');
        if (!clientSyncJournalReady) {
          await AppDataSource.query('PRAGMA synchronous = FULL');
          await journal.initializeClientSyncJournal(AppDataSource);
          clientSyncJournalReady = true;
        }
        await journal.touchClientSyncPresence(AppDataSource, String(args[0]), Date.now());
        break;
      }
      case 'client-sync.failures': {
        if (!clientSyncJournalReady) {
          value = [];
          break;
        }
        const { AppDataSource } = require('../db') as typeof import('../db');
        const { clientSyncFailures } = require('./client-sync-journal') as typeof import('./client-sync-journal');
        value = await clientSyncFailures(AppDataSource, String(args[0]));
        break;
      }
      case 'client-sync.begin': {
        const { AppDataSource } = require('../db') as typeof import('../db');
        if (!clientSyncJournalReady) {
          const journal = require('./client-sync-journal') as typeof import('./client-sync-journal');
          await AppDataSource.query('PRAGMA synchronous = FULL');
          await journal.initializeClientSyncJournal(AppDataSource);
          clientSyncJournalReady = true;
        }
        if (!clientSyncIngress) {
          const { ClientSyncIngress } = require('./client-sync-ingress') as typeof import('./client-sync-ingress');
          clientSyncIngress = new ClientSyncIngress(AppDataSource);
        }
        value = clientSyncIngress.begin(args[0] as string, args[1] as string);
        break;
      }
      case 'client-sync.append':
        if (!clientSyncIngress) throw new Error('同步上传未初始化');
        await clientSyncIngress.append(args[0] as string, args[1] as Uint8Array);
        break;
      case 'client-sync.finish':
        if (!clientSyncIngress) throw new Error('同步上传未初始化');
        value = await clientSyncIngress.finish(args[0] as string);
        scheduleClientSyncMaterialization();
        scheduleClientSyncPartial();
        break;
      case 'client-sync.abort':
        await clientSyncIngress?.abort(args[0] as string);
        break;
      case 'client-sync.commit': {
        const { AppDataSource } = require('../db') as typeof import('../db');
        const journal = require('./client-sync-journal') as typeof import('./client-sync-journal');
        if (!clientSyncJournalReady) {
          // 只有事务及其 WAL 已持久化后，确认值才允许返回接入端。
          await AppDataSource.query('PRAGMA synchronous = FULL');
          await journal.initializeClientSyncJournal(AppDataSource);
          clientSyncJournalReady = true;
        }
        value = await journal.commitClientSyncEvents(
          AppDataSource, args[0] as string, args[1] as import('./client-sync-journal').ClientSyncEvent[],
        );
        scheduleClientSyncMaterialization();
        scheduleClientSyncPartial();
        break;
      }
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
          args[4] as string | undefined,
        );
        break;
      case 'credentials.list':
        value = await store.listCredentials();
        break;
      case 'credentials.setAlias':
        await store.setCredentialAlias(String(args[0]), String(args[1]));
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
      case 'retention.run':
      case 'retention.start': {
        if (activeArchive) {
          if (method === 'retention.run') {
            if (activeArchive.waiters.length >= 32) throw new Error('归档任务等待请求过多');
            activeArchive.waiters.push(correlationId);
            return;
          }
          value = { started: true };
          break;
        }
        // 配置由主线程保存，执行前强制重读文件，避免用到启动时的旧值。
        // 先完成归档和回读校验，再删除已经结束的记录。
        const { getRetentionConfigFresh, shouldRotate, RETENTION_ROTATE_BATCH_LIMIT, retentionArchiveDir, retentionProgressFilePath, buildParquetArchiveFileName } =
          require('../retention') as typeof import('../retention');
        const conf = getRetentionConfigFresh();
        const total = await store.countRequests();
        const decision = shouldRotate(total, conf);
        const progressPath = retentionProgressFilePath();
        const inProgress = fs.existsSync(progressPath);
        if (!conf.enabled || (inProgress && total <= conf.keepCount)) {
          if (inProgress) fs.unlinkSync(progressPath);
          value = { rotated: false, enabled: conf.enabled, total };
          break;
        }
        if (inProgress) {
          const progress: unknown = JSON.parse(fs.readFileSync(progressPath, 'utf8'));
          if (!progress || typeof progress !== 'object' || (progress as { version?: unknown }).version !== 1) {
            throw new Error('轮转进度文件格式非法，已停止归档');
          }
        }
        if (!inProgress && !decision.rotate) {
          value = { rotated: false, enabled: conf.enabled, total };
          break;
        }
        if (!inProgress) fs.writeFileSync(progressPath, '{"version":1}\n', { flag: 'wx' });
        const toDelete = Math.min(total - conf.keepCount, RETENTION_ROTATE_BATCH_LIMIT);
        const ids = await store.getArchiveRequestIds(toDelete);
        if (ids.length === 0) {
          value = { rotated: false, enabled: conf.enabled, total };
          break;
        }
        const archiveDir = retentionArchiveDir();
        fs.mkdirSync(archiveDir, { recursive: true });
        const fileName = buildParquetArchiveFileName(new Date(), randomUUID().replace(/-/g, ''));
        try {
          await trackArchiveChanges(ids);
          const { AppDataSource } = require('../db') as typeof import('../db');
          const version: Array<{ data_version: number }> = await AppDataSource.query('PRAGMA data_version');
          startArchiveWorker(path.join(archiveDir, fileName), ids, conf, progressPath, version[0].data_version, method === 'retention.run' ? correlationId : undefined);
        } catch (error) {
          await clearArchiveTracking();
          throw error;
        }
        if (method === 'retention.run') return;
        value = { started: true, total };
        break;
      }
      case 'retention.status':
        value = archiveStatus;
        break;
      case 'retention.archives': {
        const { retentionArchiveDir, ARCHIVE_FILE_PATTERN } = require('../retention') as typeof import('../retention');
        const archiveDir = retentionArchiveDir();
        const [page, pageSize, search] = args as [number, number, string];
        const names = fs.existsSync(archiveDir)
          ? fs.readdirSync(archiveDir, { withFileTypes: true })
            .filter(entry => entry.isFile() && ARCHIVE_FILE_PATTERN.test(entry.name) && entry.name.toLowerCase().includes(search.toLowerCase()))
            .map(entry => entry.name).sort((a, b) => b.localeCompare(a))
          : [];
        const total = names.length;
        const actualPage = Math.min(page, Math.max(1, Math.ceil(total / pageSize)));
        const archives = names.slice((actualPage - 1) * pageSize, actualPage * pageSize).flatMap(name => {
          try {
            const stat = fs.statSync(path.join(archiveDir, name));
            return [{ name, size: stat.size, modifiedAt: stat.mtime.toISOString() }];
          } catch (error) {
            if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error;
            logger.warn({ err: serializeError(error) }, 'archive disappeared while listing');
            return [];
          }
        });
        value = { archives, total, page: actualPage };
        break;
      }
      case 'retention.delete': {
        const { retentionArchiveDir, ARCHIVE_FILE_PATTERN } = require('../retention') as typeof import('../retention');
        const name = String(args[0]);
        if (!ARCHIVE_FILE_PATTERN.test(name)) throw new Error('非法归档文件名');
        const archivePath = path.join(retentionArchiveDir(), name);
        try {
          if (!(await fs.promises.lstat(archivePath)).isFile()) { value = false; break; }
          await fs.promises.unlink(archivePath);
          value = true;
        } catch (error) {
          if ((error as NodeJS.ErrnoException).code !== 'ENOENT') throw error;
          logger.warn({ err: serializeError(error) }, 'archive file not found for deletion');
          value = false;
        }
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
  if (activeArchive) {
    const job = activeArchive;
    job.finished = true;
    await job.worker.terminate();
    await clearArchiveTracking();
    for (const file of [job.stagedPath, `${job.stagedPath}.tmp`]) fs.rmSync(file, { force: true });
    removeArchiveTempDir(job.tempDir);
    for (const correlationId of job.waiters) send({ type: 'rpc.result', correlationId, ok: false, error: '服务关闭，归档已中断' });
    activeArchive = null;
  }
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
