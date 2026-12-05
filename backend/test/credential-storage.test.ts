import assert from 'node:assert/strict';
import { mkdtempSync, rmSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';
import { redactCredentialHeaders } from '../src/credential-redact';
import { ApiEndpoint, ApiType, type RecordedRequest } from '../src/types';

/** 验证脱敏后凭据筛选、别名和列表仍可用，且旧记录的原始请求头不被改写。 */
async function run(): Promise<void> {
  const dir = mkdtempSync(join(tmpdir(), 'ssei-cred-store-'));
  process.env.SSEI_DB_PATH = join(dir, 'data.db');
  const { setConfig } = await import('../src/config');
  setConfig({ dbPath: join(dir, 'data.db') } as never);
  const [{ AppDataSource, initDb }, { getAll, getById, upsertRecord, listCredentials, setCredentialAlias }] = await Promise.all([
    import('../src/db'), import('../src/store'),
  ]);
  try {
    await initDb();
    const token = 'sk-live-0123456789-abcdefghijklmnop';
    const record = (id: string, requestHeaders: Record<string, string>, credentialHash?: string, credentialHint?: string): RecordedRequest => ({
      id, timestamp: new Date().toISOString(), method: 'POST', path: '/v1/chat/completions',
      upstreamUrl: 'http://upstream.test/v1/chat/completions', requestHeaders, credentialHash, credentialHint,
      requestBody: { model: 'm', messages: [] } as unknown as RecordedRequest['requestBody'], responseStatus: 200,
      responseContent: null, responseBody: '', streaming: false, durationMs: 5,
      apiType: ApiType.OpenAI, apiEndpoint: ApiEndpoint.OpenAIChat, state: 'done', finished: 'ok',
    });

    // 旧数据：请求头里是完整凭据，没有单独保存哈希和简写。
    await upsertRecord(record('legacy', { authorization: `Bearer ${token}`, accept: 'application/json' }));
    // 新数据：代理已脱敏，哈希和简写在脱敏前算好。
    const redacted = redactCredentialHeaders({ authorization: `Bearer ${token}`, accept: 'application/json' });
    await upsertRecord(record('fresh', redacted.headers, redacted.identity?.hash, redacted.identity?.hint));

    const legacy = await getById('legacy');
    assert.equal(legacy?.requestHeaders.authorization, `Bearer ${token}`, '历史记录的请求头保持原样');
    assert.ok(legacy?.credentialHash, '历史记录仍能算出哈希');
    const fresh = await getById('fresh');
    assert.equal(fresh?.requestHeaders.authorization, 'Bearer sk-l…mnop');
    assert.equal(fresh?.credentialHash, legacy?.credentialHash, '新旧记录必须归到同一个凭据');

    const credentials = await listCredentials();
    const entry = credentials.find(item => item.hash === legacy?.credentialHash);
    assert.equal(entry?.hint, 'sk-l…mnop', '筛选下拉框的简写必须保留');

    // 凭据筛选必须同时命中新旧两种记录。
    const filtered = await getAll(1, 10, 'all', undefined, legacy?.credentialHash) as { items: Array<{ id: string }> };
    assert.deepEqual(filtered.items.map(item => item.id).sort(), ['fresh', 'legacy']);

    // 别名功能不受脱敏影响。
    await setCredentialAlias(legacy!.credentialHash!, '工作密钥');
    assert.equal((await listCredentials()).find(item => item.hash === legacy?.credentialHash)?.alias, '工作密钥');
    assert.equal((await getById('fresh'))?.credentialHash, legacy?.credentialHash);
    process.stdout.write('credential storage passed\n');
  } finally {
    if (AppDataSource.isInitialized) await AppDataSource.destroy();
    rmSync(dir, { recursive: true, force: true });
    delete process.env.SSEI_DB_PATH;
  }
}

void run().catch(error => {
  process.stderr.write(`${error instanceof Error ? error.stack : String(error)}\n`);
  process.exitCode = 1;
});
