<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { createSyncClient, fetchSyncClients, fetchSyncFailures, fetchSyncStatus, retrySyncClient, revokeSyncClient } from '../api'
import { formatErrorChain } from '../error'
import type { ClientSyncFailure, ClientSyncIdentity, ClientSyncStatus } from '../types'

const clients = ref<ClientSyncIdentity[]>([])
const statuses = ref<ClientSyncStatus[]>([])
const failures = ref<Record<string, ClientSyncFailure[]>>({})
const name = ref('')
const token = ref('')
const error = ref('')
const copied = ref(false)
const busy = ref(false)
const loading = ref(true)
const expanded = ref<string | null>(null)
/** 页面打开期间用到的当前时间，用于计算“最近联系”的相对时长。 */
const now = ref(Date.now())
let refreshTimer: ReturnType<typeof setInterval> | undefined
/** 与服务端 CLIENT_SYNC_ONLINE_WINDOW_MS 一致；超过该时长没有心跳或上报即显示为离线。 */
const ONLINE_WINDOW_MS = 90_000
const emit = defineEmits<{ 'token-pending': [value: boolean] }>()
watch(token, value => emit('token-pending', !!value))

const onlineClientIds = computed(() => new Set(
  statuses.value.filter(item => item.lastSeenAt !== null && now.value - item.lastSeenAt <= ONLINE_WINDOW_MS).map(item => item.clientId),
))

onMounted(async () => {
  try {
    ;[clients.value, statuses.value] = await Promise.all([fetchSyncClients(), fetchSyncStatus()])
  } catch (cause) {
    error.value = `加载客户端失败：${formatErrorChain(cause)}`
  } finally {
    loading.value = false
  }
  refreshTimer = setInterval(() => {
    now.value = Date.now()
    if (document.visibilityState === 'visible') void refreshStatus()
  }, 15000)
})

onBeforeUnmount(() => {
  if (refreshTimer) clearInterval(refreshTimer)
})

/** 相对时长只做展示，不用于任何判定；判定统一使用服务端时间戳与固定窗口。 */
function formatSince(timestamp: number | null): string {
  if (timestamp === null) return '从未联系'
  const seconds = Math.max(0, Math.round((now.value - timestamp) / 1000))
  if (seconds < 60) return `${seconds} 秒前`
  const minutes = Math.round(seconds / 60)
  if (minutes < 60) return `${minutes} 分钟前`
  const hours = Math.round(minutes / 60)
  if (hours < 24) return `${hours} 小时前`
  return `${Math.round(hours / 24)} 天前`
}

/** 状态来自服务端，不能代表客户端尚未发送的队列数量。 */
async function refreshStatus() {
  error.value = ''
  try {
    statuses.value = await fetchSyncStatus()
    await Promise.all(clients.value
      .filter(client => statusOf(client.id).failed > 0)
      .map(async client => { failures.value[client.id] = await fetchSyncFailures(client.id) }))
  } catch (cause) {
    error.value = `加载同步状态失败：${formatErrorChain(cause)}`
  }
}

function statusOf(clientId: string): ClientSyncStatus {
  return statuses.value.find(item => item.clientId === clientId) ?? { clientId, pending: 0, completed: 0, failed: 0, lastSeenAt: null }
}

async function toggleFailures(clientId: string) {
  if (expanded.value === clientId) {
    expanded.value = null
    return
  }
  if (!failures.value[clientId]) {
    try {
      failures.value[clientId] = await fetchSyncFailures(clientId)
    } catch (cause) {
      error.value = `加载失败原因失败：${formatErrorChain(cause)}`
      return
    }
  }
  expanded.value = clientId
}

/** 新令牌只展示一次，列表接口不会返回已保存的令牌。 */
async function createClient() {
  if (!name.value.trim() || busy.value || token.value) return
  busy.value = true
  error.value = ''
  try {
    const result = await createSyncClient(name.value.trim())
    clients.value.push(result.client)
    token.value = result.token
    copied.value = false
    name.value = ''
  } catch (cause) {
    error.value = `创建客户端失败：${formatErrorChain(cause)}`
  } finally {
    busy.value = false
  }
}

