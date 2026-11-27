import 'reflect-metadata';
import { DataSource } from 'typeorm';
import { RequestEntity } from '../entity/RequestEntity';
import { ToolCall } from '../entity/ToolCall';
import { RawResponse } from '../entity/RawResponse';
import { WebAuthSession } from '../entity/WebAuthSession';
import { WebAuthMetadata } from '../entity/WebAuthMetadata';
import { CredentialAlias } from '../entity/CredentialAlias';
import { credentialIdentity } from '../credential-hash';
import { config } from '../config';
import { SlowQueryLogger } from './slow-query-logger';
import { getLogger } from '../logger';

const logger = getLogger('db');

/**
 * 解析数据库路径。
 *
 * 由 CLI 入口（bin/sse-inspector.js）通过 setConfig 填充 config.dbPath。
 * config.assertConfigured 已在 DataSource 求值前兜底空值，此处直接返回。
 */
function resolveDbPath(): string {
  return config.dbPath;
}

export const AppDataSource = new DataSource({
  type: 'better-sqlite3',
  database: resolveDbPath(),
  synchronize: true,
  logger: new SlowQueryLogger(),
  maxQueryExecutionTime: 200,
  entities: [RequestEntity, ToolCall, RawResponse, WebAuthSession, WebAuthMetadata, CredentialAlias],
});

/** 异步初始化：WAL + FK + 标记未完成，完成后回调启动服务 */
export async function initDb(): Promise<void> {
  await AppDataSource.initialize();
  await AppDataSource.query('PRAGMA journal_mode = WAL');
  await AppDataSource.query('PRAGMA foreign_keys = ON');

  // 历史记录按批补充哈希；空字符串区分无凭据与尚未处理，重启时可继续。
  for (;;) {
    const rows: Array<{ id: string; headers: string }> = await AppDataSource.query(
      "SELECT id, CASE WHEN json_valid(request_headers) THEN request_headers ELSE '{}' END AS headers FROM requests WHERE credential_hash IS NULL LIMIT 500",
    );
    if (rows.length === 0) break;
    await AppDataSource.transaction(async manager => {
      for (const row of rows) {
        const headers: unknown = JSON.parse(row.headers);
        const hash = headers && typeof headers === 'object' && !Array.isArray(headers)
          ? credentialIdentity(headers as Record<string, string>)?.hash ?? '' : '';
        await manager.update(RequestEntity, { id: row.id }, { credential_hash: hash });
      }
    });
  }

  // 标记未完成的请求（finished='pending' → 进程异常退出）
  const repo = AppDataSource.getRepository(RequestEntity);
  await repo.update(
    { finished: 'pending' },
    { finished: 'startup_fallback' },
  );
  logger.info({ database: AppDataSource.options.database }, 'SQLite is ready');
}
