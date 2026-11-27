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

/** 链路图只呈现代理已经做出的结论，用户不需要把开关翻译成行为。 */
const requestLabel = computed(() => props.options.request ? '代理压缩请求' : '原样转发')
const negotiateLabel = computed(() => negotiationEnabled.value ? props.options.response.join(' / ') : '不协商')

/** 代理到客户端这一段的结果由「是否协商」和「交付方式」共同决定。 */
const deliveryLabel = computed(() => {
  if (!negotiationEnabled.value) return '原样返回'
  return deliveryMode.value === 'compressed' ? '压缩内容' : '未压缩内容'
})

/**
 * 客户端是否声明 Accept-Encoding 决定代理的介入程度，这是用户最容易误解的一点，
 * 因此直接把两种情形并列展示，而不是藏在说明文字里。
 */
const clientCases = computed(() => {
  const negotiated = negotiationEnabled.value
  const direct = deliveryMode.value === 'compressed'
  const offer = props.options.response.join(' / ') || '无可用编码'
  return [
    {
      condition: '客户端未声明可接受编码',
      result: negotiated ? deliveryLabel.value : '原样返回',
      note: negotiated
        ? (direct ? `代理向上游协商 ${offer}，压缩字节直接交给客户端；上游未压缩时由代理压缩。` : `代理向上游协商 ${offer}，解压后把未压缩内容交给客户端。`)
        : '代理不介入，上游返回什么就转发什么。',
    },
    {
      condition: '客户端已声明可接受编码',
      result: direct ? '按客户端声明' : '上游编码原样透传',
      note: direct
        ? '上游未压缩时，代理按客户端声明压缩。'
        : '代理把客户端的声明原样转交上游，不改变响应编码。',
    },
  ]
})
</script>

<template>
  <div class="flow">
    <div class="flow-canvas">
      <div class="flow-row">
        <span class="row-label">请求</span>
        <div class="flow-track request-track">
          <div class="node edge">客户端</div>
          <div class="wire passthrough"><span>原样</span></div>
          <div class="node proxy">代理</div>
          <div class="wire configurable request" :class="{ active: options.request }">
            <span class="wire-state">{{ requestLabel }}</span>
            <select v-model="options.request" class="wire-select" aria-label="请求体编码">
              <option :value="null">不压缩</option>
              <option value="gzip">gzip</option>
              <option value="deflate">deflate</option>
              <option value="br">br</option>
              <option value="zstd">zstd</option>
            </select>
            <span class="wire-hint">已压缩的请求原样透传。</span>
          </div>
          <div class="node edge">上游</div>
        </div>
      </div>

      <div class="flow-row">
        <span class="row-label">响应</span>
        <div class="flow-track response-track">
          <div class="node edge">上游</div>
          <div class="wire configurable inbound" :class="{ active: negotiationEnabled }">
            <span class="wire-state">{{ negotiateLabel }}</span>
            <div class="wire-controls">
              <button type="button" class="wire-toggle" :aria-pressed="negotiationEnabled" @click="setNegotiation(!negotiationEnabled)">{{ negotiationEnabled ? '协商已开启' : '协商未开启' }}</button>
              <label v-for="algorithm in ALGORITHMS" :key="algorithm" class="algorithm" :class="{ selected: options.response.includes(algorithm), off: !negotiationEnabled }">
                <input v-model="options.response" type="checkbox" :value="algorithm" :disabled="!negotiationEnabled" />{{ algorithm }}
              </label>
            </div>
          </div>
          <div class="node proxy">代理</div>
          <div class="wire configurable outbound" :class="{ active: deliveryMode === 'compressed' }">
            <span class="wire-state">{{ deliveryLabel }}</span>
            <div class="wire-controls">
              <label class="mode" :class="{ selected: deliveryMode === 'negotiate' }"><input v-model="deliveryMode" type="radio" value="negotiate" />解压后返回</label>
              <label class="mode" :class="{ selected: deliveryMode === 'compressed' }"><input v-model="deliveryMode" type="radio" value="compressed" />直接返回压缩内容</label>
            </div>
          </div>
          <div class="node edge">客户端</div>
        </div>
      </div>

      <p class="canvas-note">客户端未声明可接受编码时，代理才代为协商；客户端已声明时原样转交。客户端明确拒绝未压缩内容，又不接受任何可用编码时，代理返回 406。</p>
    </div>
    <div class="delivery">
      <div class="delivery-head"><span class="delivery-title">当前设置下的实际结果</span></div>
      <table class="case-table">
        <thead><tr><th>客户端情形</th><th>代理实际返回</th><th>说明</th></tr></thead>
        <tbody>
          <tr v-for="item in clientCases" :key="item.condition">
            <td class="case">{{ item.condition }}</td>
            <td><span class="result">{{ item.result }}</span></td>
            <td class="explain">{{ item.note }}</td>
          </tr>
        </tbody>
      </table>
    </div>  </div>
