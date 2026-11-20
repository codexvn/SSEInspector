<script setup lang="ts">
import { onBeforeUnmount, ref, toRaw, watch } from 'vue'
import type * as Monaco from 'monaco-editor'
import { loadMonaco } from '../composables/useMonaco'
import { formatErrorChain } from '../error'
import DiffInputWorker from '../workers/diff-input.worker?worker'
import type { DiffInput, DiffText } from '../workers/diff-input.worker'

const props = withDefaults(defineProps<{
  oldValue: unknown
  newValue: unknown
  requestBody?: boolean
  mode?: 'unified' | 'split'
  context?: number
  collapsed?: boolean
}>(), {
  requestBody: false,
  mode: 'unified',
  context: 3,
  collapsed: true,
})

const editorHost = ref<HTMLElement | null>(null)
const ready = ref(false)
const calculatingMessage = '正在计算差异…'
const statusMessage = ref(calculatingMessage)
let editor: Monaco.editor.IStandaloneDiffEditor | undefined
let original: Monaco.editor.ITextModel | undefined
let modified: Monaco.editor.ITextModel | undefined
let identicalText = false

function layoutOptions(): Monaco.editor.IDiffEditorOptions {
  return {
    renderSideBySide: props.mode === 'split',
    useInlineViewWhenSpaceIsLimited: false,
    hideUnchangedRegions: {
      enabled: props.collapsed,
      contextLineCount: props.context,
    },
  }
}

function releaseModels() {
  editor?.setModel(null)
  original?.dispose()
  modified?.dispose()
  original = undefined
  modified = undefined
}

function showError(cause: unknown) {
  releaseModels()
  statusMessage.value = '无法计算差异，请关闭后重试。'
  console.warn(`[DiffViewer] 无法计算差异: ${formatErrorChain(cause)}`)
}

watch(
  () => [editorHost.value, props.oldValue, props.newValue, props.requestBody] as const,
  ([host, oldValue, newValue, requestBody], _previous, onCleanup) => {
    if (!host) return
    ready.value = false
    statusMessage.value = calculatingMessage
    releaseModels()

    let worker: Worker | undefined
    let current = true
    onCleanup(() => {
      current = false
      worker?.terminate()
    })

    try {
      worker = new DiffInputWorker()
      worker.onmessage = async ({ data }: MessageEvent<DiffText>) => {
        worker?.terminate()
        try {
          const monaco = await loadMonaco()
          if (!current) return
          if (!editor) {
            editor = monaco.editor.createDiffEditor(host, {
              ...layoutOptions(),
              readOnly: true,
              automaticLayout: true,
              minimap: { enabled: false },
              scrollBeyondLastLine: false,
              diffAlgorithm: 'advanced',
              ignoreTrimWhitespace: false,
              // 完整计算由 Monaco Worker 执行，折叠设置仅影响可见行。
              maxComputationTime: 0,
              maxFileSize: 0,
              stopRenderingLineAfter: -1,
            })
            editor.onDidUpdateDiff(() => {
              const changes = editor?.getLineChanges()
              if (changes == null) return
              // Monaco 的文本模型会规范化换行符。只有两侧文本相同时才显示无差异。
              statusMessage.value = changes.length > 0
                ? ''
                : identicalText ? '（无差异）' : '两侧文本有差异，编辑器未标出行级变更。'
              ready.value = true
            })
          }
          identicalText = data.identical
          original = monaco.editor.createModel(data.oldText, 'plaintext')
          modified = monaco.editor.createModel(data.newText, 'plaintext')
          editor.setModel({ original, modified })
        } catch (cause) {
          if (current) showError(cause)
        }
      }
      worker.onerror = event => {
        event.preventDefault()
        worker?.terminate()
        if (current) showError(event.error ?? new Error(event.message))
      }
      worker.postMessage({
        oldValue: toRaw(oldValue),
        newValue: toRaw(newValue),
        requestBody,
      } satisfies DiffInput)
    } catch (cause) {
      worker?.terminate()
      showError(cause)
    }
  },
)

watch(() => [props.mode, props.collapsed, props.context], () => {
  editor?.updateOptions(layoutOptions())
})

onBeforeUnmount(() => {
  releaseModels()
  editor?.dispose()
  editor = undefined
})

/** 上一处和下一处变更由编辑器负责定位，变更行无需提前挂载。 */
function jumpToChange(direction: 'prev' | 'next') {
  if (ready.value) editor?.goToDiff(direction === 'prev' ? 'previous' : 'next')
}

defineExpose({ jumpToChange })
</script>

<template>
  <div class="diff-viewer">
    <div v-if="statusMessage" class="diff-status" role="status">{{ statusMessage }}</div>
    <div ref="editorHost" class="diff-editor" :class="{ 'diff-editor-pending': !ready }"></div>
  </div>
</template>

<style scoped>
.diff-viewer {
  display: flex;
  flex: 1;
  flex-direction: column;
  min-width: 0;
  min-height: 0;
}
.diff-editor {
  flex: 1;
  min-height: 0;
  min-width: 0;
}
.diff-editor-pending { visibility: hidden; }
.diff-status {
  padding: 12px 16px;
  font-size: 0.82rem;
  color: var(--text-muted);
}
</style>
