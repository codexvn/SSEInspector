<script setup lang="ts">
import { computed, nextTick, ref, watch, type ComponentPublicInstance } from 'vue'
import SystemMessageCard from './SystemMessageCard.vue'
import UserMessageCard from './UserMessageCard.vue'
import AssistantTextCard from './AssistantTextCard.vue'
import AssistantThinkingCard from './AssistantThinkingCard.vue'
import ToolCallCard from './ToolCallCard.vue'
import ToolCallResultCard from './ToolCallResultCard.vue'
import MessageMetaCard from './MessageMetaCard.vue'
import ToolsListCard from './ToolsListCard.vue'
import RawJsonCard from './RawJsonCard.vue'
import MediaBlockCard from './MediaBlockCard.vue'
import type { ApiEndpoint } from '../types'
import { buildGroups, type MessageFlowCardType, type MessageFlowGroupDescriptor } from '../message-flow'

const props = defineProps<{
  body: Record<string, unknown>
  previousBody?: Record<string, unknown>
  apiEndpoint: ApiEndpoint
}>()

const format = computed(() => props.apiEndpoint)
const groups = computed<MessageFlowGroupDescriptor[]>(() => buildGroups(props.body, format.value, props.previousBody))
const newGroupCount = computed(() => groups.value.filter(group => group.isNew).length)
const totalGroupCount = computed(() => groups.value.length)
const expandedGroupIds = ref(new Set<string>())
const activeGroupId = ref('')
const groupElements = new Map<string, HTMLElement>()
const scrollBody = ref<HTMLElement | null>(null)
const activeGroupIndex = computed(() => groups.value.findIndex(group => group.id === activeGroupId.value))
const activeGroupPosition = computed(() => activeGroupIndex.value >= 0 ? activeGroupIndex.value + 1 : 0)
watch(groups, (nextGroups, previousGroups) => {
  const nextIds = new Set(nextGroups.map(group => group.id))
  // 首次只展开开头的三组。分组更新时保留用户的展开和折叠操作。
  expandedGroupIds.value = new Set(previousGroups
    ? [...expandedGroupIds.value].filter(id => nextIds.has(id))
    : nextGroups.slice(0, 3).map(group => group.id))
  if (!nextIds.has(activeGroupId.value)) activeGroupId.value = nextGroups[0]?.id ?? ''
}, { immediate: true })

function isGroupExpanded(groupId: string): boolean {
  return expandedGroupIds.value.has(groupId)
}

function toggleGroup(groupId: string) {
  const expanded = expandedGroupIds.value
  if (expanded.has(groupId)) expanded.delete(groupId)
  else expanded.add(groupId)
}

function setGroupElement(groupId: string, element: Element | ComponentPublicInstance | null) {
  if (element instanceof HTMLElement) groupElements.set(groupId, element)
  else groupElements.delete(groupId)
}

function focusGroup(index: number) {
  const group = groups.value[index]
  if (!group) return
  activeGroupId.value = group.id
  expandedGroupIds.value.add(group.id)
  nextTick(() => {
    const container = scrollBody.value
    const target = groupElements.get(group.id)
    if (!container || !target || activeGroupId.value !== group.id) return
    // 顶栏在滚动容器之外。待目标正文挂载后，再按容器的可视区域定位。
    const offset = target.getBoundingClientRect().top - container.getBoundingClientRect().top
    container.scrollTop += offset - container.clientTop
  })
}

function focusPreviousGroup() {
  focusGroup(Math.max(activeGroupIndex.value - 1, 0))
}

function focusNextGroup() {
  const currentIndex = activeGroupIndex.value < 0 ? 0 : activeGroupIndex.value
  focusGroup(Math.min(currentIndex + 1, groups.value.length - 1))
}

function timelineTitle(group: MessageFlowGroupDescriptor, index: number): string {
  return `#${index + 1} ${group.title} ${group.badges.join(' ')}`
}

function componentFor(type: MessageFlowCardType) {
  return {
    system_message: SystemMessageCard,
    user_message: UserMessageCard,
    assistant_text: AssistantTextCard,
    assistant_thinking: AssistantThinkingCard,
    tool_call_request: ToolCallCard,
    tool_call_result: ToolCallResultCard,
    message_meta: MessageMetaCard,
    tools_list: ToolsListCard,
    media_block: MediaBlockCard,
    raw_json: RawJsonCard,
  }[type]
}
</script>

