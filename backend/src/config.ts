/**
 * 中央运行时配置容器。
 *
 * 由 CLI 入口（bin/sse-inspector.js）在启动时通过 setConfig() 填充，
 * 主线程由 index.ts / proxy.ts 读取；Recorder Worker 收到同一配置后再加载 db/index.ts。
 *
 * 关键时序约束：主线程必须先配置再启动 index；Worker 必须先 setConfig，
 * 再通过同一 CJS 模块缓存延迟加载 db/index.ts。
 */

export interface SseInspectorConfig {
  /** 默认上游地址（无尾斜杠）；CLI --upstream 可选，缺省时由设置页持久化的默认上游兜底 */
  upstreamUrl: string;
  /** 监听端口，默认 3000 */
  port: number;
  /** 代理与管理服务分别监听的地址和端口 */
  host: string | undefined;
  webPort: number | undefined;
  webHost: string | undefined;
  /** 未设置时不启用管理页面登录 */
  webPassword?: string;
  webTrustProxy?: string;
  /** SQLite 数据库绝对路径，必填，已校验非空 */
  dbPath: string;
  /** 标记是否已完成配置，setConfig 后置为 true */
  configured: boolean;
}

const _config: SseInspectorConfig = {
  upstreamUrl: '',
  port: 3000,
  host: undefined,
  webPort: undefined,
  webHost: undefined,
  dbPath: '',
  configured: false,
};

/** 用部分字段覆盖现有配置，通常在进程启动早期调用一次 */
export function setConfig(patch: Partial<SseInspectorConfig>): void {
  Object.assign(_config, patch);
  _config.configured = true;
}

/**
 * 断言配置已就绪。db 模块顶层调用，确保 AppDataSource 求值时 dbPath 非空，
 * 避免落入 better-sqlite3 对空路径的晦涩报错。
 */
export function assertConfigured(): void {
  if (!_config.configured || !_config.dbPath) {
    throw new Error(
      '[config] 运行时配置未初始化：dbPath 为空。' +
      '请通过 CLI 入口 bin/sse-inspector.js 启动，或在 require dist/index.js 前 setConfig。',
    );
  }
}

export const config: SseInspectorConfig = _config;
