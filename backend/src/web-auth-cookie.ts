import type { IncomingMessage } from 'node:http';

export const WEB_SESSION_COOKIE_PREFIX = 'X-Inspector-Session-';

/** 浏览器不按端口隔离 Cookie，转发或录制之前移除管理会话凭证。 */
export function removeWebSessionCookie(req: IncomingMessage): void {
  const cookie = req.headers.cookie;
  if (!cookie) return;
  const parts = cookie.split(';');
  const kept = parts.filter(part => !part.trim().split('=', 1)[0].startsWith(WEB_SESSION_COOKIE_PREFIX));
  if (kept.length === parts.length) return;
  if (kept.length) req.headers.cookie = kept.join(';');
  else delete req.headers.cookie;
}
