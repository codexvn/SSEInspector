<script setup lang="ts">
import { onMounted, onUnmounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import { authFetch, setSession } from './auth'

const ready = ref(false)
const authenticated = ref(false)
const authEnabled = ref(false)
const password = ref('')
const remember = ref(true)
const errorMessage = ref('')
const busy = ref(false)
const route = useRoute()
const insecureTransport = window.location.protocol === 'http:' && !['localhost', '127.0.0.1', '[::1]'].includes(window.location.hostname)

function sessionExpired(): void {
  authenticated.value = false
}

onMounted(async () => {
  window.addEventListener('inspector-session-expired', sessionExpired)
  try {
    const response = await authFetch('/api/auth/status')
    if (!response.ok) throw new Error(`HTTP ${response.status}`)
    const status = await response.json() as { enabled: boolean; authenticated: boolean; csrfToken?: string }
    if (status.csrfToken) setSession(status.csrfToken)
    authEnabled.value = status.enabled
    authenticated.value = status.authenticated
  } catch (error) {
    console.error('读取登录状态失败', error)
    errorMessage.value = '无法连接管理服务，请刷新页面重试'
  } finally {
    ready.value = true
  }
})
onUnmounted(() => window.removeEventListener('inspector-session-expired', sessionExpired))

async function login(): Promise<void> {
  busy.value = true
  errorMessage.value = ''
  try {
    const response = await authFetch('/api/auth/login', {
      method: 'POST', headers: { 'content-type': 'application/json' }, body: JSON.stringify({ password: password.value, remember: remember.value }),
    })
    if (!response.ok) { errorMessage.value = response.status === 429 ? '尝试次数过多，请稍后重试' : response.status === 503 ? '无法保存登录状态，请稍后重试' : '密码错误'; return }
    const result = await response.json() as { csrfToken: string }
    setSession(result.csrfToken)
    password.value = ''
    authenticated.value = true
  } catch (error) {
    console.error('登录请求失败', error)
    errorMessage.value = '无法连接管理服务，请重试'
  } finally {
    busy.value = false
  }
}

</script>

<template>
  <template v-if="ready && authenticated">
    <header class="app-header">
      <div class="app-header-inner">
        <router-link class="brand" :to="{ name: 'list' }" aria-label="SSEInspector 首页">
          <span class="brand-mark" aria-hidden="true"><i></i><i></i><i></i></span>
          <span>SSE<span class="brand-light">Inspector</span></span>
        </router-link>
        <nav class="app-nav" aria-label="主导航">
          <router-link :class="{ selected: route.name === 'list' || route.name === 'detail' }" :to="{ name: 'list' }">请求记录</router-link>
          <router-link :class="{ selected: route.name === 'settings' }" :to="{ name: 'settings' }">设置</router-link>
        </nav>
        <span class="app-product-label">API 流量观察</span>
      </div>
    </header>
    <router-view />
  </template>
  <main v-else-if="ready" class="login-page">
    <form v-if="authEnabled" class="login-card" @submit.prevent="login">
      <div class="login-brand"><span class="brand-mark" aria-hidden="true"><i></i><i></i><i></i></span><span>SSEInspector</span></div>
      <div><h1>登录管理页面</h1><p class="login-description">输入管理密码，继续查看请求和配置。</p></div>
      <label for="web-password">管理密码</label>
      <input id="web-password" v-model="password" type="password" autocomplete="current-password" autofocus required>
      <label class="remember-row"><input v-model="remember" type="checkbox"> 记住登录</label>
      <p v-if="insecureTransport" class="login-warning">当前连接未加密，密码和登录状态可能在传输途中被窃取。</p>
      <p v-if="errorMessage" class="login-error">{{ errorMessage }}</p>
      <button type="submit" :disabled="busy">登录</button>
    </form>
    <p v-else>{{ errorMessage }}</p>
  </main>
</template>

<style>
:root {
  --bg: #f0f2f5;
  --bg-card: #ffffff;
  --bg-inset: #f8f9fb;
  --text-primary: #1f2937;
  --text-secondary: #6b7280;
  --text-muted: #9ca3af;
  --accent: #6366f1;
  --accent-hover: #4f46e5;
  --success: #10b981;
  --warning: #f59e0b;
  --error: #ef4444;
  --border: #e5e7eb;
  --shadow-sm: 0 1px 2px rgba(0,0,0,.05);
  --shadow: 0 1px 3px rgba(0,0,0,.08), 0 1px 2px rgba(0,0,0,.06);
  --shadow-lg: 0 4px 6px rgba(0,0,0,.05), 0 2px 4px rgba(0,0,0,.04);
  --radius: 12px;
  --radius-sm: 8px;
  /* 等宽字体用于 ID、哈希、时间和代码。JetBrains Mono 以 OFL-1.1 授权，随构建产物分发。 */
  --font-mono: 'JetBrains Mono Variable', 'Cascadia Code', 'Consolas', 'Noto Sans SC Variable', monospace;
  /* 正文使用思源黑体（Noto Sans SC，OFL-1.1），中西文共用一套字形，混排时重心一致。系统字体只在字体加载前临时回退。 */
  --font-sans: 'Noto Sans SC Variable', 'Segoe UI', 'Microsoft YaHei UI', 'Microsoft YaHei', 'PingFang SC', system-ui, sans-serif;
}

* { margin: 0; padding: 0; box-sizing: border-box; }

body {
  background: var(--bg);
  color: var(--text-primary);
  font-family: var(--font-sans);
  font-size: 14px;
  line-height: 1.5;
  min-height: 100vh;
  /* 小字号下按灰度抗锯齿，避免中文笔画在 1.25 缩放时发虚。 */
  -webkit-font-smoothing: antialiased;
  text-rendering: optimizeLegibility;
}

button, input, select { font: inherit; }
button:focus-visible, input:focus-visible, select:focus-visible, summary:focus-visible, a:focus-visible { outline: 2px solid var(--accent); outline-offset: 2px; }
.app-header { background: #fff; border-bottom: 1px solid var(--border); }
.app-header-inner { width: min(100% - 64px, 1280px); min-height: 56px; margin: auto; display: flex; align-items: center; gap: 36px; }
.brand { display: inline-flex; align-items: center; gap: 11px; color: #111827; text-decoration: none; font-size: 17px; font-weight: 700; letter-spacing: 0; white-space: nowrap; }
.brand-light { font-weight: 500; }
.brand-mark { width: 29px; height: 29px; border-radius: 9px; background: #3730a3; display: flex; align-items: center; justify-content: center; gap: 3px; }
.brand-mark i { display: block; width: 3px; border-radius: 2px; background: #c7d2fe; height: 9px; }
.brand-mark i:nth-child(2) { height: 17px; }
.brand-mark i:nth-child(3) { height: 12px; }
.app-nav { display: flex; align-self: stretch; gap: 30px; }
.app-nav a { display: flex; align-items: center; color: var(--text-secondary); text-decoration: none; font-weight: 600; border-bottom: 2px solid transparent; }
.app-nav a.selected { color: var(--accent); border-color: var(--accent); }
.app-product-label { margin-left: auto; color: var(--text-muted); font-size: 12px; }
@media (max-width: 640px) { .app-header-inner { width: calc(100% - 32px); gap: 24px; } .app-nav { gap: 16px; } .app-product-label { display: none; } }

.login-page { min-height: 100vh; display: grid; place-items: center; padding: 24px; }
.login-card { width: min(400px, 100%); display: grid; gap: 16px; padding: 32px; background: var(--bg-card); border: 1px solid var(--border); border-radius: 14px; box-shadow: 0 18px 55px #1f29370c; }
.login-brand { display: flex; align-items: center; gap: 10px; margin-bottom: 8px; font-weight: 750; color: #111827; }
.login-card h1 { font-size: 18px; line-height: 1.3; letter-spacing: 0; }
.login-description { margin-top: 6px; color: var(--text-secondary); font-size: 13px; }
.login-card input { width: 100%; padding: 10px; border: 1px solid var(--border); border-radius: var(--radius-sm); }
.login-card .remember-row { display: flex; align-items: center; gap: 6px; }
.login-card .remember-row input { width: auto; }
.login-warning { color: #a15c00; }
.login-card button { padding: 10px; border: 0; border-radius: var(--radius-sm); background: var(--accent); color: white; cursor: pointer; }
.login-error { color: var(--error); }

/* ---- Badges ---- */

.badge {
  display: inline-block;
  padding: 3px 10px;
  border-radius: 12px;
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.02em;
}
.badge-ok { background: #d1fae5; color: #065f46; }
.badge-err { background: #fee2e2; color: #991b1b; }
.badge-warn { background: #fef3c7; color: #92400e; }
.badge-streaming { background: #e0e7ff; color: #3730a3; animation: pulse 1.5s ease-in-out infinite; }
.badge-openai { background: #e8f5e9; color: #2e7d32; }
.badge-anthropic { background: #fce4ec; color: #c62828; }
.badge-passthrough {
  background: #e5e7eb;
  color: #374151;
  border: 1px solid #d1d5db;
}

@keyframes pulse {
  0%,100% { opacity: 1; }
  50% { opacity: .6; }
}

/* ---- Detail meta (shared) ---- */

.kv {
  display: inline-block;
  padding: 2px 8px;
  border-radius: 5px;
  font-weight: 600;
  font-size: 12px;
  font-family: var(--font-mono);
}
.kv-model { background: #e0e7ff; color: #3730a3; border: 1px solid #c7d2fe; }
.kv-finish { background: #d1fae5; color: #065f46; border: 1px solid #a7f3d0; }
.kv-finish-stop { background: #d1fae5; color: #065f46; border-color: #a7f3d0; }
.kv-finish-length { background: #fee2e2; color: #991b1b; border-color: #fecaca; }
.kv-finish-tool_calls { background: #fef3c7; color: #92400e; border-color: #fde68a; }
.kv-finish-content_filter { background: #fee2e2; color: #991b1b; border-color: #fecaca; }

.kv-stop { background: #f3f4f6; color: #4b5563; border: 1px solid #d1d5db; }
.kv-stop-end_turn, .kv-stop-completed, .kv-stop-stop { background: #d1fae5; color: #065f46; border-color: #a7f3d0; }
.kv-stop-tool_use { background: #fef3c7; color: #92400e; border-color: #fde68a; }
.kv-stop-max_tokens { background: #fee2e2; color: #991b1b; border-color: #fecaca; }
.kv-stop-stop_sequence { background: #e5e7eb; color: #4b5563; border-color: #d1d5db; }

/* ---- Section Labels ---- */

.section-label {
  display: inline-block;
  font-size: 11px;
  text-transform: uppercase;
  letter-spacing: 0.07em;
  padding: 4px 10px;
  border-radius: 4px;
  margin-bottom: 8px;
  font-weight: 600;
}
</style>
