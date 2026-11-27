/** HTTP 和 WebSocket 代理共用的请求头过滤与会话标识提取。 */

const HOP_HEADERS = [
  'connection', 'keep-alive', 'transfer-encoding', 'te',
  'trailer', 'proxy-authenticate', 'proxy-authorization', 'upgrade',
];

/** 已知的 session ID 请求头（小写），按优先级排序。 */
const KNOWN_SESSION_HEADERS = [
  'x-claude-code-session-id',
  'session_id',
  'x-amp-thread-id',
  'x-grok-conv-id',
  'x-session-affinity',
];

/** 从已知请求头或以 -session-id 结尾的请求头中提取会话标识。 */
export function extractSessionId(req: { headers: Record<string, string | string[] | undefined> }): { value: string; key: string } | null {
  const headers = req.headers;
  for (const name of KNOWN_SESSION_HEADERS) {
    const v = headers[name];
    if (v) {
      const value = Array.isArray(v) ? v[0] : v;
      if (value) return { value, key: name };
    }
  }
  for (const key of Object.keys(headers)) {
    if (key.toLowerCase().endsWith('session-id')) {
      const v = headers[key];
      if (v) {
        const value = Array.isArray(v) ? v[0] : v;
        if (value) return { value, key: key.toLowerCase() };
      }
    }
  }
  return null;
}

type ForwardHeaders = Record<string, string | string[]>;

/** 排除不能跨连接转发的逐跳请求头。 */
export function filterHeaders(headers: Record<string, string | string[] | undefined>): ForwardHeaders {
  const result: ForwardHeaders = {};
  for (const [key, value] of Object.entries(headers)) {
    if (HOP_HEADERS.includes(key.toLowerCase())) continue;
    if (value !== undefined) result[key] = value;
  }
  return result;
}

/** 将多值请求头合并为录制使用的字符串。 */
export function flattenHeaders(headers: ForwardHeaders): Record<string, string> {
  return Object.fromEntries(
    Object.entries(headers).map(([name, value]) => [name, Array.isArray(value) ? value.join(', ') : value]),
  );
}