<template>
  <div class="msg-flow">
    <div class="msg-flow-sticky-head">
      <div class="msg-flow-toolbar">
        <span class="msg-flow-total">总数 {{ totalGroupCount }}</span>
        <span class="msg-flow-current">当前 {{ activeGroupPosition }} / {{ totalGroupCount }}</span>
        <button class="msg-flow-nav-btn" type="button" :disabled="activeGroupIndex <= 0" @click="focusPreviousGroup">上一个</button>
        <button class="msg-flow-nav-btn" type="button" :disabled="activeGroupIndex < 0 || activeGroupIndex >= totalGroupCount - 1" @click="focusNextGroup">下一个</button>
      </div>
      <div v-if="newGroupCount" class="msg-flow-new-summary">
        本次新增 {{ newGroupCount }} 组内容
      </div>
    </div>
    <div class="msg-flow-body" ref="scrollBody">
    <div
      v-for="(group, index) in groups"
      :key="group.id"
      :ref="element => setGroupElement(group.id, element)"
      class="msg-flow-group"
      :class="{ 'msg-flow-group-new': group.isNew, 'msg-flow-group-active': activeGroupId === group.id }"
    >
      <button
        class="msg-flow-anchor"
        type="button"
        :title="timelineTitle(group, index)"
        @click.stop="focusGroup(index)"
      >
        #{{ index + 1 }}
      </button>
      <button class="msg-flow-group-head" type="button" :aria-expanded="isGroupExpanded(group.id)" @click="toggleGroup(group.id)">
        <div class="msg-flow-group-title">
          <span class="msg-flow-toggle">{{ isGroupExpanded(group.id) ? '收起' : '展开' }}</span>
          <span>{{ group.title }}</span>
          <span v-if="group.isNew" class="msg-flow-new-badge">新增</span>
        </div>
        <div class="msg-flow-group-badges">
          <span v-for="badge in group.badges" :key="badge" class="msg-flow-badge">{{ badge }}</span>
        </div>
        <div v-if="group.subtitle" class="msg-flow-group-subtitle">{{ group.subtitle }}</div>
      </button>
      <div v-if="isGroupExpanded(group.id)" class="msg-flow-group-body">
        <div v-for="card in group.cards" :key="card.id" class="msg-flow-item" :class="`flow-${card.type}`">
          <component :is="componentFor(card.type)" v-bind="card.props" />
        </div>
      </div>
    </div>
    </div>
  </div>
</template>

<style scoped>
.msg-flow {
  display: flex;
  flex-direction: column;
  gap: 0;
  min-width: 0;
  min-height: 0;
  max-width: 100%;
}

.msg-flow-sticky-head {
  flex-shrink: 0;
  display: flex;
  flex-direction: column;
  gap: 10px;
  margin-left: 4px;
  padding: 12px 14px 10px 52px;
  background: var(--bg-card);
  border-bottom: 1px solid var(--border);
}

.msg-flow-body {
  position: relative;
  flex: 1;
  min-height: 0;
  overflow-y: auto;
  margin-left: 4px;
  border-left: 2px solid var(--border);
  padding: 12px 14px 16px 52px;
}

.msg-flow-body .msg-flow-group + .msg-flow-group {
  margin-top: 12px;
}

.msg-flow-toolbar {
  display: flex;
  align-items: center;
  gap: 8px;
  padding: 8px 10px;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: rgba(255,255,255,.94);
  box-shadow: var(--shadow-sm);
}

.msg-flow-total,
.msg-flow-current {
  color: var(--text-secondary);
  font-family: var(--font-mono);
  font-size: 11px;
  white-space: nowrap;
}

.msg-flow-current {
  margin-right: auto;
}

.msg-flow-nav-btn {
  border: 1px solid var(--border);
  border-radius: var(--radius-sm);
  background: var(--bg-card);
  color: var(--text-secondary);
  cursor: pointer;
  font-size: 11px;
  font-weight: 700;
  min-height: 28px;
  padding: 4px 10px;
}

.msg-flow-nav-btn:hover:not(:disabled) {
  border-color: var(--accent);
  color: var(--accent);
}

.msg-flow-nav-btn:disabled {
  cursor: default;
  opacity: .42;
}

.msg-flow-new-summary {
  align-self: flex-start;
  padding: 5px 10px;
  border: 1px solid #a7f3d0;
  border-radius: var(--radius-sm);
  background: #d1fae5;
  color: #065f46;
  font-size: 11px;
  font-weight: 700;
}

