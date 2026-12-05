<script setup lang="ts">
import { ref, shallowRef, watch, onMounted, onUnmounted, computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { useRequestsStore } from '../stores/requests'
import type { RecordedRequest, GlobalNeighbors } from '../types'
import { ApiEndpoint } from '../types'
import { formatBytes, transportTag } from '../format'
import { formatErrorChain } from '../error'
import { fetchPrev, fetchNext, fetchNeighbors } from '../api'
import type { RequestContextAnalysis } from '../context-composition'
import { buildResponseCards } from '../response-flow'
import HeadersViewer from '../components/HeadersViewer.vue'
import BodyInspector from '../components/BodyInspector.vue'
import ToolCallCard from '../components/ToolCallCard.vue'
import ToolCallResultCard from '../components/ToolCallResultCard.vue'
import MediaBlockCard from '../components/MediaBlockCard.vue'
import { getHeaderValue } from '../body-presentation'
import StreamLive from '../components/StreamLive.vue'
import TokenSpeed from '../components/TokenSpeed.vue'
import TimingWaterfall from '../components/TimingWaterfall.vue'
import DiffViewer from '../components/DiffViewer.vue'
import MessageFlow from '../components/MessageFlow.vue'
import UserMessageCard from '../components/UserMessageCard.vue'
import AssistantTextCard from '../components/AssistantTextCard.vue'
import AssistantThinkingCard from '../components/AssistantThinkingCard.vue'
import AssistantRefusalCard from '../components/AssistantRefusalCard.vue'
import RawJsonCard from '../components/RawJsonCard.vue'
import ContextComposition from '../components/ContextComposition.vue'

const route = useRoute()
const router = useRouter()
const store = useRequestsStore()
let detailGeneration = 0

const record = ref<RecordedRequest | null>(null)
const loading = ref(false)
const error = ref('')
const parsedBody = shallowRef<Record<string, unknown>>()
const parsedBodyCache = new Map<string, Record<string, unknown> | undefined>()
const contextAnalysis = shallowRef<RequestContextAnalysis>()
let requestAnalysisWorker: Worker | null = null

const id = computed(() => route.params.id as string)
const isStreaming = computed(() => record.value?.state === 'streaming')
const isOpenAI = computed(() => record.value?.apiType === 'openai')
const isPassthrough = computed(
  () => record.value?.apiEndpoint === ApiEndpoint.Passthrough
    || record.value?.apiType === 'passthrough',
)
/** 请求地址旁的传输形态小标签（共享纯函数，与列表页同源）：WS 升级 / SSE 流式 / JSON 非流式 */
const endpointLabel = computed(() => {
  const r = record.value
  return r ? transportTag(r) : 'JSON'
})
function parseBody(body: unknown, label: string): Record<string, unknown> | undefined {
  if (!body) return undefined
  if (typeof body === 'string') {
    try {
      return JSON.parse(body) as Record<string, unknown>
    } catch (e) {
      console.warn(`[DetailView] ${label} JSON 解析失败: ${formatErrorChain(e)}`)
      return undefined
    }
  }
  return body as Record<string, unknown>
}

function parseRecordBody(target: RecordedRequest, label: string): Record<string, unknown> | undefined {
  if (parsedBodyCache.has(target.id)) return parsedBodyCache.get(target.id)
  const parsed = parseBody(target.requestBody, label)
  parsedBodyCache.set(target.id, parsed)
  return parsed
}

const latestUserMessage = computed(() => contextAnalysis.value?.latestUserMessage ?? '')
const responseCards = computed(() => {
  if (!record.value || isPassthrough.value) return []
  return buildResponseCards(record.value.responseContent, record.value.apiEndpoint)
})

const requestBodyOpen = ref(false)
const responseBodyOpen = ref(false)
/** 合并后的响应内容 JSON（用于 BodyInspector「合并」tab） */
const mergedContentText = computed(() =>
  record.value?.responseContent ? JSON.stringify(record.value.responseContent, null, 2) : ''
)
const requestContentType = computed(() =>
  getHeaderValue(record.value?.requestHeaders, 'content-type'),
)
const responseContentType = computed(() =>
  getHeaderValue(record.value?.responseHeaders, 'content-type'),
)
/** 编码缺失表示历史记录没有保存实际转发状态，不能从当前配置推断。 */
function displayEncoding(encoding: string | undefined): string {
  return !encoding || encoding.toLowerCase() === 'identity' ? '未压缩' : encoding
}

function requestEncodingLabel(): string | null {
  const current = record.value
  if (!current || current.method === 'WS') return null
  const incoming = getHeaderValue(current.requestHeaders, 'content-encoding')?.trim() || 'identity'
  const outgoing = current.upstreamRequestEncoding
  return `客户端 → 代理：${displayEncoding(incoming)} | 代理 → 上游：${outgoing ? displayEncoding(outgoing) : '未知'}`
}

function responseEncodingLabel(): string | null {
  const current = record.value
  if (!current?.responseHeaders || current.method === 'WS') return null
  const upstream = getHeaderValue(current.responseHeaders, 'content-encoding')?.trim() || 'identity'
  const outgoing = current.clientResponseEncoding
  return `上游 → 代理：${displayEncoding(upstream)} | 代理 → 客户端：${outgoing ? displayEncoding(outgoing) : '未知'}`
}

// ---- 会话导航 & diff ----
const prevRecord = ref<RecordedRequest | null>(null)
const nextRecord = ref<RecordedRequest | null>(null)
const previousParsedBody = shallowRef<Record<string, unknown>>()
const prevResolved = ref(false)
const nextResolved = ref(false)
const previousBodyResolved = ref(false)
let prevRequest: Promise<RecordedRequest | null> | null = null
let nextRequest: Promise<RecordedRequest | null> | null = null
const diffOpen = ref(false)
const diffDirection = ref<'prev' | 'next'>('prev')
const diffTab = ref<'reqHead' | 'reqBody' | 'resHead' | 'resBody'>('reqBody')
const diffMode = ref<'unified' | 'split'>('split')
const diffCollapsed = ref(true)
const diffLoading = ref(false)
const flowOpen = ref(false)
const flowLoading = ref(false)

const hasSession = computed(() => !!record.value?.sessionId)
const hasPrev = computed(() => hasSession.value && (!prevResolved.value || !!prevRecord.value))
const hasNext = computed(() => hasSession.value && (!nextResolved.value || !!nextRecord.value))
/** 会话导航中间文案：未解析完显示省略号；两侧皆无则「仅此」；否则短 id */
const sessionNavPos = computed(() => {
  if (!hasSession.value) return '无'
  if (!prevResolved.value || !nextResolved.value) return '…'
  const prev = prevRecord.value ? prevRecord.value.id.slice(0, 6) : null
  const next = nextRecord.value ? nextRecord.value.id.slice(0, 6) : null
  if (!prev && !next) return '仅此'
  return `${prev ?? '—'} · ${next ?? '—'}`
})

const diffViewerRef = ref<InstanceType<typeof DiffViewer> | null>(null)

/** 请求体标题摘要 */
const requestBodySummary = computed(() => contextAnalysis.value?.summary ?? '')

/** 与上一条或下一条对比时，两侧始终按时间由旧到新排列。 */
const diffRecords = computed(() => {
  const current = record.value
  const previous = diffDirection.value === 'prev'
  const neighbor = previous ? prevRecord.value : nextRecord.value
  if (!current || !neighbor) return null
  return previous ? { old: neighbor, new: current } : { old: current, new: neighbor }
})

function diffValue(r: RecordedRequest, tab: typeof diffTab.value): unknown {
  switch (tab) {
    case 'reqHead': return r.requestHeaders
    // 使用已录制的请求体，JSON 格式化和纯文本回退由 DiffViewer 的 Worker 处理。
    case 'reqBody': return r.requestBody
    case 'resHead': return r.responseHeaders
    case 'resBody':
      return r.responseBody && (r.apiEndpoint === ApiEndpoint.Passthrough || r.responseContent == null)
        ? r.responseBody
        : r.responseContent
  }
}

function resetSessionNeighbors() {
  prevRecord.value = null
  nextRecord.value = null
  previousParsedBody.value = undefined
  prevResolved.value = false
  nextResolved.value = false
  previousBodyResolved.value = false
  prevRequest = null
  nextRequest = null
}

async function ensureSessionNeighbor(direction: 'prev' | 'next'): Promise<RecordedRequest | null> {
  if (!record.value?.sessionId) return null
  const inFlight = direction === 'prev' ? prevRequest : nextRequest
  if (inFlight) return inFlight
  const request = loadSessionNeighbor(direction)
  if (direction === 'prev') prevRequest = request
  else nextRequest = request
  try {
    return await request
  } finally {
    if (direction === 'prev' && prevRequest === request) prevRequest = null
    if (direction === 'next' && nextRequest === request) nextRequest = null
  }
}

async function loadSessionNeighbor(direction: 'prev' | 'next'): Promise<RecordedRequest | null> {
  const current = record.value
  if (!current?.sessionId) return null
  const generation = detailGeneration
  const recordId = current.id
  const resolved = direction === 'prev' ? prevResolved : nextResolved
  const target = direction === 'prev' ? prevRecord : nextRecord
  if (resolved.value) return target.value
  try {
    const neighbor = direction === 'prev'
      ? await fetchPrev(recordId)
      : await fetchNext(recordId)
    if (generation !== detailGeneration || record.value?.id !== recordId) return null
    target.value = neighbor
    resolved.value = true
    return target.value
  } catch (e) {
    console.warn(`[DetailView] 查询会话${direction === 'prev' ? '上一条' : '下一条'}请求失败: ${formatErrorChain(e)}`)
    if (generation === detailGeneration && record.value?.id === recordId) {
      target.value = null
      resolved.value = true
    }
    return null
  }
}

async function goToPrev() {
  const target = await ensureSessionNeighbor('prev')
  if (target) router.push({ name: 'detail', params: { id: target.id } })
}

async function goToNext() {
  const target = await ensureSessionNeighbor('next')
  if (target) router.push({ name: 'detail', params: { id: target.id } })
}

async function openDiff(dir: 'prev' | 'next') {
  if (diffOpen.value && diffDirection.value === dir) { diffOpen.value = false; return }
  diffLoading.value = true
  try {
    const target = await ensureSessionNeighbor(dir)
    if (target) { diffDirection.value = dir; diffOpen.value = true }
  } finally {
    diffLoading.value = false
  }
}

/** 消息流打开失败的行内提示（请求体缺失或解析失败时），随下次尝试清空 */
const flowError = ref('')

async function openMessageFlow() {
  if (flowLoading.value || !record.value || isPassthrough.value) return
  flowLoading.value = true
  flowError.value = ''
  try {
    parsedBody.value ??= parseRecordBody(record.value, '当前请求体')
    if (!parsedBody.value) {
      flowError.value = '请求体缺失或不是可解析的 JSON，无法构建消息流'
      return
    }
    if (!previousBodyResolved.value) {
      const previous = await ensureSessionNeighbor('prev')
      if (!hasSession.value || prevResolved.value) {
        previousParsedBody.value = previous
          ? parseRecordBody(previous, '上一条请求体')
          : undefined
        previousBodyResolved.value = true
      }
    }
    flowOpen.value = true
  } finally {
    flowLoading.value = false
  }
}

/** 流式文本：优先从 store.items（SSE 推送）取，fallback 到完整 record */
const streamText = computed(() => {
  const summary = store.items.find(r => r.id === id.value)
  return summary?.streamText ?? record.value?.streamText
})

async function load(detailId: string) {
  const generation = ++detailGeneration
  loading.value = true
  error.value = ''
  diffOpen.value = false
  flowOpen.value = false
  requestBodyOpen.value = false
  responseBodyOpen.value = false
  globalNeighbors.value = null
  parsedBody.value = undefined
  contextAnalysis.value = undefined
  parsedBodyCache.clear()
  resetSessionNeighbors()
  try {
    const r = await store.loadDetail(detailId)
    if (generation !== detailGeneration) return
    if (!r) { error.value = '请求未找到'; return }
    record.value = r
    analyzeRequestBody(r, generation)
    loadGlobalNeighbors(detailId, generation)
    // 预取会话相邻，避免顶栏长期显示「- · -」且箭头可点却无目标
    if (r.sessionId) {
      void ensureSessionNeighbor('prev')
      void ensureSessionNeighbor('next')
    }
  } catch (e) {
    if (generation !== detailGeneration) return
    error.value = `加载失败: ${formatErrorChain(e)}`
  } finally {
    if (generation === detailGeneration) loading.value = false
  }
}

// 注册 streaming→done 回调，自动刷新
const initId = computed(() => route.params.id as string)
onMounted(() => {
  load(initId.value)
  store.onStreamDone = (doneId: string) => {
    if (doneId === route.params.id) load(doneId)
  }
  // 列表结构变化：刷新全局导航，并重新预取会话相邻
  store.onListUpdate = () => {
    loadGlobalNeighbors()
    resetSessionNeighbors()
    if (record.value?.sessionId) {
      void ensureSessionNeighbor('prev')
      void ensureSessionNeighbor('next')
    }
  }
  document.addEventListener('keydown', onKeydown)
})
onUnmounted(() => {
  store.onStreamDone = null
  store.onListUpdate = null
  document.removeEventListener('keydown', onKeydown)
  requestAnalysisWorker?.terminate()
  requestAnalysisWorker = null
})
watch(() => route.params.id as string, load)

function onKeydown(e: KeyboardEvent) {
  if (e.key === 'Escape') {
    if (diffOpen.value) diffOpen.value = false
    else if (flowOpen.value) flowOpen.value = false
  }
}

// ---- 全局导航（直接查接口，实时反映新记录插入） ----
const globalNeighbors = ref<GlobalNeighbors | null>(null)

async function loadGlobalNeighbors(detailId = id.value, generation = detailGeneration) {
  try {
    const neighbors = await fetchNeighbors(detailId)
    if (generation === detailGeneration && id.value === detailId) globalNeighbors.value = neighbors
  } catch (e) {
    if (generation !== detailGeneration || id.value !== detailId) return
    console.warn(`[DetailView] 加载全局导航失败: ${formatErrorChain(e)}`)
    globalNeighbors.value = null
  }
}
function globalPrev() {
  if (globalNeighbors.value?.prevId) router.push({ name: 'detail', params: { id: globalNeighbors.value.prevId } })
}
function globalNext() {
  if (globalNeighbors.value?.nextId) router.push({ name: 'detail', params: { id: globalNeighbors.value.nextId } })
}

/** 请求体写入 shell/export：解开 JSON 字符串字面量，避免 -d 双重编码 */
function formatBodyForShell(body: unknown): string | undefined {
  if (body == null) return undefined
  if (typeof body === 'string') {
    try {
      const parsed = JSON.parse(body)
      if (typeof parsed === 'string') return parsed
      return JSON.stringify(parsed)
    } catch {
      return body
    }
  }
  return JSON.stringify(body)
}

function buildCurl(url: string): string {
  const r = record.value!
  const headers = r.requestHeaders ?? {}
  let cmd = `curl -X ${r.method} '${url}'`
  for (const [k, v] of Object.entries(headers)) {
    if (k.toLowerCase() === 'accept-encoding') continue
    cmd += ` \\\n  -H '${k}: ${v}'`
  }
  if (r.requestBody && r.method !== 'GET' && r.method !== 'HEAD') {
    const body = formatBodyForShell(r.requestBody)
    if (body != null) cmd += ` \\\n  -d '${body.replace(/'/g, "'\\''")}'`
  }
  return cmd
}

function copyText(text: string) {
  const el = document.createElement('textarea')
  el.value = text
  el.style.position = 'fixed'; el.style.left = '-9999px'
  document.body.appendChild(el)
  el.select()
  document.execCommand('copy')
  document.body.removeChild(el)
}

async function doExport() {
  if (!record.value) return
  const r = record.value
  let out = `# SSEInspector Export\n\n`
  out += `| 字段 | 值 |\n|------|----|\n`
  out += `| ID | ${r.id} |\n| 时间 | ${new Date(r.timestamp).toLocaleString('zh-CN')} |\n`
  if (isPassthrough.value) {
    out += `| API | 透传 |\n| 路径 | ${r.method} ${r.path} |\n| 耗时 | ${r.durationMs}ms |\n| 状态 | ${r.responseStatus} |\n\n`
    out += `## 请求头\n\n${JSON.stringify(r.requestHeaders ?? {}, null, 2)}\n\n`
    if (r.requestBody != null && r.requestBody !== '') {
      const body = formatBodyForShell(r.requestBody) ?? ''
      out += `## 请求体\n\n${body}\n\n`
    }
    out += `## 响应头\n\n${JSON.stringify(r.responseHeaders ?? {}, null, 2)}\n\n`
    if (r.responseBody) out += `## 响应体\n\n${r.responseBody}\n\n`
  } else {
    out += `| API | ${r.apiType} |\n| 耗时 | ${r.durationMs}ms |\n| 状态 | ${r.responseStatus} |\n\n`
    const ui = latestUserMessage.value
    if (ui) out += `## 用户请求\n\n${ui}\n\n`
    if (r.responseContent) out += `## 响应\n\n${JSON.stringify(r.responseContent, null, 2)}\n\n`
  }
  copyText(out)
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null
}

function analyzeRequestBody(target: RecordedRequest, generation: number) {
  if (target.apiEndpoint === ApiEndpoint.Passthrough || target.apiType === 'passthrough') return
  if (!target.requestBody || (typeof target.requestBody !== 'string' && !isRecord(target.requestBody))) return
  requestAnalysisWorker ??= createRequestAnalysisWorker()
  requestAnalysisWorker.postMessage({
    generation,
    recordId: target.id,
    body: target.requestBody,
    endpoint: target.apiEndpoint,
  })
}

function createRequestAnalysisWorker(): Worker {
  const worker = new Worker(new URL('../workers/request-analysis.worker.ts', import.meta.url), { type: 'module' })
  worker.onmessage = (event: MessageEvent<{
    generation: number
    recordId: string
    ok: boolean
    analysis?: RequestContextAnalysis
    error?: string
  }>) => {
    const result = event.data
    if (result.generation !== detailGeneration || result.recordId !== record.value?.id) return
    if (result.ok && result.analysis) {
      contextAnalysis.value = result.analysis
      return
    }
    console.warn(`[DetailView] 请求上下文分析失败: ${result.error ?? '未知错误'}`)
  }
  worker.onerror = event => {
    console.warn(`[DetailView] 请求分析 Worker 失败: ${event.message}`)
  }
  return worker
}
</script>

<template>
  <div class="detail-page">
    <div class="detail-heading">
      <div><div class="eyebrow">流量观察 <span>/</span> 请求详情</div><h1>请求详情</h1><p>查看请求、响应与会话上下文。</p></div>
      <button v-if="record" class="btn-export" title="把该请求的基本信息、请求头、请求体和响应导出为 Markdown 文件" @click="doExport">导出为 Markdown</button>
    </div>
    <!-- 导航栏 -->
    <div class="nav-bar">
      <button class="btn-back" @click="router.push({ name: 'list' })">&larr; 返回列表</button>

      <span class="nav-sep"></span>

      <!-- 全局导航 -->
      <div class="nav-group">
        <span class="nav-group-label" title="在全部请求中按时间切换，不受会话限制">全部请求</span>
        <button class="btn-nav" :disabled="!globalNeighbors?.prevId" @click="globalPrev">&#9650;</button>
        <span class="nav-pos">{{ globalNeighbors ? globalNeighbors.index : "-" }} / {{ globalNeighbors?.total ?? store.total }}</span>
        <button class="btn-nav" :disabled="!globalNeighbors?.nextId" @click="globalNext">&#9660;</button>
      </div>

      <span class="nav-sep"></span>

      <!-- 会话导航 -->
      <div class="nav-group">
        <span class="nav-group-label" title="只在当前请求所属的会话内切换">会话内</span>
        <button class="btn-nav" :disabled="!hasPrev" @click="goToPrev" title="会话内上一条">&#9664;</button>
        <span class="nav-pos" :title="record?.sessionId ? `会话 ${record.sessionId}，括号内为本会话可对比的相邻请求数` : '该请求没有会话标识，只能在全部请求中切换'">{{ sessionNavPos }}</span>
        <button class="btn-nav" :disabled="!hasNext" @click="goToNext" title="会话内下一条">&#9654;</button>
      </div>

      <span class="nav-sep"></span>

      <!-- Diff -->
      <div class="nav-group">
        <span class="nav-group-label" title="把当前请求与同一会话中的相邻请求做对比">对比</span>
        <button class="btn-nav btn-diff" :disabled="diffLoading || !hasPrev" @click="openDiff('prev')" title="与同一会话中的上一条请求对比">&#9664;</button>
        <button class="btn-nav btn-diff" :disabled="diffLoading || !hasNext" @click="openDiff('next')" title="与同一会话中的下一条请求对比">&#9654;</button>
      </div>
    </div>

    <div v-if="loading && !record" class="status-msg">加载中…</div>
    <div v-else-if="error" class="status-msg error-msg">{{ error }}</div>

    <template v-if="record">
      <!-- Meta -->
      <div class="detail-meta">
        <span><small>请求 ID</small>{{ record.id }}</span>
        <span><small>时间</small>{{ new Date(record.timestamp).toLocaleString('zh-CN') }}</span>
        <span><small>API</small>
          <span v-if="isPassthrough" class="badge badge-passthrough">透传</span>
          <span v-else-if="isOpenAI" class="badge badge-openai">OpenAI</span>
          <span v-else class="badge badge-anthropic">Anthropic</span>
        </span>
        <span v-if="isPassthrough"><small>路径</small>{{ record.method }} {{ record.path }}</span>
        <span><small>流式</small>{{ record.streaming ? '是' : '否' }}</span>
        <span><small>耗时</small>{{ isStreaming ? '…' : record.durationMs + 'ms' }}</span>
        <span><small>状态</small><span :class="`badge ${record.responseStatus < 300 ? 'badge-ok' : record.responseStatus < 500 ? 'badge-warn' : 'badge-err'}`">{{ record.responseStatus }}</span></span>
        <span v-if="!isPassthrough"><small>速度</small><TokenSpeed :state="record.state" :output-tokens="record.outputTokens" :duration-ms="record.durationMs" :response-chars="record.responseChars" /></span>
        <span v-else><small>速度</small>-</span>
        <span v-if="record.error" style="color:var(--error);font-weight:600;">错误: {{ record.error }}</span>
        <span v-if="isStreaming" style="color:var(--accent);font-weight:600;">● 传输中…</span>
      </div>

      <!-- 旧版单段摘要只在没有分段上报时显示，避免同一份客户端指标重复出现 -->
      <div v-if="record.clientTiming && !(record.clientTimings && record.clientTimings.length)" class="client-timing">
        <strong>客户端上报 · 单段</strong>
        <span>总耗时 {{ record.clientTiming.totalMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.dnsMs != null">DNS {{ record.clientTiming.dnsMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.connectMs != null">连接 {{ record.clientTiming.connectMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.tlsMs != null">TLS {{ record.clientTiming.tlsMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.requestSentMs != null">请求发送 {{ record.clientTiming.requestSentMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.firstByteMs != null">响应首字节 {{ record.clientTiming.firstByteMs.toFixed(1) }} ms</span>
        <span v-if="record.clientTiming.requestBytes != null">请求 {{ formatBytes(record.clientTiming.requestBytes) }}</span>
        <span v-if="record.clientTiming.responseBytes != null">响应 {{ formatBytes(record.clientTiming.responseBytes) }}</span>
      </div>

      <div v-for="timing in record.clientTimings" :key="`${timing.clientId}:${timing.hop}`" class="client-timing">
        <strong>客户端上报 · 第 {{ timing.hop + 1 }} 段</strong>
        <span>客户端 {{ timing.clientId }}</span>
        <span>总耗时 {{ timing.totalMs.toFixed(1) }} ms</span>
        <span v-if="timing.dnsMs != null">DNS {{ timing.dnsMs.toFixed(1) }} ms</span>
        <span v-if="timing.connectMs != null">连接 {{ timing.connectMs.toFixed(1) }} ms</span>
        <span v-if="timing.tlsMs != null">TLS {{ timing.tlsMs.toFixed(1) }} ms</span>
        <span v-if="timing.requestSentMs != null">请求发送 {{ timing.requestSentMs.toFixed(1) }} ms</span>
        <span v-if="timing.firstByteMs != null">响应首字节 {{ timing.firstByteMs.toFixed(1) }} ms</span>
        <span v-if="timing.requestBytes != null">请求 {{ formatBytes(timing.requestBytes) }}</span>
        <span v-if="timing.responseBytes != null">响应 {{ formatBytes(timing.responseBytes) }}</span>
      </div>

      <!-- F12 Network 风格的耗时分解（发送/响应头/等待首字/内容下载 + 字节吞吐 + chunk 时间线） -->
      <TimingWaterfall
        :state="record.state"
        :timestamp="record.timestamp"
        :method="record.method"
        :request-sent-ms="record.requestSentMs"
        :response-start-ms="record.responseStartMs"
        :dns-ms="record.dnsMs"
        :connect-ms="record.connectMs"
        :tls-ms="record.tlsMs"
        :connection-reused="record.connectionReused"
        :first-chunk-ms="record.firstChunkMs"
        :duration-ms="record.durationMs"
        :request-bytes="record.requestBytes"
        :response-bytes="record.responseBytes"
        :response-chunk-count="record.responseChunkCount"
        :response-decoded-bytes="record.responseDecodedBytes"
        :response-chunk-timeline="record.responseChunkTimeline"
        :response-body="record.responseBody"
      />


      <!-- Diff 弹窗 -->
      <Teleport to="body">
        <div v-if="diffOpen && diffRecords" class="diff-overlay" @click.self="diffOpen = false">
          <div class="diff-modal">
            <div class="diff-modal-header">
              <div class="diff-tabs-row">
                <button class="diff-tab" :class="{ active: diffTab === 'reqHead' }" @click="diffTab = 'reqHead'">请求头</button>
                <button class="diff-tab" :class="{ active: diffTab === 'reqBody' }" @click="diffTab = 'reqBody'">请求体</button>
                <button class="diff-tab" :class="{ active: diffTab === 'resHead' }" @click="diffTab = 'resHead'">响应头</button>
                <button class="diff-tab" :class="{ active: diffTab === 'resBody' }" @click="diffTab = 'resBody'">响应体</button>
              </div>
              <div class="diff-pair-info">
                <span class="diff-pair-old" :title="diffRecords.old.id">--- {{ diffRecords.old.id.slice(0,8) }} {{ new Date(diffRecords.old.timestamp).toLocaleTimeString('zh-CN') }}</span>
                <span class="diff-pair-new" :title="diffRecords.new.id">+++ {{ diffRecords.new.id.slice(0,8) }} {{ new Date(diffRecords.new.timestamp).toLocaleTimeString('zh-CN') }}</span>
              </div>
              <div class="diff-toolbar">
                <button class="diff-tool-btn" :class="{ active: diffCollapsed }" @click="diffCollapsed = !diffCollapsed" :title="diffCollapsed ? '展开全部' : '折叠上下文'">
                  {{ diffCollapsed ? '📋 折叠' : '📜 展开' }}
                </button>
                <button class="diff-tool-btn" :class="{ active: diffMode === 'unified' }" @click="diffMode = 'unified'" title="单栏模式">☰ 单栏</button>
                <button class="diff-tool-btn" :class="{ active: diffMode === 'split' }" @click="diffMode = 'split'" title="双栏模式">◫ 双栏</button>
                <span class="diff-tool-sep"></span>
                <button class="diff-tool-btn" @click="diffViewerRef?.jumpToChange('prev')" title="上一处变更">&#9650;</button>
                <button class="diff-tool-btn" @click="diffViewerRef?.jumpToChange('next')" title="下一处变更">&#9660;</button>
                <button class="diff-tool-btn diff-close-btn" @click="diffOpen = false" title="关闭 (Esc)">✕</button>
              </div>
            </div>
            <div class="diff-modal-body">
              <DiffViewer
                ref="diffViewerRef"
                :old-value="diffValue(diffRecords.old, diffTab)"
                :new-value="diffValue(diffRecords.new, diffTab)"
                :request-body="diffTab === 'reqBody'"
                :mode="diffMode" :collapsed="diffCollapsed"
                :context="diffTab === 'reqBody' || diffTab === 'resBody' ? 5 : 3"
              />
            </div>
          </div>
        </div>
      </Teleport>

      <!-- 请求地址 -->
      <div class="card request-url-card">
        <div class="card-title">请求地址</div>
        <div class="url-row">
          <code>{{ record.method }} {{ record.path }}</code>
          <span class="endpoint-tag">{{ endpointLabel }}</span>
          <button class="curl-btn" title="复制客户端请求地址对应的 curl 命令，不含 Accept-Encoding 请求头" @click="copyText(buildCurl(record.path))">curl</button>
        </div>
        <div class="url-row" style="margin-top:10px">
          <code>{{ record.method }} {{ record.upstreamUrl }}</code>
          <button class="curl-btn" title="复制上游请求地址对应的 curl 命令，不含 Accept-Encoding 请求头" @click="copyText(buildCurl(record.upstreamUrl))">curl</button>
        </div>
      </div>

      <!-- 透传：raw inspector -->
      <template v-if="isPassthrough">
        <HeadersViewer title="请求头" :headers="record.requestHeaders" />

        <BodyInspector
          title="请求体"
          :body="record.requestBody"
          :content-type="requestContentType"
          :content-encoding-label="requestEncodingLabel()"
          v-model:open="requestBodyOpen"
        />

        <div v-if="isStreaming" class="card streaming-card">
          <span class="section-label label-streaming">实时接收中…</span>
          <StreamLive :text="streamText ?? ''" />
        </div>

        <HeadersViewer title="响应头" :headers="record.responseHeaders ?? {}" />

        <BodyInspector
          title="响应体"
          :body="record.responseBody"
          :content-type="responseContentType"
          :content-encoding-label="responseEncodingLabel()"
          v-model:open="responseBodyOpen"
        />
      </template>

      <!-- AI 协议详情 -->
      <template v-else>
        <HeadersViewer title="请求头" :headers="record.requestHeaders" />

        <ContextComposition v-if="contextAnalysis" :analysis="contextAnalysis" />

        <BodyInspector
          title="请求体"
          :body="record.requestBody"
          :content-type="requestContentType"
          :content-encoding-label="requestEncodingLabel()"
          :summary="requestBodySummary"
          v-model:open="requestBodyOpen"
        >
          <template #actions>
            <button class="curl-btn" :disabled="flowLoading" @click.prevent.stop="openMessageFlow">
              {{ flowLoading ? '加载中…' : '消息流' }}
            </button>
            <span v-if="flowError" class="flow-error">{{ flowError }}</span>
          </template>
        </BodyInspector>

        <!-- 消息流弹窗 -->
        <Teleport to="body">
          <div v-if="flowOpen && parsedBody" class="diff-overlay" @click.self="flowOpen = false">
            <div class="diff-modal flow-modal">
              <div class="diff-modal-header">
                <div class="diff-tabs-row">
                  <span class="diff-title">消息流</span>
                </div>
                <div class="diff-toolbar">
                  <button class="diff-tool-btn diff-close-btn" @click="flowOpen = false" title="关闭 (Esc)">✕</button>
                </div>
              </div>
              <div class="diff-modal-body flow-body">
                <MessageFlow
                  :body="parsedBody"
                  :previous-body="previousParsedBody"
                  :api-endpoint="record.apiEndpoint"
                />
              </div>
            </div>
          </div>
        </Teleport>

        <!-- 用户请求 -->
        <UserMessageCard v-if="latestUserMessage" title="用户请求" :text="latestUserMessage" />

        <!-- 响应内容 -->
        <div v-if="isStreaming" class="card streaming-card">
          <span class="section-label label-streaming">实时接收中…</span>
          <StreamLive :text="streamText ?? ''" />
        </div>

        <div v-else-if="record.responseContent && !isStreaming">
          <template v-for="card in responseCards" :key="card.id">
            <AssistantTextCard v-if="card.type === 'assistant_text'" :text="card.text" />
            <AssistantThinkingCard v-else-if="card.type === 'assistant_thinking'" :text="card.text" />
            <AssistantRefusalCard v-else-if="card.type === 'assistant_refusal'" :text="card.text" />
            <ToolCallCard
              v-else-if="card.type === 'tool_call'"
              :tool-call-id="card.callId"
              :tool-name="card.name"
              :tool-args="card.arguments"
              :pairing="card.pairing !== false"
            />
            <ToolCallResultCard
              v-else-if="card.type === 'tool_result'"
              :tool-call-id="card.callId"
              :tool-name="card.name"
              :result="card.result"
              :pairing="card.pairing !== false"
            />
            <MediaBlockCard v-else-if="card.type === 'media_block'" v-bind="card.props" />
            <RawJsonCard v-else-if="card.type === 'raw_item'" :title="card.title" :value="card.value" />
            <div v-else-if="card.type === 'finish_reason'" class="finish-reason">
              结束原因: <span :class="`kv kv-finish kv-finish-${card.value}`">{{ card.value }}</span>
            </div>
          </template>
        </div>

        <!-- 响应头 -->
        <HeadersViewer title="响应头" :headers="record.responseHeaders ?? {}" />

        <BodyInspector
          title="响应体"
          :body="record.responseBody"
          :content-type="responseContentType"
          :content-encoding-label="responseEncodingLabel()"
          :merged-text="mergedContentText"
          enable-merged
          v-model:open="responseBodyOpen"
        />
      </template>

    </template>
  </div>
</template>

<style scoped>
.client-timing { display: flex; flex-wrap: wrap; gap: 8px 18px; align-items: center; margin: 14px 0; padding: 12px 16px; border: 1px solid var(--border); border-radius: 10px; background: var(--bg-card, #fff); color: var(--text-secondary); font-size: 13px; }
.client-timing strong { color: var(--text-primary); }
.detail-page { width: min(100% - 80px, 1600px); max-width: none; margin: 0 auto; padding: 28px 0; }
.detail-heading { display: flex; justify-content: space-between; align-items: flex-end; gap: 20px; margin-bottom: 16px; }
.detail-heading h1 { font-size: 22px; line-height: 1.3; letter-spacing: 0; margin: 4px 0 2px; }
.detail-heading p { color: var(--text-secondary); font-size: 13px; }
.eyebrow { color: var(--text-muted); font-size: 12px; font-weight: 600; }
.eyebrow span { padding: 0 6px; color: #d1d5db; }

/* Nav */
.nav-bar {
  display: flex; align-items: center; gap: 4px; margin-bottom: 16px; flex-wrap: wrap;
  padding: 10px 14px; background: var(--bg-card); border-radius: var(--radius);
  box-shadow: var(--shadow-sm);
}

.btn-back {
  display: inline-flex; align-items: center; gap: 6px;
  background: var(--bg-card); color: var(--accent); border: 1px solid var(--border);
  padding: 8px 14px; border-radius: var(--radius-sm); cursor: pointer;
  font-size: 12px; font-weight: 500; transition: all .15s;
}
.btn-back:hover { background: var(--accent); color: #fff; border-color: var(--accent); }

.btn-export {
  background: var(--bg-card); color: var(--text-secondary); border: 1px solid var(--border);
  padding: 8px 12px; border-radius: var(--radius-sm); cursor: pointer;
  font-size: 12px; font-weight: 500; transition: all .15s;
}
.btn-export:hover { background: var(--success); color: #fff; border-color: var(--success); }

.nav-sep {
  width: 1px; height: 26px; background: var(--border); flex-shrink: 0;
}

.nav-group {
  display: inline-flex; align-items: center; gap: 2px;
}
.nav-group-label {
  font-size: 10px; font-weight: 600; color: var(--text-muted);
  text-transform: uppercase; letter-spacing: 0.06em; margin-right: 2px;
}

.btn-nav {
  display: inline-flex; align-items: center; justify-content: center;
  background: var(--bg-inset); color: var(--text-secondary); border: 1px solid var(--border);
  width: 28px; height: 28px; border-radius: var(--radius-sm); cursor: pointer;
  font-size: 11px; transition: all .15s;
}
.btn-nav:hover:not(:disabled) { background: var(--accent); color: #fff; border-color: var(--accent); }
.btn-nav:disabled { opacity: .35; cursor: default; }

.nav-pos {
  font-size: 11px; color: var(--text-muted); font-family: var(--font-mono);
  padding: 0 2px; min-width: 24px; text-align: center;
}

.btn-diff { width: auto; padding: 0 6px; }
.btn-diff:hover:not(:disabled) {
  background: #fef3c7; color: #92400e; border-color: #f59e0b;
}


/* Meta */
.detail-meta {
  display: flex; align-items: center; gap: 14px; flex-wrap: nowrap;
  font-size: 12px; color: var(--text-secondary); margin-bottom: 16px;
  padding: 14px 18px; background: var(--bg-card); border-radius: var(--radius);
  box-shadow: var(--shadow-sm); overflow-x: auto;
}
.detail-meta span { font-family: var(--font-mono); font-size: 11px; }
.detail-meta { align-items: stretch; gap: 0; padding: 16px 4px; border: 1px solid var(--border); box-shadow: 0 4px 18px #1f293708; }
.detail-meta > span { display: flex; flex-direction: column; align-items: flex-start; justify-content: center; gap: 6px; padding: 0 16px; border-right: 1px solid var(--border); white-space: nowrap; color: var(--text-primary); }
.detail-meta > span:last-child { border-right: 0; }
.detail-meta small { color: var(--text-muted); font-family: var(--font-sans); font-size: 11px; font-weight: 600; }
.nav-bar { gap: 10px; border: 1px solid var(--border); box-shadow: none; }
.nav-group { gap: 5px; }
.nav-group-label { margin-right: 5px; font-size: 11px; letter-spacing: 0; }

/* Cards */
.card {
  background: var(--bg-card); border-radius: var(--radius); padding: 18px 20px;
  margin-bottom: 12px; border: 1px solid var(--border); box-shadow: 0 4px 18px #1f293708;
}
.card + .card { margin-top: 0; }
.card-title {
  font-size: 11px; text-transform: uppercase; letter-spacing: 0.05em;
  color: var(--text-secondary); font-weight: 600; margin-bottom: 8px;
}
.card-title .kv { text-transform: none; }

.request-url-card { padding: 14px 18px; }
.url-row { display: flex; align-items: center; gap: 12px; }
.url-row code {
  font-family: var(--font-mono); font-size: 12px; color: var(--text-primary);
  background: var(--bg-inset); padding: 8px 14px; border-radius: var(--radius-sm);
  flex: 1; word-break: break-all;
}
.endpoint-tag {
  flex-shrink: 0; padding: 2px 8px; border-radius: var(--radius-sm);
  font-family: var(--font-mono); font-size: 11px; font-weight: 600;
  color: var(--accent); border: 1px solid var(--accent); white-space: nowrap;
}
.curl-btn {
  position: static; opacity: 1; width: auto; height: auto;
  padding: 8px 18px; font-family: var(--font-mono); font-size: 11px;
  font-weight: 600; color: var(--accent); border: 1px solid var(--accent);
  border-radius: var(--radius-sm); cursor: pointer; white-space: nowrap; flex-shrink: 0;
}
.curl-btn:hover { background: var(--accent); color: #fff; }
.curl-btn::after { display: none; }
/* 消息流打开失败的行内提示 */
.flow-error { color: var(--error); font-size: 11px; margin-left: 8px; }

/* Section labels */
.label-streaming { background: #e0e7ff; color: #3730a3; animation: pulse 1.5s ease-in-out infinite; }

/* Finish reason */
.finish-reason { font-size: 12px; color: var(--text-secondary); margin-top: 8px; }

.status-msg { text-align: center; padding: 40px 0; color: var(--text-secondary); }
.error-msg { color: var(--error); }

@media (max-width: 768px) {
  .detail-page { width: calc(100% - 32px); padding-top: 25px; }
  .detail-meta { flex-wrap: wrap; }
  .detail-meta > span { padding: 8px 14px; }
}

/* ---- Diff 弹窗 ---- */
.diff-overlay {
  position: fixed; inset: 0; z-index: 1000;
  background: rgba(0,0,0,.45);
  display: flex; align-items: stretch; justify-content: stretch;
}
.diff-modal {
  margin: 2vh 2vw; flex: 1; background: var(--bg-card);
  border-radius: var(--radius); box-shadow: var(--shadow-lg);
  display: flex; flex-direction: column; overflow: hidden;
}
/* 消息流弹窗：高度与宽度均贴合内容（少量分组时不留大片空白），超出视口时封顶滚动 */
.diff-modal.flow-modal {
  flex: 0 1 auto;
  margin: auto;
  max-height: 96vh;
  min-height: 30vh;
  width: fit-content;
  /* 宽度下限贴近常见内容宽：短内容分组与工具密集分组间切换时，弹窗宽度不会大幅跳动 */
  min-width: 960px;
  max-width: min(1400px, 96vw);
}
.diff-modal-header {
  display: flex; justify-content: space-between; align-items: center;
  padding: 10px 16px; border-bottom: 1px solid var(--border);
  background: var(--bg-inset); gap: 12px; flex-wrap: wrap;
}
.diff-tabs-row { display: flex; gap: 2px; }
.diff-tab {
  padding: 7px 14px; border: none; background: none; cursor: pointer;
  font-size: 11px; font-weight: 500; color: var(--text-muted);
  border-radius: var(--radius-sm); transition: all .15s;
}
.diff-tab.active { background: var(--accent); color: #fff; }
.diff-tab:hover:not(.active) { color: var(--text-secondary); background: var(--bg-card); }

.diff-pair-info {
  display: flex; gap: 16px; font-family: var(--font-mono); font-size: 11px; font-weight: 600;
}
.diff-pair-old { color: #c62828; }
.diff-pair-new { color: #2e7d32; }

.diff-toolbar { display: flex; gap: 6px; align-items: center; }
.diff-tool-btn {
  padding: 6px 12px; border: 1px solid var(--border); border-radius: var(--radius-sm);
  background: var(--bg-card); cursor: pointer; font-size: 11px; font-weight: 500;
  color: var(--text-secondary); transition: all .15s;
}
.diff-tool-btn.active { background: var(--accent); color: #fff; border-color: var(--accent); }
.diff-tool-btn:hover:not(.active) { border-color: var(--accent); color: var(--accent); }
.diff-tool-sep { width: 1px; height: 20px; background: var(--border); margin: 0 4px; }
.diff-close-btn {
  font-size: 14px; padding: 6px 10px; font-weight: 700;
}
.diff-close-btn:hover { background: var(--error); color: #fff; border-color: var(--error); }

.diff-modal-body {
  flex: 1; min-height: 0; overflow: hidden; display: flex;
}
.diff-modal-body.flow-body {
  padding: 0;
}

.diff-title {
  font-size: 12px; font-weight: 700; color: var(--accent);
  text-transform: uppercase; letter-spacing: 0.04em;
}
</style>
