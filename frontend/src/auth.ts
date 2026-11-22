/** 登录凭证由 HttpOnly Cookie 保存，防跨站请求凭证只保存在页面内存中。 */
const SESSION_KEY = 'sse-inspector-session'
let csrfToken: string | null = null

export function setSession(token: string): void {
  csrfToken = token
  localStorage.removeItem(SESSION_KEY)
  sessionStorage.removeItem(SESSION_KEY)
}

export function clearSession(): void {
  csrfToken = null
  localStorage.removeItem(SESSION_KEY)
  sessionStorage.removeItem(SESSION_KEY)
}

if (typeof window !== 'undefined') {
  localStorage.removeItem(SESSION_KEY)
  sessionStorage.removeItem(SESSION_KEY)
}

export async function authFetch(input: RequestInfo | URL, init: RequestInit = {}): Promise<Response> {
  const headers = new Headers(init.headers)
  const method = (init.method ?? 'GET').toUpperCase()
  if (!['GET', 'HEAD', 'OPTIONS'].includes(method)) {
    headers.set('X-Inspector-Request', '1')
    if (csrfToken) headers.set('X-Inspector-CSRF', csrfToken)
  }
  const response = await fetch(input, { ...init, headers })
  if (response.status === 401 && !String(input).endsWith('/auth/login')) {
    clearSession()
    window.dispatchEvent(new Event('inspector-session-expired'))
  }
  return response
}

/** EventSource 和下载请求由浏览器自动附带同源会话 Cookie。 */
export async function authorizedUrl(path: string): Promise<string> {
  return `/api${path}`
}
