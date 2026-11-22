import crypto from 'crypto';
import express from 'express';
import fs from 'node:fs';
import session from 'express-session';
import { config } from './config';
import { getLogger, serializeError } from './logger';
import { recorderRpc } from './recorder/client';
import { WEB_SESSION_COOKIE_PREFIX } from './web-auth-cookie';
import { RecorderWebSessionStore } from './web-session-store';

const logger = getLogger('web-auth');
const REMEMBER_MS = 30 * 24 * 60 * 60 * 1000;
const SESSION_MS = 12 * 60 * 60 * 1000;

/** 签名密钥独立于登录密码，缺失时创建，损坏时拒绝启动。 */
function loadSessionSecret(): string {
  const filename = `${config.dbPath}.web-session-secret`;
  try {
    const fd = fs.openSync(filename, 'wx', 0o600);
    try {
      fs.writeFileSync(fd, crypto.randomBytes(48).toString('hex'), 'utf8');
      fs.fsyncSync(fd);
    } finally {
      fs.closeSync(fd);
    }
  } catch (error) {
    if ((error as NodeJS.ErrnoException).code !== 'EEXIST') throw error;
  }
  const secret = fs.readFileSync(filename, 'utf8');
  if (!/^[0-9a-f]{96}$/.test(secret)) throw new Error('管理会话签名密钥格式非法');
  return secret;
}

function derivePassword(password: string, secret: string): Promise<Buffer> {
  const salt = crypto.createHmac('sha256', secret).update('web-auth-password-v1').digest();
  return new Promise((resolve, reject) => {
    crypto.scrypt(password, salt, 32, { N: 32768, r: 8, p: 1, maxmem: 64 * 1024 * 1024 }, (error, key) => {
      if (error) reject(error);
      else resolve(key);
    });
  });
}

