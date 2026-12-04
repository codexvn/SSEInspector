import 'reflect-metadata';
import express from 'express';
import compression from 'compression';
import path from 'path';
import { createServer, type Server } from 'http';
import { handleProxy, handlePassthrough, initializeProxy } from './proxy';
import { createUpgradeHandler } from './ws-proxy';
import { config } from './config';
import {
  getRoutingState,
  initRouting,
  replaceRoutingConfig,
  routingFilePath,
  validateRoutingConfig,
} from './routing';
import {
  ARCHIVE_FILE_PATTERN,
  getRetentionConfig,
  replaceRetentionConfig,
  retentionArchiveDir,
  validateRetentionConfig,
} from './retention';
import { RequestListFilter } from './types';
import { ENDPOINT_DEFINITIONS } from './endpoints';
import {
  onRecorderUiEvent,
  recorderAvailable,
  recorderRpc,
  startRecorder,
  stopRecorder,
} from './recorder/client';
import { RecorderUiEventBuffer } from './recorder/ui-event-buffer';
import { RecorderUiEvent } from './recorder/protocol';
import { getLogger, serializeError } from './logger';
import { installWebAuth } from './web-auth';
import { ClientSyncRegistry } from './client-sync-auth';
import { installClientSyncRoutes } from './client-sync-routes';

const serverLogger = getLogger('server');
const apiLogger = getLogger('api');
const passthroughLogger = getLogger('passthrough');
/** 轮转探查定时器句柄：shutdown 时清理，避免关停窗口内的探查噪声日志 */
let retentionProbeTimer: NodeJS.Timeout | null = null;
const shutdownLogger = getLogger('shutdown');

/**
 * 运行模式判定。
 * - 生产模式（NODE_ENV=production，经 bin/sse-inspector.js 启动）：用原生 express.static 服务前端构建产物。
 * - 开发模式（tsx 直跑 index.ts）：用 vite-express 提供 HMR。
 */
const isDev = process.env.NODE_ENV !== 'production';

const SHUTDOWN_TIMEOUT_MS = 5000;
let server: Server | null = null;
let webServer: Server | null = null;
let shutdownStarted = false;

/** 包装 async handler：任意 reject 自动 → 500 + 打印日志 */
function route(fn: (req: express.Request, res: express.Response) => Promise<void>) {
  return (req: express.Request, res: express.Response) => {
    fn(req, res).catch((err) => {
      apiLogger.error({ method: req.method, path: req.path, err: serializeError(err) }, 'API request failed');
      if (!res.headersSent) {
        const unavailable = !recorderAvailable();
        res.status(unavailable ? 503 : 500).json({
          error: unavailable ? '检查器暂不可用' : '服务器内部错误',
        });
      }
    });
  };
}

function parseRequestListFilter(value: unknown): RequestListFilter {
  const allowedFilters = Object.values(RequestListFilter);
  return allowedFilters.includes(value as RequestListFilter) ? value as RequestListFilter : 'all';
}

