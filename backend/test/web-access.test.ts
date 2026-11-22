import assert from 'node:assert/strict';
import { spawn, spawnSync } from 'node:child_process';
import http from 'node:http';
import { mkdir, mkdtemp, rm, writeFile } from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { gzipSync } from 'node:zlib';

/** 通过真实端口验证管理鉴权与代理字节转发的边界。 */
async function main(): Promise<void> {
  const upstream = http.createServer((req, res) => {
    const chunks: Buffer[] = [];
    req.on('data', chunk => chunks.push(chunk));
    req.on('end', () => {
      res.setHeader('content-type', 'application/octet-stream');
      res.end(Buffer.concat(chunks).length ? Buffer.concat(chunks) : Buffer.from(`upstream:${req.url}`));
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
  assert.match(collision.stdout + collision.stderr, /EADDRINUSE/);
  const noPassword = process.argv.includes('--no-password');
  const args = ['bin/sse-inspector.js', '--upstream', `http://127.0.0.1:${upstreamPort}`, '--db-path', path.join(directory, 'data.db'), '--host', '127.0.0.1', '--port', String(proxyPort), '--web-host', '127.0.0.1', '--web-port', String(webPort)];
  if (!noPassword) args.push('--web-password', 'test-password');
  if (process.argv.includes('--dev')) args.push('--dev');
  const child = spawn(process.execPath, args, { cwd: process.cwd(), stdio: 'ignore' });
  const web = `http://127.0.0.1:${webPort}`;
  const proxy = `http://127.0.0.1:${proxyPort}`;
  try {
    let ready = false;
    for (let i = 0; i < 100 && !ready; i++) {
      if (child.exitCode !== null) throw new Error(`服务提前退出: ${child.exitCode}`);
      try { ready = (await fetch(`${web}/api/auth/status`)).ok; } catch (error) {
        if (i === 99) throw error;
        await new Promise(resolve => setTimeout(resolve, 100));
      }
    }
    assert.equal(ready, true);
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
    assert.equal((await fetch(`${web}/api/auth/login`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ password: 'wrong' }) })).status, 401);
    const login = await fetch(`${web}/api/auth/login`, { method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ password: 'test-password' }) });
    const { token } = await login.json() as { token: string };
    const headers = { 'X-Inspector-Session': token };
    assert.deepEqual(await (await fetch(`${web}/api/server-info`, { headers })).json(), { proxyPort });
    assert.equal((await fetch(`${web}/api/requests`, { headers })).status, 200);
    const ticketResponse = await fetch(`${web}/api/auth/ticket`, { method: 'POST', headers: { ...headers, 'content-type': 'application/json' }, body: JSON.stringify({ path: '/events' }) });
    const { ticket } = await ticketResponse.json() as { ticket: string };
    const events = await fetch(`${web}/api/events?ticket=${ticket}`);
    assert.equal(events.status, 200);
    assert.equal((await fetch(`${web}/api/events?ticket=${ticket}`)).status, 401);
    await mkdir(path.join(directory, 'retention-archive'));
    const archiveName = 'archive-20261122-000000.json.gz';
    await writeFile(path.join(directory, 'retention-archive', archiveName), body);
    const archivePath = `/retention/archives/${archiveName}`;
    const archiveTicketResponse = await fetch(`${web}/api/auth/ticket`, { method: 'POST', headers: { ...headers, 'content-type': 'application/json' }, body: JSON.stringify({ path: archivePath }) });
    const archiveTicket = (await archiveTicketResponse.json() as { ticket: string }).ticket;
    const archive = await fetch(`${web}/api${archivePath}?ticket=${archiveTicket}`);
    assert.equal(archive.status, 200);
    assert.deepEqual(Buffer.from(await archive.arrayBuffer()), body);
    assert.equal((await fetch(`${web}/api${archivePath}?ticket=${archiveTicket}`)).status, 401);
    assert.equal((await fetch(`${web}/api/auth/logout`, { method: 'POST', headers })).status, 204);
    assert.equal((await fetch(`${web}/api/requests`, { headers })).status, 401);
    await events.body?.cancel();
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
