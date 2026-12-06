import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import 'reflect-metadata';
import { DataSource } from 'typeorm';
import { setConfig } from '../src/config';
import { RequestEntity } from '../src/entity/RequestEntity';
import { RawResponse } from '../src/entity/RawResponse';
import { ToolCall } from '../src/entity/ToolCall';
import {
  clientSyncFailures, clientSyncStatus, commitClientSyncEvents, initializeClientSyncJournal,
  retryClientSyncFailures, touchClientSyncPresence, type ClientSyncEvent,
} from '../src/recorder/client-sync-journal';
import { streamBuf } from '../src/store';

function events(requestId: string, request: unknown, response: Buffer): ClientSyncEvent[] {
  const parts: Array<[string, object, Buffer]> = [
    ['request.started', { mode: 'direct_report', method: 'POST', path: '/v1/messages', timestamp: '2026-01-01T00:00:00Z', upstream: 'http://localhost', headers: {} }, Buffer.alloc(0)],
    ['request.body_chunk', {}, Buffer.from(JSON.stringify(request))],
    ['request.body_completed', {}, Buffer.alloc(0)],
    ['response.started', { status: 200, headers: { 'content-type': 'application/json' } }, Buffer.alloc(0)],
    ['response.body_chunk', {}, response],
    ['response.completed', {}, Buffer.alloc(0)],
    ['metrics.completed', { total_ns: 2_000_000, dns_ns: 1_000_000, connect_ns: 2_000_000, tls_ns: 3_000_000, connection_reused: false }, Buffer.alloc(0)],
  ];
  return parts.map(([kind, metadata, payload], sequence) => ({
    epoch: 'epoch', requestId, sequence, eventId: `${requestId}-${sequence}`, kind,
    metadata: JSON.stringify(metadata), payload, payloadSha256: createHash('sha256').update(payload).digest('hex'),
  }));
}

