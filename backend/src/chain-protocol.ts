/** 客户端链路协议仅用于关联记录，节点身份仍由同步接口认证。 */
export const CHAIN_VERSION_HEADER = 'x-ssei-protocol';
export const CHAIN_TRACE_HEADER = 'x-ssei-trace';
export const CHAIN_HOP_HEADER = 'x-ssei-hop';
export const CHAIN_NODE_HEADER = 'x-ssei-node';
export const CHAIN_VERSION = '1';

export interface ChainRequest {
  traceId: string;
  hop: number;
}

/** 拒绝重复头和不支持的版本，避免不同节点对同一链路产生不同解释。 */
export function parseChainRequest(rawHeaders: readonly string[]): ChainRequest | undefined {
  const values = new Map<string, string[]>();
  for (let index = 0; index + 1 < rawHeaders.length; index += 2) {
    const name = rawHeaders[index].toLowerCase();
    if (![CHAIN_VERSION_HEADER, CHAIN_TRACE_HEADER, CHAIN_HOP_HEADER].includes(name)) continue;
    const entries = values.get(name) ?? [];
    entries.push(rawHeaders[index + 1]);
    values.set(name, entries);
  }
  const version = values.get(CHAIN_VERSION_HEADER);
  const trace = values.get(CHAIN_TRACE_HEADER);
  const hop = values.get(CHAIN_HOP_HEADER);
  if (version?.length !== 1 || version[0] !== CHAIN_VERSION || trace?.length !== 1 ||
      !/^[a-f0-9]{32}(?::[1-9][0-9]*)?$/.test(trace[0]) || hop?.length !== 1 || !/^(0|[1-9][0-9]*)$/.test(hop[0])) {
    return undefined;
  }
  const number = Number(hop[0]);
  if (!Number.isSafeInteger(number)) return undefined;
  return { traceId: trace[0], hop: number };
}

/** 链路头不属于模型 API，在传递普通响应时应移除。 */
export function removeChainHeaders(headers: Record<string, unknown>): void {
  for (const name of Object.keys(headers)) {
    if ([CHAIN_VERSION_HEADER, CHAIN_TRACE_HEADER, CHAIN_HOP_HEADER, CHAIN_NODE_HEADER].includes(name.toLowerCase())) {
      delete headers[name];
    }
  }
}
