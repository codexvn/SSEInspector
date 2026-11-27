import { createHash } from 'node:crypto';

/** 对请求凭据计算稳定标识和用于显示的简写；Bearer 前缀不是密钥的一部分。 */
export function credentialIdentity(headers: Record<string, string>): { hash: string; hint: string } | undefined {
  const normalized = new Map(Object.entries(headers).map(([name, value]) => [name.toLowerCase(), value]));
  const authorization = normalized.get('authorization');
  const bearer = typeof authorization === 'string' ? /^\s*Bearer\s+(.+?)\s*$/i.exec(authorization)?.[1] : undefined;
  const googleKey = normalized.get('x-goog-api-key');
  const apiKey = normalized.get('x-api-key');
  const key = bearer || (typeof googleKey === 'string' ? googleKey.trim() : '')
    || (typeof apiKey === 'string' ? apiKey.trim() : '');
  if (!key) return undefined;
  const visible = key.length >= 12 ? 4 : 1;
  const hint = key.length > 2 ? `${key.slice(0, visible)}…${key.slice(-visible)}` : '…';
  return { hash: createHash('sha256').update(key, 'utf8').digest('hex'), hint };
}