/** 验证物化事务、原始字节保存、重传以及不同客户端之间的工具结果隔离。 */
async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-materialize-test-'));
  const database = path.join(dir, 'test.db');
  setConfig({ dbPath: database });
  const { applyNextClientSyncPartial, materializeNextClientSyncRequest } = await import('../src/recorder/client-sync-materializer');
  const db = new DataSource({ type: 'better-sqlite3', database, synchronize: true, entities: [RequestEntity, RawResponse, ToolCall] });
  try {
    await db.initialize();
    await db.query('PRAGMA foreign_keys = ON');
    await initializeClientSyncJournal(db);
    const call = Buffer.from(JSON.stringify({ content: [{ type: 'tool_use', id: 'shared', name: 'test', input: {} }] }));
    const first = events('first', { messages: [] }, call);
    await commitClientSyncEvents(db, 'client-a', first);
    await db.query("CREATE TRIGGER deny_test_insert BEFORE INSERT ON requests BEGIN SELECT RAISE(ABORT, 'test failure'); END");
    await assert.rejects(materializeNextClientSyncRequest(db));
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_materializations'))[0].n, 0);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM requests'))[0].n, 0);
    await db.query('DROP TRIGGER deny_test_insert');
    assert.equal(await materializeNextClientSyncRequest(db), true);
    assert.equal(await materializeNextClientSyncRequest(db), false);
    assert.deepEqual((await db.query('SELECT body FROM raw_responses'))[0].body, call);
    await commitClientSyncEvents(db, 'client-a', first);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM requests'))[0].n, 1);
    const output = { messages: [{ role: 'user', content: [{ type: 'tool_result', tool_use_id: 'shared', content: 'result-b' }] }] };
    await commitClientSyncEvents(db, 'client-b', events('second', output, Buffer.from('{}')));
    await materializeNextClientSyncRequest(db);
    assert.equal((await db.query('SELECT result FROM tool_calls'))[0].result, null, '其他客户端不得回填工具结果');
    await commitClientSyncEvents(db, 'client-a', events('third', output, Buffer.from('{}')));
    await materializeNextClientSyncRequest(db);
    assert.equal((await db.query('SELECT result FROM tool_calls'))[0].result, 'result-b');
    const timing = (await db.query('SELECT dns_ms, connect_ms, tls_ms, connection_reused FROM requests LIMIT 1'))[0];
    assert.deepEqual(timing, { dns_ms: 1, connect_ms: 2, tls_ms: 3, connection_reused: 0 }, '连接阶段指标应随记录持久化');
    const binary = Buffer.from([0xff, 0x00, 0x80]);
    await commitClientSyncEvents(db, 'client-a', events('binary', {}, binary));
    await materializeNextClientSyncRequest(db);
    const rows = await db.query(`SELECT r.body FROM raw_responses r JOIN client_sync_materializations m ON m.record_id = r.request_id WHERE m.request_id = 'binary'`);
    assert.deepEqual(rows[0].body, binary, '非 UTF-8 响应必须保留原始字节');
    const wsResponse = Buffer.from('{"type":"response.completed","response":{"id":"resp-ws","model":"actual","status":"completed","output":[]}}\n');
    const wsEvents = events('websocket', { type: 'response.create', model: 'alias' }, wsResponse);
    wsEvents[0].metadata = JSON.stringify({ mode: 'direct_report', protocol: 'websocket', method: 'WS', path: '/v1/responses', timestamp: '2026-01-01T00:00:00Z', upstream: 'http://localhost', headers: {} });
    wsEvents[3].metadata = JSON.stringify({ status: 101, headers: {} });
    await commitClientSyncEvents(db, 'client-a', wsEvents);
    await materializeNextClientSyncRequest(db);
    const wsRow = (await db.query(`SELECT r.method, r.response_body, r.response_content, raw.body FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id JOIN raw_responses raw ON raw.request_id = r.id
      WHERE m.request_id = 'websocket'`))[0];
    assert.equal(wsRow.method, 'WS');
    assert.equal(wsRow.response_body, wsResponse.toString());
    assert.deepEqual(wsRow.body, wsResponse);
    assert.ok(String(wsRow.response_content).includes('resp-ws'), 'WebSocket 原始消息应参与响应合并');
    const correlationId = '1234567890abcdef1234567890abcdef';
    const correlatedEvents = events(correlationId, {}, Buffer.alloc(0));
    correlatedEvents[0].metadata = JSON.stringify({ mode: 'through_sseinspector' });
    correlatedEvents[6].sequence = 1;
    await commitClientSyncEvents(db, 'client-a', [correlatedEvents[0], correlatedEvents[6]]);
    await materializeNextClientSyncRequest(db);
    const linked = (await db.query('SELECT metrics FROM client_sync_linked_metrics WHERE record_id = ?', [`client:client-a:${correlationId}`]))[0];
    assert.equal(JSON.parse(linked.metrics).total_ns, 2_000_000, '客户端指标应关联到服务端请求标识');
    assert.equal((await db.query("SELECT COUNT(*) AS n FROM requests r JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = ?", [correlationId]))[0].n, 0, '关联指标不能额外创建请求记录');
    const wsCorrelationId = `${correlationId}:1`;
    const wsMetrics = events(wsCorrelationId, {}, Buffer.alloc(0));
    wsMetrics[0].metadata = JSON.stringify({ mode: 'through_sseinspector', protocol: 'websocket' });
    wsMetrics[6].sequence = 1;
    await commitClientSyncEvents(db, 'client-a', [wsMetrics[0], wsMetrics[6]]);
    await materializeNextClientSyncRequest(db);
    const linkedWs = (await db.query('SELECT metrics FROM client_sync_linked_metrics WHERE record_id = ?', [`client:client-a:${wsCorrelationId}`]))[0];
    assert.equal(JSON.parse(linkedWs.metrics).total_ns, 2_000_000, 'WebSocket 每轮指标应关联服务端对应记录');
    // 后段先上报也不能覆盖首段；各段保留独立的认证身份和本机耗时。
    for (const [clientId, requestId, hop, total] of [
      ['client-b', 'hop-b', 1, 3_000_000], ['client-a', 'hop-a', 0, 7_000_000],
    ] as const) {
      const chain = events(requestId, {}, Buffer.alloc(0));
      chain[0].metadata = JSON.stringify({ mode: 'chain_metrics', trace_id: correlationId, hop });
      chain[6].sequence = 1;
      chain[6].metadata = JSON.stringify({ total_ns: total });
      await commitClientSyncEvents(db, clientId, [chain[0], chain[6]]);
      assert.equal(await materializeNextClientSyncRequest(db), true);
    }
    const chainRows = await db.query('SELECT client_id AS clientId, hop, metrics FROM client_sync_chain_metrics WHERE trace_id = ? ORDER BY hop', [correlationId]);
    assert.deepEqual(chainRows.map((row: { clientId: string; hop: number; metrics: string }) =>
      [row.clientId, row.hop, JSON.parse(row.metrics).total_ns]), [['client-a', 0, 7_000_000], ['client-b', 1, 3_000_000]]);
    assert.equal((await db.query("SELECT COUNT(*) AS n FROM requests r JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id IN ('hop-a', 'hop-b')"))[0].n, 0,
      '仅有指标的事件不能创建完整请求记录');
    const owner = events('chain-owner', { messages: [] }, Buffer.from('{}'));
    owner[0].metadata = JSON.stringify({ ...JSON.parse(owner[0].metadata), trace_id: correlationId });
    await commitClientSyncEvents(db, 'client-a', owner);
    await materializeNextClientSyncRequest(db);
    const joined = await db.query(`SELECT m.hop, m.client_id AS clientId FROM client_sync_chain_records c
      JOIN client_sync_chain_metrics m ON m.trace_id = c.trace_id
      JOIN requests r ON r.id = c.record_id WHERE c.trace_id = ? ORDER BY m.hop`, [correlationId]);
    assert.deepEqual(joined, [{ hop: 0, clientId: 'client-a' }, { hop: 1, clientId: 'client-b' }],
      '完整记录晚于指标到达时仍能关联各段');
    const invalid = events('invalid', {}, Buffer.from('{}'));
    invalid[2].kind = 'request.started';
    await commitClientSyncEvents(db, 'client-a', invalid);
    await materializeNextClientSyncRequest(db);
    assert.equal((await db.query("SELECT state FROM client_sync_materializations WHERE request_id = 'invalid'"))[0].state, 'failed');
    // 失败原因必须能区分“重试无用的数据问题”，不能只保留笼统文本。
    const invalidRow = (await db.query("SELECT error, failed_at AS failedAt FROM client_sync_materializations WHERE request_id = 'invalid'"))[0];
    assert.equal(invalidRow.error, '同步请求开始事件重复');
    assert.ok(Number.isSafeInteger(invalidRow.failedAt) && invalidRow.failedAt > 0, '失败记录必须带时间戳');
    const reported = await clientSyncFailures(db, 'client-a');
    assert.equal(reported.length, 1);
    assert.equal(reported[0].requestId, 'invalid');
    assert.equal(reported[0].error, '同步请求开始事件重复');
    assert.deepEqual(await clientSyncFailures(db, 'client-b'), [], '失败原因按客户端隔离');
    assert.equal((await db.query("SELECT COUNT(*) AS n FROM requests r JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'invalid'"))[0].n, 0);
    assert.equal(await retryClientSyncFailures(db, 'client-b'), 0, '只能重试指定客户端的请求');
    assert.equal(await retryClientSyncFailures(db, 'client-a'), 1);
    assert.equal((await db.query("SELECT failed_at AS failedAt FROM client_sync_materializations WHERE request_id = 'invalid'"))[0].failedAt, null, '重新处理后清除旧时间戳');
    assert.equal(await materializeNextClientSyncRequest(db), true);
    assert.equal((await db.query("SELECT state FROM client_sync_materializations WHERE request_id = 'invalid'"))[0].state, 'failed');
    // 心跳与上报都会刷新最近联系时间；从未联系的客户端返回 null。
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-a').lastSeenAt, null);
    await touchClientSyncPresence(db, 'client-a', 1_700_000_000_000);
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-a').lastSeenAt, 1_700_000_000_000);
    await touchClientSyncPresence(db, 'client-a', 1_700_000_001_000);
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-a').lastSeenAt, 1_700_000_001_000, '重复心跳覆盖旧时间');
    assert.equal((await clientSyncStatus(db)).find(item => item.clientId === 'client-b').lastSeenAt, null, '心跳不影响其他客户端');
    await commitClientSyncEvents(db, 'client-a', events('damaged', {}, Buffer.from('{}')));
    await db.query("UPDATE client_sync_events SET payload = ? WHERE client_id = ? AND request_id = 'damaged' AND kind = 'response.body_chunk'", [Buffer.from('damaged'), 'client-a']);
    await commitClientSyncEvents(db, 'client-b', events('after-damaged', {}, Buffer.from('{}')));
    assert.equal(await materializeNextClientSyncRequest(db), true);
    assert.equal((await db.query("SELECT state FROM client_sync_materializations WHERE request_id = 'damaged'"))[0].state, 'failed');
    assert.equal(await materializeNextClientSyncRequest(db), true, '损坏的请求不得阻塞其他客户端');
    assert.equal((await db.query("SELECT state FROM client_sync_materializations WHERE request_id = 'after-damaged'"))[0].state, 'completed');

    // 采集中断原因映射为可读文案：调用方提前断开不能与上游中断混为一谈。
    const closed = events('closed-early', { messages: [] }, Buffer.from('{}'));
    closed[5] = { ...closed[5], kind: 'capture.incomplete', metadata: JSON.stringify({ reason: 'client_closed' }) };
    await commitClientSyncEvents(db, 'client-a', closed);
    while (await materializeNextClientSyncRequest(db)) { /* 处理队列中剩余请求。 */ }
    const closedRow = (await db.query(`SELECT r.error AS error FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'closed-early'`))[0];
    assert.equal(closedRow.error, '调用方在响应完成前断开');

    // 在途请求：响应尚未结束时也应出现记录与逐步增长的正文，终态沿用同一记录 ID。
    const live = events('live', { messages: [] }, Buffer.from('{"ok":true}'));
    await commitClientSyncEvents(db, 'client-a', live.slice(0, 5));
    assert.equal(await applyNextClientSyncPartial(db), true);
    const partial = (await db.query(`SELECT r.id, r.finished, r.status FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'live'`))[0];
    assert.equal(partial.finished, 'pending', '在途记录不能提前标记完成');
    assert.equal(partial.status, 200, '响应头到达后应显示状态码');
    assert.equal(streamBuf.get(partial.id), '{"ok":true}', '在途正文应写入流式快照');
    assert.equal(await applyNextClientSyncPartial(db), false, '没有新事件时不应重复应用');
    await commitClientSyncEvents(db, 'client-a', live.slice(5));
    assert.equal(await materializeNextClientSyncRequest(db), true);
    assert.equal((await db.query("SELECT COUNT(*) AS n FROM requests WHERE id = ?", [partial.id]))[0].n, 1,
      '终态必须复用同一记录 ID，不能产生第二行');
    assert.equal(streamBuf.get(partial.id), undefined, '终态后释放流式快照');

    // 在途记录物化失败：保留同一记录行并置为失败态，重试不得产生重复记录。
    const broken = events('broken-live', {}, Buffer.from('{}'));
    broken[2] = { ...broken[2], kind: 'request.started', metadata: '{}' };
    await commitClientSyncEvents(db, 'client-a', broken.slice(0, 5));
    assert.equal(await applyNextClientSyncPartial(db), true);
    const pendingId = (await db.query(
      "SELECT record_id AS recordId FROM client_sync_materializations WHERE request_id = 'broken-live'",
    ))[0].recordId as string;
    assert.ok(pendingId, '在途阶段应分配记录 ID');
    await commitClientSyncEvents(db, 'client-a', broken.slice(5));
    assert.equal(await materializeNextClientSyncRequest(db), true);
    const failed = (await db.query('SELECT finished, error FROM requests WHERE id = ?', [pendingId]))[0];
    assert.equal(failed.finished, 'error', '失败的在途记录必须收敛为失败终态');
    assert.equal(streamBuf.get(pendingId), undefined, '失败后释放流式快照');
    assert.equal((await db.query(`SELECT COUNT(*) AS n FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'broken-live'`))[0].n, 1,
    '失败重试不得产生重复记录');
    await retryClientSyncFailures(db, 'client-a');
    while (await materializeNextClientSyncRequest(db)) { /* 重试后仍是同一行。 */ }
    assert.equal((await db.query("SELECT COUNT(*) AS n FROM requests WHERE id = ?", [pendingId]))[0].n, 1,
      '重试后仍复用原记录 ID');

    // 序号缺口只跳过该请求，不能阻塞其他请求的在途展示。
    const gap = events('gap', { messages: [] }, Buffer.from('{}'));
    await commitClientSyncEvents(db, 'client-a', [gap[0], gap[2]]);
    const healthy = events('healthy', { messages: [] }, Buffer.from('{"ok":1}'));
    await commitClientSyncEvents(db, 'client-a', healthy.slice(0, 5));
    await applyNextClientSyncPartial(db);
    assert.equal((await db.query(`SELECT COUNT(*) AS n FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'healthy'`))[0].n, 1,
    '有缺口请求存在时其他请求仍应增量物化');

    // 升级前的旧事件 received_at 为 0，不能算出天文数字的耗时。
    await commitClientSyncEvents(db, 'client-a', events('legacy-time', { messages: [] }, Buffer.from('{}')).slice(0, 5));
    await db.query("UPDATE client_sync_events SET received_at = 0 WHERE request_id = 'legacy-time'");
    await applyNextClientSyncPartial(db);
    const legacy = (await db.query(`SELECT r.duration_ms AS durationMs FROM requests r
      JOIN client_sync_materializations m ON m.record_id = r.id WHERE m.request_id = 'legacy-time'`))[0];
    assert.ok(legacy && Number(legacy.durationMs) < 60_000, '零值接收时间不能参与耗时计算');
  } finally {
    if (db.isInitialized) await db.destroy();
    await fs.rm(dir, { recursive: true, force: true });
  }
}

void run().catch(error => { process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`); process.exitCode = 1; });
