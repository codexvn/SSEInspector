import { MIMEType } from 'node:util';
import type { ClientSyncEvent } from './client-sync-journal';

/** 解析流式消息的边界；调用方必须先完成客户端认证。 */
export function parseClientSyncBoundary(contentType: string): string {
  let mime: MIMEType;
  try {
    mime = new MIMEType(contentType);
  } catch {
    throw new Error('同步消息的 Content-Type 无效');
  }
  const boundary = mime.params.get('boundary');
  if (mime.essence !== 'multipart/mixed' || !boundary ||
      !/^[0-9A-Za-z'()+_,.\/:=? -]{1,70}$/.test(boundary) || boundary.endsWith(' ')) {
    throw new Error('同步消息的 multipart 边界无效');
  }
  return boundary;
}

/** 清单元数据保持原始 JSON，避免改变整数精度与重传摘要。 */
export function parseClientSyncManifest(content: Buffer): Omit<ClientSyncEvent, 'payload'> {
  let value: unknown;
  try {
    value = JSON.parse(new TextDecoder('utf-8', { fatal: true }).decode(content));
  } catch {
    // JSON 解析异常可能携带消息内容，不将原始异常写入日志。
    throw new Error('同步事件清单格式无效');
  }
  if (!value || typeof value !== 'object' || Array.isArray(value)) throw new Error('同步事件清单格式无效');
  const manifest = value as Record<string, unknown>;
  if (manifest.version !== 1 || typeof manifest.epoch !== 'string' ||
      typeof manifest.request_id !== 'string' || typeof manifest.sequence !== 'number' ||
      typeof manifest.event_id !== 'string' || typeof manifest.kind !== 'string' ||
      typeof manifest.payload_sha256 !== 'string' || manifest.payload_part !== 'payload' ||
      typeof manifest.metadata_json !== 'string') {
    throw new Error('同步事件清单字段无效');
  }
  return {
    epoch: manifest.epoch, requestId: manifest.request_id, sequence: manifest.sequence,
    // 保存原始 JSON 文本，避免 JavaScript 数字精度或序列化改变元数据。
    eventId: manifest.event_id, kind: manifest.kind, metadata: manifest.metadata_json,
    payloadSha256: manifest.payload_sha256,
  };
}
