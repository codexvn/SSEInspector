import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { zstdCompressSync } from 'node:zlib';
import express from 'express';
import 'reflect-metadata';
import { DataSource } from 'typeorm';
import { ClientSyncRegistry } from '../src/client-sync-auth';
import { installClientSyncRoutes } from '../src/client-sync-routes';
import { ClientSyncIngress } from '../src/recorder/client-sync-ingress';
import { clientSyncStatus, initializeClientSyncJournal, touchClientSyncPresence } from '../src/recorder/client-sync-journal';

/** 在临时服务和数据库上验证认证、接收及幂等确认。 */
async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-sync-http-'));
  const db = new DataSource({ type: 'better-sqlite3', database: path.join(dir, 'db.sqlite') });
  let server: ReturnType<ReturnType<typeof express>['listen']> | undefined;
  try {
    await db.initialize();
    await initializeClientSyncJournal(db);
    const ingress = new ClientSyncIngress(db);
    const registry = new ClientSyncRegistry(path.join(dir, 'clients.json'));
    const { token } = registry.create('test');
    const admin = express();
    const proxy = express();
    const rpc = (async (method: string, ...args: unknown[]) => {
      switch (method) {
        case 'client-sync.begin': return ingress.begin(args[0] as string, args[1] as string);
        case 'client-sync.append': return ingress.append(args[0] as string, args[1] as Uint8Array);
        case 'client-sync.finish': return ingress.finish(args[0] as string);
        case 'client-sync.abort': return ingress.abort(args[0] as string);
        case 'client-sync.heartbeat': return touchClientSyncPresence(db, args[0] as string, Date.now());
        default: throw new Error('测试 RPC 不支持');
      }
    }) as Parameters<typeof installClientSyncRoutes>[3];
    installClientSyncRoutes(admin, proxy, registry, rpc);
    server = proxy.listen(0, '127.0.0.1');
    await new Promise<void>(resolve => server!.once('listening', resolve));
    const address = server.address();
    if (!address || typeof address === 'string') throw new Error('测试服务器地址无效');
    const endpoint = `http://127.0.0.1:${address.port}/client-sync/v1/events:batch`;
    function body(value: string): Buffer {
      const payload = Buffer.from(value);
      const manifest = JSON.stringify({
        version: 1, epoch: 'epoch', request_id: 'request', sequence: 0, event_id: 'event',
        kind: 'request.body_chunk', metadata_json: '{}', payload_sha256: createHash('sha256').update(payload).digest('hex'),
        payload_part: 'payload',
      });
      return Buffer.concat([
        Buffer.from('--boundary\r\nContent-Id: manifest\r\nContent-Type: application/json\r\n\r\n'),
        Buffer.from(manifest),
        Buffer.from('\r\n--boundary\r\nContent-Id: payload\r\nContent-Type: application/octet-stream\r\n\r\n'),
        payload, Buffer.from('\r\n--boundary--\r\n'),
      ]);
    }
    async function post(value: string, authorization: string, compressed = false): Promise<Response> {
      const data = body(value);
      return fetch(endpoint, {
        method: 'POST', headers: {
          authorization, 'content-type': 'multipart/mixed; boundary=boundary',
          'content-encoding': compressed ? 'zstd' : 'identity',
        },
        body: new Uint8Array(compressed ? zstdCompressSync(data) : data),
      });
    }
    assert.equal((await post('content', 'Bearer invalid')).status, 401);
    const first = await post('content', `Bearer ${token}`);
    assert.equal(first.status, 200);
    assert.deepEqual(await first.json(), {
      receipts: [{ epoch: 'epoch', request_id: 'request', committed_through: 0, missing: [] }],
    });
    assert.equal((await post('content', `Bearer ${token}`, true)).status, 200);
    assert.equal((await post('different', `Bearer ${token}`)).status, 409);
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n, 0);
    const stored: Array<{ payload: Buffer }> = await db.query('SELECT payload FROM client_sync_event_payload_parts ORDER BY part');
    assert.equal(Buffer.concat(stored.map(row => row.payload)).toString(), 'content');
    const badEncoding = await fetch(endpoint, {
      method: 'POST', headers: { authorization: `Bearer ${token}`, 'content-type': 'multipart/mixed; boundary=boundary', 'content-encoding': 'zstd' },
      body: Buffer.from('invalid-zstd-frame'),
    });
    assert.equal(badEncoding.status, 400, '无效压缩数据不能被误判为可重试的服务故障');
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_stage.client_sync_upload_parts'))[0].n, 0);
    assert.equal((await fetch(endpoint)).status, 405);
    assert.equal((await fetch(endpoint.replace(':batch', 'something'))).status, 404);

    // 心跳接口：未认证返回 401，认证后写入最近联系时间且不进入事件日志。
    const heartbeatEndpoint = endpoint.replace('events:batch', 'heartbeat');
    const clientId = registry.list()[0].id;
    assert.equal((await fetch(heartbeatEndpoint, { method: 'POST' })).status, 401, '心跳必须使用客户端令牌');
    assert.equal((await fetch(heartbeatEndpoint, { method: 'GET', headers: { authorization: `Bearer ${token}` } })).status, 405);
    const beat = await fetch(heartbeatEndpoint, { method: 'POST', headers: { authorization: `Bearer ${token}` } });
    assert.equal(beat.status, 204);
    assert.equal(beat.headers.get('cache-control'), 'no-store');
    const presence = await clientSyncStatus(db);
    const seen = presence.find(item => item.clientId === clientId)?.lastSeenAt;
    assert.ok(Number.isSafeInteger(seen) && Math.abs(Date.now() - (seen as number)) < 5_000, '心跳应写入最近联系时间');
    assert.equal((await db.query('SELECT COUNT(*) AS n FROM client_sync_requests'))[0].n, 1, '心跳不得进入事件日志');
  } finally {
    if (server) await new Promise<void>((resolve, reject) => server!.close(error => error ? reject(error) : resolve()));
    if (db.isInitialized) await db.destroy();
    await fs.rm(dir, { recursive: true, force: true });
  }
}

void run().catch(error => {
  process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`);
  process.exitCode = 1;
});
