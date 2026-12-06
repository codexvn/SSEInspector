import { ApiEndpoint, ApiType, RequestListFilter } from '../types';
import type { ClientSyncEvent } from './client-sync-journal';

export interface CaptureMetadata {
  id: string;
  startedAt: number;
  timestamp: string;
  method: string;
  path: string;
  upstreamUrl: string;
  /** 已脱敏的请求头；凭据身份由代理在脱敏前计算并单独传入。 */
  requestHeaders: Record<string, string>;
  credential?: { hash: string; hint: string };
  contentEncoding?: string;
  /** 代理向上游实际发送的请求编码；未记录表示未知。 */
  upstreamRequestEncoding?: string;
  apiType: ApiType;
  apiEndpoint: ApiEndpoint;
  sessionId?: string;
  sessionIdKey?: string;
  /** 客户端链路的非敏感关联标识；不能用作客户端身份认证。 */
  chainTraceId?: string;
  /** WebSocket 记录专属：Responses WS 模式下该 turn 的 stream_id（隐式默认 lane 省略时为空） */
  streamId?: string;
  /** 客户端允许协商压缩；实际压缩消息由帧中的 RSV1 标记识别。 */
  wsCompressionOffered?: boolean;
}

export type RecorderRpcMethod =
  | 'client-sync.begin'
  | 'client-sync.append'
  | 'client-sync.finish'
  | 'client-sync.abort'
  | 'client-sync.commit'
  | 'client-sync.status'
  | 'client-sync.heartbeat'
  | 'client-sync.failures'
  | 'client-sync.retry-failed'
  | 'requests.list'
  | 'credentials.list'
  | 'credentials.setAlias'
  | 'requests.detail'
  | 'requests.prev'
  | 'requests.next'
  | 'requests.stats'
  | 'requests.neighbors'
  | 'tools.list'
  | 'tools.pair'
  | 'retention.run'
  | 'retention.start'
  | 'retention.status'
  | 'retention.archives'
  | 'retention.delete'
  | 'web-auth.configure'
  | 'web-auth.get'
  | 'web-auth.set'
  | 'web-auth.touch'
  | 'web-auth.destroy';

export interface RecorderRpcArgs {
  'client-sync.begin': [string, string];
  'client-sync.append': [string, Uint8Array];
  'client-sync.finish': [string];
  'client-sync.abort': [string];
  'client-sync.commit': [string, ClientSyncEvent[]];
  'client-sync.status': [];
  'client-sync.heartbeat': [string];
  'client-sync.failures': [string];
  'client-sync.retry-failed': [string];
  'requests.list': [number | undefined, number | undefined, RequestListFilter, string | undefined, string | undefined];
  'credentials.list': [];
  'credentials.setAlias': [string, string];
  'requests.detail': [string];
  'requests.prev': [string];
  'requests.next': [string];
  'requests.stats': [];
  'requests.neighbors': [string];
  'tools.list': [string];
  'tools.pair': [string, string];
  'retention.run': [];
  'retention.start': [];
  'retention.status': [];
  'retention.archives': [number, number, string];
  'retention.delete': [string];
  'web-auth.configure': [string | null];
  'web-auth.get': [string];
  'web-auth.set': [string, string, number];
  'web-auth.touch': [string, number];
  'web-auth.destroy': [string];
}

export interface RecorderUiEvent {
  payload: string;
  recordId: string;
  structural: boolean;
}

export type CaptureCloseReason = 'downstream_closed' | 'request_aborted';

/**
 * WebSocket 连接级关闭原因。与 HTTP 语义的 CaptureCloseReason 分开维护：
 * 连接关闭在 Worker 内由 lane 管理器转译为各未完成 turn 的
 * capture.closed（下游先关）或 capture.failed（上游关闭/出错）。
 */
export type WsCaptureCloseReason = 'downstream_closed' | 'upstream_closed' | 'upstream_error';

/**
 * 事件发生时刻（epoch ms）。由主线程在事件发生的同步位置打点后随消息携带，
 * 排除延迟投递队列的排队延迟对耗时统计的扭曲；Worker 一律以 at 为准。
 */
export type MainToRecorderMessage =
  | { type: 'client-sync.materialize' }
  | { type: 'client-sync.partial' }
  | { type: 'capture.start'; metadata: CaptureMetadata }
  | { type: 'capture.request_chunk'; id: string; chunk: Uint8Array }
  | { type: 'capture.request_end'; id: string; at: number }
  | { type: 'capture.response_start'; id: string; status: number; headers: Record<string, string>; streaming: boolean; at: number; clientEncoding?: string }
  | { type: 'capture.response_chunk'; id: string; chunk: Uint8Array; at: number }
  | { type: 'capture.complete'; id: string; at: number }
  | { type: 'capture.closed'; id: string; status: number; reason: CaptureCloseReason; at: number }
  | { type: 'capture.failed'; id: string; status: number; error: string; at: number }
  | { type: 'capture.ws_open'; metadata: CaptureMetadata }
  | { type: 'capture.ws_chunk'; id: string; dir: 'request' | 'response'; chunk: Uint8Array; at: number }
  | { type: 'capture.ws_close'; id: string; reason: WsCaptureCloseReason; error?: string; at: number }
  | { type: 'rpc'; correlationId: number; method: RecorderRpcMethod; args: unknown[] }
  | { type: 'shutdown' };

export type RecorderToMainMessage =
  | { type: 'ready' }
  | { type: 'ack'; id: string; bytes: number }
  | { type: 'ui.event'; event: RecorderUiEvent }
  | { type: 'rpc.result'; correlationId: number; ok: true; value: unknown }
  | { type: 'rpc.result'; correlationId: number; ok: false; error: string }
  | { type: 'fatal'; error: string };
