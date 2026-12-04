import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import http from 'node:http';
import { access, mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { brotliCompressSync, deflateSync, gzipSync, zstdCompressSync } from 'node:zlib';
import Database from 'better-sqlite3';

/** 通过真实端口验证管理鉴权与代理字节转发的边界。 */
async function main(): Promise<void> {
  const upstream = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on('data', chunk => chunks.push(chunk));
    req.on('end', () => {
      res.setHeader('content-type', 'application/octet-stream');
      res.end(req.url === '/cookies' ? Buffer.from(req.headers.cookie ?? '') : Buffer.concat(chunks).length ? Buffer.concat(chunks) : Buffer.from(`upstream:${req.url}`));
    });
  });
  await new Promise<void>(resolve => upstream.listen(0, '127.0.0.1', resolve));
  const upstreamPort = (upstream.address() as { port: number }).port;
  const reserve = async () => {
    const listener = http.createServer();
    await new Promise<void>(resolve => listener.listen(0, '127.0.0.1', resolve));
    const port = (listener.address() as { port: number }).port;
    await new Promise<void>(resolve => listener.close(() => resolve()));
    return port;
  };
  const proxyPort = await reserve();
  let webPort = await reserve();
  while (webPort === proxyPort) webPort = await reserve();
  const directory = await mkdtemp(path.join(os.tmpdir(), 'sse-inspector-web-'));
  const collisionPort = await reserve();
  const collision = spawnSync(process.execPath, [
    'bin/sse-inspector.js', '--dev', '--upstream', `http://127.0.0.1:${upstreamPort}`,
    '--db-path', path.join(directory, 'collision.db'), '--host', '127.0.0.1', '--port', String(collisionPort),
    '--web-host', '127.0.0.1', '--web-port', String(collisionPort),
  ], { cwd: process.cwd(), encoding: 'utf8', timeout: 15000, env: { ...process.env, LOG_FORMAT: 'json' } });
  assert.equal(collision.status, 1);
  assert.match(collision.stdout + collision.stderr, /proxy and management ports must be different/);
  const noPassword = process.argv.includes('--no-password');
  const args = ['bin/sse-inspector.js', '--upstream', `http://127.0.0.1:${upstreamPort}`, '--db-path', path.join(directory, 'data.db'), '--host', '127.0.0.1', '--port', String(proxyPort), '--web-host', '127.0.0.1', '--web-port', String(webPort)];
  if (!noPassword) args.push('--web-password', 'test-password');
  if (process.argv.includes('--dev')) args.push('--dev');
  let child = spawn(process.execPath, args, { cwd: process.cwd(), stdio: 'ignore' });
  const web = `http://127.0.0.1:${webPort}`;
  const proxy = `http://127.0.0.1:${proxyPort}`;
  const waitReady = async () => {
    for (let i = 0; i < 100; i++) {
      if (child.exitCode !== null) throw new Error(`服务提前退出: ${child.exitCode}`);
      try { if ((await fetch(`${web}/api/auth/status`)).ok) return; } catch (error) {
        if (i === 99) throw error;
      }
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    throw new Error('管理服务未就绪');
  };
  const restart = async (nextArgs = args) => {
    if (child.exitCode === null) {
      child.kill();
      await new Promise<void>(resolve => child.once('exit', () => resolve()));
    }
    child = spawn(process.execPath, nextArgs, { cwd: process.cwd(), stdio: 'ignore' });
    await waitReady();
  };
  try {
    await waitReady();
    assert.equal((await fetch(`${web}/`)).status, 200);
    assert.equal((await fetch(`${web}/v1/models`)).status, 404);
    assert.equal((await fetch(`${web}/api/requests`)).status, noPassword ? 200 : 401);
    const publicInfo = await fetch(`${web}/api/server-info`);
    assert.equal(publicInfo.status, noPassword ? 200 : 401);
    if (noPassword) assert.deepEqual(await publicInfo.json(), { proxyPort });
    assert.equal(await (await fetch(`${proxy}/api/requests`)).text(), 'upstream:/api/requests');
    assert.equal(await (await fetch(`${proxy}/`)).text(), 'upstream:/');
    const body = gzipSync(Buffer.from('{"model":"test"}'));
    const forwarded = await fetch(`${proxy}/api/v1/responses`, { method: 'POST', headers: { 'content-encoding': 'gzip', 'content-type': 'application/json' }, body });
    assert.deepEqual(Buffer.from(await forwarded.arrayBuffer()), body);
    if (noPassword) return;
    const loginHeaders = { Origin: web, 'content-type': 'application/json', 'X-Inspector-Request': '1' };
    assert.equal((await fetch(`${web}/api/auth/login`, { method: 'POST', headers: loginHeaders, body: JSON.stringify({ password: 'wrong' }) })).status, 401);
    const login = await fetch(`${web}/api/auth/login`, { method: 'POST', headers: loginHeaders, body: JSON.stringify({ password: 'test-password', remember: true }) });
    assert.equal(login.status, 200);
    const setCookie = login.headers.get('set-cookie') ?? '';
    assert.match(setCookie, /HttpOnly/i);
    assert.match(setCookie, /SameSite=Strict/i);
    assert.match(setCookie, /Expires=/i);
    assert.doesNotMatch(setCookie, /; Secure/i);
    const cookie = setCookie.split(';')[0];
    const { csrfToken } = await login.json() as { csrfToken: string };
    const db = new Database(path.join(directory, 'data.db'), { readonly: true });
    const stored = db.prepare('SELECT id_hash, data FROM web_auth_sessions').all() as Array<{ id_hash: string; data: string }>;
    db.close();
    assert.equal(stored.length, 1);
    assert.ok(!JSON.stringify(stored).includes(decodeURIComponent(cookie.split('=')[1])));
    assert.ok(!JSON.stringify(stored).includes('test-password'));
    const headers = { Cookie: cookie };
    const mutationHeaders = { ...headers, Origin: web, 'X-Inspector-CSRF': csrfToken };
    assert.deepEqual(await (await fetch(`${web}/api/server-info`, { headers })).json(), { proxyPort });
    assert.equal((await fetch(`${web}/api/requests`, { headers })).status, 200);
    assert.equal((await fetch(`${web}/api/credentials`)).status, 401);
    assert.equal((await fetch(`${web}/api/client-sync/clients`)).status, 401);
    assert.deepEqual(await (await fetch(`${web}/api/client-sync/clients`, { headers })).json(), []);
    assert.equal((await fetch(`${web}/api/client-sync/status`)).status, 401);
    assert.deepEqual(await (await fetch(`${web}/api/client-sync/status`, { headers })).json(), []);
    const syncCreate = { method: 'POST', body: JSON.stringify({ name: '测试客户端' }) };
    assert.equal((await fetch(`${web}/api/client-sync/clients`, {
      ...syncCreate, headers: { ...headers, Origin: web, 'content-type': 'application/json' },
    })).status, 403);
    const createdSync = await fetch(`${web}/api/client-sync/clients`, {
      ...syncCreate, headers: { ...mutationHeaders, 'content-type': 'application/json' },
    });
    assert.equal(createdSync.status, 201);
    assert.equal(createdSync.headers.get('cache-control'), 'no-store');
    const created = await createdSync.json() as { client: { id: string }; token: string };
    assert.ok(created.token);
    const clientRequestBody = Buffer.from('{"model":"client-transport"}');
    for (const [encoding, compress] of [
      ['gzip', gzipSync], ['deflate', deflateSync], ['br', brotliCompressSync], ['zstd', zstdCompressSync],
    ] as const) {
      const clientTransport = await fetch(`${proxy}/client-transport`, {
        method: 'POST',
        headers: {
          'content-type': 'application/json', 'content-encoding': encoding,
          'x-ssei-client-token': created.token, 'x-ssei-transport-encoding': encoding,
        },
        body: compress(clientRequestBody),
      });
      assert.equal(clientTransport.status, 200);
      assert.deepEqual(Buffer.from(await clientTransport.arrayBuffer()), clientRequestBody);
    }
    assert.equal((await fetch(`${proxy}/client-transport`, {
      method: 'POST', headers: { 'content-encoding': 'zstd', 'x-ssei-transport-encoding': 'zstd' },
      body: zstdCompressSync(clientRequestBody),
    })).status, 400);
    const correlationId = '1234567890abcdef1234567890abcdef';
    const correlated = await fetch(`${proxy}/client-transport`, {
      method: 'POST', headers: { 'x-ssei-client-token': created.token, 'x-ssei-client-request-id': correlationId }, body: clientRequestBody,
    });
    assert.equal(correlated.status, 200);
    await correlated.arrayBuffer();
    let correlatedRecord: unknown;
    for (let attempt = 0; attempt < 50 && !correlatedRecord; attempt++) {
      const database = new Database(path.join(directory, 'data.db'), { readonly: true });
      correlatedRecord = database.prepare('SELECT id FROM requests WHERE id = ?').get(`client:${created.client.id}:${correlationId}`);
      database.close();
      if (!correlatedRecord) await new Promise(resolve => setTimeout(resolve, 100));
    }
    assert.ok(correlatedRecord, '客户端请求标识应与服务端记录关联');
    assert.equal((await fetch(`${proxy}/client-transport`, {
      method: 'POST', headers: { 'x-ssei-client-request-id': correlationId }, body: clientRequestBody,
    })).status, 400, '未认证客户端不能指定关联标识');
    const upstreamClientBody = await (await fetch(`${proxy}/client-transport`, {
      method: 'POST',
      headers: { 'content-type': 'application/json', 'x-ssei-client-token': created.token },
      body: clientRequestBody,
    })).text();
    assert.equal(upstreamClientBody, clientRequestBody.toString());
    const syncList = await (await fetch(`${web}/api/client-sync/clients`, { headers })).text();
    assert.ok(!syncList.includes(created.token));
    const retryUrl = `${web}/api/client-sync/clients/${created.client.id}/retry`;
    assert.equal((await fetch(retryUrl, { method: 'POST', headers: { Origin: web } })).status, 401);
    assert.equal((await fetch(retryUrl, { method: 'POST', headers: { ...headers, Origin: web } })).status, 403);
    assert.deepEqual(await (await fetch(retryUrl, { method: 'POST', headers: mutationHeaders })).json(), { count: 0 });
    assert.equal((await fetch(`${web}/api/client-sync/clients/${created.client.id}`, {
      method: 'DELETE', headers: mutationHeaders,
    })).status, 204);
    await fetch(`${proxy}/credential-test`, { headers: { Authorization: 'Bearer dummy-credential-123456' } });
    let credential: { hash: string; hint: string; alias: string } | undefined;
    for (let i = 0; i < 50; i++) {
      const entries = await (await fetch(`${web}/api/credentials`, { headers })).json() as Array<{ hash: string; hint: string; alias: string }>;
      credential = entries.find(entry => entry.hint === 'dumm…3456');
      if (credential) break;
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    assert.ok(credential);
    assert.equal((await fetch(`${web}/api/credentials/${credential.hash}`, { method: 'PUT', headers: { ...headers, Origin: web, 'content-type': 'application/json' }, body: JSON.stringify({ alias: '示例' }) })).status, 403);
    assert.equal((await fetch(`${web}/api/credentials/${credential.hash}`, { method: 'PUT', headers: { ...mutationHeaders, 'content-type': 'application/json' }, body: JSON.stringify({ alias: '示例' }) })).status, 200);
    const filtered = await (await fetch(`${web}/api/requests?page=1&pageSize=50&credentialHash=${credential.hash}`, { headers })).json() as { total: number; items: Array<{ credentialHash: string }> };
    assert.equal(filtered.total, 1);
    assert.equal(filtered.items[0].credentialHash, credential.hash);
    const retentionHeaders = { ...mutationHeaders, 'content-type': 'application/json' };
    const retentionConfig = { enabled: true, triggerCount: 2, keepCount: 1 };
    assert.equal((await fetch(`${web}/api/retention`, { method: 'PUT', headers: retentionHeaders, body: JSON.stringify(retentionConfig) })).status, 200);
    const seed = new Database(path.join(directory, 'data.db'));
    const selected = seed.prepare('SELECT id FROM requests ORDER BY timestamp, id LIMIT 1').get() as { id: string };
    seed.prepare('INSERT INTO tool_calls (request_id, tool_call_id, tool_name, created_at) VALUES (?, ?, ?, ?)')
      .run(selected.id, 'archive-test-call', 'example', new Date().toISOString());
    seed.close();
    const waitForArchive = async () => {
      for (let i = 0; i < 100; i++) {
        const state = await (await fetch(`${web}/api/retention/status`, { headers })).json() as { state: string };
        if (state.state === 'running') return;
        await new Promise(resolve => setTimeout(resolve, 10));
      }
      throw new Error('后台归档未进入运行状态');
    };
    // 后台归档启动后，管理查询和新录制必须在归档结束前完成。
    const interruptedRotation = fetch(`${web}/api/retention/run`, { method: 'POST', headers: retentionHeaders });
    await waitForArchive();
    const startAgain = await (await fetch(`${web}/api/retention/start`, { method: 'POST', headers: retentionHeaders })).json() as { started: boolean };
    assert.equal(startAgain.started, true, '已有任务运行时应立即返回运行状态');
    const concurrent = await fetch(`${web}/api/requests?page=1&pageSize=10`, { headers });
    assert.equal(concurrent.status, 200, '后台归档期间应能查询记录');
    await fetch(`${proxy}/v1/chat/completions`, {
      method: 'POST', headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ messages: [{ role: 'tool', tool_call_id: 'archive-test-call', content: 'backfilled' }] }),
    });
    const interrupted = await interruptedRotation;
    assert.equal(interrupted.status, 500, '工具结果回填时必须拒绝删除');
    const afterBackfill = new Database(path.join(directory, 'data.db'), { readonly: true });
    const backfilled = afterBackfill.prepare('SELECT result FROM tool_calls WHERE tool_call_id = ?').get('archive-test-call') as { result: string };
    afterBackfill.close();
    assert.equal(backfilled.result, 'backfilled', '归档期间回填的工具结果必须保留');

    const changedRotation = fetch(`${web}/api/retention/run`, { method: 'POST', headers: retentionHeaders });
    await waitForArchive();
    // 模拟其他连接更改数据库，归档必须拒绝删除已变化的源数据。
    const writer = new Database(path.join(directory, 'data.db'));
    writer.prepare("UPDATE requests SET path = path || '-updated' WHERE id = ?").run(selected.id);
    writer.close();
    const changed = await changedRotation;
    assert.equal(changed.status, 500, '源数据库变化时必须拒绝删除');
    const check = new Database(path.join(directory, 'data.db'), { readonly: true });
    const preserved = check.prepare('SELECT path FROM requests WHERE id = ?').get(selected.id) as { path: string } | undefined;
    check.close();
    assert.ok(preserved?.path.endsWith('-updated'), '变化后的记录必须保留');
    const rotationResponse = await fetch(`${web}/api/retention/run`, { method: 'POST', headers: retentionHeaders });
    assert.equal(rotationResponse.status, 200);
    const rotation = await rotationResponse.json() as { rotated: boolean; deleted: number; archivedFile: string };
    assert.equal(rotation.rotated, true);
    assert.ok(rotation.deleted > 0);
    assert.match(rotation.archivedFile, /^archive-\d{8}-\d{6}-[a-f0-9]{32}\.parquet$/);
    const parquet = await fetch(`${web}/api/retention/archives/${rotation.archivedFile}`, { headers });
    assert.equal(parquet.status, 200);
    assert.equal(Buffer.from(await parquet.arrayBuffer()).subarray(0, 4).toString(), 'PAR1');
    assert.equal((await fetch(`${web}/api/retention`, { method: 'PUT', headers: retentionHeaders, body: JSON.stringify({ enabled: true, triggerCount: 100, keepCount: 1 }) })).status, 200);
    await fetch(`${proxy}/retention-progress-1`);
    await fetch(`${proxy}/retention-progress-2`);
    for (let i = 0; i < 50; i++) {
      const stats = await (await fetch(`${web}/api/stats`, { headers })).json() as { total: number };
      if (stats.total >= 3) break;
      await new Promise(resolve => setTimeout(resolve, 100));
    }
    const progressPath = path.join(directory, 'retention-progress.json');
    await writeFile(progressPath, '{"version":1}\n');
    await restart();
    const resumed = await (await fetch(`${web}/api/retention/run`, { method: 'POST', headers: retentionHeaders })).json() as { rotated: boolean; total: number };
    assert.equal(resumed.rotated, true, '重启后应继续此前未完成的轮转');
    assert.equal(resumed.total, 1);
    await assert.rejects(access(progressPath), '达到保留量后应清理轮转进度');
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...headers, Origin: web } })).status, 403);
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...mutationHeaders, Origin: proxy, 'Sec-Fetch-Site': 'same-site' } })).status, 403);
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...mutationHeaders, 'content-type': 'application/json' }, body: '{}' })).status, 400);
    assert.equal((await fetch(`${web}/api/requests`, { headers: { ...headers, Origin: proxy, 'Sec-Fetch-Site': 'same-site' } })).status, 403);
    const forwardedCookies = await fetch(`${proxy}/cookies`, { headers: { Cookie: `first=1; ${cookie}; second=2` } });
    assert.equal(await forwardedCookies.text(), 'first=1; second=2');
    const events = await fetch(`${web}/api/events`, { headers });
    assert.equal(events.status, 200);
    assert.equal((await fetch(`${web}/api/events`)).status, 401);
    await mkdir(path.join(directory, 'retention-archive'), { recursive: true });
    const archiveName = 'archive-20261122-000000.json.gz';
    await writeFile(path.join(directory, 'retention-archive', archiveName), body);
    const archivePath = `/retention/archives/${archiveName}`;
    const archive = await fetch(`${web}/api${archivePath}`, { headers });
    assert.equal(archive.status, 200);
    assert.deepEqual(Buffer.from(await archive.arrayBuffer()), body);
    assert.equal((await fetch(`${web}/api${archivePath}`)).status, 401);
    for (let i = 0; i < 25; i++) {
      await writeFile(path.join(directory, 'retention-archive', `archive-20261120-0000${String(i).padStart(2, '0')}.json.gz`), body);
    }
    const query = 'page=2&pageSize=10&search=archive-20261120';
    const archiveList = await (await fetch(`${web}/api/retention?${query}`, { headers })).json() as {
      archives: Array<{ name: string }>; archivesTotal: number; archivesPage: number;
    };
    assert.equal(archiveList.archivesTotal, 25);
    assert.equal(archiveList.archivesPage, 2);
    assert.equal(archiveList.archives.length, 10);
    assert.equal(archiveList.archives[0].name, 'archive-20261120-000014.json.gz');
    assert.equal((await fetch(`${web}/api/retention?page=0`, { headers })).status, 400);
    assert.equal((await fetch(`${web}/api/retention?pageSize=101`, { headers })).status, 400);
    const last = await (await fetch(`${web}/api/retention?page=3&pageSize=10&search=archive-20261120`, { headers })).json() as typeof archiveList;
    assert.equal(last.archives.length, 5);
    const deletePath = `${web}/api/retention/archives/${last.archives[0].name}`;
    assert.equal((await fetch(deletePath, { method: 'DELETE', headers: { Origin: web } })).status, 401);
    assert.equal((await fetch(deletePath, { method: 'DELETE', headers: { ...headers, Origin: web } })).status, 403);
    assert.equal((await fetch(`${web}/api/retention/archives/invalid.txt`, { method: 'DELETE', headers: mutationHeaders })).status, 400);
    assert.equal((await fetch(`${web}/api/retention/archives/${rotation.archivedFile}.pending`, { method: 'DELETE', headers: mutationHeaders })).status, 400);
    for (const entry of last.archives) {
      assert.equal((await fetch(`${web}/api/retention/archives/${entry.name}`, { method: 'DELETE', headers: mutationHeaders })).status, 204);
    }
    assert.equal((await fetch(deletePath, { method: 'DELETE', headers: mutationHeaders })).status, 404);
    const remaining = await (await fetch(`${web}/api/retention?page=3&pageSize=10&search=archive-20261120`, { headers })).json() as typeof archiveList;
    assert.equal(remaining.archivesTotal, 20);
    assert.equal(remaining.archivesPage, 2, '删除最后一页的全部文件后应返回上一页');
    assert.equal((await fetch(`${web}/api/retention/archives/${rotation.archivedFile}`, { method: 'DELETE', headers: mutationHeaders })).status, 204);
    assert.equal((await fetch(`${web}/api/retention/archives/${rotation.archivedFile}`, { headers })).status, 404);
    await events.body?.cancel();
    // 会话在服务重启后继续有效。
    await restart();
    const status = await (await fetch(`${web}/api/auth/status`, { headers })).json() as { authenticated: boolean; csrfToken: string };
    assert.equal(status.authenticated, true);
    assert.equal(status.csrfToken, csrfToken);
    // 修改密码及之后改回原密码时，旧会话均不能恢复。
    const newLogin = await fetch(`${web}/api/auth/login`, { method: 'POST', headers: loginHeaders, body: JSON.stringify({ password: 'test-password' }) });
    assert.equal(newLogin.status, 200);
    const sessionCookie = (newLogin.headers.get('set-cookie') ?? '').split(';')[0];
    assert.doesNotMatch(newLogin.headers.get('set-cookie') ?? '', /Expires=/i);
    const oldHeaders = { Cookie: sessionCookie };
    const passwordIndex = args.indexOf('--web-password') + 1;
    const changedArgs = [...args];
    changedArgs[passwordIndex] = 'different-password';
    await restart(changedArgs);
    assert.equal((await fetch(`${web}/api/requests`, { headers: oldHeaders })).status, 401);
    await restart();
    assert.equal((await fetch(`${web}/api/requests`, { headers: oldHeaders })).status, 401);

    // 明确配置可信代理后，HTTPS 请求获得 Secure Cookie；普通 HTTP 仍可使用。
    await restart([...args, '--web-trust-proxy', '127.0.0.1']);
    const secureLogin = await fetch(`${web}/api/auth/login`, {
      method: 'POST',
      headers: { ...loginHeaders, Origin: web.replace('http:', 'https:'), 'X-Forwarded-Proto': 'https' },
      body: JSON.stringify({ password: 'test-password', remember: true }),
    });
    assert.equal(secureLogin.status, 200);
    assert.match(secureLogin.headers.get('set-cookie') ?? '', /; Secure/i);
  } finally {
    if (child.exitCode === null) {
      child.kill();
      await new Promise<void>(resolve => child.once('exit', () => resolve()));
    }
    await new Promise<void>(resolve => upstream.close(() => resolve()));
    await rm(directory, { recursive: true, force: true });
  }
  console.log('web access tests passed');
}

main().catch(error => { console.error(error); process.exitCode = 1; });
