<script setup lang="ts">
import { onMounted, ref, watch } from 'vue'
import { createSyncClient, fetchSyncClients, fetchSyncStatus, retrySyncClient, revokeSyncClient } from '../api'
import { formatErrorChain } from '../error'
import type { ClientSyncIdentity, ClientSyncStatus } from '../types'

const clients = ref<ClientSyncIdentity[]>([])
const statuses = ref<ClientSyncStatus[]>([])
const name = ref('')
const token = ref('')
const error = ref('')
const copied = ref(false)
const busy = ref(false)
const loading = ref(true)
const emit = defineEmits<{ 'token-pending': [value: boolean] }>()
watch(token, value => emit('token-pending', !!value))

onMounted(async () => {
  try {
    ;[clients.value, statuses.value] = await Promise.all([fetchSyncClients(), fetchSyncStatus()])
  } catch (cause) {
    error.value = `加载客户端失败：${formatErrorChain(cause)}`
  } finally {
    loading.value = false
  }
})

/** 状态来自服务端，不能代表客户端尚未发送的队列数量。 */
async function refreshStatus() {
  error.value = ''
  try {
    statuses.value = await fetchSyncStatus()
  } catch (cause) {
    error.value = `加载同步状态失败：${formatErrorChain(cause)}`
  }
}

function statusOf(clientId: string): ClientSyncStatus {
  return statuses.value.find(item => item.clientId === clientId) ?? { clientId, pending: 0, completed: 0, failed: 0 }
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
    await retrySyncClient(client.id)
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
        <thead><tr><th>名称</th><th>客户端 ID</th><th>等待完成或处理</th><th>已处理</th><th>处理失败</th><th>操作</th></tr></thead>
        <tbody>
          <tr v-for="client in clients" :key="client.id">
            <td>{{ client.name }}</td>
            <td class="mono">{{ client.id }}</td>
            <td>{{ statusOf(client.id).pending }}</td>
            <td>{{ statusOf(client.id).completed }}</td>
            <td>{{ statusOf(client.id).failed }}</td>
            <td>
              <button v-if="statusOf(client.id).failed" type="button" :disabled="busy" @click="retry(client)">重试处理</button>
              <button type="button" class="revoke" :disabled="busy" @click="revoke(client)">撤销</button>
            </td>
          </tr>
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
</style>