async function copyToken() {
  try {
    await navigator.clipboard.writeText(token.value)
    copied.value = true
  } catch {
    error.value = '无法使用剪贴板，请手动选择并复制令牌。'
  }
}

async function revoke(client: ClientSyncIdentity) {
  if (!window.confirm(`确定撤销“${client.name}”的同步权限吗？该客户端将无法继续上报。`)) return
  busy.value = true
  error.value = ''
  try {
    await revokeSyncClient(client.id)
    clients.value = clients.value.filter(item => item.id !== client.id)
  } catch (cause) {
    error.value = `撤销失败：${formatErrorChain(cause)}`
  } finally {
    busy.value = false
  }
}

async function retry(client: ClientSyncIdentity) {
  busy.value = true
  error.value = ''
  try {
    const count = await retrySyncClient(client.id)
    if (expanded.value === client.id) expanded.value = null
    delete failures.value[client.id]
    error.value = count > 0 ? `已重新提交 ${count} 条失败记录。` : ''
    await refreshStatus()
  } catch (cause) {
    error.value = `重试失败：${formatErrorChain(cause)}`
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <section class="sync-card">
    <h2>同步客户端</h2>
    <p class="hint">为客户端创建独立的上报令牌。撤销后不会删除已接收的数据。上报并处理成功的直连请求会显示在请求列表中。</p>
    <p class="hint">状态仅统计服务端已接收的请求，不包含客户端本地尚未发送的数据。</p>
    <form class="create-row" @submit.prevent="createClient">
      <label for="sync-client-name">客户端名称</label>
      <div class="create-controls">
        <input id="sync-client-name" v-model="name" type="text" placeholder="例如：工作电脑" />
        <button type="submit" :disabled="busy || !!token || !name.trim()">创建客户端</button>
      </div>
    </form>
    <div v-if="token" class="token-panel" role="status">
      <strong>请立即复制令牌</strong>
      <p>关闭此提示或离开页面后，将无法再次查看。请将令牌保存到客户端配置中。</p>
      <div class="token-controls">
        <input :value="token" type="text" readonly aria-label="客户端同步令牌" @focus="($event.target as HTMLInputElement).select()" />
        <button type="button" @click="copyToken">{{ copied ? '已复制' : '复制' }}</button>
        <button type="button" @click="token = ''">关闭</button>
      </div>
    </div>
    <p v-if="error" class="error" role="alert">{{ error }}</p>
    <p v-if="loading" class="hint">正在加载客户端…</p>
    <p v-else-if="!clients.length" class="hint">暂无同步客户端。</p>
    <div v-else class="table-wrap">
      <table>
        <thead><tr><th>名称</th><th>状态</th><th>客户端 ID</th><th>等待完成或处理</th><th>已处理</th><th>处理失败</th><th>操作</th></tr></thead>
        <tbody>
          <template v-for="client in clients" :key="client.id">
          <tr>
            <td>{{ client.name }}</td>
            <td>
              <span v-if="onlineClientIds.has(client.id)" class="presence online"><i aria-hidden="true"></i>在线</span>
              <span v-else class="presence offline" :title="`最近联系：${formatSince(statusOf(client.id).lastSeenAt)}`">
                <i aria-hidden="true"></i>{{ statusOf(client.id).lastSeenAt === null ? '未联系' : '离线' }}
              </span>
              <span class="since">{{ formatSince(statusOf(client.id).lastSeenAt) }}</span>
            </td>
            <td class="mono">{{ client.id }}</td>
            <td>{{ statusOf(client.id).pending }}</td>
            <td>{{ statusOf(client.id).completed }}</td>
            <td>
              <button v-if="statusOf(client.id).failed" type="button" class="link" :aria-expanded="expanded === client.id" @click="toggleFailures(client.id)">
                {{ statusOf(client.id).failed }} 条
              </button>
              <template v-else>0</template>
            </td>
            <td>
              <button v-if="statusOf(client.id).failed" type="button" :disabled="busy" @click="retry(client)">重试处理</button>
              <button type="button" class="revoke" :disabled="busy" @click="revoke(client)">撤销</button>
            </td>
          </tr>
          <tr v-if="expanded === client.id" class="failure-row">
            <td colspan="7">
              <ul v-if="failures[client.id]?.length" class="failure-list">
                <li v-for="item in failures[client.id]" :key="item.requestId">
                  <span class="mono">{{ item.requestId.slice(0, 8) }}</span>
                  <span>{{ item.error }}</span>
                  <span v-if="item.failedAt" class="since">{{ new Date(item.failedAt).toLocaleString() }}</span>
                </li>
              </ul>
              <p v-else class="hint">没有失败的记录。</p>
            </td>
          </tr>
          </template>
        </tbody>
      </table>
      <button type="button" @click="refreshStatus">刷新状态</button>
    </div>
  </section>
</template>

<style scoped>
.sync-card { padding: 20px; border: 1px solid var(--border); border-radius: var(--radius); background: var(--bg-card); box-shadow: 0 4px 18px #1f293708; }
h2 { margin: 0; color: var(--text-primary); font-size: 16px; }
.hint, .token-panel p { color: var(--text-secondary); font-size: 13px; line-height: 1.6; }
.create-row { margin: 20px 0; }
label { display: block; margin-bottom: 6px; color: var(--text-secondary); font-size: 12px; font-weight: 600; }
.create-controls, .token-controls { display: flex; flex-wrap: wrap; gap: 8px; }
input { min-width: 0; padding: 9px 12px; border: 1px solid var(--border); border-radius: 7px; color: var(--text-primary); background: #fff; }
.create-controls input { flex: 1 1 220px; max-width: 420px; }
button { padding: 9px 14px; border: 1px solid var(--border); border-radius: 7px; color: var(--text-primary); background: var(--bg-card); cursor: pointer; }
button:disabled { opacity: .5; cursor: default; }
.create-controls button { border-color: var(--accent); background: var(--accent); color: #fff; }
.token-panel { margin: 18px 0; padding: 14px; border: 1px solid #c7d2fe; border-radius: 8px; background: #eef2ff; }
.token-panel strong { font-size: 13px; }
.token-controls input { flex: 1 1 280px; font-family: var(--font-mono); }
.table-wrap { overflow-x: auto; }
table { width: 100%; border-collapse: collapse; text-align: left; font-size: 13px; }
th, td { padding: 12px 8px; border-bottom: 1px solid var(--border); }
th { color: var(--text-muted); }
.mono { font-family: var(--font-mono); overflow-wrap: anywhere; }
.revoke:hover { border-color: var(--error); color: var(--error); }
td button + button { margin-left: 8px; }
.error { color: var(--error); font-size: 13px; }
.presence { display: inline-flex; align-items: center; gap: 5px; white-space: nowrap; font-size: 12px; }
.presence i { width: 8px; height: 8px; border-radius: 50%; background: var(--text-muted); }
.presence.online { color: #15803d; }
.presence.online i { background: #22c55e; }
.presence.offline { color: var(--text-secondary); }
.since { display: block; margin-top: 2px; color: var(--text-muted); font-size: 12px; white-space: nowrap; }
.link { padding: 0; border: 0; background: none; color: var(--accent); text-decoration: underline; cursor: pointer; font-size: 13px; }
.failure-row td { background: var(--bg-secondary, #f8fafc); padding: 10px 16px; }
.failure-list { margin: 0; padding: 0; list-style: none; display: grid; gap: 6px; font-size: 13px; }
.failure-list li { display: flex; flex-wrap: wrap; gap: 12px; align-items: baseline; }
.failure-list li > span:nth-child(2) { flex: 1 1 240px; }
</style>