/** Cookie 自动发送，因此管理请求同时校验来源和会话内的防跨站请求凭证。 */
export async function installWebAuth(app: express.Express, password: string | undefined): Promise<void> {
  if (!password) {
    await recorderRpc('web-auth.configure', null);
    app.get('/api/auth/status', (_req, res) => {
      res.setHeader('Cache-Control', 'no-store');
      res.json({ enabled: false, authenticated: true });
    });
    return;
  }

  const secret = loadSessionSecret();
  const passwordVerifier = await derivePassword(password, secret);
  await recorderRpc('web-auth.configure', passwordVerifier.toString('hex'));
  const cookieName = `${WEB_SESSION_COOKIE_PREFIX}${config.webPort}`;
  const attempts = new Map<string, { count: number; expires: number }>();
  let verifications = 0;

  app.use('/api', (req, res, next) => {
    res.setHeader('Cache-Control', 'no-store');
    const site = req.get('Sec-Fetch-Site');
    if (site && site !== 'same-origin' && site !== 'none') {
      res.status(403).json({ error: '请求来源不被允许' }); return;
    }
    const supplied = req.get('Origin') ?? req.get('Referer');
    const unsafe = !['GET', 'HEAD', 'OPTIONS'].includes(req.method);
    if (!supplied) {
      if (unsafe) { res.status(403).json({ error: '请求来源不被允许' }); return; }
      next(); return;
    }
    try {
      const origin = new URL(supplied);
      const expected = new URL(`${req.protocol}://${req.get('Host')}`).origin;
      if (origin.origin !== expected) { res.status(403).json({ error: '请求来源不被允许' }); return; }
    } catch (error) {
      logger.warn({ err: serializeError(error) }, 'invalid management request origin');
      res.status(403).json({ error: '请求来源不被允许' }); return;
    }
    next();
  });

  app.use('/api', session({
    name: cookieName,
    secret,
    store: new RecorderWebSessionStore(),
    resave: false,
    saveUninitialized: false,
    rolling: false,
    genid: () => crypto.randomBytes(32).toString('base64url'),
    cookie: { httpOnly: true, sameSite: 'strict', secure: 'auto', path: '/' },
  }));

  app.use('/api', (error: unknown, _req: express.Request, res: express.Response, _next: express.NextFunction) => {
    logger.error({ err: serializeError(error) }, 'management session store failed');
    res.status(503).json({ error: '管理会话暂不可用' });
  });

  function authenticated(req: express.Request): boolean {
    return req.session?.authenticated === true && typeof req.session.authExpiresAt === 'number'
      && req.session.authExpiresAt > Date.now() && typeof req.session.csrfToken === 'string';
  }

  app.get('/api/auth/status', (req, res) => {
    const valid = authenticated(req);
    res.json({ enabled: true, authenticated: valid, ...(valid ? { csrfToken: req.session.csrfToken } : {}) });
  });

  app.post('/api/auth/login', express.json({ limit: '4kb' }), (req, res) => {
    if (req.get('X-Inspector-Request') !== '1') { res.status(403).json({ error: '请求不被允许' }); return; }
    const now = Date.now();
    const address = req.ip ?? req.socket.remoteAddress ?? '';
    for (const [key, value] of attempts) if (value.expires <= now) attempts.delete(key);
    const attempt = attempts.get(address);
    if ((attempt?.count ?? 0) >= 10 || (!attempt && attempts.size >= 1000)) {
      res.status(429).json({ error: '尝试次数过多，请稍后重试' }); return;
    }
    if (verifications >= 2) { res.status(503).json({ error: '登录繁忙，请稍后重试' }); return; }
    attempts.set(address, { count: (attempt?.count ?? 0) + 1, expires: attempt?.expires ?? now + 60_000 });
    const supplied = typeof req.body?.password === 'string' ? req.body.password : '';
    if (Buffer.byteLength(supplied, 'utf8') > 1024) { res.status(401).json({ error: '密码错误' }); return; }
    verifications++;
    void derivePassword(supplied, secret).then(candidate => {
      if (!crypto.timingSafeEqual(candidate, passwordVerifier)) { res.status(401).json({ error: '密码错误' }); return; }
      attempts.delete(address);
      req.session.regenerate(error => {
        if (error) { logger.error({ err: serializeError(error) }, 'management session regeneration failed'); res.status(503).json({ error: '无法保存登录状态' }); return; }
        const remember = req.body?.remember === true;
        req.session.authenticated = true;
        req.session.csrfToken = crypto.randomBytes(32).toString('base64url');
        req.session.authExpiresAt = Date.now() + (remember ? REMEMBER_MS : SESSION_MS);
        if (remember) req.session.cookie.maxAge = REMEMBER_MS;
        req.session.save(saveError => {
          if (saveError) { logger.error({ err: serializeError(saveError) }, 'management session save failed'); res.status(503).json({ error: '无法保存登录状态' }); return; }
          res.json({ csrfToken: req.session.csrfToken });
        });
      });
    }).catch(error => {
      logger.error({ err: serializeError(error) }, 'management password verification failed');
      res.status(503).json({ error: '登录暂不可用' });
    }).finally(() => { verifications--; });
  });

  app.use('/api', (req, res, next) => {
    if (!authenticated(req)) { res.status(401).json({ error: '请先登录' }); return; }
    if (!['GET', 'HEAD', 'OPTIONS'].includes(req.method)) {
      const given = Buffer.from(req.get('X-Inspector-CSRF') ?? '');
      const expected = Buffer.from(req.session.csrfToken!);
      if (given.length !== expected.length || !crypto.timingSafeEqual(given, expected)) {
        res.status(403).json({ error: '请求校验失败' }); return;
      }
    }
    if (req.method === 'GET' && req.path === '/events') {
      // 定期重连以重新校验会话的空闲过期时间。
      const timer = setTimeout(() => res.end(), Math.min(5 * 60_000, req.session.authExpiresAt! - Date.now()));
      res.once('close', () => clearTimeout(timer));
    }
    next();
  });
}