.msg-flow-group {
  position: relative;
  min-width: 0;
  border: 1px solid var(--border);
  border-radius: var(--radius);
  background: var(--bg-inset);
}

.msg-flow-anchor {
  position: absolute;
  left: -52px;
  top: 8px;
  z-index: 1;
  min-width: 34px;
  height: 24px;
  border: 1px solid var(--border);
  border-radius: 999px;
  background: var(--bg-card);
  color: var(--text-muted);
  cursor: pointer;
  font-family: var(--font-mono);
  font-size: 11px;
  font-weight: 700;
  line-height: 1;
}

.msg-flow-anchor:hover,
.msg-flow-group-active .msg-flow-anchor {
  border-color: var(--accent);
  color: var(--accent);
}

.msg-flow-group-active {
  border-color: var(--accent);
  box-shadow: 0 0 0 2px rgba(99,102,241,.12);
}

.msg-flow-group-new {
  border-color: #10b981;
  background: #f0fdf4;
}

.msg-flow-group-new .msg-flow-anchor {
  border-color: #10b981;
  color: #065f46;
}

.msg-flow-group-head {
  display: grid;
  width: 100%;
  grid-template-columns: minmax(140px, max-content) 1fr;
  gap: 4px 10px;
  padding: 10px 12px;
  border: 0;
  border-bottom: 1px solid var(--border);
  background: rgba(255,255,255,.76);
  color: inherit;
  cursor: pointer;
  text-align: left;
}

.msg-flow-group-head:hover {
  background: var(--bg-card);
}

.msg-flow-group-title {
  display: inline-flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
  font-family: var(--font-mono);
  font-size: 11px;
  font-weight: 700;
  color: var(--text-primary);
}

.msg-flow-toggle {
  display: inline-flex;
  align-items: center;
  min-height: 20px;
  padding: 2px 7px;
  border-radius: var(--radius-sm);
  background: var(--bg-card);
  color: var(--accent);
  border: 1px solid var(--border);
  font-size: 11px;
  font-weight: 700;
}

.msg-flow-group-badges {
  display: flex;
  flex-wrap: wrap;
  justify-content: flex-end;
  gap: 6px;
  min-width: 0;
}

.msg-flow-badge,
.msg-flow-new-badge {
  display: inline-flex;
  align-items: center;
  min-height: 20px;
  padding: 2px 7px;
  border-radius: var(--radius-sm);
  font-size: 11px;
  font-weight: 700;
  line-height: 1.2;
}

.msg-flow-badge {
  background: var(--bg-card);
  color: var(--text-secondary);
  border: 1px solid var(--border);
}

.msg-flow-new-badge {
  background: #d1fae5;
  color: #065f46;
  border: 1px solid #a7f3d0;
}

.msg-flow-group-subtitle {
  grid-column: 1 / -1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  color: var(--text-muted);
  font-size: 11px;
}

.msg-flow-group-body {
  display: flex;
  flex-direction: column;
  row-gap: 12px;
  padding: 10px;
}

.msg-flow-item {
  display: block;
  min-width: 0;
}

.msg-flow-item > :deep(*) {
  margin-bottom: 0;
}

@media (max-width: 768px) {
  .msg-flow-body {
    padding-left: 46px;
  }

  .msg-flow-sticky-head {
    padding-left: 46px;
  }

  .msg-flow-toolbar {
    align-items: flex-start;
    flex-wrap: wrap;
  }

  .msg-flow-current {
    margin-right: 0;
  }

  .msg-flow-anchor {
    left: -46px;
  }

  .msg-flow-group-head {
    grid-template-columns: 1fr;
  }

  .msg-flow-group-badges {
    justify-content: flex-start;
  }
}

/* 统一消息流滚动条：窄而低调，避免顶栏预留空滚动条突兀 */
.msg-flow ::-webkit-scrollbar {
  width: 8px;
  height: 8px;
}
.msg-flow ::-webkit-scrollbar-track {
  background: transparent;
}
.msg-flow ::-webkit-scrollbar-thumb {
  background: rgba(0, 0, 0, 0.18);
  border-radius: 4px;
}
.msg-flow ::-webkit-scrollbar-thumb:hover {
  background: rgba(0, 0, 0, 0.3);
}
.msg-flow {
  scrollbar-width: thin;
  scrollbar-color: rgba(0, 0, 0, 0.18) transparent;
}
</style>
