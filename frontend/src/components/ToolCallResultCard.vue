<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import { fetchToolCallPair } from '../api'
import { serializeResultValue } from '../media-block'
import JsonViewer from './JsonViewer.vue'
import { formatErrorChain } from '../error'

const props = withDefaults(defineProps<{
  toolCallId: string
  toolName?: string
  result?: unknown
  empty?: boolean
  /** 服务端工具结果没有对应的工具调用记录，关闭悬停配对查询 */
  pairing?: boolean
}>(), {
  pairing: true,
})

const hoverData = ref<string | null>(null)
const loading = ref(false)
const resultText = computed(() => serializeResultValue(props.result ?? ''))
// 组件可能被复用（:key 变化前的过渡窗口）：代际计数丢弃过期响应，
// props 变化时重置悬停态，与 ToolCallCard 的防护对齐
let generation = 0

async function onEnter() {
  if (!props.pairing || !props.toolName || hoverData.value || loading.value) return
  const current = ++generation
  loading.value = true
  try {
    const pair = await fetchToolCallPair(props.toolName, props.toolCallId)
    if (current !== generation) return
    hoverData.value = pair.nextRequest ?? null
  } catch (error) {
    if (current !== generation) return
    console.warn(`[ToolCallResultCard] 加载工具配对失败: ${formatErrorChain(error)}`)
    hoverData.value = null
  } finally {
    if (current === generation) loading.value = false
  }
}

watch(() => [props.toolCallId, props.toolName], () => {
  generation++
  hoverData.value = null
  loading.value = false
})

function onLeave() {
  hoverData.value = null
}
</script>

<template>
  <div class="tool-result-card" @mouseenter="onEnter" @mouseleave="onLeave">
    <div class="tool-result-header">
      <span class="tool-result-title">工具结果</span>
      <span v-if="toolName" class="tool-name">{{ toolName }}</span>
      <span class="tool-id">{{ toolCallId }}</span>
      <div v-if="hoverData" class="tool-tip-popup">
        <div class="tool-tip-name">{{ toolName || 'tool' }}</div>
        <JsonViewer :value="hoverData" />
      </div>
    </div>
    <div v-if="empty" class="empty-result">空结果</div>
    <JsonViewer v-else :value="resultText" />
  </div>
</template>

<style scoped>
.tool-result-card {
  background: var(--bg-card);
  border-radius: var(--radius);
  box-shadow: var(--shadow-sm);
  overflow: hidden;
  margin-bottom: 12px;
  border-left: 4px solid #ab47bc;
}

.tool-result-header {
  position: relative;
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 10px 16px;
  background: #ede7f6;
  border-bottom: 1px solid #d1c4e9;
}

.tool-result-title,
.tool-name {
  font-size: 11px;
  font-weight: 700;
  color: #7b1fa2;
}

.tool-name {
  font-family: var(--font-mono);
}

.tool-id {
  font-family: var(--font-mono);
  color: var(--text-muted);
  font-size: 11px;
}

.empty-result {
  padding: 10px 16px;
  color: var(--text-muted);
  font-size: 11px;
  font-style: italic;
  background: var(--bg-inset);
}

.tool-result-header:hover .tool-tip-popup,
.tool-tip-popup:hover {
  display: block;
}

.tool-tip-popup {
  display: none;
  position: absolute;
  top: 100%;
  left: 0;
  z-index: 100;
  background: var(--bg-card);
  border: 1px solid var(--border);
  border-radius: var(--radius);
  box-shadow: var(--shadow-lg);
  padding: 12px 16px;
  min-width: 320px;
  max-width: 480px;
}

.tool-tip-name {
  display: inline-block;
  font-family: var(--font-mono);
  font-size: 11px;
  font-weight: 700;
  color: #4338ca;
  background: #eef2ff;
  padding: 4px 10px;
  border-radius: 5px;
  border: 1px solid #c7d2fe;
  margin-bottom: 8px;
}
</style>