</template>

<style scoped>
.flow { display: grid; gap: 14px; margin: 18px 0 0; container-type: inline-size; }

/* 代理居中，它左右两侧的连线是代理能够配置的两段；另一侧的连线代理无法改变。 */
.flow-canvas { display: grid; gap: 12px; padding: 16px; border: 1px solid var(--border); border-radius: 10px; background: #fbfcfc; }
.flow-row { display: grid; grid-template-columns: 44px minmax(0, 1fr); align-items: center; gap: 10px; }
.row-label { color: var(--text-secondary); font-size: 11px; font-weight: 600; }
.flow-track { display: grid; align-items: stretch; }
/* 请求行只有「代理 → 上游」一个控件，空间向右倾斜；响应行两段都有控件，平分空间。 */
.flow-track.request-track { grid-template-columns: auto minmax(60px, .5fr) auto minmax(220px, 1.5fr) auto; column-gap: 10px; }
.flow-track.response-track { grid-template-columns: auto minmax(180px, 1.25fr) auto minmax(180px, 1.25fr) auto; column-gap: 10px; }
.node { display: grid; place-items: center; min-width: 64px; padding: 10px 12px; border: 1px solid var(--border); border-radius: 10px; background: #fff; color: var(--text-primary); font-size: 12px; font-weight: 600; white-space: nowrap; }
.node.proxy { border-color: #c7d2fe; background: #eef2ff; color: #3730a3; }

.wire { position: relative; display: grid; align-content: center; justify-items: start; gap: 6px; color: var(--text-muted); font-size: 11px; }
/* 代理无法改变的连线只画一条细线，表示原样经过。 */
.wire.passthrough { justify-items: center; }
/* 细线向两侧各延伸 10px，贴住相邻节点，避免视觉断口。 */
.wire.passthrough::before { content: ''; position: absolute; top: 50%; left: -10px; right: -10px; height: 1px; background: var(--border); }
.wire.passthrough span { position: relative; padding: 0 8px; background: #fbfcfc; }
.wire.configurable { padding: 10px 14px; border: 1px dashed var(--border); border-radius: 8px; background: #fff; }
.wire.configurable.active { border-style: solid; border-color: #c7d2fe; background: #f5f7ff; }
.wire-state { padding: 2px 8px; border-radius: 999px; background: var(--bg-inset); color: var(--text-secondary); font-family: var(--font-mono); font-size: 11px; font-weight: 600; white-space: nowrap; }
.wire.configurable.active .wire-state { background: #fff; color: #3730a3; }
.wire-controls { display: flex; align-items: center; flex-wrap: wrap; gap: 6px; }
.wire-select { min-width: 140px; border: 1px solid var(--border); border-radius: 7px; padding: 5px 8px; color: var(--text-primary); background: #fff; font-size: 12px; }
.wire-toggle { padding: 4px 10px; border: 1px solid var(--border); border-radius: 999px; background: #fff; color: var(--text-secondary); font-size: 11px; cursor: pointer; }
.wire-toggle[aria-pressed='true'] { border-color: #c7d2fe; background: #eef2ff; color: #3730a3; }
.algorithm, .mode { display: inline-flex; align-items: center; gap: 4px; padding: 4px 8px; border: 1px solid var(--border); border-radius: 7px; background: #fff; color: var(--text-secondary); font-size: 11px; cursor: pointer; }
.algorithm { font-family: var(--font-mono); }
.algorithm.selected, .mode.selected { border-color: #c7d2fe; background: #eef2ff; color: #3730a3; }
.algorithm.off { opacity: 0.45; }
.algorithm input, .mode input { accent-color: var(--accent); }
/* 箭头标出数据流向：两行都由左向右，箭头画在连线靠目标节点的一端。 */
.wire::after {
  content: ''; position: absolute; top: 50%; right: -10px; transform: translateY(-50%);
  border-left: 7px solid var(--wire-arrow, #cbd5e1);
  border-top: 5px solid transparent; border-bottom: 5px solid transparent;
}
.wire.passthrough { --wire-arrow: #a5b4fc; }
.wire.active { --wire-arrow: #818cf8; }
.wire-hint { color: var(--text-muted); font-size: 11px; line-height: 1.5; }
.canvas-note { margin: 0; color: var(--text-muted); font-size: 11px; line-height: 1.6; }
.delivery { display: grid; gap: 10px; padding: 14px 16px; border: 1px solid var(--border); border-radius: 10px; background: #fff; }
.delivery-head { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.delivery-title { color: var(--text-primary); font-size: 12px; font-weight: 600; }
.delivery-chip { padding: 2px 10px; border-radius: 999px; background: #eef2ff; color: #3730a3; font-size: 11px; font-weight: 600; }
.delivery-modes { display: grid; grid-template-columns: 1fr 1fr; gap: 10px; }
.mode { display: flex; gap: 10px; padding: 10px 12px; border: 1px solid var(--border); border-radius: 8px; background: #fff; cursor: pointer; }
.mode.selected { border-color: #c7d2fe; background: #eef2ff; }
.mode input { margin-top: 2px; accent-color: var(--accent); }
.mode-body { display: grid; gap: 3px; }
.mode-body strong { color: var(--text-primary); font-size: 12px; }
.mode-body span { color: var(--text-secondary); font-size: 11px; line-height: 1.5; }

.case-table { width: 100%; border-collapse: collapse; font-size: 11px; }
.case-table th { padding: 6px 10px; border-bottom: 1px solid var(--border); color: var(--text-secondary); font-weight: 600; text-align: left; white-space: nowrap; }
.case-table td { padding: 6px 10px; border-bottom: 1px solid var(--border); color: var(--text-primary); vertical-align: top; line-height: 1.5; }
.case-table tr:last-child td { border-bottom: 0; }
.case { white-space: nowrap; }
.result { font-family: var(--font-mono); font-size: 11px; font-weight: 600; color: #3730a3; }
.explain { color: var(--text-secondary); }
.delivery-note { margin: 0; color: var(--text-muted); font-size: 11px; line-height: 1.6; }

/* 布局按组件自身可用宽度切换：默认上游卡片与规则卡片内的宽度不同，视口断点覆盖不到两种情况。 */
@container (max-width: 640px) {
  .flow-row { grid-template-columns: 1fr; }
  .flow-track.request-track,
  .flow-track.response-track { grid-template-columns: 1fr; gap: 10px; justify-items: start; }
  .wire.passthrough { display: none; }
  /* 纵向排列时数据由上向下流动：箭头改为向下，画在连线靠下一节点的一端，水平居中。 */
  .wire::after {
    top: auto; right: auto; left: 50%; bottom: -10px;
    transform: translateX(-50%);
    border-left: 5px solid transparent;
    border-right: 5px solid transparent;
    border-top: 7px solid var(--wire-arrow, #cbd5e1);
    border-bottom: 0;
  }
}
</style>
