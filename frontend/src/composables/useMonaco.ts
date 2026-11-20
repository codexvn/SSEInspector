import { onUnmounted } from 'vue'
import type * as Monaco from 'monaco-editor'
import EditorWorker from 'monaco-editor/esm/vs/editor/editor.worker.js?worker'
import JsonWorker from 'monaco-editor/esm/vs/language/json/json.worker.js?worker'

let monaco: typeof Monaco | null = null
let loading: Promise<typeof Monaco> | null = null

/** 用 Vite 打包后的 Worker 处理编辑器任务，避免差异计算退回主线程。 */
export async function loadMonaco(): Promise<typeof Monaco> {
  if (monaco) return monaco
  globalThis.MonacoEnvironment ??= {
    getWorker: (_id, label) => label === 'json' ? new JsonWorker() : new EditorWorker(),
  }
  loading ??= import('monaco-editor')
    .then(module => { monaco = module; return module })
    .finally(() => { loading = null })
  return loading
}

/** 创建 Monaco 编辑器，组件销毁时自动 dispose */
export function useMonaco() {
  let editor: Monaco.editor.IStandaloneCodeEditor | null = null

  async function create(el: HTMLElement, value: string, lang = 'json') {
    const m = await loadMonaco()
    if (editor) {
      if (editor.getValue() !== value) editor.setValue(value)
      // 复用实例时同步语言：编辑器按内容类型切换（如 JSON → XML/Markdown），
      // 模型语言不同步会让高亮停留在首次创建的语言
      const model = editor.getModel()
      if (model && model.getLanguageId() !== lang) {
        m.editor.setModelLanguage(model, lang)
      }
      return editor
    }
    editor = m.editor.create(el, {
      value, language: lang, readOnly: true,
      minimap: { enabled: false }, lineNumbers: 'off',
      scrollBeyondLastLine: false, wordWrap: 'on',
      automaticLayout: true, theme: 'vs',
      renderLineHighlight: 'none',
      glyphMargin: false,
      lineDecorationsWidth: 4,
      lineNumbersMinChars: 0,
      overviewRulerLanes: 0,
      hideCursorInOverviewRuler: true,
      overviewRulerBorder: false,
      unicodeHighlight: { ambiguousCharacters: false, invisibleCharacters: false, nonBasicASCII: false },
    })
    editor.onDidContentSizeChange(() => {
      const h = Math.min(editor!.getContentHeight(), 500)
      el.style.height = h + 'px'
      editor!.layout()
    })
    requestAnimationFrame(() => editor!.layout())
    return editor
  }

  onUnmounted(() => {
    if (editor) {
      editor.dispose()
      editor = null
    }
  })

  return { create }
}
