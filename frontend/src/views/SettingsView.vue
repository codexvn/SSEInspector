<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { onBeforeRouteLeave } from 'vue-router'
import { deleteRetentionArchive, fetchCredentials, fetchRetention, fetchRetentionTask, fetchRouting, retentionArchiveUrl, runRetention, saveCredentialAlias, saveRetention, saveRouting } from '../api'
import type { CompressionOptions, CredentialOption, RetentionArchiveEntry, RetentionConfig, RetentionTaskStatus, RoutingState, UpstreamRoute } from '../types'
import CompressionSettings from '../components/CompressionSettings.vue'
import ClientSyncClients from '../components/ClientSyncClients.vue'
import { formatBytes } from '../format'
import { formatErrorChain } from '../error'

const settingsTab = ref<'routing' | 'credentials' | 'storage' | 'sync'>('routing')
const syncTokenPending = ref(false)

function switchSettingsTab(tab: typeof settingsTab.value): void {
  if (settingsTab.value === 'sync' && tab !== 'sync' && syncTokenPending.value &&
      !window.confirm('令牌关闭后无法再次查看。确定离开吗？')) return
  if (settingsTab.value === 'sync' && tab !== 'sync') syncTokenPending.value = false
  settingsTab.value = tab
}

const loading = ref(true)
const error = ref('')
const saving = ref(false)
/** 保存失败的错误信息（含后端校验清单），展示后随下次保存清空 */
const saveErrors = ref<string[]>([])
const state = ref<RoutingState | null>(null)

/** 草稿：默认上游（空串表示不设默认）与规则数组，保存时整文档替换 */
const defaultUpstream = ref('')
const defaultUpstreamCompression = ref(false)
const defaultCompression = ref<CompressionOptions>(newCompressionDefaults())
const routes = ref<UpstreamRoute[]>([])
const loadedSnapshot = ref('')
const credentials = ref<CredentialOption[]>([])
const credentialError = ref('')
const credentialSaving = ref(false)
const credentialSnapshot = ref<Record<string, string>>({})
const credentialsDirty = computed(() => credentials.value.some(item => item.alias.trim() !== (credentialSnapshot.value[item.hash] ?? '')))

async function loadCredentials() {
  try {
    credentials.value = await fetchCredentials()
    credentialSnapshot.value = Object.fromEntries(credentials.value.map(item => [item.hash, item.alias]))
    credentialError.value = ''
  } catch (e) {
    credentialError.value = `凭据加载失败: ${formatErrorChain(e)}`
  }
}

/** 分别保存有变化的别名，失败时保留尚未保存的输入。 */
async function onSaveCredentials() {
  credentialSaving.value = true
  credentialError.value = ''
  try {
    for (const item of credentials.value) {
      const alias = item.alias.trim()
      if (alias === (credentialSnapshot.value[item.hash] ?? '')) continue
      await saveCredentialAlias(item.hash, alias)
      item.alias = alias
      credentialSnapshot.value[item.hash] = alias
    }
  } catch (e) {
    credentialError.value = `凭据别名保存失败: ${formatErrorChain(e)}`
  } finally {
    credentialSaving.value = false
  }
}

function serializeDraft(): string {
  return JSON.stringify({ defaultUpstream: defaultUpstream.value.trim() || null, defaultUpstreamCompression: defaultUpstreamCompression.value, defaultCompression: defaultCompression.value, routes: routes.value })
}

/**
 * 读取没有压缩字段的旧配置。旧版只有「上游使用 gzip」一个开关，按它还原响应编码；
 * 客户端未发送 Accept-Encoding 时，默认解压后返回。
 */
function emptyCompression(legacy = false): CompressionOptions {
  return { request: null, response: legacy ? ['gzip'] : [], returnCompressed: false }
}

/** 新建上游的默认值：默认与上游协商压缩响应，让下行流量在启用后即得到优化。 */
function newCompressionDefaults(): CompressionOptions {
  return { request: null, response: ['gzip', 'br', 'zstd'], returnCompressed: false }
}

function normalizeRoutes(items: UpstreamRoute[]): UpstreamRoute[] {
  return items.map(route => ({ ...route, compression: route.compression ? { ...route.compression, response: [...route.compression.response] } : emptyCompression(route.upstreamCompression) }))
}

const dirty = computed(() => serializeDraft() !== loadedSnapshot.value)

onBeforeRouteLeave(() => {
  if (syncTokenPending.value && !window.confirm('令牌关闭后无法再次查看。确定离开吗？')) return false
  if (!dirty.value && !credentialsDirty.value && !retentionDirty.value) return true
  return window.confirm('还有未保存的设置。离开后，这些修改将丢失，确定离开吗？')
})

/** CLI 显式传入 --upstream 时覆盖界面值，提示用户界面值当前不生效 */
const cliOverridden = computed(() =>
  state.value?.cliUpstream != null && state.value.cliUpstream !== state.value.persistedDefault,
)

