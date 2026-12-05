import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import 'reflect-metadata';
import { DataSource } from 'typeorm';
import {
  commitClientSyncEvents,
  clientSyncStatus,
  initializeClientSyncJournal,
  readClientSyncPayload,
  touchClientSyncPresence,
  type ClientSyncEvent,
} from '../src/recorder/client-sync-journal';
import { ClientSyncStream } from '../src/recorder/client-sync-stream';
import { ClientSyncIngress } from '../src/recorder/client-sync-ingress';

function event(sequence: number, content: string): ClientSyncEvent {
  const payload = Buffer.from(content);
  return {
    epoch: 'epoch-a',
    requestId: 'request-a',
    sequence,
    eventId: `event-${sequence}`,
    kind: 'request.body_chunk',
    metadata: '{}',
    payload,
    payloadSha256: createHash('sha256').update(payload).digest('hex'),
  };
}

/** 以文件数据库验证缺口、重传、事务回滚及进程重启后的确认语义。 */
async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-sync-test-'));
  const database = path.join(dir, 'journal.db');
  let db = new DataSource({ type: 'better-sqlite3', database });
  try {
    await db.initialize();
    await db.query('PRAGMA journal_mode = WAL');
    await db.query('PRAGMA synchronous = FULL');
    await db.query('PRAGMA foreign_keys = ON');
    await db.query('CREATE TEMP TABLE preserved_temp (value TEXT)');
    await db.query("INSERT INTO preserved_temp VALUES ('preserved')");
    await initializeClientSyncJournal(db);
    assert.equal((await db.query('SELECT value FROM preserved_temp'))[0].value, 'preserved');
    assert.equal((await db.query('PRAGMA main.synchronous'))[0].synchronous, 2);
    assert.equal((await db.query('PRAGMA client_sync_stage.synchronous'))[0].synchronous, 0);
    const bytes = Buffer.from('binary\r\n--test-boundary-not-a-delimiter\x00content');
    const digest = createHash('sha256').update(bytes).digest('hex');
    const manifest = JSON.stringify({
      version: 1, epoch: 'multipart-epoch', request_id: 'multipart-request', sequence: 0,
      event_id: 'multipart-event', kind: 'request.body_chunk', metadata_json: '{"count":9007199254740993,"ratio":1.0}',
      payload_sha256: digest, payload_part: 'payload',
    });
    const multipart = Buffer.concat([
      Buffer.from('--test-boundary\r\nContent-Id: manifest\r\nContent-Type: application/json\r\n\r\n'),
      Buffer.from(manifest),
      Buffer.from('\r\n--test-boundary\r\nContent-Id: payload\r\nContent-Type: application/octet-stream\r\n\r\n'),
      bytes,
      Buffer.from('\r\n--test-boundary--\r\n'),
    ]);
    const chunks: Buffer[] = [];
    const parser = new ClientSyncStream('multipart/mixed; boundary=test-boundary', async chunk => { chunks.push(Buffer.from(chunk)); });
    for (const byte of multipart) await parser.append(Buffer.from([byte]));
    const parsed = parser.finish();
    assert.deepEqual(Buffer.concat(chunks), bytes, '分隔符跨块和前缀不能改变二进制正文');
    assert.equal(parsed.metadata, '{"count":9007199254740993,"ratio":1.0}', '元数据数值与格式必须原样保存');
    assert.equal((await commitClientSyncEvents(db, 'client-a', [{ ...parsed, payload: bytes }]))[0].committedThrough, 0);
    const incomplete = new ClientSyncStream('multipart/mixed; boundary=test-boundary', async () => {});
    await incomplete.append(multipart.subarray(0, -3));
    assert.throws(() => incomplete.finish(), /不完整|无效/);
    assert.throws(() => new ClientSyncStream('application/json', async () => {}), /边界无效/);
    await assert.rejects(parser.append(Buffer.from('extra')), /多余内容/);

    // 暂存的数据只有完整校验后才能进入持久化日志；中断时清理未提交分块。
    const ingress = new ClientSyncIngress(db);
    const aborted = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(aborted, multipart.subarray(0, -3));
    assert.ok((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n > 0);
    await ingress.abort(aborted);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n, 0);
    const upload = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    for (let i = 0; i < multipart.length; i += 7) await ingress.append(upload, multipart.subarray(i, i + 7));
    assert.equal((await ingress.finish(upload))[0].committedThrough, 0);
    const parts: Array<{ payload: Buffer }> = await db.query(
      'SELECT payload FROM client_sync_event_payload_parts WHERE client_id = ? ORDER BY part', ['stream-client'],
    );
    assert.deepEqual(Buffer.concat(parts.map(part => part.payload)), bytes);
    const recovered: Buffer[] = [];
    for await (const part of readClientSyncPayload(db.manager, 'stream-client', 'multipart-epoch', 'multipart-request', 0)) recovered.push(part);
    assert.deepEqual(Buffer.concat(recovered), bytes, '应能从持久化分块还原原始正文');
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n, 0);
    const retry = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(retry, multipart);
    await ingress.finish(retry);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_events WHERE client_id = ?', ['stream-client']))[0].n, 1);
    await db.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, state)
      VALUES (?, ?, ?, 'completed')`, ['stream-client', 'multipart-epoch', 'multipart-request']);
    const completedRetry = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(completedRetry, multipart);
    await ingress.finish(completedRetry);
    const late = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(late, Buffer.from(multipart.toString('latin1').replace('"sequence":0', '"sequence":1'), 'latin1'));
    await assert.rejects(ingress.finish(late), /序号冲突/);
    const corrupt = Buffer.from(multipart);
    corrupt[corrupt.indexOf(bytes)] ^= 1;
    const invalid = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(invalid, corrupt);
    await assert.rejects(ingress.finish(invalid), /摘要不匹配/);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n, 0);
    const largePayload = Buffer.alloc(4 * 1024 * 1024, 65);
    const largeManifest = JSON.stringify({
      version: 1, epoch: 'large-epoch', request_id: 'large-request', sequence: 0,
      event_id: 'large-event', kind: 'request.body_chunk', metadata_json: '{}',
      payload_sha256: createHash('sha256').update(largePayload).digest('hex'), payload_part: 'payload',
    });
    const largePrefix = Buffer.from(`--test-boundary\r\nContent-Id: manifest\r\nContent-Type: application/json\r\n\r\n${largeManifest}\r\n--test-boundary\r\nContent-Id: payload\r\nContent-Type: application/octet-stream\r\n\r\n`);
    const large = ingress.begin('stream-client', 'multipart/mixed; boundary=test-boundary');
    await ingress.append(large, largePrefix);
    for (let i = 0; i < largePayload.length; i += 64 * 1024) await ingress.append(large, largePayload.subarray(i, i + 64 * 1024));
    await ingress.append(large, Buffer.from('\r\n--test-boundary--\r\n'));
    await ingress.finish(large);
    const largeParts: Array<{ payload: Buffer }> = await db.query(
      'SELECT payload FROM client_sync_event_payload_parts WHERE client_id = ? AND request_id = ? ORDER BY part', ['stream-client', 'large-request'],
    );
    assert.ok(largeParts.length > 1);
    assert.deepEqual(Buffer.concat(largeParts.map(part => part.payload)), largePayload);
    const recoveredLarge = createHash('sha256');
    for await (const part of readClientSyncPayload(db.manager, 'stream-client', 'large-epoch', 'large-request', 0)) recoveredLarge.update(part);
    assert.equal(recoveredLarge.digest('hex'), createHash('sha256').update(largePayload).digest('hex'));
    await db.query('UPDATE client_sync_event_payload_parts SET payload = ? WHERE client_id = ? AND request_id = ? AND part = 0',
      [Buffer.from('damaged'), 'stream-client', 'large-request']);
    await assert.rejects(async () => {
      for await (const _ of readClientSyncPayload(db.manager, 'stream-client', 'large-epoch', 'large-request', 0)) { /* 读取至校验完成。 */ }
    }, /完整性校验失败/);
    await db.query('UPDATE client_sync_event_payload_parts SET payload = ? WHERE client_id = ? AND request_id = ? AND part = 0',
      [largeParts[0].payload, 'stream-client', 'large-request']);
    let result = await commitClientSyncEvents(db, 'client-a', [event(0, 'a'), event(2, 'c')]);
    assert.deepEqual(result, [{
      epoch: 'epoch-a', requestId: 'request-a', committedThrough: 0,
      missing: [{ from: 1, to: 1 }],
    }]);
    result = await commitClientSyncEvents(db, 'client-a', [event(0, 'a'), event(1, 'b')]);
    assert.equal(result[0].committedThrough, 2);
    assert.deepEqual(result[0].missing, []);

    await assert.rejects(
      commitClientSyncEvents(db, 'client-a', [event(3, 'd'), event(1, 'changed')]),
      /序号冲突/,
    );
    const count: Array<{ n: number }> = await db.query(
      'SELECT COUNT(*) AS n FROM client_sync_events WHERE client_id = ? AND sequence = ?',
      ['client-a', 3],
    );
    assert.equal(count[0].n, 0, '批次冲突时必须回滚整个事务');
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [{
      ...event(3, 'bad'), payloadSha256: '0'.repeat(64),
    }]), /摘要不匹配/);
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [{
      ...event(3, 'bad'), metadata: '[]',
    }]), /元数据格式无效/);
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [{
      ...event(3, 'bad'), kind: 'unsupported',
    }]), /事件格式无效/);
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [{
      ...event(1, 'b'), metadata: '{"different":true}',
    }]), /序号冲突/);
    await assert.rejects(commitClientSyncEvents(db, '', [event(3, 'd')]), /客户端身份/);

    const memoryOnly = new DataSource({ type: 'better-sqlite3', database: ':memory:' });
    await memoryOnly.initialize();
    try {
      await memoryOnly.query('PRAGMA temp_store = MEMORY');
      await assert.rejects(initializeClientSyncJournal(memoryOnly), /仅支持内存/);
    } finally { await memoryOnly.destroy(); }

    await db.destroy();
    db = new DataSource({ type: 'better-sqlite3', database });
    await db.initialize();
    await initializeClientSyncJournal(db);
    result = await commitClientSyncEvents(db, 'client-a', [event(2, 'c'), event(3, 'd')]);
    assert.equal(result[0].committedThrough, 3);
    result = await commitClientSyncEvents(db, 'client-b', [event(0, 'independent')]);
    assert.equal(result[0].committedThrough, 0, '不同客户端的相同请求标识必须隔离');
    await db.query(`INSERT INTO client_sync_materializations (client_id, epoch, request_id, state)
      VALUES (?, ?, ?, 'completed')`, ['client-a', 'epoch-a', 'request-a']);
    result = await commitClientSyncEvents(db, 'client-a', [event(3, 'd')]);
    assert.equal(result[0].committedThrough, 3, '完成后的相同事件应允许重传');
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [event(4, 'late')]), /序号冲突/);
    await assert.rejects(commitClientSyncEvents(db, 'client-a', [event(3, 'changed')]), /序号冲突/);
    const status = await clientSyncStatus(db);
    assert.deepEqual(status.find(item => item.clientId === 'client-a'), { clientId: 'client-a', pending: 1, completed: 1, failed: 0, lastSeenAt: null });
    assert.deepEqual(status.find(item => item.clientId === 'client-b'), { clientId: 'client-b', pending: 1, completed: 0, failed: 0, lastSeenAt: null });
    // 旧版本建立的库没有 failed_at 列和 presence 表；重新初始化必须就地补齐且保留已有数据。
    await db.query('ALTER TABLE client_sync_materializations DROP COLUMN failed_at');
    await db.query('DROP TABLE client_sync_presence');
    await initializeClientSyncJournal(db);
    const upgradedColumns = (await db.query('PRAGMA table_info(client_sync_materializations)')).map((column: { name: string }) => column.name);
    assert.ok(upgradedColumns.includes('failed_at'), '重新初始化应补齐 failed_at 列');
    await touchClientSyncPresence(db, 'client-a', 1_700_000_000_000);
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-a').lastSeenAt, 1_700_000_000_000);
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-a').completed, 1, '升级不得丢失已有处理状态');
    // 只有心跳、没有任何请求记录的客户端也必须出现在状态里，且计数为零。
    await touchClientSyncPresence(db, 'heartbeat-only', 1_700_000_002_000);
    const heartbeatOnly = (await clientSyncStatus(db)).find(item => item.clientId === 'heartbeat-only');
    assert.deepEqual(heartbeatOnly, { clientId: 'heartbeat-only', pending: 0, completed: 0, failed: 0, lastSeenAt: 1_700_000_002_000 });
  } finally {
    if (db.isInitialized) await db.destroy();
    await fs.rm(dir, { recursive: true, force: true });
  }
}

void run().catch(error => {
  process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`);
  process.exitCode = 1;
});
