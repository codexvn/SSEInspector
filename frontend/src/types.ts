export const ApiType = {
  OpenAI: 'openai',
  Anthropic: 'anthropic',
  Passthrough: 'passthrough',
} as const
export type ApiType = (typeof ApiType)[keyof typeof ApiType]
/** 兼容旧名 */
export type ApiProvider = ApiType

export const ApiEndpoint = {
  OpenAIChat: 'openai-chat',
  OpenAIResponses: 'openai-responses',
  AnthropicMessages: 'anthropic-messages',
  Passthrough: 'passthrough',
} as const
export type ApiEndpoint = (typeof ApiEndpoint)[keyof typeof ApiEndpoint]

export const RequestListFilter = {
  All: 'all',
  OpenAI: 'openai',
  Anthropic: 'anthropic',
  Passthrough: 'passthrough',
  Streaming: 'streaming',
  Error: 'error',
} as const
export type RequestListFilter = (typeof RequestListFilter)[keyof typeof RequestListFilter]

/** 后端 RecordSummary 的前端映射 */
export interface RecordSummary {
  id: string
  credentialHash?: string
  timestamp: string
  method: string
  model: string
  status: number
  preview: string
  streaming: boolean
  durationMs: number
  /** pending = 请求已发出、上游尚未响应；streaming = 响应进行中 */
  state: 'pending' | 'streaming' | 'done' | 'error'
  apiType: ApiType
  apiEndpoint: ApiEndpoint
  /** 请求路径仅用于展示。 */
  path: string
  streamText?: string
  cacheRead?: number
  apiReportedInput?: number
  sessionId?: string
  sessionIdKey?: string
  /** API 报告输出 token 数（completion_tokens / output_tokens） */
  outputTokens?: number
  /** 响应文本字符数：usage 输出 token 缺失时的速度兜底指标 */
  responseChars?: number
  /** 分段耗时（ms）：请求体发送完成 / 首个响应 chunk 到达（TTFT 近似）/ 响应头到达 */
  requestSentMs?: number
  firstChunkMs?: number
  responseStartMs?: number
  dnsMs?: number
  connectMs?: number
  tlsMs?: number
  connectionReused?: boolean
  /** 网络层累计字节（线上原始字节，压缩体按实际传输计） */
  requestBytes?: number
  responseBytes?: number
  /** 流式统计：chunk 总数 */
  responseChunkCount?: number
  /** 压缩响应解压后字节数（压缩比 = responseDecodedBytes ÷ responseBytes） */
  responseDecodedBytes?: number
}

/** 凭据筛选项只包含截断后的密钥、完整哈希和用户设置的别名。 */
export interface CredentialOption {
  hash: string
  hint: string
  alias: string
}

/** 已授权上报的客户端，不包含认证令牌。 */
export interface ClientSyncIdentity {
  id: string
  name: string
  createdAt: string
}

/** 单条处理失败记录的原因；原因文本由服务端生成，不含正文或凭据。 */
export interface ClientSyncFailure {
  requestId: string
  error: string
  failedAt: number | null
}

/** 服务端已接收请求的处理数量与最近联系时间；不包含客户端本地待发送队列。 */
export interface ClientSyncStatus {
  clientId: string
  pending: number
  completed: number
  failed: number
  /** 服务端最近一次收到该客户端心跳或上报的毫秒时间戳；从未联系时为 null。 */
  lastSeenAt: number | null
}

