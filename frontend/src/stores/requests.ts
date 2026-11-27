import { defineStore } from 'pinia'
import { ref, computed } from 'vue'
import type { RecordSummary, RecordedRequest, RequestListFilter } from '../types'
import { fetchList, fetchDetail, connectSSE, fetchStats } from '../api'
import { formatErrorChain } from '../error'

export const useRequestsStore = defineStore('requests', () => {
  // ---- 列表状态 ----
  const items = ref<RecordSummary[]>([])
  const page = ref(1)
  const pageSize = 50
  const total = ref(0)
  const loading = ref(false)
  const counts = ref({ total: 0, openai: 0, anthropic: 0, passthrough: 0, streaming: 0, error: 0 })
  const activeFilter = ref<RequestListFilter>('all')
  /** 会话维度过滤，与类别 filter 正交；非空时只显示该会话的请求 */
  const sessionFilter = ref<string | null>(null)
  /** 凭据筛选使用完整哈希，与类别和会话取交集。 */
  const credentialFilter = ref<string | null>(null)

  const totalPages = computed(() => Math.max(1, Math.ceil(total.value / pageSize)))

  function matchesActiveFilter(record: RecordSummary): boolean {
    // 类别维度
    switch (activeFilter.value) {
      case 'openai':
        if (record.apiType !== 'openai') return false
        break
      case 'anthropic':
        if (record.apiType !== 'anthropic') return false
        break
      case 'passthrough':
        if (record.apiType !== 'passthrough') return false
        break
      case 'streaming':
        // 进行中 = 等待响应（pending）或响应传输中（streaming）
        if (record.state !== 'streaming' && record.state !== 'pending') return false
        break
      case 'error':
        if (record.state !== 'error') return false
        break
      case 'all':
      default:
        break
    }
    // 会话维度：与类别 filter 取交集
    if (sessionFilter.value && record.sessionId !== sessionFilter.value) return false
    if (credentialFilter.value && record.credentialHash !== credentialFilter.value) return false
    return true
  }

  // ---- SSE ----
  let sseCleanup: (() => void) | null = null
  /** 外部注册的 streaming→done 回调，供 DetailView 绑定刷新。
   *  使用 ref 以便 Pinia 正确代理 store 上的赋值。 */
  const onStreamDone = ref<((id: string) => void) | null>(null)
  /** 外部注册的列表结构变化回调：仅新增、移除或状态变化时触发，
   *  纯 streamText 快照更新不得触发统计和导航查询。 */
  const onListUpdate = ref<(() => void) | null>(null)
  const sseStates = new Map<string, RecordSummary['state']>()

  function startSSE() {
    if (sseCleanup) sseCleanup()
    sseCleanup = connectSSE((summary) => {
      const idx = items.value.findIndex(r => r.id === summary.id)
      const previousState = sseStates.get(summary.id)
      // 进行中状态（等待响应/传输中）都可能随后完成，需触发详情页刷新
      const wasLive = previousState === 'streaming' || previousState === 'pending'
      const structuralChange = previousState === undefined || previousState !== summary.state
      rememberSseState(summary)
      const matchesFilter = matchesActiveFilter(summary)
      if (!matchesFilter) {
        if (idx >= 0) {
          items.value.splice(idx, 1)
          total.value = Math.max(0, total.value - 1)
        }
        if (structuralChange) onListUpdate.value?.()
        if (wasLive && summary.state === 'done') {
          onStreamDone.value?.(summary.id)
        }
        return
      }
      if (idx >= 0) {
        items.value.splice(idx, 1, summary)
      } else {
        total.value++
        if (page.value === 1) {
          items.value.unshift(summary)
          if (items.value.length > pageSize) items.value.pop()
        }
      }
      if (structuralChange) onListUpdate.value?.()
      // 进行中 → done 转换：通知详情页刷新
      if (wasLive && summary.state === 'done') {
        onStreamDone.value?.(summary.id)
      }
    }, {
      // EventSource 自动重连，但断线期间推送的更新已丢失：
      // 重连成功后全量刷新当前页与统计对齐
      onReconnect: () => {
        void loadPage(page.value)
      },
    })
  }

  // ---- 操作 ----
  /** 列表加载失败的错误信息（空串表示无错误）：与「暂无记录」空态区分，供界面展示与重试 */
  const listError = ref('')
  async function loadPage(p: number) {
    loading.value = true
    listError.value = ''
    try {
      const data = await fetchList(p, pageSize, activeFilter.value, sessionFilter.value ?? undefined, credentialFilter.value ?? undefined)
      items.value = data.items
      for (const item of data.items) rememberSseState(item)
      total.value = data.total
      page.value = data.page
      // 统一通过 /api/stats 实时查询统计，避免增量维护偏差
      await loadStats()
    } catch (e) {
      listError.value = `列表加载失败: ${formatErrorChain(e)}`
    } finally {
      loading.value = false
    }
  }

  function rememberSseState(record: RecordSummary) {
    sseStates.set(record.id, record.state)
    if (sseStates.size <= 2048) return
    const oldest = sseStates.keys().next().value
    if (oldest !== undefined) sseStates.delete(oldest)
  }

  /** 实时查询统计并更新 counts（供 ListView 与 SSE 推送后刷新） */
  async function loadStats() {
    try {
      counts.value = await fetchStats()
    } catch (e) {
      console.warn(`[store] 加载统计失败: ${formatErrorChain(e)}`)
    }
  }

  async function setFilter(filter: RequestListFilter) {
    if (activeFilter.value === filter) {
      activeFilter.value = 'all'
    } else {
      activeFilter.value = filter
    }
    await loadPage(1)
  }

  /** 设置/切换会话维度过滤：传入当前会话 id 则清除（toggle），否则设为该会话 */
  async function setSessionFilter(sid: string | null) {
    if (!sid || sessionFilter.value === sid) {
      sessionFilter.value = null
    } else {
      sessionFilter.value = sid
    }
    await loadPage(1)
  }

  /** 切换凭据后从第一页开始读取筛选结果。 */
  async function setCredentialFilter(hash: string | null) {
    credentialFilter.value = hash
    await loadPage(1)
  }

  // ---- 详情缓存 ----
  const detailCache = ref<Map<string, RecordedRequest>>(new Map())
  /** 缓存容量上限：done 记录含 MB 级正文，超出后按插入序淘汰最旧（Map 迭代序即插入序） */
  const DETAIL_CACHE_LIMIT = 50

  /** 写入并保持 LRU 语义：命中即提升为最新，超限淘汰最旧 */
  function touchDetailCache(id: string, record: RecordedRequest) {
    detailCache.value.delete(id)
    detailCache.value.set(id, record)
    while (detailCache.value.size > DETAIL_CACHE_LIMIT) {
      const oldest = detailCache.value.keys().next().value
      if (oldest === undefined) break
      detailCache.value.delete(oldest)
    }
  }

  async function loadDetail(id: string): Promise<RecordedRequest | undefined> {
    // 缓存的是进行中状态（等待响应/传输中）时重新 fetch（可能已推进或完成）
    const cached = detailCache.value.get(id)
    if (cached && cached.state !== 'streaming' && cached.state !== 'pending') return cached

    try {
      const record = await fetchDetail(id)
      touchDetailCache(id, record)
      return record
    } catch (e) {
      console.warn(`[store] 加载详情失败: ${formatErrorChain(e)}`)
      // 如果 fetch 失败但有缓存，返回缓存
      return cached ?? undefined
    }
  }

  function updateDetailInCache(id: string, patch: Partial<RecordedRequest>) {
    const existing = detailCache.value.get(id)
    if (existing) {
      touchDetailCache(id, { ...existing, ...patch })
    }
  }

  // ---- 初始化 ----
  startSSE()

  return {
    items, page, pageSize, total, loading, totalPages, counts, activeFilter, sessionFilter, credentialFilter, listError,
    loadPage, loadStats, setFilter, setSessionFilter, setCredentialFilter,
    detailCache, loadDetail, updateDetailInCache,
    onStreamDone, onListUpdate,
  }
})

