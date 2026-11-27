import { DuckDBInstance, type DuckDBAppender, type DuckDBConnection } from '@duckdb/node-api';
import fs from 'node:fs';
import os from 'node:os';
import path from 'node:path';
import { getLogger, serializeError } from '../logger';

const logger = getLogger('parquet-archive');
const REQUEST_BATCH_SIZE = 1;
/** 单个请求超过上限时仍需完整归档，不能拆开或截断。 */
export const ARCHIVE_SOURCE_BYTES_LIMIT = 2 * 1024 * 1024 * 1024;

type SqlColumn = { name: string; type: 'VARCHAR' | 'BIGINT' | 'BLOB' };
type SqlRow = Record<string, string | number | Buffer | null>;
type ArchiveQuery = (sql: string, parameters?: unknown[]) => Promise<any[]>;

/** 引号转义仅用于数据库内的列名，不拼接用户输入的路径或正文。 */
function identifier(name: string): string {
  return `"${name.replace(/"/g, '""')}"`;
}

/** SQLite 请求列原样映射到 Parquet；未知类型必须显式处理，不能静默丢列。 */
async function requestColumns(query: ArchiveQuery): Promise<SqlColumn[]> {
  const schema: Array<{ name: string; type: string }> = await query('PRAGMA table_info(requests)');
  return schema.map(column => {
    const type = column.type.toUpperCase();
    if (type.includes('INT')) return { name: column.name, type: 'BIGINT' };
    if (type.includes('CHAR') || type.includes('TEXT') || type.includes('CLOB')) return { name: column.name, type: 'VARCHAR' };
    if (type.includes('BLOB')) return { name: column.name, type: 'BLOB' };
    throw new Error(`归档不支持请求列类型: ${column.name} ${column.type}`);
  });
}

/** 关联表的列有显式映射；模型增加字段时必须先扩展归档格式。 */
async function assertRelatedSchema(query: ArchiveQuery, table: 'tool_calls' | 'raw_responses', expected: string[]): Promise<void> {
  const schema: Array<{ name: string }> = await query(`PRAGMA table_info(${table})`);
  const actual = schema.map(column => column.name).sort();
  if (JSON.stringify(actual) !== JSON.stringify([...expected].sort())) throw new Error(`归档不支持当前 ${table} 表结构`);
}

function appendValue(appender: DuckDBAppender, column: SqlColumn, value: SqlRow[string] | undefined): void {
  if (value === null || value === undefined) { appender.appendNull(); return; }
  if (column.type === 'VARCHAR' && typeof value === 'string') { appender.appendVarchar(value); return; }
  if (column.type === 'BIGINT' && typeof value === 'number' && Number.isSafeInteger(value)) { appender.appendBigInt(BigInt(value)); return; }
  if (column.type === 'BLOB' && Buffer.isBuffer(value)) { appender.appendBlob(value); return; }
  throw new Error(`归档列的数据类型非法: ${column.name}`);
}

/**
 * 写入并验证单文件归档。请求和工具调用各占一行，request_id 连接两类记录；
 * 原始响应 BLOB 位于请求行。所有请求列直接来自 SQLite，避免字段遗漏。
 */