export interface RecordedRequest {
  id: string
  timestamp: string
  method: string
  path: string
  upstreamUrl: string
  requestHeaders: Record<string, string>
  upstreamRequestEncoding?: string
  clientResponseEncoding?: string
  responseHeaders?: Record<string, string>
  requestBody: unknown
  responseStatus: number
  responseContent: unknown
  streaming: boolean
  durationMs: number
  apiType: ApiType
  apiEndpoint: ApiEndpoint
  error?: string
  state: 'pending' | 'streaming' | 'done' | 'error'
  finished?: string
  streamText?: string
  responseBody?: string
  /** API 报告输出 token 数（completion_tokens / output_tokens） */
  outputTokens?: number
  /** 响应文本字符数：usage 输出 token 缺失时的速度兜底指标 */
  responseChars?: number
  /** 分段耗时（ms）：请求体发送完成 / 首个响应 chunk 到达（TTFT 近似）/ 响应头到达 */
  requestSentMs?: number
  firstChunkMs?: number
  responseStartMs?: number
  dnsMs?: number
  connectMs?: number
  tlsMs?: number
  connectionReused?: boolean
  /** 客户端至 SSEInspector 这一段的单调时钟指标。 */
  clientTiming?: { totalMs: number; dnsMs?: number; connectMs?: number; tlsMs?: number; requestSentMs?: number; firstByteMs?: number; requestBytes?: number; responseBytes?: number; connectionReused?: boolean }
  clientTimings?: Array<{ clientId: string; hop: number; totalMs: number; dnsMs?: number; connectMs?: number; tlsMs?: number; requestSentMs?: number; firstByteMs?: number; requestBytes?: number; responseBytes?: number; connectionReused?: boolean }>
  /** 网络层累计字节（线上原始字节，压缩体按实际传输计） */
  requestBytes?: number
  responseBytes?: number
  /** 流式统计：chunk 总数 */
  responseChunkCount?: number
  /** chunk 时间线：[距首 chunk 偏移 ms, 原始字节, 解码后起始字符, 解码后结束字符] 四元组数组（仅详情接口返回） */
  responseChunkTimeline?: Array<[number, number, number, number]>
  /** 压缩响应解压后字节数（压缩比 = responseDecodedBytes ÷ responseBytes） */
  responseDecodedBytes?: number
  sessionId?: string
  sessionIdKey?: string
}

export interface ToolCallEntry {
  tool_call_id: string
  tool_name: string
  arguments?: string
  result?: string
}

export interface ListCounts {
  openai: number
  anthropic: number
  passthrough: number
  streaming: number
  error: number
}

export interface ListResult {
  items: RecordSummary[]
  total: number
  page: number
  pageSize: number
  counts?: ListCounts
}

export interface StatsResult {
  total: number
  openai: number
  anthropic: number
  passthrough: number
  streaming: number
  error: number
}

export interface GlobalNeighbors {
  prevId: string | null
  nextId: string | null
  index: number
  total: number
}

export interface SSEEvent {
  type: 'update'
  record?: RecordSummary
}

/** 分流规则：路径前缀 → 上游，数组顺序即优先级 */
export type CompressionAlgorithm = 'gzip' | 'deflate' | 'br' | 'zstd'
export interface CompressionOptions {
  request: CompressionAlgorithm | null
  response: CompressionAlgorithm[]
  returnCompressed: boolean
  websocket?: boolean
}

export interface UpstreamRoute {
  id: string
  name: string
  enabled: boolean
  prefix: string
  upstream: string
  upstreamCompression: boolean
  compression?: CompressionOptions
}

/** 设置页读回的路由状态：CLI 默认上游、界面持久值与生效值 */
export interface RoutingState {
  cliUpstream: string | null
  persistedDefault: string | null
  effectiveDefault: string | null
  defaultUpstreamCompression: boolean
  defaultCompression?: CompressionOptions
  routes: UpstreamRoute[]
}

/** 保存请求体：整文档替换 */
export interface RoutingSavePayload {
  defaultUpstream: string | null
  defaultUpstreamCompression: boolean
  defaultCompression?: CompressionOptions
  routes: UpstreamRoute[]
}

/** 数据轮转配置：启用后按数据量轮转（总数超过触发阈值时删最老至保留量） */
export interface RetentionConfig {
  enabled: boolean
  triggerCount: number
  keepCount: number
}

/** 轮转归档文件条目 */
export interface RetentionArchiveEntry {
  name: string
  size: number
  modifiedAt: string
}

/** GET /api/retention 响应：配置 + 当前总数 + 归档列表 */
export interface RetentionStatus {
  config: RetentionConfig
  total: number
  archives: RetentionArchiveEntry[]
  archivesTotal: number
  archivesPage: number
}

/** 手动或定时轮转的执行结果 */
export interface RetentionRunResult {
  rotated?: boolean
  started?: boolean
  enabled?: boolean
  deleted?: number
  archivedFile?: string
  total: number
}

/** 当前进程中最近一次后台归档的状态。 */
export interface RetentionTaskStatus {
  state: 'idle' | 'running' | 'completed' | 'failed'
  deleted?: number
  archivedFile?: string
  total?: number
  error?: string
}