onMounted(async () => {
  void loadCredentials()
  void refreshRetentionTask()
  retentionTaskTimer = setInterval(() => void refreshRetentionTask(), 3000)
  try {
    const loaded = await fetchRouting()
    state.value = loaded
    defaultUpstream.value = loaded.persistedDefault ?? ''
    defaultUpstreamCompression.value = loaded.defaultUpstreamCompression
    defaultCompression.value = loaded.defaultCompression ? { ...loaded.defaultCompression, response: [...loaded.defaultCompression.response] } : emptyCompression(loaded.defaultUpstreamCompression)
    routes.value = normalizeRoutes(loaded.routes)
    loadedSnapshot.value = serializeDraft()
  } catch (e) {
    error.value = `加载失败: ${formatErrorChain(e)}`
  } finally {
    loading.value = false
  }
  // 轮转状态独立加载：失败不阻塞分流配置的展示
  try {
    await refreshRetention()
  } catch (e) {
    retentionErrors.value = [`轮转状态加载失败: ${formatErrorChain(e)}`]
  }
})

onUnmounted(() => {
  if (retentionTaskTimer) clearInterval(retentionTaskTimer)
  if (archiveSearchTimer) clearTimeout(archiveSearchTimer)
})

function moveRoute(index: number, offset: -1 | 1): void {
  const target = index + offset
  if (target < 0 || target >= routes.value.length) return
  const [item] = routes.value.splice(index, 1)
  routes.value.splice(target, 0, item)
}

function removeRoute(index: number): void {
  routes.value.splice(index, 1)
}

const adding = ref({ name: '', prefix: '', upstream: '' })
const addError = ref('')

function addRoute(): void {
  const prefix = adding.value.prefix.trim()
  const upstream = adding.value.upstream.trim()
  if (!prefix || !upstream) {
    addError.value = '前缀与上游均为必填'
    return
  }
  const normalizedPrefix = prefix.startsWith('/') ? prefix.replace(/\/+$/, '') : `/${prefix.replace(/\/+$/, '')}`
  const normalizedForReservedPath = normalizedPrefix.toLowerCase()
  if (normalizedForReservedPath === '/client-sync' || normalizedForReservedPath.startsWith('/client-sync/')) {
    addError.value = '/client-sync 是客户端同步接口的保留前缀，不能用于普通上游路由'
    return
  }
  addError.value = ''
  routes.value.push({
    id: crypto.randomUUID(),
    name: adding.value.name.trim(),
    enabled: true,
    prefix,
    upstream,
    upstreamCompression: false,
    compression: newCompressionDefaults(),
  })
  adding.value = { name: '', prefix: '', upstream: '' }
}

async function onSave(): Promise<void> {
  saving.value = true
  saveErrors.value = []
  try {
    const saved = await saveRouting({
      defaultUpstream: defaultUpstream.value.trim() || null,
      defaultUpstreamCompression: defaultUpstreamCompression.value,
      defaultCompression: defaultCompression.value,
      routes: routes.value,
    })
    state.value = saved
    defaultUpstream.value = saved.persistedDefault ?? ''
    defaultUpstreamCompression.value = saved.defaultUpstreamCompression
    defaultCompression.value = saved.defaultCompression ? { ...saved.defaultCompression, response: [...saved.defaultCompression.response] } : emptyCompression(saved.defaultUpstreamCompression)
    routes.value = normalizeRoutes(saved.routes)
    loadedSnapshot.value = serializeDraft()
  } catch (e) {
    saveErrors.value = [formatErrorChain(e)]
  } finally {
    saving.value = false
  }
}

// ---- 数据轮转（独立于分流配置的保存与执行）----

const retention = ref<RetentionConfig>({ enabled: false, triggerCount: 0, keepCount: 0 })
const retentionTotal = ref(0)
const archives = ref<RetentionArchiveEntry[]>([])
const archivePage = ref(1)
const archiveTotal = ref(0)
const archiveSearch = ref('')
const archiveDeleting = ref('')
const ARCHIVE_PAGE_SIZE = 20
const archiveTotalPages = computed(() => Math.max(1, Math.ceil(archiveTotal.value / ARCHIVE_PAGE_SIZE)))
let archiveSearchTimer: ReturnType<typeof setTimeout> | undefined
let archiveRequestVersion = 0
const retentionSnapshot = ref('')
const retentionLoaded = ref(false)
const retentionSaving = ref(false)
const retentionErrors = ref<string[]>([])
const retentionRunning = ref(false)
const runResult = ref('')
const retentionTask = ref<RetentionTaskStatus>({ state: 'idle' })
let retentionTaskTimer: ReturnType<typeof setInterval> | undefined

