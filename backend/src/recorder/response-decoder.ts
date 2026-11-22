import zlib from 'node:zlib';
import { Transform } from 'node:stream';

/** deflate 通常使用 zlib 包装，部分上游发送裸 deflate，依据头部选择解压器。 */
class DeflateDecoder extends Transform {
  private prefix = Buffer.alloc(0);
  private decoder?: Transform;

  _transform(chunk: Buffer, _encoding: BufferEncoding, callback: (error?: Error | null) => void): void {
    if (!this.decoder) {
      this.prefix = Buffer.concat([this.prefix, chunk]);
      if (this.prefix.length < 2) { callback(); return; }
      const [cmf, flg] = this.prefix;
      const wrapped = (cmf & 15) === 8 && (cmf >> 4) <= 7 && ((cmf << 8) | flg) % 31 === 0;
      this.decoder = wrapped ? zlib.createInflate() : zlib.createInflateRaw();
      this.decoder.on('data', (data: Buffer) => this.push(data));
      this.decoder.on('error', error => this.destroy(error));
      chunk = this.prefix;
      this.prefix = Buffer.alloc(0);
    }
    this.decoder.write(chunk, callback);
  }

  _flush(callback: (error?: Error | null) => void): void {
    if (!this.decoder) { callback(new Error('deflate 响应不完整')); return; }
    this.decoder.once('end', () => callback());
    this.decoder.end();
  }

  _destroy(error: Error | null, callback: (error: Error | null) => void): void {
    this.decoder?.destroy();
    callback(error);
  }
}

/** 在 Worker 中增量解压响应，输入片段的回调完成后才进入下一条录制消息。 */
export class ResponseDecoder {
  private readonly streams: Transform[];
  private readonly output: Buffer[][];
  private readonly failures = new Set<() => void>();
  private failure?: Error;
  private finished = false;
  decodedBytes = 0;

  constructor(contentEncoding: string) {
    const encodings = contentEncoding.split(',').map(value => value.trim().toLowerCase()).reverse();
    for (const encoding of encodings) {
      if (!['identity', 'gzip', 'x-gzip', 'deflate', 'br'].includes(encoding)
        && !(encoding === 'zstd' && typeof zlib.createZstdDecompress === 'function')) {
        throw new Error(`当前运行时不支持的响应内容编码: ${encoding}`);
      }
    }
    this.streams = encodings.filter(value => value !== 'identity').map(encoding => {
      if (encoding === 'gzip' || encoding === 'x-gzip') return zlib.createGunzip();
      if (encoding === 'deflate') return new DeflateDecoder();
      if (encoding === 'br') return zlib.createBrotliDecompress();
      if (encoding === 'zstd' && typeof zlib.createZstdDecompress === 'function') return zlib.createZstdDecompress();
      throw new Error(`当前运行时不支持的响应内容编码: ${encoding}`);
    });
    if (this.streams.length === 0) throw new Error('无可用的响应内容编码');
    this.output = this.streams.map(() => []);
    for (let i = 0; i < this.streams.length; i++) {
      const stream = this.streams[i];
      stream.on('error', (error: Error) => this.fail(error));
      stream.on('data', (chunk: Buffer) => {
        if (i === this.streams.length - 1) this.decodedBytes += chunk.length;
        this.output[i].push(chunk);
      });
    }
  }

  async write(chunk: Buffer): Promise<Buffer> {
    return this.writeFrom(0, chunk);
  }

  async finish(): Promise<Buffer> {
    if (this.finished) return Buffer.alloc(0);
    this.finished = true;
    const result: Buffer[] = [];
    for (let i = 0; i < this.streams.length && !this.failure; i++) {
      await new Promise<void>(resolve => {
        const done = () => { this.failures.delete(done); resolve(); };
        this.failures.add(done);
        this.streams[i].once('end', done);
        this.streams[i].end();
      });
      const decoded = this.takeOutput(i);
      if (i === this.streams.length - 1) result.push(decoded);
      else result.push(await this.writeFrom(i + 1, decoded));
    }
    this.close();
    return Buffer.concat(result);
  }

  get error(): Error | undefined { return this.failure; }

  close(): void {
    for (const stream of this.streams) stream.destroy();
  }

  private fail(error: Error): void {
    if (this.failure) return;
    this.failure = error;
    for (const done of this.failures) done();
    this.close();
  }

  private async writeFrom(start: number, chunk: Buffer): Promise<Buffer> {
    let decoded = chunk;
    for (let i = start; i < this.streams.length && !this.failure; i++) {
      if (decoded.length === 0) return decoded;
      await new Promise<void>(resolve => {
        const done = () => { this.failures.delete(done); resolve(); };
        this.failures.add(done);
        this.streams[i].write(decoded, (error?: Error | null) => {
          if (error) this.fail(error);
          done();
        });
      });
      decoded = this.takeOutput(i);
    }
    return this.failure ? Buffer.alloc(0) : decoded;
  }

  private takeOutput(index: number): Buffer {
    return Buffer.concat(this.output[index].splice(0));
  }
}
