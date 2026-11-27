import zlib from 'node:zlib';
import { Transform, pipeline } from 'node:stream';
import type { CompressionAlgorithm } from './routing';

/** 创建流式编码器，流式响应逐块冲刷以避免 SSE 长时间缓冲。 */
export function createEncoder(algorithm: CompressionAlgorithm, streaming = false): Transform {
  switch (algorithm) {
    case 'gzip': return zlib.createGzip(streaming ? { flush: zlib.constants.Z_SYNC_FLUSH } : {});
    case 'deflate': return zlib.createDeflate(streaming ? { flush: zlib.constants.Z_SYNC_FLUSH } : {});
    case 'br': return zlib.createBrotliCompress(streaming ? { flush: zlib.constants.BROTLI_OPERATION_FLUSH } : {});
    case 'zstd':
      if (typeof zlib.createZstdCompress !== 'function') throw new Error('当前 Node.js 运行时不支持 zstd 压缩');
      return zlib.createZstdCompress(streaming ? { flush: zlib.constants.ZSTD_e_flush } : {});
  }
}

/** 创建单层内容编码对应的流式解码器。 */
function createDecoder(encoding: string): Transform | undefined {
  switch (encoding) {
    case 'gzip': case 'x-gzip': return zlib.createGunzip();
    case 'deflate': return zlib.createInflate();
    case 'br': return zlib.createBrotliDecompress();
    case 'zstd': return typeof zlib.createZstdDecompress === 'function' ? zlib.createZstdDecompress() : undefined;
    default: return undefined;
  }
}

/**
 * 按 Content-Encoding 列表创建一个解码器。该头可以列出多层编码（RFC 9110 第 8.4.1 节），
 * 解码顺序与编码顺序相反：gzip, br 表示先 gzip 再 br，数据因此先经过 br 再进入 gzip。
 * identity 不产生数据变换，直接跳过。任一层不支持时返回 undefined，由调用方拒绝响应，
 * 避免把只解了部分的字节当作完整正文。
 *
 * 多层时把各层包成一个可读写流：写入端是列表最后一项的解码器，读取端是第一项的解码器。
 */
export function createContentDecoder(contentEncoding: string): Transform | undefined {
  const encodings = contentEncoding.split(',').map(value => value.trim().toLowerCase())
    .filter(value => value && value !== 'identity');
  const decoders = encodings.map(createDecoder);
  if (decoders.some(decoder => decoder === undefined)) {
    for (const decoder of decoders) decoder?.destroy();
    return undefined;
  }
  if (decoders.length === 1) return decoders[0];
  // 解码顺序与编码顺序相反：最后一项的解码器接收原始字节，第一项的解码器输出最终正文。
  const entry = decoders[decoders.length - 1]!;
  const exit = decoders[0]!;
  for (let i = decoders.length - 1; i > 0; i--) {
    pipeline(decoders[i]!, decoders[i - 1]!, error => { if (error) composed.destroy(error); });
  }
  const composed = new Transform({
    transform(chunk, _encoding, callback) { if (composed.destroyed || entry.destroyed) { callback(); return; } entry.write(chunk, callback); },
    flush(callback) { exit.once('end', () => callback()); entry.end(); },
    destroy(error, callback) { entry.destroy(); exit.destroy(); callback(error); },
  });
  // 出口的数据直接推到包装流，使出口自始至终处于被读取状态，避免等到 flush 才开始流动。
  exit.on('data', chunk => { if (!composed.destroyed) composed.push(chunk); });
  exit.once('error', error => composed.destroy(error));
  entry.once('error', error => composed.destroy(error));
  return composed;
}

/** 解析 Accept-Encoding 中各编码的权重；未列出的编码由通配符决定，两者都没有则为 0。 */
function encodingWeights(header: string): Map<string, number> {
  const weights = new Map<string, number>();
  for (const part of header.split(',')) {
    const [name, ...params] = part.trim().toLowerCase().split(';');
    if (!name) continue;
    const q = params.find(value => value.trim().startsWith('q='));
    const quality = q ? Number(q.trim().slice(2)) : 1;
    weights.set(name, Number.isFinite(quality) && quality >= 0 && quality <= 1 ? quality : 0);
  }
  return weights;
}

/**
 * 客户端是否明确拒绝未压缩内容。RFC 9110 第 12.5.3 节：未编码的表示默认可接受，
 * 只有 identity;q=0，或 *;q=0 且没有更具体的 identity 声明时才不可接受。
 */
export function rejectsIdentity(header: string | undefined): boolean {
  if (header === undefined) return false;
  const weights = encodingWeights(header);
  if (weights.has('identity')) return weights.get('identity') === 0;
  return weights.get('*') === 0;
}

/** 客户端声明的质量因子优先于通配符；无声明不自动推测客户端能力。 */
export function preferredEncoding(header: string | undefined, candidates: CompressionAlgorithm[]): CompressionAlgorithm | undefined {
  if (header === undefined) return undefined;
  const weights = encodingWeights(header);
  let best: CompressionAlgorithm | undefined;
  let bestWeight = 0;
  for (const candidate of candidates) {
    const weight = weights.get(candidate) ?? weights.get('*') ?? 0;
    if (weight > bestWeight) { best = candidate; bestWeight = weight; }
  }
  return best;
}