async function refreshRetentionTask(): Promise<void> {
  try {
    const previous = retentionTask.value.state
    retentionTask.value = await fetchRetentionTask()
    if (previous === 'running' && retentionTask.value.state === 'completed') {
      await refreshArchives()
    }
  } catch (error) {
    retentionErrors.value = [`归档状态加载失败: ${formatErrorChain(error)}`]
  }
}

const retentionDirty = computed(() => JSON.stringify(retention.value) !== retentionSnapshot.value)
/** 当前生效的轮转设置来自已保存的配置，而不是表单草稿。 */
const savedRetention = computed<RetentionConfig | null>(() => retentionLoaded.value ? JSON.parse(retentionSnapshot.value) as RetentionConfig : null)
// 任一操作进行中互斥：立即轮转按磁盘上已保存的配置执行，保存未落盘时执行会用到旧值
const retentionBusy = computed(() => retentionSaving.value || retentionRunning.value || retentionTask.value.state === 'running')

/** 按本机历史数据库平均每条约 1 MiB 估算，分别对应约 10 GiB 和 5 GiB。 */
const RETENTION_DEFAULT_TRIGGER = 10000
const RETENTION_DEFAULT_KEEP = 5000
// 首次启用且未填阈值时预填默认值，避免面对空输入猜数字
watch(() => retention.value.enabled, (enabled) => {
  if (!enabled) return
  if (!retention.value.triggerCount) retention.value.triggerCount = RETENTION_DEFAULT_TRIGGER
  if (!retention.value.keepCount) retention.value.keepCount = RETENTION_DEFAULT_KEEP
})

async function refreshRetention(): Promise<void> {
  const version = ++archiveRequestVersion
  const loaded = await fetchRetention(archivePage.value, ARCHIVE_PAGE_SIZE, archiveSearch.value.trim())
  retention.value = { ...loaded.config }
  if (version === archiveRequestVersion) {
    retentionTotal.value = loaded.total
    archives.value = loaded.archives
    archiveTotal.value = loaded.archivesTotal
    archivePage.value = loaded.archivesPage
  }
  retentionSnapshot.value = JSON.stringify(retention.value)
  retentionLoaded.value = true
}

/** 翻页和搜索只刷新列表，避免覆盖尚未保存的轮转配置。 */
async function refreshArchives(): Promise<void> {
  const version = ++archiveRequestVersion
  try {
    const loaded = await fetchRetention(archivePage.value, ARCHIVE_PAGE_SIZE, archiveSearch.value.trim())
    if (version !== archiveRequestVersion) return
    retentionTotal.value = loaded.total
    archives.value = loaded.archives
    archiveTotal.value = loaded.archivesTotal
    archivePage.value = loaded.archivesPage
  } catch (error) {
    if (version === archiveRequestVersion) retentionErrors.value = [`归档列表加载失败: ${formatErrorChain(error)}`]
  }
}

function searchArchives(): void {
  if (archiveSearchTimer) clearTimeout(archiveSearchTimer)
  archiveSearchTimer = setTimeout(() => { archivePage.value = 1; void refreshArchives() }, 250)
}

function changeArchivePage(page: number): void {
  archivePage.value = page
  void refreshArchives()
}

async function deleteArchive(name: string): Promise<void> {
  if (!window.confirm(`确定删除归档文件 ${name} 吗？\n\n其中已归档的请求不会恢复到列表，删除后无法撤销。`)) return
  archiveDeleting.value = name
  try {
    await deleteRetentionArchive(name)
    await refreshArchives()
  } catch (error) {
    retentionErrors.value = [`归档删除失败: ${formatErrorChain(error)}`]
  } finally {
    archiveDeleting.value = ''
  }
}

async function onSaveRetention(): Promise<void> {
  retentionSaving.value = true
  retentionErrors.value = []
  try {
    const saved = await saveRetention({ ...retention.value })
    retention.value = { ...saved }
    retentionSnapshot.value = JSON.stringify(retention.value)
  } catch (e) {
    retentionErrors.value = [formatErrorChain(e)]
  } finally {
    retentionSaving.value = false
  }
}

async function onRunRetention(): Promise<void> {
  retentionRunning.value = true
  runResult.value = ''
  try {
    const result = await runRetention()
    if (result.started) {
      runResult.value = '后台归档已启动，任务状态会自动更新。'
      await refreshRetentionTask()
    } else if (result.rotated) {
      runResult.value = `已轮转：删除 ${result.deleted} 条并归档为 ${result.archivedFile}（剩余 ${result.total} 条）`
    } else if (result.enabled) {
      runResult.value = `本次未归档：当前 ${result.total} 条，可能尚未达到触发条件或没有已结束的可归档请求。`
    } else {
      runResult.value = '轮转未启用'
    }
  } catch (e) {
    runResult.value = `执行失败: ${formatErrorChain(e)}`
  } finally {
    retentionRunning.value = false
  }
  // 轮转已生效，刷新失败只提示、不覆盖执行结果
  try {
    await refreshRetention()
  } catch (e) {
    retentionErrors.value = [`轮转状态刷新失败: ${formatErrorChain(e)}`]
  }
}

