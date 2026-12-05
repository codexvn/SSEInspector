import type { Express, Request, Response } from 'express';
import { createZstdDecompress } from 'node:zlib';
import type { RecorderRpcArgs, RecorderRpcMethod } from './recorder/protocol';
import type { ClientSyncReceipt } from './recorder/client-sync-journal';
import { ClientSyncRegistry } from './client-sync-auth';
import { getLogger, serializeError } from './logger';

type SyncRpc = <M extends RecorderRpcMethod>(method: M, ...args: RecorderRpcArgs[M]) => Promise<unknown>;
const logger = getLogger('client-sync');
const INVALID_ZSTD_CODES = new Set([
  'ZSTD_error_prefix_unknown', 'ZSTD_error_corruption_detected', 'ZSTD_error_checksum_wrong',
  'ZSTD_error_dictionary_corrupted', 'ZSTD_error_dictionary_wrong', 'ZSTD_error_srcSize_wrong',
]);

function headerCount(req: Request, name: string): number {
  let count = 0;
  for (let i = 0; i < req.rawHeaders.length; i += 2) {
    if (req.rawHeaders[i].toLowerCase() === name) count++;
  }
  return count;
}

function singleHeader(req: Request, name: string): string | undefined {
  return headerCount(req, name) === 1 ? req.headers[name] as string | undefined : undefined;
}

function authHeader(req: Request): string | undefined {
  return singleHeader(req, 'authorization');
}

/** 管理接口使用现有 Web 鉴权；接收接口仅接受独立的客户端令牌。 */
export function installClientSyncRoutes(
  app: Express, proxyApp: Express, registry: ClientSyncRegistry, rpc: SyncRpc,
): void {
  app.get('/api/client-sync/clients', (_req, res) => {
    res.json(registry.list());
  });
  app.get('/api/client-sync/status', (_req, res, next) => {
    void rpc('client-sync.status').then(status => res.json(status)).catch(next);
  });
  app.get('/api/client-sync/clients/:id/failures', (req, res, next) => {
    if (!registry.list().some(client => client.id === req.params.id)) {
      res.status(404).json({ error: '客户端不存在' });
      return;
    }
    void rpc('client-sync.failures', req.params.id).then(failures => res.json(failures)).catch(next);
  });
  app.post('/api/client-sync/clients/:id/retry', (req, res, next) => {
    if (!registry.list().some(client => client.id === req.params.id)) {
      res.status(404).json({ error: '客户端不存在' });
      return;
    }
    void rpc('client-sync.retry-failed', req.params.id).then(count => res.json({ count })).catch(next);
  });
  app.post('/api/client-sync/clients', (req, res, next) => {
    try {
      if (typeof req.body?.name !== 'string' || !req.body.name.trim()) {
        res.status(400).json({ error: '客户端名称不能为空' });
        return;
      }
      const created = registry.create(req.body.name);
      logger.info({ clientId: created.client.id }, 'client sync access created');
      res.setHeader('Cache-Control', 'no-store');
      res.status(201).json(created);
    } catch (error) {
      next(error);
    }
  });
  // 本机客户端访问业务代理时使用独立令牌；该头不会进入请求记录或上游。
  proxyApp.use((req, res, next) => {
    const tokenCount = headerCount(req, 'x-ssei-client-token');
    const transportCount = headerCount(req, 'x-ssei-transport-encoding');
    const requestIdCount = headerCount(req, 'x-ssei-client-request-id');
    if (tokenCount === 0 && transportCount === 0 && requestIdCount === 0) {
      next();
      return;
    }
    const token = tokenCount === 1 ? req.headers['x-ssei-client-token'] as string | undefined : undefined;
    const transport = transportCount === 1 ? req.headers['x-ssei-transport-encoding'] as string | undefined : undefined;
    const clientId = token ? registry.authenticateToken(token) : null;
    const requestId = requestIdCount === 1 ? req.headers['x-ssei-client-request-id'] as string | undefined : undefined;
    if (tokenCount !== 1 || !clientId || transportCount > 1 || requestIdCount > 1 ||
        (requestIdCount === 1 && !/^[a-f0-9]{32}$/.test(requestId ?? '')) ||
        (transportCount === 1 && !['gzip', 'deflate', 'br', 'zstd'].includes(transport ?? ''))) {
      res.status(400).json({ error: '客户端代理认证或编码无效' });
      return;
    }
    res.locals.sseiClientId = clientId;
    next();
  });

  app.delete('/api/client-sync/clients/:id', (req, res, next) => {
    try {
      if (!registry.revoke(req.params.id)) {
        res.status(404).json({ error: '客户端不存在' });
        return;
      }
      logger.info({ clientId: req.params.id }, 'client sync access revoked');
      res.status(204).end();
    } catch (error) {
      next(error);
    }
  });

  proxyApp.all(/^\/client-sync\/v1\/events:batch$/, (req, res) => {
    void receive(req, res, registry, rpc);
  });

  // 心跳只用于在线判定：不读取正文、不进入事件日志，响应体固定为空。
  proxyApp.all(/^\/client-sync\/v1\/heartbeat$/, (req, res, next) => {
    if (req.method !== 'POST') {
      res.setHeader('Allow', 'POST');
      res.status(405).end();
      return;
    }
    const clientId = registry.authenticate(authHeader(req));
    if (!clientId) {
      res.setHeader('WWW-Authenticate', 'Bearer');
      res.status(401).json({ error: '客户端认证失败' });
      return;
    }
    req.resume();
    void rpc('client-sync.heartbeat', clientId).then(() => {
      res.setHeader('Cache-Control', 'no-store');
      res.status(204).end();
    }).catch(next);
  });
}

