import { defineConfig } from 'vite'
import vue from '@vitejs/plugin-vue'
import { fileURLToPath } from 'node:url'

// 生成可嵌入 Go 客户端的独立组件，复用同一份 Vue 实现。
export default defineConfig({
  plugins: [vue()],
  define: { 'process.env.NODE_ENV': JSON.stringify('production') },
  build: {
    outDir: fileURLToPath(new URL('../client/src/webui/assets', import.meta.url)),
    emptyOutDir: false,
    lib: {
      entry: fileURLToPath(new URL('./src/client-compression.ts', import.meta.url)),
      name: 'SSEICompression',
      formats: ['iife'],
      fileName: () => 'compression.js',
      cssFileName: 'compression',
    },
  },
})