function formatArchiveTime(iso: string): string {
  return new Date(iso).toLocaleString('zh-CN', { hour12: false })
}

async function downloadArchive(name: string): Promise<void> {
  try {
    const link = document.createElement('a')
    link.href = await retentionArchiveUrl(name)
    link.download = name
    link.click()
  } catch (error) {
    retentionErrors.value = [`下载失败: ${formatErrorChain(error)}`]
  }
}
</script>

<template>
  <div class="settings-page">
    <div class="settings-header">
      <div><div class="eyebrow">管理 <span>/</span> 设置</div><h1>设置</h1><p>管理上游路由、凭据、客户端和归档策略。</p></div>
      <div v-if="settingsTab === 'routing'" class="header-actions">
        <span v-if="dirty" class="dirty-hint">路由设置有未保存的修改</span>
        <button class="save-btn" :disabled="!dirty || saving" @click="onSave">{{ saving ? '保存中…' : '保存路由设置' }}</button>
      </div>
    </div>

    <div v-if="loading" class="placeholder">加载中…</div>
    <div v-else-if="error" class="placeholder error">{{ error }}</div>
    <template v-else>
      <div class="settings-layout">
      <nav class="settings-nav" aria-label="设置分类">
        <span class="nav-caption">设置分类</span>
        <button :class="{ active: settingsTab === 'routing' }" @click="switchSettingsTab('routing')">上游与路由 <i v-if="dirty"></i></button>
        <button :class="{ active: settingsTab === 'credentials' }" @click="switchSettingsTab('credentials')">凭据别名 <i v-if="credentialsDirty"></i></button>
        <button :class="{ active: settingsTab === 'sync' }" @click="switchSettingsTab('sync')">同步客户端</button>
        <button :class="{ active: settingsTab === 'storage' }" @click="switchSettingsTab('storage')">数据与归档 <i v-if="retentionDirty"></i></button>
      </nav>
      <div class="settings-content">
      <ClientSyncClients v-if="settingsTab === 'sync'" @token-pending="syncTokenPending = $event" />
      <section v-show="settingsTab === 'credentials'" class="card">
        <div class="section-label">凭据别名</div>
        <p class="hint">为已记录的凭据设置易于识别的名称。请求列表支持按密钥简写、哈希或别名筛选。</p>
        <div v-if="credentialError" class="error">{{ credentialError }}</div>
        <div v-if="credentials.length" class="table-scroll">
          <table class="routes-table">
            <thead><tr><th>密钥简写</th><th>SHA-256 哈希</th><th>别名</th></tr></thead>
            <tbody>
              <tr v-for="item in credentials" :key="item.hash">
                <td class="mono">{{ item.hint || '不可用' }}</td>
                <td class="mono">{{ item.hash }}</td>
                <td><input v-model="item.alias" class="text-input" maxlength="100" placeholder="未设置" /></td>
              </tr>
            </tbody>
          </table>
          <button class="save-btn" :disabled="!credentialsDirty || credentialSaving" @click="onSaveCredentials">{{ credentialSaving ? '保存中…' : '保存凭据别名' }}</button>
        </div>
        <p v-else class="hint">暂无已记录的凭据。</p>
      </section>

      <section v-show="settingsTab === 'routing'" class="card">
        <div class="section-label">默认上游</div>
        <p class="hint">
          未命中任何分流规则的请求转发到此地址；留空表示不设默认——此时未命中规则的请求会被拒绝（503）。
        </p>
        <div class="default-row">
          <input
            v-model="defaultUpstream"
            placeholder="如 http://127.0.0.1:8317（留空表示不设默认）"
            class="text-input"
            :disabled="cliOverridden"
          />
          <span v-if="cliOverridden" class="override-hint">
            CLI --upstream 已指定 {{ state?.cliUpstream }}，本次运行以此地址为准；压缩设置仍然生效。
          </span>
        </div>
        <CompressionSettings :options="defaultCompression" />
      </section>

      <section v-show="settingsTab === 'routing'" class="card">
        <div class="card-heading"><div><div class="section-label">分流规则</div><p class="hint">按顺序匹配请求路径，命中首条启用的规则后转发。</p></div><span class="count-pill">{{ routes.length }} 条规则</span></div>
        <details class="routing-help"><summary>了解匹配与转发规则</summary><ul class="hint rules-hint">
          <li>按顺序使用第一条已启用且路径前缀匹配的规则；例如 /v1 匹配 /v1/...，但不匹配 /v1foo。</li>
          <li>转发时会移除匹配的前缀；例如 /easytier/v1/models 会转发为 /v1/models。需要保留前缀时，可将其写入上游地址。</li>
          <li>上游地址须使用 HTTP 或 HTTPS，可以包含路径前缀。</li>
          <li>修改后点击「保存」，配置立即生效，无需重启。</li>
        </ul></details>
        <div v-if="routes.length > 0" class="route-list">
          <article v-for="(route, index) in routes" :key="route.id" class="route-card" :class="{ disabled: !route.enabled }">
            <div class="route-card-header">
              <div class="route-heading"><span class="route-number">{{ String(index + 1).padStart(2, '0') }}</span><strong>{{ route.name || route.prefix || '未命名规则' }}</strong><span class="route-state" :class="{ enabled: route.enabled }">{{ route.enabled ? '已启用' : '已停用' }}</span></div>
              <div class="route-actions">
                <label class="route-enabled"><input v-model="route.enabled" type="checkbox" />启用</label>
                <button class="mini-btn" :disabled="index === 0" title="上移" aria-label="上移规则" @click="moveRoute(index, -1)">↑</button>
                <button class="mini-btn" :disabled="index === routes.length - 1" title="下移" aria-label="下移规则" @click="moveRoute(index, 1)">↓</button>
                <button class="mini-btn danger" @click="removeRoute(index)">删除</button>
              </div>
            </div>
            <div class="route-fields">
              <label>名称 <input v-model="route.name" class="text-input" placeholder="可选" /></label>
              <label>路径前缀 <input v-model="route.prefix" class="text-input mono" placeholder="/v1/messages" /></label>
              <label class="upstream-field">上游地址 <input v-model="route.upstream" class="text-input mono" placeholder="http://host:port" /></label>
            </div>
            <details class="route-compression"><summary>压缩设置 <span>{{ route.compression?.request || '请求透传' }} · 响应 {{ route.compression?.response.length ? route.compression.response.join(' / ') : '不主动协商' }}</span></summary><CompressionSettings v-if="route.compression" :options="route.compression" /></details>
          </article>
        </div>
        <div v-else class="empty-rules">暂无规则。请求会使用默认上游；未配置默认上游时，请求会被拒绝。</div>

        <div class="add-row">
          <strong class="add-title">添加规则</strong>
          <label>名称 <input v-model="adding.name" class="text-input" placeholder="可选" /></label>
          <label>路径前缀 <input v-model="adding.prefix" class="text-input mono" placeholder="例如 /beta" /></label>
          <label class="add-upstream">上游地址 <input v-model="adding.upstream" class="text-input mono" placeholder="例如 http://host:port" /></label>
          <p class="hint add-hint">新规则默认与上游协商 gzip、br、zstd 压缩响应，添加后可在规则中调整。</p>
          <div class="add-actions"><span></span><button class="mini-btn" @click="addRoute">添加规则</button></div>
        </div>
        <div v-if="addError" class="error">{{ addError }}</div>
        <div class="route-save-bar"><span>{{ dirty ? '路由设置有未保存的修改' : '修改保存后立即生效' }}</span><button class="save-btn" :disabled="!dirty || saving" @click="onSave">{{ saving ? '保存中…' : '保存路由设置' }}</button></div>
      </section>

      <section v-show="settingsTab === 'storage'" class="card">
        <div class="section-label">数据轮转</div>
        <p class="hint">
          按数据量轮转：记录总数超过「触发阈值」时，先将已结束的最老请求及关联数据导出为 Parquet 归档，再删除这些请求。
          每次最多处理 5,000 条请求，并在原始数据约达到 2 GiB 时结束当前批次；单条超出时仍完整保存。后台每 60 秒检查一次，也可手动检查。
          启用时两个阈值必填，且保留量须小于触发阈值。
        </p>
        <p v-if="savedRetention && !savedRetention.enabled" class="warn-hint">当前未启用轮转，录制数据将持续累积（当前 {{ retentionTotal }} 条）。</p>

        <div class="retention-row">
          <label class="retention-toggle">
            <input v-model="retention.enabled" type="checkbox" />
            启用轮转
          </label>
          <label>触发阈值（请求数） <input v-model.number="retention.triggerCount" class="text-input mono num" type="number" min="1" placeholder="默认 10000" /></label>
          <label>保留量（请求数） <input v-model.number="retention.keepCount" class="text-input mono num" type="number" min="1" placeholder="默认 5000" /></label>
          <button class="save-btn retention-save" :disabled="!retentionLoaded || !retentionDirty || retentionBusy" @click="onSaveRetention">
            {{ retentionSaving ? '保存中…' : '保存轮转配置' }}
          </button>
          <button class="mini-btn" :disabled="retentionBusy" @click="onRunRetention">
            {{ retentionRunning ? '检查中…' : '立即检查' }}
          </button>
        </div>
        <div v-if="savedRetention?.enabled" class="hint">当前 {{ retentionTotal }} 条；已保存的策略在超过 {{ savedRetention.triggerCount }} 条时分批归档，目标保留 {{ savedRetention.keepCount }} 条。</div>
        <div class="hint">立即检查使用已保存的轮转配置；未达到触发条件且没有未完成的轮转任务时，不会启动归档。</div>
        <div v-if="retentionTask.state === 'running'" class="hint">后台归档进行中，录制和查询可以继续。</div>
        <div v-else-if="retentionTask.state === 'failed'" class="run-result run-result-error">后台归档失败：{{ retentionTask.error }}</div>
        <div v-else-if="retentionTask.state === 'completed'" class="hint">最近一次归档完成：{{ retentionTask.archivedFile }}，删除 {{ retentionTask.deleted }} 条。</div>
        <div v-if="runResult" class="run-result" :class="{ 'run-result-error': runResult.startsWith('执行失败') }">{{ runResult }}</div>
        <div v-if="retentionErrors.length > 0" class="save-errors">
          <div v-for="(message, index) in retentionErrors" :key="index">{{ message }}</div>
        </div>

        <input v-model="archiveSearch" class="text-input archive-search" maxlength="200" placeholder="搜索归档文件名" aria-label="搜索归档文件名" @input="searchArchives" />
        <table v-if="archives.length > 0" class="routes-table archives-table">
          <thead>
            <tr>
              <th title="文件名包含归档时间；parquet 为当前格式，json.gz 为旧格式，两者都可下载">归档文件</th>
              <th>大小</th>
              <th title="文件最后写入的时间">时间</th>
              <th class="col-op">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="entry in archives" :key="entry.name">
              <td class="mono">{{ entry.name }}</td>
              <td>{{ formatBytes(entry.size) }}</td>
              <td>{{ formatArchiveTime(entry.modifiedAt) }}</td>
              <td class="col-op">
                <button class="mini-btn download-link" @click="downloadArchive(entry.name)">下载</button>
                <button class="mini-btn danger" :disabled="!!archiveDeleting" @click="deleteArchive(entry.name)">{{ archiveDeleting === entry.name ? '删除中…' : '删除' }}</button>
              </td>
            </tr>
          </tbody>
        </table>
        <p v-else class="hint">{{ archiveSearch ? '没有匹配的归档文件。' : '暂无归档文件。' }}</p>
        <div class="archive-pagination">
          <span>共 {{ archiveTotal }} 个文件</span>
          <button class="mini-btn" :disabled="archivePage <= 1" @click="changeArchivePage(archivePage - 1)">上一页</button>
          <span>{{ archivePage }} / {{ archiveTotalPages }}</span>
          <button class="mini-btn" :disabled="archivePage >= archiveTotalPages" @click="changeArchivePage(archivePage + 1)">下一页</button>
        </div>
      </section>

      <div v-if="saveErrors.length > 0" class="save-errors">
        <div v-for="(message, index) in saveErrors" :key="index">{{ message }}</div>
      </div>
      </div>
      </div>
    </template>
  </div>