async function receive(req: Request, res: Response, registry: ClientSyncRegistry, rpc: SyncRpc): Promise<void> {
  if (req.method !== 'POST') {
    res.setHeader('Allow', 'POST');
    res.status(405).end();
    return;
  }
  const clientId = registry.authenticate(authHeader(req));
  if (!clientId) {
    res.setHeader('WWW-Authenticate', 'Bearer');
    res.status(401).json({ error: '客户端认证失败' });
    return;
  }
  const contentType = req.headers['content-type'];
  const encoding = (req.headers['content-encoding'] || 'identity').trim().toLowerCase();
  if (!contentType || (encoding !== 'identity' && encoding !== 'zstd')) {
    res.status(415).json({ error: '同步消息编码不受支持' });
    return;
  }
  let sessionId: string | undefined;
  let finished = false;
  const decoder = encoding === 'zstd' ? createZstdDecompress() : null;
  const onInputError = (error: Error) => decoder?.destroy(error);
  if (decoder) req.once('error', onInputError);
  try {
    sessionId = await rpc('client-sync.begin', clientId, contentType) as string;
    // 按块等待 Worker 接收，避免代理线程累积完整正文。
    const source = decoder ? req.pipe(decoder) : req;
    for await (const chunk of source) {
      await rpc('client-sync.append', sessionId, chunk as Buffer);
    }
    const receipts = await rpc('client-sync.finish', sessionId) as ClientSyncReceipt[];
    finished = true;
    res.setHeader('Cache-Control', 'no-store');
    res.json({
      receipts: receipts.map(receipt => ({
        epoch: receipt.epoch, request_id: receipt.requestId,
        committed_through: receipt.committedThrough, missing: receipt.missing,
      })),
    });
  } catch (error) {
    const detail = error instanceof Error ? error.message : '';
    const code = (error as NodeJS.ErrnoException | undefined)?.code;
    const status = detail.includes('同步事件序号冲突') ? 409
      : /同步消息|同步事件|摘要不匹配/.test(detail) || (code && INVALID_ZSTD_CODES.has(code)) ? 400 : 503;
    logger.warn({ clientId, err: serializeError(error), status }, 'client sync request failed');
    if (!res.destroyed && !res.headersSent) {
      res.status(status).json({ error: status === 409 ? '同步事件冲突' : status === 400 ? '同步消息无效' : '同步服务暂不可用' });
    }
  } finally {
    if (decoder) {
      req.off('error', onInputError);
      req.unpipe(decoder);
      decoder.destroy();
    }
    if (sessionId && !finished) {
      try {
        await rpc('client-sync.abort', sessionId);
      } catch (error) {
        logger.error({ err: serializeError(error) }, 'client sync upload cleanup failed');
      }
    }
  }
}
