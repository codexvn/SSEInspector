<script setup lang="ts">
import { onMounted, onUnmounted, ref, computed, watch } from 'vue'
import { useRouter } from 'vue-router'
import { useRequestsStore } from '../stores/requests'
import type { CredentialOption, RecordSummary } from '../types'
import Pagination from '../components/Pagination.vue'
import TokenSpeed from '../components/TokenSpeed.vue'
import { transportTag } from '../format'
import { fetchCredentials, fetchServerInfo } from '../api'
import { formatErrorChain } from '../error'

const store = useRequestsStore()
const router = useRouter()
const searchQuery = ref('')
const proxyPort = ref<number | null>(null)
const credentials = ref<CredentialOption[]>([])
const credentialQuery = ref('')
const credentialError = ref('')
const credentialMenu = ref<HTMLDetailsElement | null>(null)
const selectedCredential = computed(() => credentials.value.find(item => item.hash === store.credentialFilter))
const filteredCredentials = computed(() => {
  const query = credentialQuery.value.trim().toLowerCase()
  return credentials.value.filter(item => [item.hint, item.hash, item.alias].some(value => value.toLowerCase().includes(query)))
})

/** 每次展开时刷新选项，使新增请求和修改后的别名立即可见。 */
async function refreshCredentials() {
  try {
    credentials.value = await fetchCredentials()
    credentialError.value = ''
  } catch (error) {
    credentialError.value = `凭据加载失败: ${formatErrorChain(error)}`
  }
}

function onCredentialMenuToggle() {
  if (credentialMenu.value?.open) void refreshCredentials()
}

function selectCredential(hash: string | null) {
  credentialQuery.value = ''
  if (credentialMenu.value) credentialMenu.value.open = false
  void store.setCredentialFilter(hash)
}

/** 展开的透传连续分组 id（默认折叠） */
const expandedPassthroughGroups = ref(new Set<string>())

const filtered = computed(() => {
  const q = searchQuery.value.toLowerCase().trim()
  if (!q) return store.items
  return store.items.filter(r => {
    const hay = [r.id, r.model, r.preview, r.apiType, r.path, String(r.status), r.state, r.sessionId, r.sessionIdKey].join('\n').toLowerCase()
    return hay.includes(q)
  })
})

type ListRow =
  | { kind: 'record'; record: RecordSummary; nested?: boolean }
  | {
      kind: 'passthrough-group'
      id: string
      items: RecordSummary[]
      expanded: boolean
    }

/** 扫描连续透传 run（≥2 才成组），返回 [起点, 终点) 区间与组 id */
function scanPassthroughRuns(items: RecordSummary[]): Array<{ start: number; end: number; id: string }> {
  const runs: Array<{ start: number; end: number; id: string }> = []
  let i = 0
  while (i < items.length) {
    if (items[i].apiType !== 'passthrough') { i++; continue }
    let j = i + 1
    while (j < items.length && items[j].apiType === 'passthrough') j++
    if (j - i >= 2) {
      runs.push({ start: i, end: j, id: `${items[i].id}:${items[j - 1].id}:${j - i}` })
    }
    i = j
  }
  return runs
}

/** 将连续透传（≥2）收成分组；单条透传仍为普通行。 */
function groupConsecutivePassthrough(items: RecordSummary[], expanded: Set<string>): ListRow[] {
  const rows: ListRow[] = []
  const runsByStart = new Map(scanPassthroughRuns(items).map(run => [run.start, run]))
  let i = 0
  while (i < items.length) {
    const run = runsByStart.get(i)
    if (!run) {
      rows.push({ kind: 'record', record: items[i] })
      i++
      continue
    }
    const groupItems = items.slice(run.start, run.end)
    const isExpanded = expanded.has(run.id)
    rows.push({ kind: 'passthrough-group', id: run.id, items: groupItems, expanded: isExpanded })
    if (isExpanded) {
      for (const rec of groupItems) rows.push({ kind: 'record', record: rec, nested: true })
    }
    i = run.end
  }
  return rows
}

const listRows = computed(() => groupConsecutivePassthrough(filtered.value, expandedPassthroughGroups.value))

