import { createHash, randomUUID } from 'node:crypto';
import type { DataSource } from 'typeorm';
import { commitStagedClientSyncEvent, type ClientSyncReceipt } from './client-sync-journal';
import { ClientSyncStream } from './client-sync-stream';

interface PendingUpload {
  clientId: string;
  stream: ClientSyncStream;
  digest: ReturnType<typeof createHash>;
}

/**
 * 仅在 Recorder Worker 中运行。每个上传按原始顺序接收，未提交的上传不产生确认。
 * 正文分块暂存于 SQLite 临时表，完整 HTTP 正文不进入内存或代理线程解析逻辑。
 */
export class ClientSyncIngress {
  private readonly uploads = new Map<string, PendingUpload>();

  constructor(private readonly db: DataSource) {}

  begin(clientId: string, contentType: string): string {
    if (!clientId || !contentType) throw new Error('同步身份或内容类型无效');
    const id = randomUUID();
    const digest = createHash('sha256');
    let part = 0;
    const stream = new ClientSyncStream(contentType, async payload => {
      await this.db.query('INSERT INTO client_sync_stage.client_sync_upload_parts (upload_id, part, payload) VALUES (?, ?, ?)', [id, part++, payload]);
      digest.update(payload);
    });
    this.uploads.set(id, { clientId, stream, digest });
    return id;
  }

  async append(id: string, chunk: Uint8Array): Promise<void> {
    const upload = this.uploads.get(id);
    if (!upload || !(chunk instanceof Uint8Array)) throw new Error('同步上传不存在或数据无效');
    await upload.stream.append(chunk);
  }

  async finish(id: string): Promise<ClientSyncReceipt[]> {
    const upload = this.uploads.get(id);
    if (!upload) throw new Error('同步上传不存在');
    this.uploads.delete(id);
    let receipts: ClientSyncReceipt[];
    try {
      const event = upload.stream.finish();
      receipts = await commitStagedClientSyncEvent(this.db, upload.clientId, id, event, upload.digest.digest('hex'));
    } catch (error) {
      try {
        await this.db.query('DELETE FROM client_sync_stage.client_sync_upload_parts WHERE upload_id = ?', [id]);
      } catch (cleanupError) {
        throw new AggregateError([error, cleanupError], '同步提交失败且临时分块清理失败');
      }
      throw error;
    }
    // 如果清理失败，不返回确认；客户端重传时提交事务保持幂等。
    await this.db.query('DELETE FROM client_sync_stage.client_sync_upload_parts WHERE upload_id = ?', [id]);
    return receipts;
  }

  async abort(id: string): Promise<void> {
    this.uploads.delete(id);
    await this.db.query('DELETE FROM client_sync_stage.client_sync_upload_parts WHERE upload_id = ?', [id]);
  }
}