async function start() {
  if (config.webPort === undefined) {
    throw new Error('必须通过 --web-port 指定管理端口');
  }
  if (config.port === config.webPort) {
    throw new Error('代理端口和管理端口不能相同');
  }
  if (!config.host?.trim() || !config.webHost?.trim()) {
    throw new Error('必须通过 --host 和 --web-host 指定监听地址');
  }
  const webPort = config.webPort;
  const host = config.host;
  const webHost = config.webHost;
  // 分流路由初始化：读取 routing.json 并固化 CLI 默认上游的覆盖关系。
  // 生效默认上游与启用中的规则同时为空视为配置错误（服务起来也无法代理
  // 任何请求）；CLI --upstream 非法时 initRouting 直接抛错，同样终止启动。
  initRouting({ cliUpstream: config.upstreamUrl || null, filePath: routingFilePath() });
  const routing = getRoutingState();
  if (!routing.effectiveDefault && routing.routes.every(route => !route.enabled)) {
    serverLogger.error(
      { argument: '--upstream' },
      'no default upstream and no enabled routing rules; pass --upstream or configure routing via the settings page',
    );
    process.exit(1);
  }
  serverLogger.info(
    { defaultUpstream: routing.effectiveDefault, routes: routing.routes.length },
    'routing initialized',
  );
  await initializeProxy();
  await startRecorder();
  // 数据轮转：固定间隔探查，超限时在 Worker 内分批归档+删除（配置见 retention.json，
  // 未启用时每次探查仅一次 count 查询）
  const RETENTION_PROBE_INTERVAL_MS = 60_000;
  let retentionProbeRunning = false;
  retentionProbeTimer = setInterval(() => {
    if (retentionProbeRunning) return;
    retentionProbeRunning = true;
    void recorderRpc('retention.run')
      .then(result => {
        if ((result as { rotated?: boolean }).rotated) {
          serverLogger.info(result, 'retention probe rotated records');
        }
      })
      .catch(error => {
        serverLogger.warn({ err: serializeError(error) }, 'retention probe failed');
      }).finally(() => { retentionProbeRunning = false; });
  }, RETENTION_PROBE_INTERVAL_MS);
  const app = express();
  const proxyApp = express();
  if (config.webTrustProxy) app.set('trust proxy', config.webTrustProxy);
  await installWebAuth(app, config.webPassword);

  app.use('/api', compression({
    // SSE 响应不压缩：压缩流会缓冲小块数据，导致 /api/events 推送不及时
    filter: (req, res) => {
      const type = res.getHeader('Content-Type');
      if (typeof type === 'string' && type.includes('text/event-stream')) return false;
      return compression.filter(req, res);
    },
  }));

  // JSON 解析只挂载在管理服务，代理服务保留原始请求字节。
  app.use('/api', express.json({ limit: '10mb' }));
  const clientSyncRegistry = new ClientSyncRegistry(path.join(path.dirname(config.dbPath), 'client-sync.json'));
  installClientSyncRoutes(app, proxyApp, clientSyncRegistry, recorderRpc);

  // ---- API 路由 ----

  // 返回实际配置的代理端口，供管理页面提示模型客户端接入。
  app.get('/api/server-info', (_req, res) => {
    res.json({ proxyPort: config.port });
  });

  app.get('/api/requests', route(async (req, res) => {
    const page = parseInt(req.query.page as string) || undefined;
    const pageSize = parseInt(req.query.pageSize as string) || undefined;
    const filter = parseRequestListFilter(req.query.filter);
    // 可选会话维度过滤，与类别 filter 正交组合
    const sessionIdRaw = typeof req.query.sessionId === 'string' ? req.query.sessionId.trim() : '';
    const sessionId = sessionIdRaw || undefined;
    const credentialHash = typeof req.query.credentialHash === 'string' ? req.query.credentialHash : undefined;
    if (credentialHash && !/^[a-f0-9]{64}$/.test(credentialHash)) {
      res.status(400).json({ error: '凭据哈希格式非法' });
      return;
    }
    res.json(await recorderRpc('requests.list', page, pageSize, filter, sessionId, credentialHash));
  }));

  // 别名只关联哈希，原始凭据不会通过此接口返回。
  app.get('/api/credentials', route(async (_req, res) => {
    res.json(await recorderRpc('credentials.list'));
  }));
  app.put('/api/credentials/:hash', route(async (req, res) => {
    const hash = req.params.hash;
    const alias = typeof req.body?.alias === 'string' ? req.body.alias.trim() : null;
    if (!/^[a-f0-9]{64}$/.test(hash) || alias === null || alias.length > 100) {
      res.status(400).json({ error: '凭据哈希或别名格式非法' });
      return;
    }
    await recorderRpc('credentials.setAlias', hash, alias);
    res.json({ hash, alias });
  }));

  app.get('/api/requests/:id', route(async (req, res) => {
    const record = await recorderRpc('requests.detail', req.params.id);
    if (!record) {
      apiLogger.warn({ requestId: req.params.id }, 'request record not found');
      res.status(404).json({ error: 'Request not found' });
      return;
    }
    res.json(record);
  }));

  // 同一会话中指定请求的上一条 / 下一条
  app.get('/api/requests/:id/prev', route(async (req, res) => {
    res.json(await recorderRpc('requests.prev', req.params.id));
  }));

  app.get('/api/requests/:id/next', route(async (req, res) => {
    res.json(await recorderRpc('requests.next', req.params.id));
  }));

  app.get('/api/stats', route(async (_req, res) => {
    res.json(await recorderRpc('requests.stats'));
  }));

  app.get('/api/requests/:id/neighbors', route(async (req, res) => {
    res.json(await recorderRpc('requests.neighbors', req.params.id));
  }));

  // SSE events stream
  app.get('/api/events', (req, res) => {
    res.writeHead(200, {
      'Content-Type': 'text/event-stream',
      'Cache-Control': 'no-cache',
      'Connection': 'keep-alive',
      'X-Accel-Buffering': 'no',
    });
    res.flushHeaders();

    let blocked = false;
    const pendingEvents = new RecorderUiEventBuffer();
    const writeEvent = (event: RecorderUiEvent) => {
      if (blocked) {
        pendingEvents.push(event);
        return;
      }
      blocked = !res.write(event.payload);
    };
    const onDrain = () => {
      blocked = false;
      let event = pendingEvents.shift();
      while (event && !blocked) {
        writeEvent(event);
        event = blocked ? undefined : pendingEvents.shift();
      }
    };
    res.on('drain', onDrain);

    const removeUpdate = onRecorderUiEvent(writeEvent);

    const heartbeat = setInterval(() => {
      if (!blocked && pendingEvents.empty) res.write(': heartbeat\n\n');
    }, 15000);

    req.on('close', () => {
      clearInterval(heartbeat);
      removeUpdate();
      res.off('drain', onDrain);
    });
  });

  app.get('/api/tool-calls', route(async (req, res) => {
    const requestId = req.query.requestId as string;
    const toolName = req.query.toolName as string;
    const toolCallId = req.query.toolCallId as string;
    if (toolName && toolCallId) {
      res.json(await recorderRpc('tools.pair', toolName, toolCallId));
    } else if (requestId) {
      res.json(await recorderRpc('tools.list', requestId));
    } else {
      res.status(400).json({ error: 'Need requestId or toolName+toolCallId' });
    }
  }));

  // ---- 设置：多上游分流路由（整文档替换，保存即时生效） ----

  app.get('/api/routing', route(async (_req, res) => {
    res.json(getRoutingState());
  }));

  app.put('/api/routing', route(async (req, res) => {
    const validated = validateRoutingConfig(req.body);
    if (!validated.ok) {
      res.status(400).json({ error: '路由配置校验失败', details: validated.errors });
      return;
    }
    replaceRoutingConfig(validated.config);
    res.json(getRoutingState());
  }));

  // ---- 数据轮转 ----

  app.get('/api/retention', route(async (req, res) => {
    const pageText = req.query.page === undefined ? '1' : req.query.page;
    const sizeText = req.query.pageSize === undefined ? '20' : req.query.pageSize;
    const search = req.query.search === undefined ? '' : req.query.search;
    if (typeof pageText !== 'string' || !/^[1-9]\d{0,8}$/.test(pageText)
      || typeof sizeText !== 'string' || !/^[1-9]\d{0,2}$/.test(sizeText)
      || Number(sizeText) > 100 || typeof search !== 'string' || search.length > 200) {
      res.status(400).json({ error: '归档分页或搜索参数非法' });
      return;
    }
    const [stats, archives] = await Promise.all([
      recorderRpc('requests.stats'),
      recorderRpc('retention.archives', Number(pageText), Number(sizeText), search.trim()),
    ]);
    const listing = archives as { archives: unknown[]; total: number; page: number };
    res.json({
      config: getRetentionConfig(),
      total: (stats as { total: number }).total,
      archives: listing.archives,
      archivesTotal: listing.total,
      archivesPage: listing.page,
    });
  }));

  // 保存只写主线程侧文件；Worker 每次执行前强制重读，两端不会脱节
  app.put('/api/retention', route(async (req, res) => {
    const validated = validateRetentionConfig(req.body);
    if (!validated.ok) {
      res.status(400).json({ error: '轮转配置校验失败', details: validated.errors });
      return;
    }
    replaceRetentionConfig(validated.config);
    res.json(getRetentionConfig());
  }));

  app.post('/api/retention/run', route(async (_req, res) => {
    res.json(await recorderRpc('retention.run'));
  }));

  app.post('/api/retention/start', route(async (_req, res) => {
    res.json(await recorderRpc('retention.start'));
  }));

  app.get('/api/retention/status', route(async (_req, res) => {
    res.json(await recorderRpc('retention.status'));
  }));

  // 归档下载：文件名白名单校验防路径穿越（模式与 Worker 归档侧共用同一来源）；文件 IO 不经 Worker（数据库红线只限数据访问）
  app.get('/api/retention/archives/:name', route(async (req, res) => {
    const name = req.params.name;
    if (!ARCHIVE_FILE_PATTERN.test(name)) {
      res.status(400).json({ error: '非法归档文件名' });
      return;
    }
    res.download(path.join(retentionArchiveDir(), name));
  }));

  // 删除仅接受已发布归档的文件名，不处理临时文件和目录。
  app.delete('/api/retention/archives/:name', route(async (req, res) => {
    const name = req.params.name;
    if (!ARCHIVE_FILE_PATTERN.test(name)) {
      res.status(400).json({ error: '非法归档文件名' });
      return;
    }
    if (!(await recorderRpc('retention.delete', name))) {
      res.status(404).json({ error: '归档文件不存在' });
      return;
    }
    res.status(204).end();
  }));

  // ---- Proxy 路由 ----

  for (const definition of ENDPOINT_DEFINITIONS) {
    proxyApp.post(definition.routePattern, route((req, res) => handleProxy(req, res, definition)));
  }

  // ---- 前端静态资源 ----

  if (isDev) {
    // 开发模式：vite-express 直接从 frontend/ 源码目录起 Vite dev server（HMR）
    // vite-express 是 CJS 包，直接导出 config/listen/static；
    // ESM 上下文（tsx 直跑 index.ts）下经 cjs 互操作会包成 .default，CJS 上下文（bin --dev 经 tsx/cjs/api）则无 .default，故兼容两者。
    const ve = require('vite-express');
    const ViteExpress = ve.default ?? ve;
    const frontRoot = path.resolve(__dirname, '..', '..', 'frontend');
    ViteExpress.config({
      inlineViteConfig: { root: frontRoot },
      ignorePaths: (pathname: string) => pathname !== '/' && pathname !== '/index.html',
    });
    app.use(ViteExpress.static());
  } else {
    // 生产模式：直接服务 frontend/dist 静态产物（前端用 hash 路由，无需 SPA fallback）
    // __dirname = <pkgroot>/dist，上一级到 pkgroot，再进 frontend/dist
    const frontendDist = path.resolve(__dirname, '..', 'frontend', 'dist');
    // index.html 引用带内容哈希的资源名：HTML 本体必须每次协商校验（no-cache），
    // 否则浏览器按启发式缓存旧 HTML、继续加载旧资源——部署后界面不更新的根因；
    // assets/ 下文件名带哈希可安全长缓存，其余（favicon 等）跟随协商缓存。
    app.use(express.static(frontendDist, {
      index: 'index.html',
      setHeaders: (res, filePath) => {
        const isHashedAsset = filePath.split(/[\\/]/).includes('assets');
        res.setHeader('Cache-Control', isHashedAsset ? 'public, max-age=31536000, immutable' : 'no-cache');
      },
    }));
  }

  // ---- Catch-all：透传未匹配请求到上游 ----
  // 管理服务与代理服务独立，因此所有未注册的代理路径均可透传。
  proxyApp.use((req, res, next) => {
    void handlePassthrough(req, res).catch(error => {
      passthroughLogger.error({
        method: req.method,
        path: req.path,
        err: serializeError(error),
      }, 'passthrough request failed');
      next(error);
    });
  });

  // ---- 启动 ----
  server = proxyApp.listen(config.port, host);
  // 同步批次和代理请求可能持续超过 Node 默认的完整请求接收时限；
  // 请求头仍由 headersTimeout 约束，避免慢速发送请求头长期占用连接。
  server.requestTimeout = 0;
  await new Promise<void>((resolve, reject) => {
    server!.once('listening', resolve);
    server!.once('error', reject);
  });
  if (isDev) {
    const ve = require('vite-express');
    const ViteExpress = ve.default ?? ve;
    // bind 为已创建的服务安装 Vite HMR，保留显式监听地址。
    webServer = createServer(app);
    await ViteExpress.bind(app, webServer);
    webServer.listen(webPort, webHost);
  } else {
    webServer = app.listen(webPort, webHost);
  }
  await new Promise<void>((resolve, reject) => {
    if (webServer!.listening) { resolve(); return; }
    webServer!.once('listening', resolve);
    webServer!.once('error', reject);
  });
  serverLogger.info({ host: config.host, port: config.port, webHost: config.webHost, webPort: config.webPort }, 'SSEInspector started');
  // WebSocket 升级接管：升级请求不经过 Express 中间件栈（Node 以 'upgrade' 事件分发）。
  // 开发模式的 Vite HMR 使用独立的管理服务。
  // 带 Connection: Upgrade 但非 WebSocket 的请求（如 JDK HttpClient 的 h2c 升级尝试）
  // 由处理器拒绝升级并桥接回普通请求管线，因此需要把 server 实例传入。
  // 模块级 let 的控制流空值收窄在此不延续，两种 listen 分支都已赋值后显式断言非空。
  const activeServer = server as Server;

  // 空闲 keep-alive 超时：Node 默认 5s，会在两次请求的间隙主动关闭空闲连接；
  // JDK HttpClient 等按「复用池内连接、不校验存活」工作的客户端，会把请求写进
  // 恰在此刻被服务端关闭的 socket——客户端表现为 Connection reset 且服务端无任何日志。
  // 调大到 120s 显著收窄该竞态窗口；headersTimeout 必须大于 keepAliveTimeout。
  activeServer.keepAliveTimeout = 120_000;
  activeServer.headersTimeout = 125_000;
  // 请求头解析失败等 socket 级错误默认被静默销毁，不留任何痕迹；挂日志并回 400 以便排查
  activeServer.on('clientError', (err, socket) => {
    serverLogger.warn({ err: serializeError(err) }, 'http client error');
    if (socket.writable) socket.end('HTTP/1.1 400 Bad Request\r\n\r\n');
  });

  activeServer.on('upgrade', createUpgradeHandler({ isDev: false, server: activeServer,
    authenticateClient: token => clientSyncRegistry.authenticateToken(token) }));
}