export async function writeParquetArchive(
  filePath: string,
  ids: string[],
  config: { triggerCount: number; keepCount: number },
  query: ArchiveQuery = (sql, parameters) => (require('../db') as typeof import('../db')).AppDataSource.query(sql, parameters),
  tempDirectory?: string,
): Promise<string[]> {
  if (ids.length === 0) throw new Error('归档请求列表不能为空');
  const requestFields = await requestColumns(query);
  await assertRelatedSchema(query, 'tool_calls', ['id', 'request_id', 'tool_call_id', 'tool_name', 'arguments', 'result', 'created_at']);
  await assertRelatedSchema(query, 'raw_responses', ['request_id', 'body']);
  const columns: SqlColumn[] = [
    { name: 'record_type', type: 'VARCHAR' },
    { name: 'request_id', type: 'VARCHAR' },
    ...requestFields,
    { name: 'tool_record_id', type: 'BIGINT' },
    { name: 'tool_call_id', type: 'VARCHAR' },
    { name: 'tool_name', type: 'VARCHAR' },
    { name: 'tool_arguments', type: 'VARCHAR' },
    { name: 'tool_result', type: 'VARCHAR' },
    { name: 'tool_created_at', type: 'VARCHAR' },
    { name: 'raw_response', type: 'BLOB' },
    { name: 'archive_version', type: 'BIGINT' },
    { name: 'archived_at', type: 'VARCHAR' },
    { name: 'trigger_count', type: 'BIGINT' },
    { name: 'keep_count', type: 'BIGINT' },
  ];
  if (new Set(columns.map(column => column.name)).size !== columns.length) throw new Error('归档列名冲突');
  const tempFile = `${filePath}.tmp`;
  const tempDir = tempDirectory ?? fs.mkdtempSync(path.join(os.tmpdir(), 'sseinspector-parquet-'));
  const memoryMb = Math.max(512, Math.min(8192, Math.floor(os.totalmem() / 4 / 1024 / 1024)));
  let instance: DuckDBInstance | undefined;
  let connection: DuckDBConnection | undefined;
  let appender: DuckDBAppender | undefined;
  const archivedAt = new Date().toISOString();
  const archivedIds: string[] = [];
  let sourceBytes = 0;
  try {
    // 磁盘暂存允许 DuckDB 在数据量超过内存预算时释放数据页。
    instance = await DuckDBInstance.create(path.join(tempDir, 'archive.duckdb'), {
      memory_limit: `${memoryMb}MB`, temp_directory: path.join(tempDir, 'spill'), threads: '1',
    });
    connection = await instance.connect();
    await connection.run(`CREATE TABLE archive_data (${columns.map(column => `${identifier(column.name)} ${column.type}`).join(', ')})`);
    appender = await connection.createAppender('archive_data');
    const append = (row: SqlRow) => {
      for (const column of columns) appendValue(appender!, column, row[column.name]);
      appender!.endRow();
    };
    const common = { archive_version: 1, archived_at: archivedAt, trigger_count: config.triggerCount, keep_count: config.keepCount };
    for (let offset = 0; offset < ids.length; offset += REQUEST_BATCH_SIZE) {
      const batch = ids.slice(offset, offset + REQUEST_BATCH_SIZE);
      const placeholders = batch.map(() => '?').join(', ');
      const requests: SqlRow[] = await query(`SELECT * FROM requests WHERE id IN (${placeholders})`, batch);
      const tools: SqlRow[] = await query(`SELECT id, request_id, tool_call_id, tool_name, arguments, result, created_at FROM tool_calls WHERE request_id IN (${placeholders})`, batch);
      if (requests.length !== batch.length) throw new Error('归档期间请求记录数量发生变化');
      const requestsById = new Map(requests.map(request => [request.id, request]));
      const toolsByRequest = new Map<string, SqlRow[]>();
      for (const tool of tools) {
        if (typeof tool.request_id !== 'string') throw new Error('归档工具调用缺少请求 ID');
        const list = toolsByRequest.get(tool.request_id) ?? [];
        list.push(tool);
        toolsByRequest.set(tool.request_id, list);
      }
      let full = false;
      for (const id of batch) {
        const request = requestsById.get(id);
        if (!request) throw new Error('归档请求缺少有效 ID');
        const raw: Array<{ body: Buffer }> = await query('SELECT body FROM raw_responses WHERE request_id = ?', [id]);
        const requestTools = toolsByRequest.get(id) ?? [];
        const bytes = [request, ...requestTools].reduce((total, row) => total + Object.values(row).reduce<number>(
          (size, value) => size + (typeof value === 'string' ? Buffer.byteLength(value) : Buffer.isBuffer(value) ? value.length : 0), 0,
        ), raw[0]?.body.length ?? 0);
        if (archivedIds.length > 0 && sourceBytes + bytes > ARCHIVE_SOURCE_BYTES_LIMIT) { full = true; break; }
        append({ ...common, ...request, record_type: 'request', request_id: id, raw_response: raw[0]?.body ?? null });
        for (const tool of requestTools) {
          append({ ...common, record_type: 'tool_call', request_id: tool.request_id, tool_record_id: tool.id,
            tool_call_id: tool.tool_call_id, tool_name: tool.tool_name, tool_arguments: tool.arguments,
            tool_result: tool.result, tool_created_at: tool.created_at });
        }
        archivedIds.push(id);
        sourceBytes += bytes;
      }
      appender.flushSync();
      if (full) break;
    }
    appender.closeSync();
    appender = undefined;
    await connection.run('COPY archive_data TO ? (FORMAT PARQUET, COMPRESSION ZSTD, ROW_GROUP_SIZE 2048, DICTIONARY_SIZE_LIMIT 10000, STRING_DICTIONARY_PAGE_SIZE_LIMIT 1048576, WRITE_BLOOM_FILTER true)', [tempFile]);

    // 同一 DuckDB 版本对全部列做两种聚合校验，并实际读取 Parquet 的所有数据页。
    const digest = `count(*)::VARCHAR AS count, bit_xor(hash(${columns.map(column => identifier(column.name)).join(', ')}))::VARCHAR AS xor, sum(hash(${columns.map(column => identifier(column.name)).join(', ')})::HUGEINT)::VARCHAR AS sum`;
    const source = (await connection.runAndReadAll(`SELECT ${digest} FROM archive_data`)).getRowObjectsJson();
    const saved = (await connection.runAndReadAll(`SELECT ${digest} FROM read_parquet(?)`, [tempFile])).getRowObjectsJson();
    if (JSON.stringify(source) !== JSON.stringify(saved)) throw new Error('Parquet 归档内容校验失败');

    // 字典编码下才会生成 Bloom Filter，实际检查非空 ID 列以防配置未生效。
    const idFields = ['id', 'request_id', 'session_id', 'stream_id', 'tool_record_id', 'tool_call_id'];
    const check = await connection.runAndReadAll(
      `SELECT path_in_schema FROM parquet_metadata(?) WHERE path_in_schema IN (${idFields.map(() => '?').join(', ')}) AND num_values > COALESCE(stats_null_count, 0) AND bloom_filter_offset IS NULL`,
      [tempFile, ...idFields],
    );
    if (check.getRowObjectsJson().length) throw new Error('Parquet 归档缺少 ID 的 Bloom Filter');
    const file = fs.openSync(tempFile, 'r+');
    try { fs.fsyncSync(file); } finally { fs.closeSync(file); }
    // 硬链接以原子方式发布完整文件，并确保不会覆盖同名归档。
    fs.linkSync(tempFile, filePath);
    return archivedIds;
  } finally {
    if (appender) {
      try { appender.closeSync(); } catch (error) { logger.error({ err: serializeError(error) }, 'archive appender close failed'); }
    }
    try { connection?.closeSync(); } catch (error) { logger.error({ err: serializeError(error) }, 'DuckDB connection close failed'); }
    try { instance?.closeSync(); } catch (error) { logger.error({ err: serializeError(error) }, 'DuckDB instance close failed'); }
    if (fs.existsSync(tempFile)) {
      try { fs.unlinkSync(tempFile); } catch (error) { logger.error({ err: serializeError(error) }, 'temporary archive cleanup failed'); }
    }
    try {
      const resolvedTemp = fs.realpathSync(os.tmpdir());
      const resolvedDir = fs.realpathSync(tempDir);
      if (path.dirname(resolvedDir) !== resolvedTemp || !path.basename(resolvedDir).startsWith('sseinspector-parquet-')) {
        throw new Error('DuckDB 临时目录不在预期位置');
      }
      fs.rmSync(resolvedDir, { recursive: true, force: true });
    } catch (error) { logger.error({ err: serializeError(error) }, 'DuckDB temporary directory cleanup failed'); }
  }
}
