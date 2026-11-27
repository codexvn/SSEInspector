// 开源字体随构建产物一起分发，不依赖访问者系统安装的字体。
// 中文字体按 Unicode 范围拆成多个子集，浏览器只下载页面实际用到的部分。
import '@fontsource-variable/noto-sans-sc'
import '@fontsource-variable/jetbrains-mono'
import { createApp } from 'vue'
import { createPinia } from 'pinia'
import router from './router'
import App from './App.vue'

const app = createApp(App)
app.use(createPinia())
app.use(router)
app.mount('#app')
