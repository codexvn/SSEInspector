import { parseClientSyncBoundary, parseClientSyncManifest } from './client-sync-multipart';
import type { ClientSyncEvent } from './client-sync-journal';

type Phase = 'start' | 'manifest-header' | 'manifest-body' | 'payload-header' | 'payload-body' | 'done';

/** 逐块解析 multipart；正文只保留可能跨块的边界前缀。 */
export class ClientSyncStream {
  private phase: Phase = 'start';
  private pending = Buffer.alloc(0);
  private readonly first: Buffer;
  private readonly separator: Buffer;
  private readonly manifestChunks: Buffer[] = [];
  private manifestBytes = 0;
  private manifest?: Omit<ClientSyncEvent, 'payload'>;

  constructor(contentType: string, private readonly writePayload: (chunk: Buffer) => Promise<void>) {
    const boundary = parseClientSyncBoundary(contentType);
    this.first = Buffer.from(`--${boundary}\r\n`);
    this.separator = Buffer.from(`\r\n--${boundary}`);
  }

  async append(chunk: Uint8Array): Promise<void> {
    if (this.phase === 'done' && chunk.byteLength) throw new Error('同步消息结尾有多余内容');
    this.pending = this.pending.length ? Buffer.concat([this.pending, chunk]) : Buffer.from(chunk);
    while (await this.advance()) { /* 分段可能与网络块不对齐。 */ }
  }

  finish(): Omit<ClientSyncEvent, 'payload'> {
    if (this.phase !== 'done' || this.pending.length || !this.manifest) throw new Error('同步消息分段不完整');
    return this.manifest;
  }

  private async advance(): Promise<boolean> {
    if (this.phase === 'start') {
      if (this.pending.length < this.first.length) return false;
      if (!this.pending.subarray(0, this.first.length).equals(this.first)) throw new Error('同步消息起始边界无效');
      this.pending = this.pending.subarray(this.first.length);
      this.phase = 'manifest-header';
      return true;
    }
    if (this.phase === 'manifest-header' || this.phase === 'payload-header') return this.readHeader();
    if (this.phase === 'manifest-body' || this.phase === 'payload-body') return this.readBody();
    if (this.pending.length) throw new Error('同步消息结尾有多余内容');
    return false;
  }

  private readHeader(): boolean {
    const end = this.pending.indexOf('\r\n\r\n');
    if (end < 0) return false;
    const headers = new Map<string, string>();
    for (const line of this.pending.subarray(0, end).toString('latin1').split('\r\n')) {
      const colon = line.indexOf(':');
      const name = line.slice(0, colon).trim().toLowerCase();
      if (colon <= 0 || !/^[a-z0-9!#$%&'*+.^_`|~-]+$/.test(name) || headers.has(name)) {
        throw new Error('同步消息分段头无效');
      }
      headers.set(name, line.slice(colon + 1).trim());
    }
    const isManifest = this.phase === 'manifest-header';
    if (headers.get('content-id') !== (isManifest ? 'manifest' : 'payload') ||
        headers.get('content-type') !== (isManifest ? 'application/json' : 'application/octet-stream')) {
      throw new Error('同步消息分段结构无效');
    }
    this.pending = this.pending.subarray(end + 4);
    this.phase = isManifest ? 'manifest-body' : 'payload-body';
    return true;
  }

  private async emitBody(bytes: Buffer): Promise<void> {
    if (!bytes.length) return;
    if (this.phase === 'manifest-body') {
      this.manifestChunks.push(bytes);
      this.manifestBytes += bytes.length;
    } else {
      await this.writePayload(bytes);
    }
  }

  private async readBody(): Promise<boolean> {
    let search = 0;
    for (;;) {
      const at = this.pending.indexOf(this.separator, search);
      if (at < 0) {
        const emitLength = Math.max(0, this.pending.length - this.separator.length - 3);
        if (!emitLength) return false;
        await this.emitBody(this.pending.subarray(0, emitLength));
        this.pending = this.pending.subarray(emitLength);
        return false;
      }
      const suffix = at + this.separator.length;
      if (this.pending.length < suffix + 2 ||
          (this.pending.subarray(suffix, suffix + 2).equals(Buffer.from('--')) && this.pending.length < suffix + 4)) {
        await this.emitBody(this.pending.subarray(0, at));
        this.pending = this.pending.subarray(at);
        return false;
      }
      const nextPart = this.pending.subarray(suffix, suffix + 2).equals(Buffer.from('\r\n'));
      const end = this.pending.subarray(suffix, suffix + 4).equals(Buffer.from('--\r\n'));
      if (!nextPart && !end) { search = at + 1; continue; }
      if ((this.phase === 'manifest-body' && !nextPart) || (this.phase === 'payload-body' && !end)) {
        throw new Error('同步消息分段结构无效');
      }
      await this.emitBody(this.pending.subarray(0, at));
      this.pending = this.pending.subarray(suffix + (nextPart ? 2 : 4));
      if (nextPart) {
        this.manifest = parseClientSyncManifest(Buffer.concat(this.manifestChunks, this.manifestBytes));
        this.manifestChunks.length = 0;
        this.phase = 'payload-header';
      } else {
        this.phase = 'done';
      }
      return true;
    }
  }
}