</template>

<style scoped>
.settings-page {
  max-width: 960px;
  margin: 0 auto;
  padding: 20px;
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.settings-header {
  display: flex;
  align-items: center;
  gap: 12px;
}
.settings-header h1 {
  font-size: 16px;
  font-weight: 600;
  color: var(--text-primary);
  margin: 0;
}

.back-btn {
  padding: 6px 12px;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--bg-card);
  color: var(--text-primary);
  font-size: 12px;
  cursor: pointer;
}
.back-btn:hover { border-color: var(--accent); color: var(--accent); }

.dirty-hint {
  color: var(--text-muted);
  font-size: 12px;
}

.save-btn {
  margin-left: auto;
  padding: 8px 22px;
  border: none;
  border-radius: var(--radius-sm);
  background: var(--accent);
  color: #fff;
  font-size: 12px;
  cursor: pointer;
}
.save-btn:disabled { opacity: 0.45; cursor: default; }

.card {
  background: var(--bg-card);
  border-radius: var(--radius);
  box-shadow: var(--shadow);
  padding: 16px 20px;
}

.hint {
  color: var(--text-muted);
  font-size: 12px;
  margin: 8px 0 12px;
  line-height: 1.6;
}
.rules-hint { padding-left: 1.4em; }
.rules-hint li + li { margin-top: 4px; }

