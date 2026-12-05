// ---- OpenAI types ----

export interface MergedToolCall {
  index: number;
  id?: string;
  type?: string;
  function: {
    name?: string;
    arguments: string;
  };
}

interface MergedMessage {
  role: string;
  content: string;
  refusal?: string;
  reasoning_content?: string;
  function_call?: { name?: string; arguments: string };
  tool_calls?: MergedToolCall[];
  logprobs?: unknown;
  filter_results?: unknown;
  [key: string]: unknown;
}

interface MergedChoice {
  index: number;
  message: MergedMessage;
  finish_reason: string | null;
  logprobs?: unknown;
  content_filter_results?: unknown;
  [key: string]: unknown;
}

/**
 * /chat/completions 响应中的 usage 字段（OpenAI 标准格式）。
 * 字段均为可选：非标供应商（如 DeepSeek）使用不同字段名（input_tokens 等），
 * 运行时通过模型名检测分支处理，此处不混入非标字段。
 */
interface MergedUsage {
  prompt_tokens?: number;
  completion_tokens?: number;
  total_tokens?: number;
  prompt_tokens_details?: {
    cached_tokens?: number;
    cache_miss_tokens?: number;
  };
  [key: string]: unknown;
}

export interface MergedResponse {
  id: string;
  object: string;
  created: number;
  model: string;
  choices: MergedChoice[];
  usage?: MergedUsage;
  [key: string]: unknown;
}

export interface OpenAIResponsesMergedResponse {
  id: string;
  object: string;
  created?: number;
  created_at?: number;
  model: string;
  status?: string;
  output_text?: string;
  reasoning_text?: string;
  output?: unknown[];
  tool_calls?: MergedToolCall[];
  usage?: OpenAIResponsesUsage;
  error?: Record<string, unknown> | null;
  incomplete_details?: Record<string, unknown> | null;
  [key: string]: unknown;
}

// ---- Anthropic types ----

export interface AnthropicContentBlock {
  type: 'text' | 'tool_use' | 'thinking' | 'redacted_thinking' | string;
  index: number;
  text?: string;
  thinking?: string;
  citations?: unknown[];
  signature?: string;
  id?: string;
  name?: string;
  input?: unknown;
  data?: unknown;
  [key: string]: unknown;
}

export interface AnthropicUsage {
  input_tokens?: number;
  output_tokens?: number;
  cache_creation_input_tokens?: number;
  cache_read_input_tokens?: number;
  service_tier?: string;
  [key: string]: unknown;
}

export interface AnthropicMergedResponse {
  id: string;
  model: string;
  role: string;
  content: AnthropicContentBlock[];
  stop_reason: string | null;
  stop_sequence: string | null;
  usage?: AnthropicUsage;
}

export interface OpenAIResponsesUsage {
  input_tokens?: number;
  cache_creation_input_tokens?: number;
  cache_read_input_tokens?: number;
  output_tokens?: number;
  total_tokens?: number;
  input_tokens_details?: {
    cached_tokens?: number;
  };
  output_tokens_details?: {
    reasoning_tokens?: number;
  };
  service_tier?: string;
  [key: string]: unknown;
}

// ---- Shared ----

export const ApiType = {
  OpenAI: 'openai',
  Anthropic: 'anthropic',
  Passthrough: 'passthrough',
} as const;
export type ApiType = (typeof ApiType)[keyof typeof ApiType];

export const ApiEndpoint = {
  OpenAIChat: 'openai-chat',
  OpenAIResponses: 'openai-responses',
  AnthropicMessages: 'anthropic-messages',
  Passthrough: 'passthrough',
} as const;
export type ApiEndpoint = (typeof ApiEndpoint)[keyof typeof ApiEndpoint];

export type MergedContent = MergedResponse | OpenAIResponsesMergedResponse | AnthropicMergedResponse;
/** pending = 请求已发出、上游尚未响应（status=0）；streaming = 响应已开始 */
export type RecordState = 'pending' | 'streaming' | 'done' | 'error';

export const RequestListFilter = {
  All: 'all',
  OpenAI: 'openai',
  Anthropic: 'anthropic',
  Passthrough: 'passthrough',
  Streaming: 'streaming',
  Error: 'error',
} as const;
export type RequestListFilter = (typeof RequestListFilter)[keyof typeof RequestListFilter];

export interface SSEChunk {
  event?: string;
  data: unknown;
}

