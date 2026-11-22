import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import http from 'node:http';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { gzipSync } from 'node:zlib';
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
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...headers, Origin: web } })).status, 403);
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...mutationHeaders, Origin: proxy, 'Sec-Fetch-Site': 'same-site' } })).status, 403);
    assert.equal((await fetch(`${web}/api/routing`, { method: 'PUT', headers: { ...mutationHeaders, 'content-type': 'application/json' }, body: '{}' })).status, 400);
    assert.equal((await fetch(`${web}/api/requests`, { headers: { ...headers, Origin: proxy, 'Sec-Fetch-Site': 'same-site' } })).status, 403);
    const forwardedCookies = await fetch(`${proxy}/cookies`, { headers: { Cookie: `first=1; ${cookie}; second=2` } });
    assert.equal(await forwardedCookies.text(), 'first=1; second=2');
    const events = await fetch(`${web}/api/events`, { headers });
    assert.equal(events.status, 200);
    assert.equal((await fetch(`${web}/api/events`)).status, 401);
    await mkdir(path.join(directory, 'retention-archive'));
    const archiveName = 'archive-20261122-000000.json.gz';
    await writeFile(path.join(directory, 'retention-archive', archiveName), body);
    const archivePath = `/retention/archives/${archiveName}`;
    const archive = await fetch(`${web}/api${archivePath}`, { headers });
    assert.equal(archive.status, 200);
    assert.deepEqual(Buffer.from(await archive.arrayBuffer()), body);
    assert.equal((await fetch(`${web}/api${archivePath}`)).status, 401);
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
