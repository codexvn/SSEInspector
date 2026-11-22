import crypto from 'node:crypto';
import session from 'express-session';
import { recorderRpc } from './recorder/client';

declare module 'express-session' {
  interface SessionData {
    authenticated?: boolean;
    csrfToken?: string;
    authExpiresAt?: number;
  }
}

/** 会话数据通过 Recorder Worker 存储，数据库不保存浏览器持有的原始会话标识。 */
export class RecorderWebSessionStore extends session.Store {
  private readonly idleTimeoutMs = 7 * 24 * 60 * 60 * 1000;

  private key(sid: string): string {
    return crypto.createHash('sha256').update(sid).digest('hex');
  }

  get(sid: string, callback: (error: unknown, data?: session.SessionData | null) => void): void {
    void recorderRpc('web-auth.get', this.key(sid)).then(value => {
      if (value === null) { callback(null, null); return; }
      try {
        callback(null, JSON.parse(String(value)) as session.SessionData);
      } catch (error) {
        callback(error);
      }
    }, error => callback(error));
  }

  set(sid: string, data: session.SessionData, callback?: (error?: unknown) => void): void {
    const expires = Math.min(data.authExpiresAt ?? 0, Date.now() + this.idleTimeoutMs);
    if (!data.authenticated || !Number.isFinite(expires) || expires <= Date.now()) {
      callback?.(new Error('管理会话无效或已过期'));
      return;
    }
    void recorderRpc('web-auth.set', this.key(sid), JSON.stringify(data), expires)
      .then(() => callback?.(), error => callback?.(error));
  }

  touch(sid: string, data: session.SessionData, callback?: (error?: unknown) => void): void {
    const expires = Math.min(data.authExpiresAt ?? 0, Date.now() + this.idleTimeoutMs);
    if (!data.authenticated || !Number.isFinite(expires) || expires <= Date.now()) { callback?.(); return; }
    void recorderRpc('web-auth.touch', this.key(sid), expires)
      .then(() => callback?.(), error => callback?.(error));
  }

  destroy(sid: string, callback?: (error?: unknown) => void): void {
    void recorderRpc('web-auth.destroy', this.key(sid))
      .then(() => callback?.(), error => callback?.(error));
  }
}
