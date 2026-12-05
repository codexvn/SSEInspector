import { Entity, PrimaryColumn, Column, Index } from 'typeorm';

/** 请求主表。每个被代理的 AI API 请求对应一行。 */
@Entity('requests')
@Index('idx_requests_api_type_ts', ['api_type', 'timestamp'])
@Index('idx_requests_finished_ts', ['finished', 'timestamp'])
@Index('idx_requests_error_ts', ['error', 'timestamp'])
/** 会话内邻条与会话列表：session_id 过滤 + timestamp 排序/范围（prev/next） */
@Index('idx_requests_session_ts', ['session_id', 'timestamp'])
@Index('idx_requests_credential_ts', ['credential_hash', 'timestamp'])
export class RequestEntity {
  /** UUID v4，proxy.ts 中 crypto.randomUUID() 生成 */
  @PrimaryColumn('text')
  id!: string;

  /** ISO 8601 时间戳，列表 ORDER BY 排序依据 → 索引 idx_requests_ts */
  @Column('text')
  @Index('idx_requests_ts')
  timestamp!: string;

  /** 模型名，从 responseContent.model 提取，fallback 到 requestBody.model */
  @Column('text', { default: 'unknown' })
  model!: string;

  @Column('text')
  method!: string;

  @Column('text')
  path!: string;

  @Column('text')
  upstream_url!: string;

  /** 'openai' | 'anthropic' | 'passthrough' */
  @Column('text')
  api_type!: string;

  /**
   * 协议 endpoint 事实源：'openai-chat' | 'openai-responses' | 'anthropic-messages' | 'passthrough'。
   * 读路径必须以本列为准，不得用 path 反推 endpoint（透传 path 任意）。
   */
  @Column('text')
  api_endpoint!: string;

  @Column('integer', { default: 0 })
  status!: number;

  /** 0=非流式 1=流式，创建时写入不变 */
  @Column('integer', { default: 0 })
  streaming!: number;

  /** 'pending'|'ok'|'client_close'|'startup_fallback'，状态机见计划文档 */
  @Column('text', { default: 'pending' })
  finished!: string;

  /** 错误信息，仅失败时非 null */
  @Column('text', { nullable: true })
  error?: string | null;

  /** 耗时毫秒 */
  @Column('integer', { default: 0 })
  duration_ms!: number;

  /** 列表预览：最新用户输入前 80 字符，toSummary() 从 requestBody.messages 提取 */
  @Column('text', { nullable: true })
  preview?: string | null;

  /** JSON {key:value}，请求头 */
  @Column('text', { nullable: true })
  request_headers?: string | null;

  /** 客户端凭据的 SHA-256；空字符串表示没有可识别的凭据。 */
  @Column('text', { nullable: true })
  credential_hash?: string | null;

  /** 脱敏前计算的凭据简写（开头和结尾各 4 字符）；旧记录为空时从请求头反算。 */
  @Column('text', { nullable: true })
  credential_hint?: string | null;

  /** 两段连接实际发送的正文编码；旧记录为空时表示未知。 */
  @Column('text', { nullable: true })
  upstream_request_encoding?: string | null;

  @Column('text', { nullable: true })
  client_response_encoding?: string | null;

  /** JSON 完整请求体（messages+工具+system prompt，可达 MB），详情页 Monaco */
  @Column('text', { nullable: true })
  request_body?: string | null;

  /** JSON {key:value}，响应头 */
  @Column('text', { nullable: true })
  response_headers?: string | null;

  /** JSON 合并后的 AI 响应对象，详情页主要内容渲染源 */
  @Column('text', { nullable: true })
  response_content?: string | null;

  /** 原始响应文本（非流式=JSON，流式=完整 SSE raw text 含 event/data 行） */
  @Column('text', { nullable: true })
  response_body?: string | null;

  /** 响应文本字符数：速度兜底指标（usage 输出 token 缺失时按字符/秒估算） */
  @Column('integer', { nullable: true })
  response_chars?: number | null;

  /** 请求体发送完成耗时（ms）：主线程在 request_end 事件时刻打点，排除投递队列延迟 */
  @Column('integer', { nullable: true })
  request_sent_ms?: number | null;

  /** 首字耗时（ms）：首个响应 chunk 到达时刻（TTFT 近似），无 chunk 时退回响应头到达 */
  @Column('integer', { nullable: true })
  first_chunk_ms?: number | null;

  /** 网络层请求方向累计字节（线上原始字节，压缩体按实际传输计） */
  @Column('integer', { nullable: true })
  request_bytes?: number | null;

  /** 网络层响应方向累计字节 */
  @Column('integer', { nullable: true })
  response_bytes?: number | null;

  /** 响应头到达耗时（ms）：与首字分开记录（SSE 场景头先于首个数据 chunk） */
  @Column('integer', { nullable: true })
  response_start_ms?: number | null;

  /** 以下四项仅在客户端上报记录中存在：本机测得的连接建立阶段耗时，HTTP 代理记录为 null */
  @Column('integer', { nullable: true })
  dns_ms?: number | null;

  @Column('integer', { nullable: true })
  connect_ms?: number | null;

  @Column('integer', { nullable: true })
  tls_ms?: number | null;

  /** 连接是否复用；null 表示未知（代理记录或客户端未测得） */
  @Column('integer', { nullable: true })
  connection_reused?: number | null;

  /** 响应 chunk 总数（流式统计） */
  @Column('integer', { nullable: true })
  response_chunk_count?: number | null;

  /** chunk 时间线 JSON：[[偏移 ms, 字节, 解码后起始字符, 解码后结束字符], ...]，详情页时间线可视化用 */
  @Column('text', { nullable: true })
  response_chunk_timeline?: string | null;

  /** 压缩响应解压后的字节数（与 response_bytes 相除即压缩比） */
  @Column('integer', { nullable: true })
  response_decoded_bytes?: number | null;

  /** JSON 接口原始 usage 对象，字段因供应商而异 */
  @Column('text', { nullable: true })
  api_usage?: string | null;

  /**
   * 会话标识（从已知请求头提取）。
   * 单列 idx_requests_session_id 供会话过滤；复合 idx_requests_session_ts 供会话内时间排序与 prev/next。
   */
  @Column('text', { nullable: true })
  @Index('idx_requests_session_id')
  session_id?: string | null;

  /** 会话标识来源头名称（如 x-claude-code-session-id） */
  @Column('text', { nullable: true })
  session_id_key?: string | null;

  /** Responses WS 模式的 stream_id（lane 维度；HTTP 请求与隐式默认 lane 为 null） */
  @Column('text', { nullable: true })
  stream_id?: string | null;
}
