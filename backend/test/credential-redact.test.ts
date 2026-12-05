import assert from 'node:assert/strict';
import { createHash } from 'node:crypto';
import { credentialIdentity } from '../src/credential-hash';
import { redactCredentialHeaders } from '../src/credential-redact';

/** 脱敏后的值不得还原出完整凭据，但筛选用的哈希和简写必须与脱敏前一致。 */
function redactionKeepsIdentity(): void {
  const token = 'sk-Fxx1234567890abcdefABCDEF';
  const headers = {
    authorization: `Bearer ${token}`,
    'content-type': 'application/json',
    'x-request-id': 'req-1',
  };
  const before = credentialIdentity(headers);
  const redacted = redactCredentialHeaders(headers);

  assert.equal(redacted.identity?.hash, before?.hash, '哈希必须基于脱敏前的完整凭据');
  assert.equal(redacted.identity?.hint, before?.hint, '简写必须基于脱敏前的完整凭据');
  assert.equal(redacted.identity?.hash, createHash('sha256').update(token).digest('hex'));
  assert.equal(redacted.headers.authorization, 'Bearer sk-F…CDEF');
  assert.equal(redacted.headers['content-type'], 'application/json', '非凭据头保持原样');
  assert.equal(redacted.headers['x-request-id'], 'req-1');
  assert.equal(headers.authorization, `Bearer ${token}`, '原对象不得被修改');
  assert.ok(!redacted.headers.authorization.includes('1234567890abcdefABC'), '中间部分必须被删除');
  // 脱敏后的请求头不能再算出同一个哈希，否则说明原文仍可恢复。
  assert.notEqual(credentialIdentity(redacted.headers)?.hash, before?.hash);
}

/** 各类凭据头与边界长度：任何认证方案都遮盖，空值不构成凭据。 */
function redactionCoversCredentialHeaders(): void {
  const redacted = redactCredentialHeaders({
    authorization: 'Bearer short',
    'x-api-key': 'ak-live-0123456789-xyz',
    'x-goog-api-key': 'AIza-0123456789-xyz',
    'api-key': 'azure-0123456789-xyz',
    'proxy-authorization': 'Bearer keep-me-0123456789',
  });
  assert.equal(redacted.headers.authorization, 'Bearer …', '过短的凭据整体替换');
  assert.equal(redacted.headers['x-api-key'], 'ak-l…-xyz');
  assert.equal(redacted.headers['x-goog-api-key'], 'AIza…-xyz');
  assert.equal(redacted.headers['api-key'], 'azur…-xyz');
  assert.equal(redacted.headers['proxy-authorization'], 'Bearer keep…6789', '代理凭据同样需要脱敏');

  // 任何认证方案都要遮盖；Basic 的凭据部分同样不能落库。
  const basic = redactCredentialHeaders({ authorization: 'Basic dXNlcjpwYXNz' });
  assert.equal(basic.headers.authorization, 'Basic dXNl…YXNz', 'Basic 凭据必须被替换');
  assert.equal(basic.identity?.hint, 'dXNl…YXNz', 'Basic 凭据同样参与身份计算');

  const custom = redactCredentialHeaders({ authorization: 'Token abcdef' });
  assert.equal(custom.headers.authorization, 'Token …', '非 Bearer 方案保留方案名并遮盖凭据');

  const blank = redactCredentialHeaders({ 'x-api-key': '   ' });
  assert.equal(blank.headers['x-api-key'], '   ', '空白值不构成凭据，保持原样');
  assert.equal(blank.identity, undefined, '没有可用凭据时不产生身份');

  const trailing = redactCredentialHeaders({ authorization: 'Bearer   sk-0123456789-abcdef   ' });
  assert.equal(trailing.headers.authorization, 'Bearer sk-0…cdef', '前后空白不计入凭据');
  assert.equal(trailing.identity?.hint, credentialIdentity({ authorization: 'Bearer sk-0123456789-abcdef' })?.hint);

  const none = redactCredentialHeaders({ accept: '*/*' });
  assert.equal(none.identity, undefined);
  assert.deepEqual(none.headers, { accept: '*/*' });
}

redactionKeepsIdentity();
redactionCoversCredentialHeaders();
process.stdout.write('credential redaction passed\n');