.warn-hint {
  color: var(--warning);
  font-size: 12px;
  margin: 0 0 8px;
}

.retention-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
  margin-bottom: 8px;
}
.retention-row label {
  font-size: 12px;
  color: var(--text-primary);
  display: flex;
  align-items: center;
  gap: 6px;
  /* 空间不足时整个标签换行，标签文字不在输入框前折断 */
  white-space: nowrap;
}
.retention-toggle { cursor: pointer; }
.num { width: 130px; }

.run-result {
  font-size: 12px;
  color: var(--accent);
  margin: 8px 0;
}
.run-result-error { color: var(--error); }

.archives-table td { font-size: 12px; }
.download-link {
  text-decoration: none;
  display: inline-block;
}

.default-row {
  display: flex;
  align-items: center;
  gap: 12px;
  flex-wrap: wrap;
}
.default-row .text-input { flex: 1 1 300px; min-width: 0; }
.compression-toggle { display: inline-flex; align-items: center; gap: 6px; white-space: nowrap; font-size: 12px; }

.override-hint {
  color: var(--warning);
  font-size: 12px;
  flex: 1 1 100%;
}

.text-input {
  padding: 8px 12px;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  font-size: 12px;
  color: var(--text-primary);
  background: var(--bg);
  outline: none;
  width: 100%;
  box-sizing: border-box;
}
.text-input:focus { border-color: var(--accent); }
.text-input:disabled { opacity: 0.55; }
.mono { font-family: var(--font-mono); }

