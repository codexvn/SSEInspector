import crypto from 'crypto';
import express from 'express';

/** 管理会话仅驻留内存，重启后失效。 */
export function installWebAuth(app: express.Express, password: string | undefined): void {
  const sessions = new Map<string, number>();
  const tickets = new Map<string, { path: string; expires: number; session: string }>();
  const streams = new Map<string, Set<express.Response>>();
  const attempts = new Map<string, { count: number; expires: number }>();
  const sessionDuration = 12 * 60 * 60 * 1000;
  const passwordHash = password === undefined ? undefined : crypto.createHash('sha256').update(password).digest();

  app.get('/api/auth/status', (req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    const token = req.get('X-Inspector-Session') ?? '';
    res.json({ enabled: !!passwordHash, authenticated: !passwordHash || (sessions.get(token) ?? 0) > Date.now() });
  });
  app.post('/api/auth/login', express.json({ limit: '4kb' }), (req, res) => {
    res.setHeader('Cache-Control', 'no-store');
    if (!passwordHash) { res.status(404).end(); return; }
    const now = Date.now();
    const address = req.socket.remoteAddress ?? '';
    for (const [key, value] of attempts) if (value.expires <= now) attempts.delete(key);
    for (const [key, expires] of sessions) if (expires <= now) sessions.delete(key);
    const attempt = attempts.get(address);
    if (attempt && attempt.count >= 10) { res.status(429).json({ error: '尝试次数过多，请稍后重试' }); return; }
    if (!attempt && attempts.size >= 1000) { res.status(429).json({ error: '尝试次数过多，请稍后重试' }); return; }
    const supplied = typeof req.body?.password === 'string' ? req.body.password : '';
    const hash = crypto.createHash('sha256').update(supplied).digest();
    if (!crypto.timingSafeEqual(hash, passwordHash)) {
      if (attempts.size < 1000 || attempt) attempts.set(address, { count: (attempt?.count ?? 0) + 1, expires: attempt?.expires ?? now + 60_000 });
      res.status(401).json({ error: '密码错误' });
      return;
    }
    attempts.delete(address);
    if (sessions.size >= 1000) { res.status(503).json({ error: '登录会话已满' }); return; }
    const token = crypto.randomBytes(32).toString('base64url');
    sessions.set(token, now + sessionDuration);
    res.json({ token });
  });
  app.use('/api', (req, res, next) => {
    if (!passwordHash) { next(); return; }
    const now = Date.now();
    const token = req.get('X-Inspector-Session') ?? '';
    const ticket = typeof req.query.ticket === 'string' ? req.query.ticket : '';
    const grant = tickets.get(ticket);
    if (grant) tickets.delete(ticket);
    const session = (sessions.get(token) ?? 0) > now ? token
      : req.method === 'GET' && grant && grant.expires > now && grant.path === req.path && (sessions.get(grant.session) ?? 0) > now ? grant.session : '';
    if (session) {
      if (req.method === 'GET' && req.path === '/events') {
        const connections = streams.get(session) ?? new Set<express.Response>();
        connections.add(res);
        streams.set(session, connections);
        const timer = setTimeout(() => res.end(), Math.max(0, sessions.get(session)! - now));
        res.once('close', () => { clearTimeout(timer); connections.delete(res); if (!connections.size) streams.delete(session); });
      }
      next();
      return;
    }
    res.status(401).json({ error: '请先登录' });
  });
  app.post('/api/auth/logout', (req, res) => {
    const session = req.get('X-Inspector-Session') ?? '';
    sessions.delete(session);
    for (const stream of streams.get(session) ?? []) stream.end();
    res.status(204).end();
  });
  // EventSource 和浏览器下载无法设置请求头，签发仅能使用一次的短期凭证。
  app.post('/api/auth/ticket', express.json({ limit: '4kb' }), (req, res) => {
    const target = req.body?.path;
    if (typeof target !== 'string' || !(target === '/events' || /^\/retention\/archives\/archive-[^/]+\.json\.gz$/.test(target))) {
      res.status(400).json({ error: '非法请求路径' }); return;
    }
    const now = Date.now();
    for (const [key, value] of tickets) if (value.expires <= now) tickets.delete(key);
    if (tickets.size >= 1000) { res.status(503).end(); return; }
    const ticket = crypto.randomBytes(32).toString('base64url');
    tickets.set(ticket, { path: target, expires: now + 30_000, session: req.get('X-Inspector-Session') ?? '' });
    res.setHeader('Cache-Control', 'no-store');
    res.json({ ticket });
  });
}
