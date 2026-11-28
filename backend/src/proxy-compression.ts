import zlib from 'node:zlib';
import { Duplex, Transform, pipeline } from 'node:stream';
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
export function createContentDecoder(contentEncoding: string): Duplex | undefined {
  const encodings = contentEncoding.split(',').map(value => value.trim().toLowerCase())
    .filter(value => value && value !== 'identity');
  if (encodings.length === 0) return undefined;
  const decoders = encodings.map(createDecoder);
  if (decoders.some(decoder => decoder === undefined)) {
    for (const decoder of decoders) decoder?.destroy();
    return undefined;
  }
  if (decoders.length === 1) return decoders[0];
  // 双工流将首尾解码器组合起来，pipeline 保留背压并在任何一层失败时关闭整条管道。
  const ordered = (decoders as Transform[]).reverse();
  const composed = Duplex.from({ writable: ordered[0], readable: ordered[ordered.length - 1] });
  pipeline(ordered, error => { if (error && !composed.destroyed) composed.destroy(error); });
  composed.once('close', () => { for (const decoder of ordered) decoder.destroy(); });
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

/** gzip 与 x-gzip 是等价名称；显式声明优先于通配符。 */
function encodingQuality(weights: Map<string, number>, coding: string): number {
  const equivalent = coding === 'x-gzip' ? 'gzip' : coding === 'gzip' ? 'x-gzip' : coding;
  return weights.get(coding) ?? weights.get(equivalent) ?? weights.get('*') ?? 0;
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
    const weight = encodingQuality(weights, candidate);
    if (weight > bestWeight) { best = candidate; bestWeight = weight; }
  }
  return best;
}

/** 响应编码决策同时供响应头记录和流式转发使用，避免两处对实际编码产生不同判断。 */
export type ResponseEncodingPlan =
  | { kind: 'passthrough'; encoding: string }
  | { kind: 'transform'; encoding: string; decode?: string; encode?: CompressionAlgorithm }
  | { kind: 'reject'; status: 406 | 502; message: string };

/** 根据客户端声明选择响应编码；没有声明时使用独立的透传或解压设置。 */
export function planResponseEncoding(
  clientAcceptEncoding: string | undefined,
  upstreamContentEncoding: string | undefined,
  returnCompressed: boolean,
  transformBlocked: boolean,
): ResponseEncodingPlan {
  const upstreamEncoding = upstreamContentEncoding?.trim().toLowerCase() || 'identity';
  const codings = upstreamEncoding.split(',').map(value => value.trim()).filter(value => value && value !== 'identity');
  const encoded = codings.length > 0;
  const sourceCanDecode = codings.every(coding => ['gzip', 'x-gzip', 'deflate', 'br'].includes(coding)
    || (coding === 'zstd' && typeof zlib.createZstdDecompress === 'function'));
  const passthrough: ResponseEncodingPlan = { kind: 'passthrough', encoding: upstreamEncoding };

  if (clientAcceptEncoding === undefined) {
    if (returnCompressed || !encoded) return passthrough;
    if (transformBlocked) return { kind: 'reject', status: 502, message: '上游禁止转换或返回了部分压缩内容' };
    if (!sourceCanDecode) return { kind: 'reject', status: 502, message: '上游返回了无法解码的内容编码' };
    return { kind: 'transform', encoding: 'identity', decode: upstreamEncoding };
  }

  const weights = encodingWeights(clientAcceptEncoding);
  const supported: CompressionAlgorithm[] = ['gzip', 'br', 'zstd', 'deflate'];
  const available = supported.filter(algorithm => algorithm !== 'zstd' || typeof zlib.createZstdCompress === 'function');
  const preferred = preferredEncoding(clientAcceptEncoding, available);
  const preferredQuality = preferred ? encodingQuality(weights, preferred) : 0;
  const identityQuality = weights.get('identity');
  // 客户端显式将 identity 设为更高优先级时，不应为了压缩覆盖这一偏好。
  const preferIdentity = identityQuality !== undefined && identityQuality > 0 && identityQuality > preferredQuality;
  const outputEncoding = preferIdentity ? undefined : preferred;
  const identityAllowed = !rejectsIdentity(clientAcceptEncoding);
  const sourceAccepted = encoded && codings.every(coding => encodingQuality(weights, coding) > 0);
  // 已接受的编码仅在代理能解码且客户端明确更偏好其他编码时才转换。
  if (sourceAccepted && (transformBlocked || !sourceCanDecode || (!preferIdentity && (codings.length > 1
    || !outputEncoding || encodingQuality(weights, codings[0]) >= preferredQuality)))) return passthrough;
  if (!outputEncoding && !identityAllowed) {
    return { kind: 'reject', status: 406, message: '客户端不接受任何可用的内容编码' };
  }
  if (!encoded && !outputEncoding) return passthrough;
  if (transformBlocked) {
    if (!encoded && identityAllowed) return passthrough;
    return { kind: 'reject', status: 502, message: '上游禁止转换或返回了部分压缩内容' };
  }
  if (encoded && !sourceCanDecode) return { kind: 'reject', status: 502, message: '上游返回了无法解码的内容编码' };
  return {
    kind: 'transform',
    encoding: outputEncoding ?? 'identity',
    ...(encoded ? { decode: upstreamEncoding } : {}),
    ...(outputEncoding ? { encode: outputEncoding } : {}),
  };
}
