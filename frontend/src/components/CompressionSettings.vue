<script setup lang="ts">
import { computed } from 'vue'
import type { CompressionOptions } from '../types'

/** 父页面持有草稿；各上游的压缩配置独立保存。 */
const props = defineProps<{ options: CompressionOptions }>()

/**
 * 界面按「减少哪一段流量」组织，一个意图对应后端的两个开关：
 * 「向上游协商」让上游返回压缩内容；「直接返回压缩内容」进一步避免代理到客户端这一段解压后变大。
 * 未压缩的上游响应只在「直接返回压缩内容」时才由代理压缩。
 */
type DeliveryMode = 'negotiate' | 'compressed'

const deliveryMode = computed<DeliveryMode>({
  get: () => props.options.returnCompressed ? 'compressed' : 'negotiate',
  set: mode => {
    const compressed = mode === 'compressed'
    props.options.returnCompressed = compressed
    props.options.compressIdentity = compressed
  },
})

const ALGORITHMS = ['gzip', 'br', 'zstd', 'deflate'] as const

/** 任一响应编码被勾选后，客户端与上游之间才存在压缩协商。 */
const negotiationEnabled = computed(() => props.options.response.length > 0)

function setNegotiation(enabled: boolean): void {
  props.options.response = enabled ? ['gzip', 'br', 'zstd'] : []
  if (!enabled) deliveryMode.value = 'negotiate'
}
</script>

<template>
  <div class="compression-settings">
    <section class="compression-section">
      <div class="compression-heading">
        <strong>上行：请求发往上游</strong>
        <span>减少代理到上游的请求流量</span>
      </div>
      <label class="compression-field"><span>请求体编码</span>
        <select v-model="options.request">
          <option :value="null">保持原样</option>
          <option value="gzip">gzip</option>
          <option value="deflate">deflate</option>
          <option value="br">br</option>
          <option value="zstd">zstd</option>
        </select>
      </label>
      <p class="compression-note">只压缩尚未压缩的请求体，已压缩的请求保持原样。请确认上游支持所选编码；需要压缩的请求若带有正文签名、校验或禁止转换声明，会被拒绝。</p>
    </section>

    <section class="compression-section">
      <div class="compression-heading">
        <strong>下行：响应返回客户端</strong>
        <span>减少上游到客户端的响应流量</span>
      </div>
      <label class="compression-toggle"><input type="checkbox" :checked="negotiationEnabled" @change="setNegotiation(($event.target as HTMLInputElement).checked)" />向上游协商压缩响应</label>
      <fieldset class="compression-algorithms" :disabled="!negotiationEnabled">
        <legend>可向上游声明的编码</legend>
        <label v-for="algorithm in ALGORITHMS" :key="algorithm" :class="{ selected: options.response.includes(algorithm) }">
          <input v-model="options.response" type="checkbox" :value="algorithm" />{{ algorithm }}
        </label>
      </fieldset>
      <div class="compression-behavior">
        <span class="behavior-label">客户端未声明 Accept-Encoding 时</span>
        <label><input v-model="deliveryMode" type="radio" value="negotiate" />解压后返回未压缩内容</label>
        <label><input v-model="deliveryMode" type="radio" value="compressed" />直接返回压缩内容</label>
        <small>直接返回可以省去代理到客户端这一段的流量，前提是客户端能够识别上游使用的编码。选择后，上游返回未压缩内容而客户端接受上方编码时，代理也会先压缩再返回。</small>
      </div>
      <p class="compression-note">客户端已声明 Accept-Encoding 时代理保留其要求。客户端明确拒绝未压缩内容，又不接受任何可用编码时，代理返回 406。zstd 需要运行时支持。</p>
    </section>
  </div>
</template>

<style scoped>
.compression-settings { display: grid; gap: 18px; margin: 18px 0 0; }
.compression-section { display: grid; gap: 12px; padding: 16px; border: 1px solid var(--border); border-radius: 10px; background: #fbfcfc; }
.compression-heading { display: flex; align-items: baseline; gap: 10px; flex-wrap: wrap; }
.compression-heading strong { font-size: 13px; }
.compression-heading span { color: var(--text-muted); font-size: 12px; }
.compression-field { display: grid; align-content: start; gap: 8px; color: var(--text-secondary); font-size: 12px; font-weight: 600; }
.compression-field select { width: 100%; max-width: 210px; border: 1px solid var(--border); border-radius: 8px; padding: 8px 10px; color: var(--text-primary); background: #fff; }
.compression-toggle, .compression-behavior label { display: inline-flex; align-items: center; gap: 8px; color: var(--text-primary); font-size: 12px; cursor: pointer; }
.compression-toggle input, .compression-behavior input { accent-color: var(--accent); }
.compression-algorithms { display: flex; flex-wrap: wrap; gap: 8px; border: 0; padding: 0; margin: 0; }
.compression-algorithms legend { margin-bottom: 8px; color: var(--text-secondary); font-size: 12px; font-weight: 600; float: left; width: 100%; }
.compression-algorithms:disabled { opacity: 0.5; }
.compression-algorithms label { display: inline-flex; align-items: center; gap: 5px; padding: 6px 10px; border: 1px solid var(--border); border-radius: 7px; background: #fff; color: var(--text-secondary); font-family: var(--font-mono); font-size: 11px; font-weight: 500; cursor: pointer; }
.compression-algorithms label.selected { border-color: #a8dcca; background: #eef9f4; color: #087f6a; }
.compression-behavior { display: grid; gap: 10px; padding-top: 12px; border-top: 1px solid var(--border); }
.compression-behavior .behavior-label { color: var(--text-secondary); font-size: 12px; font-weight: 600; }
.compression-behavior small, .compression-note { color: var(--text-muted); font-size: 11px; line-height: 1.6; }
.compression-note { margin: 0; }
</style>
