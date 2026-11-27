import { parentPort, workerData } from 'node:worker_threads';
import { writeParquetArchive } from './parquet-archive';
import { formatErrorChain, getLogger, serializeError } from '../logger';

if (!parentPort) throw new Error('归档 Worker 缺少 parentPort');
const port = parentPort;
const logger = getLogger('archive-worker');
let nextId = 0;
const pending = new Map<number, { resolve(rows: any[]): void; reject(error: Error): void }>();

// 每次只等待一条查询，录制线程可以在两次查询之间处理其他消息。
port.on('message', (message: { id: number; rows?: Array<Record<string, unknown>>; error?: string }) => {
  const request = pending.get(message.id);
  if (!request) return;
  pending.delete(message.id);
  if (message.error) { request.reject(new Error(message.error)); return; }
  const rows = (message.rows ?? []).map(row => Object.fromEntries(Object.entries(row).map(([key, value]) =>
    [key, value instanceof Uint8Array ? Buffer.from(value) : value],
  )));
  request.resolve(rows);
});

function query(sql: string, parameters?: unknown[]): Promise<any[]> {
  const id = ++nextId;
  return new Promise((resolve, reject) => {
    pending.set(id, { resolve, reject });
    port.postMessage({ type: 'query', id, sql, parameters });
  });
}

void writeParquetArchive(workerData.filePath, workerData.ids, workerData.config, query, workerData.tempDir).then(ids => {
  port.postMessage({ type: 'done', ids });
  port.close();
}).catch(error => {
  logger.error({ err: serializeError(error) }, 'background archive failed');
  port.postMessage({ type: 'failed', error: formatErrorChain(error) });
  port.close();
});
