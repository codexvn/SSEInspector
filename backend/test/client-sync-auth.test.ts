import assert from 'node:assert/strict';
import fs from 'node:fs/promises';
import os from 'node:os';
import path from 'node:path';
import { ClientSyncRegistry } from '../src/client-sync-auth';

/** 验证令牌只展示一次、持久化后可认证且撤销立即生效。 */
async function run(): Promise<void> {
  const dir = await fs.mkdtemp(path.join(os.tmpdir(), 'ssei-auth-test-'));
  const file = path.join(dir, 'clients.json');
  try {
    const registry = new ClientSyncRegistry(file);
    const created = registry.create('测试客户端');
    assert.equal(registry.authenticate(`Bearer ${created.token}`), created.client.id);
    assert.equal(registry.authenticate(`bearer ${created.token}`), created.client.id);
    assert.equal(registry.authenticate('Bearer wrong'), null);
    assert.equal(registry.authenticate(undefined), null);
    const persisted = await fs.readFile(file, 'utf8');
    assert.ok(!persisted.includes(created.token), '配置文件不能保存明文令牌');
    assert.ok(!JSON.stringify(registry.list()).includes('tokenHash'));
    const reopened = new ClientSyncRegistry(file);
    assert.equal(reopened.authenticate(`Bearer ${created.token}`), created.client.id);
    assert.equal(reopened.revoke(created.client.id), true);
    assert.equal(reopened.revoke(created.client.id), false);
    assert.equal(reopened.authenticate(`Bearer ${created.token}`), null);
    assert.equal(new ClientSyncRegistry(file).authenticate(`Bearer ${created.token}`), null);
    await fs.writeFile(file, '{invalid');
    assert.throws(() => new ClientSyncRegistry(file), /格式无效/);
  } finally {
    await fs.rm(dir, { recursive: true, force: true });
  }
}

void run().catch(error => {
  process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`);
  process.exitCode = 1;
});
