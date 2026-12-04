import { createApp, h, reactive, watch } from 'vue'
import CompressionSettings from './components/CompressionSettings.vue'
import type { CompressionOptions } from './types'

// 客户端管理页复用服务端组件；配置状态由宿主页面持有。
function mount(element: Element, initial: CompressionOptions, changed: (value: CompressionOptions) => void): () => void {
  const options = reactive<CompressionOptions>({ ...initial, response: [...initial.response] })
  const app = createApp({
    setup() {
      watch(options, value => changed({ ...value, response: [...value.response] }), { deep: true })
      return () => h(CompressionSettings, { options })
    },
  })
  app.mount(element)
  return () => app.unmount()
}

Object.assign(window, { mountSSEICompression: mount })
