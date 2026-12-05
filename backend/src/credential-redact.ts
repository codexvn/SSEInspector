import { CREDENTIAL_HEADERS, SCHEME_CREDENTIAL_HEADERS, credentialIdentity } from './credential-hash';

/** 两侧各保留的字符数；短于此长度的凭据整体替换，避免保留过多原文。 */
const VISIBLE = 4;

export interface RedactedHeaders {
  /** 已脱敏的请求头副本；原对象不被修改。 */
  headers: Record<string, string>;
  /** 脱敏前的凭据身份；没有可识别凭据时为 undefined。 */
  identity: { hash: string; hint: string } | undefined;
}

/**
 * 把请求头中的凭据替换为“开头…结尾”形式，同时用脱敏前的值计算凭据身份。
 * 身份必须在替换前计算：替换后的值无法还原，不能再用于哈希。
 * 只处理已知的凭据请求头；请求正文和对话内容不属于脱敏范围。
 */
export function redactCredentialHeaders(headers: Record<string, string>): RedactedHeaders {
  const result: Record<string, string> = {};
  const identity = credentialIdentity(headers);
  for (const [name, value] of Object.entries(headers)) {
    const extract = CREDENTIAL_HEADERS[name.toLowerCase()];
    const secret = extract?.(value);
    if (secret === undefined) {
      result[name] = value;
      continue;
    }
    // 只保留认证方案的名称（如 Bearer），原始值里的多余空白不带入脱敏结果。
    const scheme = SCHEME_CREDENTIAL_HEADERS.has(name.toLowerCase()) ? /^\s*(\S+)(?=\s+\S)/.exec(value)?.[1] : '';
    result[name] = scheme ? `${scheme} ${mask(secret)}` : mask(secret);
  }
  return { headers: result, identity };
}

/** 保留开头和结尾各若干字符；过短的凭据不保留任何原文。 */
function mask(secret: string): string {
  if (secret.length < 12) return '…';
  return `${secret.slice(0, VISIBLE)}…${secret.slice(-VISIBLE)}`;
}