.routes-table {
  width: 100%;
  border-collapse: collapse;
  margin-bottom: 12px;
}
.table-scroll { overflow-x: auto; }
.table-scroll .routes-table { min-width: 720px; }
.routes-table th {
  text-align: left;
  font-size: 11px;
  font-weight: 600;
  color: var(--text-muted);
  padding: 6px 8px;
  border-bottom: 1px solid var(--border);
}
.routes-table td {
  padding: 6px 8px;
  border-bottom: 1px solid var(--border);
}
.routes-table tr.disabled td { opacity: 0.55; }
.col-order { width: 76px; white-space: nowrap; }
.col-enabled { width: 48px; text-align: center; }
.routes-table .col-compression { width: 72px; text-align: center; white-space: nowrap; }
.col-op { width: 60px; white-space: nowrap; }

.mini-btn {
  padding: 4px 10px;
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--bg);
  color: var(--text-primary);
  font-size: 12px;
  cursor: pointer;
}
.mini-btn:disabled { opacity: 0.4; cursor: default; }
.mini-btn.danger:hover { border-color: var(--error); color: var(--error); }
.archive-search { max-width: 300px; margin: 12px 0; }
.archive-pagination { display: flex; align-items: center; justify-content: center; gap: 12px; color: var(--text-muted); font-size: 12px; }
.archives-table .col-op .mini-btn + .mini-btn { margin-left: 6px; }

.empty-rules {
  color: var(--text-muted);
  font-size: 12px;
  padding: 12px 0;
}

.add-row {
  display: flex;
  gap: 8px;
  align-items: center;
  flex-wrap: wrap;
}
.add-row .text-input { flex: 1 1 160px; min-width: 0; }
.add-row .mini-btn { padding: 8px 14px; white-space: nowrap; }

.error {
  color: var(--error);
  font-size: 12px;
  margin-top: 8px;
}

.save-errors {
  background: var(--bg-card);
  border: 1px solid var(--error);
  border-radius: var(--radius);
  padding: 12px 16px;
  color: var(--error);
  font-size: 12px;
  line-height: 1.6;
}

.placeholder {
  color: var(--text-muted);
  padding: 40px;
  text-align: center;
  background: var(--bg-card);
  border-radius: var(--radius);
}
.placeholder.error { color: var(--error); }