export interface RecordedRequest {
  id: string;
  timestamp: string;
  method: string;
  path: string;
  upstreamUrl: string;
  requestHeaders: Record<string, string>;
  credentialHash?: string;
  /** 脱敏前计算的凭据简写，用于筛选下拉框显示。 */
  credentialHint?: string;
  upstreamRequestEncoding?: string;
  clientResponseEncoding?: string;
  responseHeaders?: Record<string, string>;
  requestBody: unknown;
  responseStatus: number;
  responseContent: MergedContent | null;
  streaming: boolean;
  durationMs: number;
  apiType: ApiType;
  apiEndpoint: ApiEndpoint;
  error?: string;
  state: RecordState;
  /** 'pending'|'ok'|'client_close'|'startup_fallback'，store 写入 */
  finished?: string;
  streamText?: string;
  responseBody?: string;
  /** 仅用于持久化压缩响应的线上字节，不通过详情接口返回。 */
  responseRawBody?: Buffer;
  /** 接口原始 usage 对象（JSON TEXT 列 api_usage），字段因供应商而异 */
  apiUsage?: string;
  /** API 报告输出 token 数（从 apiUsage 解析：completion_tokens / output_tokens） */
  outputTokens?: number;
  /** 响应文本字符数：usage 输出 token 缺失时的速度兜底指标 */
  responseChars?: number;
  /** 分段耗时（ms）：请求体发送完成（客户端→代理收完）；首字 = 首个响应 chunk 到达（TTFT 近似，无 chunk 时退回响应头到达） */
  requestSentMs?: number;
  firstChunkMs?: number;
  /** 响应头到达耗时（ms），与首字分开记录（JSON 单包响应两者几乎相等，SSE 场景头先到） */
  responseStartMs?: number;
  dnsMs?: number;
  connectMs?: number;
  tlsMs?: number;
  connectionReused?: boolean;
  /** 客户端至 SSEInspector 这一段的单调时钟指标。 */
  clientTiming?: { totalMs: number; dnsMs?: number; connectMs?: number; tlsMs?: number; requestSentMs?: number; firstByteMs?: number; requestBytes?: number; responseBytes?: number; connectionReused?: boolean };
  /** 多客户端链路各段分别测得的指标，按请求经过顺序展示。 */
  clientTimings?: Array<{ clientId: string; hop: number; totalMs: number; dnsMs?: number; connectMs?: number; tlsMs?: number; requestSentMs?: number; firstByteMs?: number; requestBytes?: number; responseBytes?: number; connectionReused?: boolean }>;
  /** 网络层累计字节（线上原始字节，压缩体按实际传输计）：请求方向 / 响应方向 */
  requestBytes?: number;
  responseBytes?: number;
  /** 流式统计：chunk 总数 */
  responseChunkCount?: number;
  /** chunk 时间线：四元组 [距首 chunk 偏移 ms, 原始字节, 解码后起始字符, 解码后结束字符]，
   *  仅供详情页时间线可视化与按区间切出单个 chunk 的内容（数量多时仅详情接口返回，列表不带） */
  responseChunkTimeline?: Array<[number, number, number, number]>;
  /** 压缩响应解压后的字节数（与 responseBytes 相除即压缩比）；明文响应为空 */
  responseDecodedBytes?: number;
  /** 会话标识（从已知请求头提取） */
  sessionId?: string;
  /** 会话标识来源头名称 */
  sessionIdKey?: string;
  /** Responses WS 模式的 stream_id（lane 维度；HTTP 请求与隐式默认 lane 为空） */
  streamId?: string;
}

export interface RecordSummary {
  id: string;
  credentialHash?: string;
  credentialHint?: string;
  timestamp: string;
  method: string;
  model: string;
  status: number;
  preview: string;
  streaming: boolean;
  durationMs: number;
  state: RecordState;
  apiType: ApiType;
  apiEndpoint: ApiEndpoint;
  /** 请求路径仅用于展示，不承担协议分发职责。 */
  path: string;
  streamText?: string;
  /** 缓存命中 token 数（来自 apiUsage 解析） */
  cacheRead?: number;
  /** API 报告输入 token 数（来自 apiUsage 解析） */
  apiReportedInput?: number;
  /** API 报告输出 token 数（来自 apiUsage 解析：completion_tokens / output_tokens） */
  outputTokens?: number;
  /** 响应文本字符数：usage 输出 token 缺失时的速度兜底指标 */
  responseChars?: number;
  /** 分段耗时（ms）：请求体发送完成 / 首个响应 chunk 到达（TTFT 近似）/ 响应头到达 */
  requestSentMs?: number;
  firstChunkMs?: number;
  responseStartMs?: number;
  dnsMs?: number;
  connectMs?: number;
  tlsMs?: number;
  connectionReused?: boolean;
  /** 网络层累计字节（线上原始字节，压缩体按实际传输计） */
  requestBytes?: number;
  responseBytes?: number;
  /** 流式统计：chunk 总数 */
  responseChunkCount?: number;
  /** 压缩响应解压后字节数（压缩比 = responseDecodedBytes ÷ responseBytes） */
  responseDecodedBytes?: number;
  /** 会话标识（从已知请求头提取） */
  sessionId?: string;
  /** 会话标识来源头名称 */
  sessionIdKey?: string;
}
