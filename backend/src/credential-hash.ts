import { createHash } from 'node:crypto';

/** 带认证方案的请求头：第一段是方案名，第二段是凭据；只有空白没有凭据时视为无法识别。 */
function schemeCredential(value: string): string | undefined {
  const match = /^\s*(\S+)\s+(.+?)\s*$/.exec(value);
  return match?.[2];
}

/** 裸凭据请求头：整个值就是凭据。 */
function bareCredential(value: string): string | undefined {
  return value.trim() || undefined;
}

/**
 * 携带客户端凭据的请求头；提取函数返回完整凭据，无法识别时返回 undefined。
 * 脱敏与身份计算共用这份清单，避免只遮盖一部分认证头。
 */
export const CREDENTIAL_HEADERS: Record<string, (value: string) => string | undefined> = {
  authorization: schemeCredential,
  'proxy-authorization': schemeCredential,
  'x-api-key': bareCredential,
  'x-goog-api-key': bareCredential,
  'api-key': bareCredential,
};

/** 值里带认证方案的头；脱敏时保留方案名，便于辨认认证类型。 */
export const SCHEME_CREDENTIAL_HEADERS = new Set(['authorization', 'proxy-authorization']);

/**
 * 计算凭据身份时的请求头优先级。代理凭据属于逐跳头，只参与脱敏，不代表上游身份。
 */
const IDENTITY_HEADERS = ['authorization', 'x-goog-api-key', 'x-api-key', 'api-key'];

/** 对请求凭据计算稳定标识和用于显示的简写；认证方案前缀不是密钥的一部分。 */
export function credentialIdentity(headers: Record<string, string>): { hash: string; hint: string } | undefined {
  const normalized = new Map(Object.entries(headers).map(([name, value]) => [name.toLowerCase(), value]));
  const key = extractCredential(normalized);
  if (!key) return undefined;
  const visible = key.length >= 12 ? 4 : 1;
  const hint = key.length > 2 ? `${key.slice(0, visible)}…${key.slice(-visible)}` : '…';
  return { hash: createHash('sha256').update(key, 'utf8').digest('hex'), hint };
}

/** 按固定优先级取出第一个可识别的凭据。 */
function extractCredential(normalized: Map<string, string>): string | undefined {
  for (const name of IDENTITY_HEADERS) {
    const value = normalized.get(name);
    if (value === undefined) continue;
    const key = CREDENTIAL_HEADERS[name]?.(value);
    if (key) return key;
  }
  return undefined;
}