.settings-page { width: min(100% - 80px, 1440px); max-width: none; padding: 28px 0; gap: 16px; }
.settings-header { align-items: flex-end; justify-content: space-between; }
.settings-header h1 { font-size: 22px; line-height: 1.3; letter-spacing: 0; margin: 4px 0 2px; }
.settings-header p { font-size: 13px; color: var(--text-secondary); }
.eyebrow { color: var(--text-muted); font-size: 12px; font-weight: 600; }
.eyebrow span { padding: 0 6px; color: #d1d5db; }
.header-actions { display: flex; align-items: center; gap: 16px; }
.settings-layout { display: grid; grid-template-columns: 180px minmax(0, 1fr); gap: 20px; align-items: start; }
.settings-nav { position: sticky; top: 24px; display: flex; flex-direction: column; gap: 4px; }
.nav-caption { padding: 10px 12px; color: var(--text-muted); font-size: 11px; font-weight: 700; letter-spacing: .05em; }
.settings-nav button { display: flex; align-items: center; justify-content: space-between; width: 100%; padding: 11px 12px; border: 0; border-radius: 8px; color: var(--text-secondary); background: transparent; text-align: left; font-size: 13px; font-weight: 600; cursor: pointer; }
.settings-nav button:hover { background: #f3f4f6; }
.settings-nav button.active { background: #e0e7ff; color: var(--accent); }
.settings-nav i { width: 7px; height: 7px; border-radius: 50%; background: #dc9a3a; }
.settings-content { min-width: 0; display: flex; flex-direction: column; gap: 16px; }
.card { padding: 20px; border: 1px solid var(--border); box-shadow: 0 4px 18px #1f293708; }
.card .section-label { padding: 0; margin-bottom: 6px; font-size: 16px; letter-spacing: 0; text-transform: none; color: var(--text-primary); }
.card .hint { line-height: 1.65; }
.save-btn { margin-left: 0; background: var(--accent); font-size: 13px; font-weight: 650; }
.save-btn:not(:disabled):hover { background: var(--accent-hover); }
.text-input { background: #fff; }
.text-input:focus { box-shadow: 0 0 0 3px #e0e7ff; }
.card-heading { display: flex; justify-content: space-between; gap: 20px; align-items: flex-start; }
.count-pill { border-radius: 20px; padding: 5px 10px; background: #f1f5f4; color: var(--text-secondary); font-size: 12px; white-space: nowrap; }
.routing-help { margin: 14px 0 18px; color: var(--text-secondary); font-size: 12px; }
.routing-help summary { cursor: pointer; color: var(--accent); font-weight: 600; }
.routing-help ul { padding-left: 18px; margin-top: 10px; }
.route-list { display: grid; gap: 12px; }
.route-card { padding: 17px; border: 1px solid var(--border); border-radius: 10px; background: #fbfcfc; }
.route-card.disabled { background: #f7f9f9; }
.route-card-header, .route-heading, .route-actions { display: flex; align-items: center; gap: 10px; }
.route-card-header { justify-content: space-between; flex-wrap: wrap; }
.route-heading { min-width: 0; }
.route-heading strong { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; font-size: 13px; }
.route-number { color: #9ca3af; font: 600 11px var(--font-mono); }
.route-state { color: #6b7280; background: #f3f4f6; border-radius: 20px; padding: 3px 8px; font-size: 11px; white-space: nowrap; }
.route-state.enabled { color: #3730a3; background: #e0e7ff; }
.route-actions { margin-left: auto; }
.route-enabled { display: inline-flex; align-items: center; gap: 5px; font-size: 12px; color: var(--text-secondary); }
.route-fields { display: grid; grid-template-columns: minmax(110px, .8fr) minmax(140px, 1fr) minmax(220px, 2fr); gap: 12px; margin-top: 16px; }
.route-fields label { min-width: 0; display: grid; gap: 6px; color: var(--text-secondary); font-size: 12px; font-weight: 600; }
.route-fields input { font-weight: 400; }
.route-compression { margin-top: 14px; border-top: 1px solid var(--border); padding-top: 11px; }
.route-compression summary { display: flex; gap: 12px; align-items: center; color: var(--text-primary); font-size: 12px; font-weight: 600; cursor: pointer; }
.route-compression summary::before { content: '›'; color: var(--accent); font-size: 16px; transform: rotate(0); }
.route-compression[open] summary::before { transform: rotate(90deg); }
.route-compression summary span { color: var(--text-muted); font-weight: 400; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.add-row { display: grid; grid-template-columns: minmax(110px, .8fr) minmax(140px, 1fr) minmax(220px, 2fr); margin-top: 18px; padding-top: 18px; border-top: 1px solid var(--border); align-items: end; gap: 12px; }
.add-title { grid-column: 1 / -1; font-size: 13px; }
.add-row > label { min-width: 0; display: grid; gap: 6px; color: var(--text-secondary); font-size: 12px; font-weight: 600; }
.add-row > label input { font-weight: 400; }
.add-actions { grid-column: 1 / -1; display: flex; align-items: center; justify-content: space-between; gap: 10px; }
.add-actions .mini-btn { white-space: nowrap; }
.add-hint { margin-top: 4px; }
.route-save-bar { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-top: 20px; padding-top: 18px; border-top: 1px solid var(--border); color: var(--text-muted); font-size: 12px; }
.routes-table td { overflow-wrap: anywhere; }
.retention-row { margin-top: 18px; }
@media (max-width: 900px) {
  .settings-page { width: calc(100% - 32px); padding-top: 25px; }
  .settings-layout { grid-template-columns: 1fr; gap: 16px; }
  .settings-nav { position: static; flex-direction: row; overflow-x: auto; }
  .settings-nav .nav-caption { display: none; }
  .settings-nav button { width: auto; flex: 0 0 auto; gap: 8px; white-space: nowrap; }
}
@media (max-width: 650px) {
  .settings-header { align-items: flex-start; flex-direction: column; gap: 14px; }
  .header-actions { width: 100%; justify-content: space-between; }
  .route-fields { grid-template-columns: 1fr 1fr; }
  .upstream-field { grid-column: 1 / -1; }
  .add-row { grid-template-columns: 1fr 1fr; }
  .add-upstream { grid-column: 1 / -1; }
  .card { padding: 18px; }
}
</style>