async function shutdown(signal: string): Promise<void> {
  if (shutdownStarted) return;
  shutdownStarted = true;
  shutdownLogger.info({ signal }, 'shutdown started');
  if (retentionProbeTimer) clearInterval(retentionProbeTimer);
  server?.close(error => {
    if (error) shutdownLogger.error({ err: serializeError(error) }, 'HTTP server shutdown failed');
  });
  server?.closeIdleConnections?.();
  webServer?.close(error => {
    if (error) shutdownLogger.error({ err: serializeError(error) }, 'HTTP web server shutdown failed');
  });
  webServer?.closeIdleConnections?.();

  const hardExit = setTimeout(() => {
    shutdownLogger.warn({ timeoutMs: SHUTDOWN_TIMEOUT_MS }, 'shutdown deadline reached');
    process.exit(0);
  }, SHUTDOWN_TIMEOUT_MS);
  try {
    await stopRecorder(SHUTDOWN_TIMEOUT_MS);
  } catch (error) {
    shutdownLogger.error({ err: serializeError(error) }, 'Recorder Worker shutdown failed');
  } finally {
    clearTimeout(hardExit);
    process.exit(0);
  }
}

process.once('SIGINT', () => { void shutdown('SIGINT'); });
process.once('SIGTERM', () => { void shutdown('SIGTERM'); });

start().catch((err) => {
  serverLogger.fatal({ err: serializeError(err) }, 'SSEInspector startup failed');
  process.exit(1);
});
