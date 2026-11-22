/** 管理会话存于当前标签页，并只附加到管理请求。 */
const SESSION_KEY = 'sse-inspector-session'

export function setSession(token: string): void {
  sessionStorage.setItem(SESSION_KEY, token)
}

export function clearSession(): void {
  sessionStorage.removeItem(SESSION_KEY)
}

export async function authFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers)
  const token = sessionStorage.getItem(SESSION_KEY)
  if (token) headers.set('X-Inspector-Session', token)
  const response = await fetch(input, { ...init, headers })
  if (response.status === 401 && !String(input).endsWith('/auth/login')) {
    clearSession()
    window.dispatchEvent(new Event('inspector-session-expired'))
  }
  return response
}

/** 为浏览器原生流和下载生成仅可使用一次的短期地址。 */
export async function authorizedUrl(path: string): Promise<string> {
  if (!sessionStorage.getItem(SESSION_KEY)) return `/api${path}`
  const response = await authFetch('/api/auth/ticket', {
    method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ path }),
  })
  if (!response.ok) throw new Error(`HTTP ${response.status}`)
  const { ticket } = await response.json() as { ticket: string }
  return `/api${path}?ticket=${encodeURIComponent(ticket)}`
}