// 列表数据变化时清掉已不存在的 expanded id，避免 Set 无限涨
watch(filtered, (items) => {
  if (expandedPassthroughGroups.value.size === 0) return
  const valid = new Set(scanPassthroughRuns(items).map(run => run.id))
  const next = new Set<string>()
  for (const id of expandedPassthroughGroups.value) {
    if (valid.has(id)) next.add(id)
  }
  expandedPassthroughGroups.value = next
})

function togglePassthroughGroup(id: string) {
  const next = new Set(expandedPassthroughGroups.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  expandedPassthroughGroups.value = next
}

function groupPreview(items: RecordSummary[]): string {
  const paths = new Map<string, number>()
  for (const r of items) {
    const key = r.preview || `${r.path || ''}`.trim() || '(无预览)'
    paths.set(key, (paths.get(key) ?? 0) + 1)
  }
  const parts = [...paths.entries()]
    .sort((a, b) => b[1] - a[1])
    .slice(0, 3)
    .map(([text, n]) => (n > 1 ? `${text} ×${n}` : text))
  const more = paths.size > 3 ? ` 等 ${paths.size} 种` : ''
  return parts.join(' · ') + more
}

function groupTimeRange(items: RecordSummary[]): string {
  if (!items.length) return ''
  // 列表按时间 DESC：首条最新，末条最旧
  const newest = fmtTime(items[0].timestamp)
  const oldest = fmtTime(items[items.length - 1].timestamp)
  return newest === oldest ? newest : `${oldest} – ${newest}`
}

function groupStatusSummary(items: RecordSummary[]): string {
  let ok = 0
  let err = 0
  let streaming = 0
  for (const r of items) {
    if (r.state === 'streaming' || r.state === 'pending') streaming++
    else if (r.state === 'error' || r.status >= 400) err++
    else ok++
  }
  const parts: string[] = []
  if (ok) parts.push(`${ok} 成功`)
  if (err) parts.push(`${err} 错误`)
  if (streaming) parts.push(`${streaming} 进行中`)
  return parts.join(' · ') || `${items.length} 条`
}

const openaiCount = computed(() => store.counts.openai)
const anthropicCount = computed(() => store.counts.anthropic)
const passthroughCount = computed(() => store.counts.passthrough)
const streamingCount = computed(() => store.counts.streaming)
const errorCount = computed(() => store.counts.error)

function clearSessionFilter() {
  store.setSessionFilter(store.sessionFilter)
}

onMounted(() => {
  store.loadPage(1)
  void refreshCredentials()
  void fetchServerInfo().then(info => { proxyPort.value = info.proxyPort }).catch(error => {
    console.warn(`获取代理接入端口失败: ${formatErrorChain(error)}`)
  })
  // 列表每次 SSE 推送后重查统计，保证顶部计数实时准确
  store.onListUpdate = () => store.loadStats()
})

onUnmounted(() => {
  store.onListUpdate = null
})

function openDetail(id: string) {
  router.push({ name: 'detail', params: { id } })
}

/** 列表时间：完整日期到秒（毫秒按需求省略） */
function fmtTime(iso: string) {
  const d = new Date(iso)
  const p = (n: number) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`
}
function formatCacheHit(cache: number, total: number): string {
  if (!total) return '0%'
  return (cache / total * 100).toFixed(2) + '%'
}
</script>

<template>
  <div class="list-page">
    <div class="page-heading">
      <div>
        <div class="eyebrow">流量观察 <span>/</span> 请求记录</div>
        <h1>请求记录</h1>
        <p>查看代理请求、会话和响应状态。</p>
      </div>
      <div v-if="proxyPort !== null" class="connection-card">
        <span class="connection-dot"></span>
        <span>代理接入端口</span><strong>{{ proxyPort }}</strong>
      </div>
    </div>
    <div class="top-bar">
      <div class="stats">
        <button class="stat-filter" :class="{ active: store.activeFilter === 'all' }" @click="store.setFilter('all')">全部 <strong>{{ store.counts.total }}</strong></button>
        <button class="stat-filter" :class="{ active: store.activeFilter === 'openai' }" @click="store.setFilter('openai')">OpenAI <strong>{{ openaiCount }}</strong></button>
        <button class="stat-filter" :class="{ active: store.activeFilter === 'anthropic' }" @click="store.setFilter('anthropic')">Anthropic <strong>{{ anthropicCount }}</strong></button>
        <button class="stat-filter" :class="{ active: store.activeFilter === 'passthrough' }" @click="store.setFilter('passthrough')">透传 <strong>{{ passthroughCount }}</strong></button>
        <button class="stat-filter stat-streaming" :class="{ active: store.activeFilter === 'streaming' }" @click="store.setFilter('streaming')">进行中 <strong>{{ streamingCount }}</strong></button>
        <button class="stat-filter" :class="{ active: store.activeFilter === 'error' }" @click="store.setFilter('error')">错误 <strong>{{ errorCount }}</strong></button>
      </div>
      <div class="top-actions">
        <span v-if="store.sessionFilter" class="session-chip" :title="store.sessionFilter">
          <span class="session-chip-id">会话 {{ store.sessionFilter }}</span>
          <button class="session-chip-close" @click="clearSessionFilter" title="清除会话筛选">×</button>
        </span>
        <details ref="credentialMenu" class="credential-filter" @toggle="onCredentialMenuToggle">
          <summary>{{ selectedCredential?.alias || selectedCredential?.hint || (store.credentialFilter ? '已选择凭据' : '全部凭据') }}</summary>
          <div class="credential-menu">
            <input v-model="credentialQuery" class="search-input" placeholder="搜索密钥简写、哈希或别名" aria-label="搜索凭据" />
            <button type="button" class="credential-option" @click="selectCredential(null)">全部凭据</button>
            <button v-for="item in filteredCredentials" :key="item.hash" type="button" class="credential-option" @click="selectCredential(item.hash)">
              <span>Key：{{ item.hint || '不可用' }}</span>
              <span>Hash：{{ item.hash }}</span>
              <span>别名：{{ item.alias || '未设置' }}</span>
            </button>
            <p v-if="credentialError" class="credential-message">{{ credentialError }}</p>
            <p v-else-if="filteredCredentials.length === 0" class="credential-message">没有匹配的凭据</p>
          </div>
        </details>
        <input v-model="searchQuery" placeholder="筛选本页：ID、路径、模型、预览或会话" aria-label="筛选当前页请求" title="只筛选当前页，不搜索完整的请求体和响应体" class="search-input" />
      </div>
    </div>

    <div class="list-view">
      <div class="table-heading"><div><strong>请求列表</strong><span>按时间从近到远排列</span></div><span class="table-count">{{ searchQuery ? `本页匹配 ${filtered.length} 条 · ` : '' }}共 {{ store.total }} 条</span></div>
      <div class="table-scroll">
      <table v-if="listRows.length > 0">
        <colgroup>
          <col class="col-time" />
          <col class="col-api" />
          <col class="col-model" />
          <col class="col-status" />
          <col class="col-preview" />
          <col class="col-session" />
          <col class="col-duration" />
          <col class="col-cache" />
          <col class="col-speed" />
        </colgroup>
        <thead>
          <tr>
            <th>时间</th>
            <th>API</th>
            <th>模型</th>
            <th>状态</th>
            <th>预览</th>
            <th>会话</th>
            <th>耗时</th>
            <th title="缓存读取量占上游报告输入量的比例。只统计上游提供了用量数据的请求">缓存命中</th>
            <th title="根据上游报告的输出 token 数和耗时计算；上游未提供用量时显示为 -">速度</th>
          </tr>
        </thead>
        <tbody>
          <template v-for="row in listRows" :key="row.kind === 'record' ? row.record.id : row.id">
            <!-- 连续透传分组头 -->
            <tr
              v-if="row.kind === 'passthrough-group'"
              class="passthrough-group-row"
              :class="{ expanded: row.expanded }"
              tabindex="0"
              @click="togglePassthroughGroup(row.id)"
              @keydown.enter="togglePassthroughGroup(row.id)"
              @keydown.space.prevent="togglePassthroughGroup(row.id)"
            >
              <td class="cell-time group-time">{{ groupTimeRange(row.items) }}</td>
              <td class="cell-api">
                <span class="badge badge-passthrough">透传</span>
              </td>
              <td class="cell-model group-count">×{{ row.items.length }}</td>
              <td class="cell-status group-status">{{ groupStatusSummary(row.items) }}</td>
              <td class="cell-preview group-preview" :title="groupPreview(row.items)">
                <span class="group-chevron" aria-hidden="true">{{ row.expanded ? '▼' : '▶' }}</span>
                <span class="group-label">连续透传 {{ row.items.length }} 条</span>
                <span class="group-paths">{{ groupPreview(row.items) }}</span>
              </td>
              <td class="cell-session">-</td>
              <td class="cell-duration">-</td>
              <td class="cell-cache">-</td>
              <td class="cell-speed group-toggle">{{ row.expanded ? '收起' : '展开' }}</td>
            </tr>
            <!-- 普通记录 / 展开后的透传子行 -->
            <tr
              v-else
              :class="{ 'nested-passthrough': row.nested }"
              tabindex="0"
              @click="openDetail(row.record.id)"
              @keydown.enter="openDetail(row.record.id)"
            >
              <td class="cell-time">{{ fmtTime(row.record.timestamp) }}</td>
              <td class="cell-api">
                <span v-if="row.record.apiType === 'passthrough'" class="badge badge-passthrough">透传</span>
                <span v-else-if="row.record.apiType === 'anthropic'" class="badge badge-anthropic">Anthropic</span>
                <span v-else class="badge badge-openai">OpenAI</span>
                <span class="endpoint-tag" :title="transportTag(row.record) === 'WS' ? 'WebSocket 连接' : transportTag(row.record) === 'SSE' ? 'HTTP 流式响应' : 'HTTP 非流式响应'">{{ transportTag(row.record) }}</span>
              </td>
              <td class="cell-model" :title="row.record.apiType === 'passthrough' ? undefined : row.record.model">{{ row.record.apiType === 'passthrough' ? '-' : row.record.model }}</td>
              <td class="cell-status">
                <span v-if="row.record.state === 'pending'" class="badge badge-streaming">等待响应</span>
                <span v-else-if="row.record.state === 'streaming'" class="badge badge-streaming">传输中</span>
                <span v-else-if="row.record.status < 300" class="badge badge-ok">{{ row.record.status }}</span>
                <span v-else-if="row.record.status < 500" class="badge badge-warn">{{ row.record.status }}</span>
                <span v-else class="badge badge-err">{{ row.record.status }}</span>
              </td>
              <td class="cell-preview">
                <em v-if="row.record.state === 'pending'" style="color:var(--accent);margin-right:4px;">等待响应…</em>
                <em v-else-if="row.record.state === 'streaming'" style="color:var(--accent);margin-right:4px;">流式传输中…</em>
                <span v-else>{{ row.record.preview }}</span>
              </td>
              <td class="cell-session" :title="row.record.sessionId || undefined">
                <button
                  v-if="row.record.sessionId"
                  class="session-link"
                  type="button"
                  :class="{ active: store.sessionFilter === row.record.sessionId }"
                  @click.stop="store.setSessionFilter(row.record.sessionId)"
                >{{ row.record.sessionId }}</button>
                <span v-else>-</span>
              </td>
              <td class="cell-duration">
                <template v-if="row.record.state === 'streaming' || row.record.state === 'pending'">…</template>
                <template v-else>{{ row.record.durationMs }}ms</template>
              </td>
              <td class="cell-cache">
                <template v-if="row.record.state !== 'streaming' && row.record.apiReportedInput">
                  <span v-if="row.record.cacheRead" class="cache-hit" title="缓存读取 {{ row.record.cacheRead }} / 上游报告输入 {{ row.record.apiReportedInput }} token">{{ formatCacheHit(row.record.cacheRead, row.record.apiReportedInput) }}</span>
                  <span v-else class="cache-miss" title="上游报告了输入量，但缓存读取量为 0">未命中</span>
                </template>
                <template v-else>-</template>
              </td>
              <td class="cell-speed"><TokenSpeed :state="row.record.state" :output-tokens="row.record.outputTokens" :duration-ms="row.record.durationMs" :response-chars="row.record.responseChars" /></td>
            </tr>
          </template>
        </tbody>
      </table>
      </div>

      <div v-if="store.listError" class="list-error">
        <span>{{ store.listError }}</span>
        <button class="retry-btn" @click="store.loadPage(store.page)">重试</button>
      </div>

      <div v-else-if="listRows.length === 0" class="empty-state">
        {{ searchQuery || store.credentialFilter ? '无匹配请求' : (store.sessionFilter ? '当前会话无记录' : '暂无记录，发送请求到代理即可看到') }}
      </div>
    </div>

    <Pagination />
  </div>
</template>

<style scoped>
/* 与详情页同宽（1280px）：十列表格在更宽容器下只会拉长预览列行宽，统一上限更协调 */
.list-page { width: min(100% - 80px, 1280px); margin: 0 auto; padding: 28px 0; }

.top-bar {
  display: flex; justify-content: space-between; align-items: center;
  margin-bottom: 24px; padding: 20px 24px; flex-wrap: wrap; gap: 12px;
  background: var(--bg-card); border-radius: var(--radius); box-shadow: var(--shadow);
}
.stats { display: flex; gap: 8px; font-size: 0.82rem; color: var(--text-secondary); font-weight: 500; flex-wrap: wrap; }
.stat-filter {
  border: 1px solid transparent; border-radius: var(--radius-sm); background: transparent;
  padding: 5px 10px; color: var(--text-secondary); font: inherit; cursor: pointer; white-space: nowrap;
  transition: background .15s, border-color .15s, color .15s;
}
.stat-filter:hover { background: var(--bg-inset); border-color: var(--border); }
.stat-filter.active { background: #e0e7ff; border-color: #c7d2fe; color: #3730a3; }
.stat-streaming { color: var(--accent); }
.stat-hint { color: var(--text-muted); font-size: 0.7rem; }
.top-actions { display: flex; gap: 8px; align-items: center; margin-left: auto; }
.search-input {
  padding: 8px 14px; border: 1px solid var(--border); border-radius: var(--radius-sm);
  font-size: 0.84rem; font-family: var(--font-sans); width: 240px; outline: none;
  transition: border-color .15s; background: var(--bg); color: var(--text-primary);
}
.search-input:focus { border-color: var(--accent); }
.search-input::placeholder { color: var(--text-muted); }
.credential-filter { position: relative; }
.credential-filter summary { cursor: pointer; padding: 10px; border: 1px solid var(--border); border-radius: 6px; white-space: nowrap; }
.credential-menu { position: absolute; right: 0; z-index: 5; width: 420px; max-width: 90vw; max-height: 420px; overflow-y: auto; padding: 8px; background: var(--bg-card); border: 1px solid var(--border); border-radius: 6px; box-shadow: 0 4px 14px #0002; }
.credential-menu .search-input { width: 100%; box-sizing: border-box; }
.credential-option { display: block; width: 100%; padding: 8px; text-align: left; border: 0; border-bottom: 1px solid var(--border); background: transparent; color: inherit; cursor: pointer; }
.credential-option span { display: block; overflow-wrap: anywhere; }
.credential-option:hover { background: var(--bg-hover, #f2f4fa); }
.credential-message { color: var(--text-muted); padding: 8px; }

.settings-btn {
  padding: 8px 14px; border: 1px solid var(--border); border-radius: var(--radius-sm);
  font-size: 0.84rem; background: var(--bg-card); color: var(--text-primary);  cursor: pointer; transition: border-color .15s, color .15s; white-space: nowrap;
}
.settings-btn:hover { border-color: var(--accent); color: var(--accent); }

.proxy-hint { margin: 0 0 12px; color: var(--text-secondary); font-size: 0.84rem; }
.proxy-hint strong { color: var(--text-primary); font-family: var(--font-mono); }

.list-view {
  background: var(--bg-card); border-radius: var(--radius); box-shadow: var(--shadow); overflow: hidden;
}

table { width: 100%; border-collapse: collapse; table-layout: fixed; }
/* 13.5% ≈ 173px，容纳 yyyy-MM-dd HH:mm:ss（19 等宽字符约 142px）单行 */
.col-time { width: 13.5%; }
/* API 列只放徽章 + 传输标签 */
.col-api { width: 10.5%; }
.col-model { width: 10%; }
.col-status { width: 6%; }
.col-preview { width: 28.5%; }
.col-session { width: 8.5%; }
.col-duration { width: 6.5%; }
.col-cache { width: 6.5%; }
.col-speed { width: 10%; }
thead { background: var(--bg-inset); border-bottom: 1px solid var(--border); }
th {
  text-align: center; padding: 11px 10px; font-size: 0.75rem;
  font-weight: 600; text-transform: uppercase; letter-spacing: 0.06em;
  color: var(--text-secondary); white-space: nowrap;
}
td { padding: 12px 10px; font-size: 0.84rem; border-bottom: 1px solid var(--border); }
tbody tr { cursor: pointer; transition: background .12s; }
tbody tr:hover { background: #f5f6ff; }
tbody tr:last-child td { border-bottom: none; }

.cell-time { white-space: nowrap; color: var(--text-secondary); font-family: var(--font-mono); font-size: 0.78rem; text-align: center; }
.cell-model { overflow-wrap: anywhere; font-weight: 500; text-align: center; }
.cell-api { font-size: 0.75rem; text-align: center; white-space: nowrap; }
/* 协议徽章 + 传输标签（SSE/WS/JSON）同行居中，标签与徽章留一点间距 */
.cell-api .endpoint-tag { margin-left: 5px; }
.endpoint-tag {
  flex-shrink: 0; padding: 1px 6px; border-radius: var(--radius-sm);
  font-family: var(--font-mono); font-size: 0.68rem; font-weight: 600;
  color: var(--accent); border: 1px solid var(--accent); line-height: 1.4;
}
.cell-status { white-space: nowrap; text-align: center; }
.cell-preview { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; color: var(--text-secondary); }
.cell-session { white-space: nowrap; font-family: var(--font-mono); font-size: 0.76rem; color: var(--text-muted); text-align: center; }
/* 只通过样式缩略会话 ID，筛选值和提示仍使用完整 ID。 */
.session-link, .session-chip-id { min-width: 0; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.session-link {
  max-width: 100%; vertical-align: middle; cursor: pointer; padding: 2px 6px; border: none;
  color: inherit; font: inherit; background: transparent; border-radius: var(--radius-sm);
  transition: background .15s, color .15s;
}
.session-link:hover { background: var(--bg-inset); color: var(--text-secondary); }
.session-link.active { background: #e1f4ee; color: #087f6a; }
.session-chip {
  display: inline-flex; align-items: center; gap: 6px; padding: 5px 10px;
  border-radius: var(--radius-sm); background: #e1f4ee; color: #087f6a;
  font-size: 0.78rem; font-family: var(--font-mono); white-space: nowrap;
  max-width: 240px; min-width: 0;
}
.session-chip-close {
  flex-shrink: 0; border: none; background: transparent; color: #087f6a; cursor: pointer;
  font-size: 0.95rem; line-height: 1; padding: 0; margin-left: 2px;
}
.session-chip-close:hover { color: #1e1b4b; }
/* 数值列右对齐：耗时/缓存/速度按数量级纵向可比 */
.cell-duration { white-space: nowrap; color: var(--text-secondary); font-family: var(--font-mono); font-size: 0.78rem; text-align: right; }
.cell-cache { white-space: nowrap; font-size: 0.78rem; text-align: right; }
.cell-speed { white-space: nowrap; font-size: 0.78rem; color: var(--text-secondary); font-family: var(--font-mono); text-align: right; }
.cache-hit { color: var(--success); font-weight: 600; }
.cache-miss { color: var(--text-muted); }

/* 连续透传分组 */
.passthrough-group-row {
  background: #f8fafc;
}
.passthrough-group-row:hover { background: #eef2ff; }
.passthrough-group-row.expanded { background: #eef2ff; }
.group-chevron {
  display: inline-block;
  width: 1em;
  color: var(--text-muted);
  font-size: 0.7rem;
  margin-right: 6px;
}
.group-label {
  font-weight: 600;
  color: #374151;
  margin-right: 8px;
}
.group-paths {
  color: var(--text-muted);
  font-size: 0.8rem;
}
.group-count {
  font-family: var(--font-mono);
  font-weight: 600;
  color: #4b5563;
}
.group-status {
  font-size: 0.72rem;
  color: var(--text-muted);
  white-space: normal;
  line-height: 1.3;
}
.group-time {
  font-size: 0.72rem;
  white-space: normal;
  line-height: 1.35;
}
.group-toggle {
  font-size: 0.75rem;
  color: #4338ca;
  font-weight: 600;
}
.nested-passthrough td {
  background: #fafbff;
}
.nested-passthrough .cell-time {
  padding-left: 18px;
}
.nested-passthrough .cell-preview {
  padding-left: 14px;
  border-left: 2px solid #c7d2fe;
}

.empty-state { text-align: center; padding: 64px 20px; color: var(--text-muted); font-size: 0.95rem; }

/* 列表加载失败：与空态区分，提供重试 */
.list-error {
  display: flex; align-items: center; justify-content: center; gap: 12px;
  padding: 48px 20px; color: var(--error); font-size: 0.88rem;
}
.retry-btn {
  padding: 6px 14px; border: 1px solid var(--error); border-radius: var(--radius-sm);
  background: transparent; color: var(--error); font-size: 0.8rem; cursor: pointer;
}
.retry-btn:hover { background: var(--error); color: #fff; }

@media (max-width: 768px) {
  .list-page { width: calc(100% - 24px); }
  .top-bar { flex-wrap: wrap; gap: 12px; }
  .cell-preview { max-width: 120px; }
  .cell-model { max-width: 80px; }
}

.list-page { width: min(100% - 64px, 1600px); padding: 34px 0 48px; }
.page-heading { display: flex; align-items: flex-end; justify-content: space-between; gap: 20px; margin-bottom: 28px; }
.page-heading h1 { font-size: 27px; line-height: 1.25; letter-spacing: -.035em; margin: 7px 0 5px; }
.page-heading p { color: var(--text-secondary); font-size: 13px; }
.eyebrow { color: var(--text-muted); font-size: 12px; font-weight: 600; }
.eyebrow span { padding: 0 6px; color: #b7c2c6; }
.connection-card { display: flex; align-items: center; gap: 9px; padding: 9px 13px; background: #fff; border: 1px solid var(--border); border-radius: 9px; color: var(--text-secondary); font-size: 12px; white-space: nowrap; }
.connection-card strong { color: var(--text-primary); font-family: var(--font-mono); font-size: 12px; }
.connection-dot { width: 7px; height: 7px; border-radius: 50%; background: #21a17e; box-shadow: 0 0 0 3px #e3f5ef; }
.top-bar { align-items: stretch; gap: 16px; padding: 0; margin-bottom: 16px; background: transparent; box-shadow: none; }
.stats { gap: 5px; align-items: center; }
.stat-filter { display: flex; align-items: center; gap: 7px; padding: 8px 11px; color: #61717c; }
.stat-filter strong { font-size: 11px; color: inherit; opacity: .8; font-weight: 650; }
.stat-filter.active { color: #087f6a; background: #e3f3ed; border-color: #cce9df; }
.top-actions { flex-wrap: wrap; }
.search-input { width: 285px; background: #fff; }
.credential-filter summary { background: #fff; padding: 8px 12px; }
.credential-menu { border-radius: 10px; box-shadow: 0 16px 35px #152d2620; }
.credential-option { border-radius: 7px; padding: 10px; }
.list-view { border: 1px solid var(--border); box-shadow: 0 4px 18px #1c383208; }
.table-heading { display: flex; justify-content: space-between; align-items: center; padding: 19px 22px; }
.table-heading strong { font-size: 14px; }
.table-heading div { display: flex; align-items: center; gap: 12px; }
.table-heading div span, .table-count { color: var(--text-muted); font-size: 12px; }
.table-scroll { overflow-x: auto; }
table { min-width: 1060px; }
th { text-align: left; font-size: 11px; letter-spacing: .025em; padding: 11px 14px; }
td { padding: 14px; }
tbody tr:hover { background: #f4faf7; }
tbody tr:focus-visible { outline: 2px solid var(--accent); outline-offset: -2px; }
.cell-time, .cell-model, .cell-api, .cell-status, .cell-session { text-align: left; }
.cell-model { overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.endpoint-tag { color: #61777a; border-color: #cbdcda; }
.passthrough-group-row.expanded, .passthrough-group-row:hover { background: #f1f8f5; }
@media (max-width: 768px) {
  .list-page { width: calc(100% - 32px); padding-top: 25px; }
  .page-heading { align-items: flex-start; flex-direction: column; }
  .top-actions { margin-left: 0; width: 100%; }
  .top-actions > .search-input { flex: 1 1 220px; width: 100%; }
  .table-heading div span { display: none; }
}
</style>
