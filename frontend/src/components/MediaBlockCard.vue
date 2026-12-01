<script setup lang="ts">
import { computed, ref } from 'vue'
import { formatBytes } from '../format'
import type { MediaBlockKind } from '../media-block'

/**
 * 多模态内容卡片：图片直接内联预览，音频提供播放器，文档与文件提供打开入口。
 * 原始结构信息在用户展开后格式化，避免提前处理大型多模态数据。
 */
const props = defineProps<{
  kind: MediaBlockKind
  mediaType?: string
  filename?: string
  src?: string
  base64?: string
  sizeBytes?: number
  detail?: string
  meta?: Record<string, unknown>
}>()

const kindLabel: Record<MediaBlockKind, string> = {
  image: '图片',
  document: '文档',
  audio: '音频',
  video: '视频',
  file: '文件',
}

const loadFailed = ref(false)
const showMeta = ref(false)

const source = computed(() => {
  if (props.src) return props.src
  if (!props.base64) return undefined
  return `data:${props.mediaType || 'application/octet-stream'};base64,${props.base64}`
})
const sizeLabel = computed(() => (props.sizeBytes === undefined ? undefined : formatBytes(props.sizeBytes)))
const title = computed(() => props.filename ?? kindLabel[props.kind])
const formattedMeta = computed(() => showMeta.value && props.meta ? JSON.stringify(props.meta, null, 2) : '')
</script>

<template>
  <div class="media-card" :class="`media-${kind}`">
    <div class="media-header">
      <span class="media-kind">{{ kindLabel[kind] }}</span>
      <span v-if="filename" class="media-name">{{ filename }}</span>
      <span v-if="mediaType" class="media-type">{{ mediaType }}</span>
      <span v-if="sizeLabel" class="media-size">{{ sizeLabel }}</span>
      <span v-if="detail" class="media-detail">{{ detail }}</span>
      <span class="media-actions">
        <a v-if="source" :href="source" target="_blank" rel="noopener">新窗口打开</a>
        <button v-if="meta" type="button" class="media-toggle" @click="showMeta = !showMeta">
          {{ showMeta ? '收起信息' : '结构信息' }}
        </button>
      </span>
    </div>

    <div v-if="kind === 'image' && source && !loadFailed" class="media-body">
      <a :href="source" target="_blank" rel="noopener" class="media-image-link">
        <img :src="source" :alt="title" loading="lazy" @error="loadFailed = true">
      </a>
    </div>
    <div v-else-if="kind === 'audio' && source" class="media-body">
      <audio controls :src="source"></audio>
    </div>
    <div v-else-if="kind === 'video' && source" class="media-body">
      <video controls :src="source"></video>
    </div>
    <div v-else-if="kind === 'file'" class="media-body media-placeholder">
      <span class="media-filename">{{ title }}</span>
      <span class="media-hint">{{ source ? '按文件处理，可在新窗口打开' : '未附带可加载的数据' }}</span>
    </div>
    <div v-else-if="source" class="media-body media-placeholder">
      <span class="media-filename">{{ title }}</span>
      <span class="media-hint">通过「新窗口打开」查看</span>
    </div>
    <div v-else class="media-body media-placeholder">
      <span class="media-filename">{{ title }}</span>
      <span class="media-hint">图片来源不可用，仅显示结构信息</span>
    </div>

    <pre v-if="showMeta && meta" class="media-meta">{{ formattedMeta }}</pre>
  </div>
</template>

<style scoped>
.media-card {
  /* 预览高度上限：图片与结构信息各留一屏内的可视区域 */
  --media-image-max-height: 360px;
  --media-meta-max-height: 320px;
  background: var(--bg-card);
  border-radius: var(--radius);
  box-shadow: var(--shadow-sm);
  overflow: hidden;
  margin-bottom: 12px;
  border-left: 4px solid #26a69a;
  min-width: 0;
}

.media-header {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px;
  padding: 10px 16px;
  background: #e0f2f1;
  border-bottom: 1px solid #b2dfdb;
  font-size: 11px;
}

.media-kind {
  font-weight: 700;
  color: #00695c;
}

.media-name {
  font-family: var(--font-mono);
  font-weight: 700;
  color: var(--text-primary);
  word-break: break-all;
}

.media-type {
  font-family: var(--font-mono);
  color: #00796b;
}

.media-size,
.media-detail {
  color: var(--text-muted);
  font-family: var(--font-mono);
}

.media-actions {
  margin-left: auto;
  display: inline-flex;
  align-items: center;
  gap: 10px;
}

.media-actions a {
  color: var(--accent);
  font-weight: 700;
  text-decoration: none;
}

.media-actions a:hover {
  text-decoration: underline;
}

.media-toggle {
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--bg-card);
  color: var(--text-secondary);
  cursor: pointer;
  font-size: 11px;
  padding: 3px 8px;
}

.media-toggle:hover {
  border-color: var(--accent);
  color: var(--accent);
}

.media-body {
  display: flex;
  align-items: center;
  justify-content: center;
  padding: 14px 16px;
  min-height: 80px;
  background:
    repeating-conic-gradient(rgba(0, 0, 0, .04) 0% 25%, transparent 0% 50%) 50% / 16px 16px;
}

.media-image-link {
  display: block;
  max-width: 100%;
}

.media-body img {
  display: block;
  max-width: 100%;
  max-height: var(--media-image-max-height);
  object-fit: contain;
  border-radius: var(--radius-sm);
  box-shadow: 0 2px 8px rgba(0, 0, 0, .12);
}

.media-body audio,
.media-body video {
  width: 100%;
  max-width: 640px;
}

.media-placeholder {
  flex-direction: column;
  gap: 6px;
  background: var(--bg-inset);
}

.media-filename {
  color: var(--text-primary);
  font-family: var(--font-mono);
  font-size: 12px;
  font-weight: 700;
  word-break: break-all;
}

.media-hint {
  color: var(--text-muted);
  font-size: 11px;
}

.media-meta {
  margin: 0;
  padding: 12px 16px;
  background: var(--bg-inset);
  border-top: 1px solid var(--border);
  font-family: var(--font-mono);
  font-size: 12px;
  line-height: 1.6;
  color: var(--text-secondary);
  white-space: pre-wrap;
  word-break: break-word;
  max-height: var(--media-meta-max-height);
  overflow: auto;
}
</style>
