/** 消息流卡片构建：把各协议的请求体解析为分组与卡片描述，供 MessageFlow 渲染与离线校验复用。 */
import type { ApiEndpoint } from './types'
import { stableStringify } from './stable-value'
import {
  describeBlock,
  mediaFromAnthropicBlock,
  mediaFromContentPart,
  serializeResultValue,
  type MediaBlockProps,
} from './media-block'

export type MessageFlowFormat = ApiEndpoint
export type MessageFlowCardType =
  | 'system_message'
  | 'user_message'
  | 'assistant_text'
  | 'assistant_thinking'
  | 'tool_call_request'
  | 'tool_call_result'
  | 'message_meta'
  | 'tools_list'
  | 'media_block'
  | 'raw_json'

export interface MessageFlowCardDescriptor {
  id: string
  type: MessageFlowCardType
  props: Record<string, unknown>
  toolCallId?: string
}

export interface MessageFlowGroupDescriptor {
  id: string
  title: string
  subtitle?: string
  badges: string[]
  isNew: boolean
  cards: MessageFlowCardDescriptor[]
}

export function buildGroups(body: Record<string, unknown>, fmt: MessageFlowFormat, previousBody?: Record<string, unknown>): MessageFlowGroupDescriptor[] {
  const groups: MessageFlowGroupDescriptor[] = [
    {
      id: 'request-meta',
      title: '请求参数',
      badges: ['元信息'],
      isNew: false,
      cards: buildMetaCards(body, fmt),
    },
  ]
  const markNewGroup = createNewGroupMarker(previousBody ? comparisonItems(previousBody, fmt) : undefined)
  switch (fmt) {
    case 'openai-chat':
      return [...groups, ...buildOpenAIChatGroups(body, markNewGroup)]
    case 'openai-responses':
      return [...groups, ...buildOpenAIResponsesGroups(body, markNewGroup)]
    case 'anthropic-messages':
      return [...groups, ...buildAnthropicGroups(body, markNewGroup)]
    case 'passthrough':
      return [
        ...groups,
        {
          id: 'passthrough-body',
          title: '透传请求体',
          badges: ['透传'],
          isNew: false,
          cards: [{ id: 'passthrough-raw', type: 'raw_json', props: { title: '请求体', value: body } }],
        },
      ]
  }
  return assertNever(fmt)
}

function buildMetaCards(body: Record<string, unknown>, fmt: MessageFlowFormat): MessageFlowCardDescriptor[] {
  const tools = Array.isArray(body.tools) ? body.tools : []
  const result: MessageFlowCardDescriptor[] = [
    {
      id: 'meta',
      type: 'message_meta',
      props: {
        model: stringValue(body.model),
        endpoint: fmt,
        stream: typeof body.stream === 'boolean' ? body.stream : undefined,
        maxTokens: body.max_tokens ?? body.max_output_tokens,
        temperature: body.temperature,
        toolChoice: body.tool_choice,
        parallelToolCalls: body.parallel_tool_calls,
      },
    },
  ]
  if (tools.length) {
    result.push({ id: 'tools', type: 'tools_list', props: { tools } })
  }
  return result
}

function buildOpenAIChatGroups(body: Record<string, unknown>, markNewGroup: (item: unknown) => boolean): MessageFlowGroupDescriptor[] {
  const messages = arrayOfRecords(body.messages)
  const result: MessageFlowGroupDescriptor[] = []
  messages.forEach((message, index) => {
    const cards: MessageFlowCardDescriptor[] = []
    const role = String(message.role ?? 'unknown')
    if (role === 'system' || role === 'developer') {
      cards.push(textCard(`chat-system-${index}`, 'system_message', stringifyContent(message.content)))
    } else if (role === 'user') {
      pushContentCards(cards, `chat-user-${index}`, 'user_message', message.content)
    } else if (role === 'assistant') {
      if (typeof message.reasoning_content === 'string') {
        cards.push(textCard(`chat-thinking-${index}`, 'assistant_thinking', message.reasoning_content))
      }
      pushContentCards(cards, `chat-assistant-${index}`, 'assistant_text', message.content)
      for (const [toolIndex, toolCall] of arrayOfRecords(message.tool_calls).entries()) {
        cards.push(toolRequestCard(`chat-tool-request-${index}-${toolIndex}`, toolCall))
      }
    } else if (role === 'tool') {
      cards.push(toolResultCard(`chat-tool-result-${index}`, message))
    } else {
      cards.push(rawCard(`chat-raw-${index}`, `未知 Chat 消息: ${role}`, message))
    }
    result.push(messageGroup(`chat-message-${index}`, `messages[${index}]`, role, message, cards, markNewGroup(message)))
  })
  return result
}

function buildOpenAIResponsesGroups(body: Record<string, unknown>, markNewGroup: (item: unknown) => boolean): MessageFlowGroupDescriptor[] {
  const result: MessageFlowGroupDescriptor[] = []
  if (typeof body.instructions === 'string') {
    result.push(messageGroup('responses-instructions-group', 'instructions', 'system', body.instructions, [
      textCard('responses-instructions', 'system_message', body.instructions),
    ], markNewGroup(body.instructions)))
  } else if (body.instructions !== undefined) {
    result.push(messageGroup('responses-instructions-group', 'instructions', 'system', body.instructions, [
      rawCard('responses-instructions-raw', 'Instructions', body.instructions),
    ], markNewGroup(body.instructions)))
  }

  const input = body.input
  if (typeof input === 'string') {
    result.push(messageGroup('responses-input-group', 'input', 'user', input, [
      textCard('responses-input', 'user_message', input),
    ], markNewGroup(input)))
    return result
  }
  if (!Array.isArray(input)) {
    if (input !== undefined) {
      result.push(messageGroup('responses-input-group', 'input', 'unknown', input, [
        rawCard('responses-input-raw', 'Responses Input', input),
      ], markNewGroup(input)))
    }
    return result
  }

  input.forEach((item, index) => {
    const cards: MessageFlowCardDescriptor[] = []
    if (!isRecord(item)) {
      cards.push(rawCard(`responses-raw-${index}`, '未知 Responses 项', item))
      result.push(messageGroup(`responses-item-${index}`, `input[${index}]`, 'unknown', item, cards, markNewGroup(item)))
      return
    }
    const type = String(item.type ?? '')
    const role = String(item.role ?? '')
    if (type === 'message' || role) {
      const targetRole = role || 'user'
      if (targetRole === 'system' || targetRole === 'developer') pushContentCards(cards, `responses-system-${index}`, 'system_message', item.content)
      else if (targetRole === 'assistant') pushContentCards(cards, `responses-assistant-${index}`, 'assistant_text', item.content)
      else pushContentCards(cards, `responses-user-${index}`, 'user_message', item.content)
      result.push(messageGroup(`responses-item-${index}`, `input[${index}]`, targetRole, item, cards, markNewGroup(item)))
      return
    }
    if (type === 'function_call' || type === 'custom_tool_call') cards.push(toolRequestCard(`responses-tool-request-${index}`, item))
    else if (type === 'function_call_output' || type === 'custom_tool_call_output' || type === 'tool_search_output') cards.push(toolResultCard(`responses-tool-result-${index}`, item))
    else if (type === 'reasoning') pushResponsesReasoning(cards, `responses-reasoning-${index}`, item)
    else if (type === 'agent_message') pushContentCards(cards, `responses-agent-${index}`, 'assistant_text', item.content)
    else if (type === 'web_search_call') cards.push(webSearchCallCard(`responses-web-search-${index}`, item))
    else if (type === 'configuration_update') cards.push(rawCard(`responses-configuration-${index}`, '配置更新', item))
    else if (type === 'compaction') cards.push(rawCard(`responses-compaction-${index}`, '压缩上下文段（加密）', describeBlock(item)))
    else if (type === 'compaction_trigger') cards.push(rawCard(`responses-compaction-trigger-${index}`, '压缩触发标记', item))
    else if (typeof item.text === 'string') cards.push(textCard(`responses-text-${index}`, 'assistant_text', item.text))
    else if (typeof item.thinking === 'string') cards.push(textCard(`responses-thinking-${index}`, 'assistant_thinking', item.thinking))
    else cards.push(rawCard(`responses-raw-${index}`, `未知 Responses 项: ${type || 'unknown'}`, item))
    result.push(messageGroup(`responses-item-${index}`, `input[${index}]`, type || 'unknown', item, cards, markNewGroup(item)))
  })

  return result
}

function buildAnthropicGroups(body: Record<string, unknown>, markNewGroup: (item: unknown) => boolean): MessageFlowGroupDescriptor[] {
  const result: MessageFlowGroupDescriptor[] = []
  if (typeof body.system === 'string') {
    result.push(messageGroup('anthropic-system-group', 'system', 'system', body.system, [
      textCard('anthropic-system', 'system_message', body.system),
    ], markNewGroup(body.system)))
  } else if (Array.isArray(body.system)) {
    const cards: MessageFlowCardDescriptor[] = []
    pushAnthropicBlocks(cards, 'anthropic-system', 'system_message', body.system)
    result.push(messageGroup('anthropic-system-group', 'system', 'system', body.system, cards, markNewGroup(body.system)))
  } else if (body.system !== undefined) {
    result.push(messageGroup('anthropic-system-group', 'system', 'system', body.system, [
      rawCard('anthropic-system-raw', 'System', body.system),
    ], markNewGroup(body.system)))
  }

  arrayOfRecords(body.messages).forEach((message, index) => {
    const cards: MessageFlowCardDescriptor[] = []
    const role = String(message.role ?? 'user')
    if (typeof message.content === 'string') {
      cards.push(textCard(`anthropic-${role}-${index}`, role === 'assistant' ? 'assistant_text' : 'user_message', message.content))
    } else if (Array.isArray(message.content)) {
      pushAnthropicBlocks(cards, `anthropic-${role}-${index}`, role === 'assistant' ? 'assistant_text' : 'user_message', message.content)
    } else {
      cards.push(rawCard(`anthropic-raw-${index}`, `未知 Anthropic 消息: ${role}`, message))
    }
    result.push(messageGroup(`anthropic-message-${index}`, `messages[${index}]`, role, message, cards, markNewGroup(message)))
  })
  return result
}

function pushAnthropicBlocks(result: MessageFlowCardDescriptor[], prefix: string, fallbackType: MessageFlowCardType, blocks: unknown[]) {
  blocks.forEach((block, index) => {
    if (!isRecord(block)) {
      result.push(rawCard(`${prefix}-raw-${index}`, '未知 Anthropic 块', block))
      return
    }
    const type = String(block.type ?? '')
    if (type === 'text') result.push(textCard(`${prefix}-text-${index}`, fallbackType, stringifyContent(block.text)))
    else if (type === 'thinking') result.push(textCard(`${prefix}-thinking-${index}`, 'assistant_thinking', stringifyContent(block.thinking)))
    else if (type === 'redacted_thinking') result.push(rawCard(`${prefix}-redacted-${index}`, '脱敏思考块（加密数据）', describeBlock(block)))
    else if (type === 'tool_use' || type === 'server_tool_use' || type === 'mcp_tool_use') result.push(toolRequestCard(`${prefix}-tool-request-${index}`, block))
    else if (type === 'tool_result') {
      result.push(toolResultCard(`${prefix}-tool-result-${index}`, block))
      pushToolResultMedia(result, `${prefix}-tool-result-${index}`, block.content)
    }
    else if (type === 'image') pushMediaOrRaw(result, `${prefix}-image-${index}`, fallbackType, block, mediaFromAnthropicBlock(block))
    else if (type === 'document') {
      const source = isRecord(block.source) ? block.source : undefined
      if (source?.type === 'text' && typeof source.data === 'string') {
        result.push(textCard(`${prefix}-document-text-${index}`, fallbackType, stringifyDocumentText(block, source.data)))
      } else if (source?.type === 'content' && Array.isArray(source.content)) {
        pushAnthropicBlocks(result, `${prefix}-document-${index}`, fallbackType, source.content)
      } else {
        pushMediaOrRaw(result, `${prefix}-document-${index}`, fallbackType, block, mediaFromAnthropicBlock(block))
      }
    }
    else if (isAnthropicServerToolResult(type)) result.push(serverToolResultCard(`${prefix}-tool-result-${index}`, block))
    else if (type === 'search_result') {
      const text = stringifySearchResult(block)
      if (text) result.push(textCard(`${prefix}-search-result-${index}`, fallbackType, text))
      else result.push(rawCard(`${prefix}-raw-${index}`, '搜索结果', block))
    }
    else if (type === 'container_upload') result.push(missingFileCard(`${prefix}-file-${index}`, block))
    else result.push(rawCard(`${prefix}-raw-${index}`, `未知 Anthropic 块: ${type || 'unknown'}`, block))
  })
}

function pushToolResultMedia(result: MessageFlowCardDescriptor[], prefix: string, content: unknown): void {
  if (!Array.isArray(content)) return
  content.forEach((block, index) => {
    if (!isRecord(block)) return
    const type = String(block.type ?? '')
    if (type !== 'image' && type !== 'document') return
    const media = mediaFromAnthropicBlock(block)
    if (media) result.push(mediaCard(`${prefix}-media-${index}`, media))
  })
}

function pushMediaOrRaw(
  result: MessageFlowCardDescriptor[],
  id: string,
  fallbackType: MessageFlowCardType,
  block: Record<string, unknown>,
  media: MediaBlockProps | null,
): void {
  if (media) result.push(mediaCard(id, media))
  else if (typeof block.text === 'string') result.push(textCard(id, fallbackType, block.text))
  else result.push(rawCard(id, `无法识别的 ${String(block.type ?? '')} 块`, block))
}

function isAnthropicServerToolResult(type: string): boolean {
  return type === 'web_search_tool_result'
    || type === 'web_fetch_tool_result'
    || type === 'code_execution_tool_result'
    || type === 'bash_code_execution_tool_result'
    || type === 'text_editor_code_execution_tool_result'
    || type === 'mcp_tool_result'
}

function stringifyDocumentText(block: Record<string, unknown>, text: string): string {
  const title = stringValue(block.title)
  return title ? `${title}\n\n${text}` : text
}

function stringifySearchResult(block: Record<string, unknown>): string {
  const content = Array.isArray(block.content) ? block.content : []
  const text = content
    .filter(isRecord)
    .map(part => stringValue(part.text))
    .filter((part): part is string => !!part)
    .join('\n\n')
  if (!text) return ''
  const title = stringValue(block.title)
  const source = stringValue(block.source)
  const heading = [title, source].filter(Boolean).join(' · ')
  return heading ? `${heading}\n\n${text}` : text
}

function serverToolResultCard(id: string, block: Record<string, unknown>): MessageFlowCardDescriptor {
  const toolCallId = stringValue(block.tool_use_id ?? block.id) ?? id
  return {
    id,
    type: 'tool_call_result',
    toolCallId,
    props: {
      toolCallId,
      toolName: stringValue(block.name) ?? String(block.type ?? 'tool'),
      result: serializeResultValue(block.content ?? block),
      pairing: false,
    },
  }
}

function missingFileCard(id: string, block: Record<string, unknown>): MessageFlowCardDescriptor {
  const fileId = stringValue(block.file_id)
  return mediaCard(id, {
    kind: 'file',
    filename: fileId ?? '容器文件',
    detail: fileId ? `文件引用 ${fileId}` : '未附带文件数据',
    meta: describeBlock(block),
  })
}

function pushContentCards(result: MessageFlowCardDescriptor[], prefix: string, type: MessageFlowCardType, content: unknown) {
  if (typeof content === 'string') {
    result.push(textCard(prefix, type, content))
    return
  }
  if (Array.isArray(content)) {
    content.forEach((block, index) => {
      if (!isRecord(block)) {
        result.push(rawCard(`${prefix}-raw-${index}`, '未知内容块', block))
        return
      }
      const blockType = String(block.type ?? '')
      if (typeof block.text === 'string') result.push(textCard(`${prefix}-text-${index}`, type, block.text))
      else if (typeof block.input_text === 'string') result.push(textCard(`${prefix}-input-text-${index}`, type, block.input_text))
      else if (typeof block.output_text === 'string') result.push(textCard(`${prefix}-output-text-${index}`, type, block.output_text))
      else if (typeof block.refusal === 'string') result.push(textCard(`${prefix}-refusal-${index}`, 'assistant_text', block.refusal))
      else if (blockType === 'encrypted_content') result.push(rawCard(`${prefix}-encrypted-${index}`, '加密内容段', describeBlock(block)))
      else {
        const media = mediaFromContentPart(block)
        if (media) result.push(mediaCard(`${prefix}-media-${index}`, media))
        else result.push(rawCard(`${prefix}-raw-${index}`, `未知内容块: ${blockType || 'unknown'}`, block))
      }
    })
    return
  }
  if (content !== undefined && content !== null) result.push(rawCard(`${prefix}-raw`, '未知内容', content))
}

function pushResponsesReasoning(result: MessageFlowCardDescriptor[], prefix: string, item: Record<string, unknown>): void {
  const texts: string[] = []
  for (const collection of [item.summary, item.content]) {
    if (!Array.isArray(collection)) continue
    for (const part of collection) {
      if (isRecord(part) && typeof part.text === 'string' && part.text) texts.push(part.text)
    }
  }
  if (texts.length === 0) {
    result.push(rawCard(prefix, '推理上下文（加密）', describeBlock(item)))
    return
  }
  texts.forEach((text, index) => result.push(textCard(`${prefix}-text-${index}`, 'assistant_thinking', text)))
}

function webSearchCallCard(id: string, item: Record<string, unknown>): MessageFlowCardDescriptor {
  const toolCallId = stringValue(item.id) ?? id
  const action = isRecord(item.action) ? item.action : {}
  return {
    id,
    type: 'tool_call_request',
    toolCallId,
    props: {
      toolCallId,
      toolName: 'web_search',
      toolArgs: JSON.stringify(action, null, 2),
      pairing: false,
    },
  }
}

function messageGroup(
  id: string,
  title: string,
  role: string,
  source: unknown,
  cards: MessageFlowCardDescriptor[],
  isNew: boolean,
): MessageFlowGroupDescriptor {
  return {
    id,
    title,
    subtitle: summarizeGroupSource(source),
    badges: groupBadges(role, cards),
    isNew,
    cards,
  }
}

function groupBadges(role: string, cards: MessageFlowCardDescriptor[]): string[] {
  const roleBadge = roleLabel(role)
  const badges = [roleBadge]
  const toolCallCount = cards.filter(card => card.type === 'tool_call_request').length
  const toolResultCount = cards.filter(card => card.type === 'tool_call_result').length
  if (toolCallCount && roleBadge === '工具调用' && toolCallCount > 1) badges[0] = `工具调用 x ${toolCallCount}`
  else if (toolCallCount && roleBadge !== '工具调用') badges.push(`工具调用 ${toolCallCount}`)
  if (toolResultCount && roleBadge === '工具结果' && toolResultCount > 1) badges[0] = `工具结果 x ${toolResultCount}`
  else if (toolResultCount && roleBadge !== '工具结果') badges.push(`工具结果 ${toolResultCount}`)
  if (cards.some(card => card.type === 'assistant_thinking')) badges.push('思考')
  return badges
}

function roleLabel(role: string): string {
  return {
    system: '系统',
    developer: '开发者',
    user: '用户',
    assistant: '助手',
    tool: '工具',
    function_call: '工具调用',
    custom_tool_call: '自定义工具',
    function_call_output: '工具结果',
    agent_message: '代理消息',
    reasoning: '推理上下文',
    web_search_call: '联网搜索',
    configuration_update: '配置更新',
    compaction: '压缩段',
    compaction_trigger: '压缩标记',
  }[role] ?? role
}

function summarizeGroupSource(source: unknown): string | undefined {
  if (typeof source === 'string') return truncate(source)
  if (!isRecord(source)) return undefined
  const content = source.content
  if (typeof content === 'string') return truncate(content)
  if (Array.isArray(content)) {
    const firstText = content
      .filter(isRecord)
      .map(block => stringValue(block.text ?? block.input_text ?? block.output_text ?? block.thinking))
      .find(Boolean)
    if (firstText) return truncate(firstText)
  }
  const fn = isRecord(source.function) ? source.function : undefined
  const name = stringValue(source.name ?? source.tool_name ?? fn?.name)
  if (name) return name
  return undefined
}

function truncate(value: string): string {
  const normalized = value.replace(/\s+/g, ' ').trim()
  return normalized.length > 120 ? `${normalized.slice(0, 120)}...` : normalized
}

function createNewGroupMarker(previousItems?: Map<string, number>): (item: unknown) => boolean {
  if (!previousItems) return () => false
  return item => {
    const key = stableStringify(item)
    const remainingCount = previousItems.get(key) ?? 0
    if (remainingCount <= 0) return true
    previousItems.set(key, remainingCount - 1)
    return false
  }
}

function comparisonItems(body: Record<string, unknown>, fmt: MessageFlowFormat): Map<string, number> {
  const result = new Map<string, number>()
  for (const item of comparableItems(body, fmt)) {
    const key = stableStringify(item)
    result.set(key, (result.get(key) ?? 0) + 1)
  }
  return result
}

function comparableItems(body: Record<string, unknown>, fmt: MessageFlowFormat): unknown[] {
  switch (fmt) {
    case 'openai-chat':
    case 'anthropic-messages':
      return [
        ...(body.system !== undefined ? [body.system] : []),
        ...arrayOfRecords(body.messages),
      ]
    case 'openai-responses':
      return [
        ...(body.instructions !== undefined ? [body.instructions] : []),
        ...(Array.isArray(body.input) ? body.input : body.input !== undefined ? [body.input] : []),
      ]
    case 'passthrough':
      return [body]
  }
  return assertNever(fmt)
}

function textCard(id: string, type: MessageFlowCardType, text: string): MessageFlowCardDescriptor {
  return { id, type, props: { text } }
}

function toolRequestCard(id: string, source: Record<string, unknown>): MessageFlowCardDescriptor {
  const fn = isRecord(source.function) ? source.function : undefined
  const toolCallId = stringValue(source.call_id ?? source.id ?? source.tool_call_id) ?? id
  const toolName = stringValue(source.name ?? fn?.name ?? source.tool_name) ?? 'tool'
  const rawArgs = source.arguments ?? source.input ?? fn?.arguments ?? source
  return {
    id,
    type: 'tool_call_request',
    toolCallId,
    props: {
      toolCallId,
      toolName,
      toolArgs: typeof rawArgs === 'string' ? rawArgs : JSON.stringify(rawArgs, null, 2),
    },
  }
}

function toolResultCard(id: string, source: Record<string, unknown>): MessageFlowCardDescriptor {
  const toolCallId = stringValue(source.tool_call_id ?? source.tool_use_id ?? source.call_id ?? source.id) ?? id
  const result = source.output ?? source.content ?? source.result ?? source
  return {
    id,
    type: 'tool_call_result',
    toolCallId,
    props: {
      toolCallId,
      toolName: stringValue(source.name ?? source.tool_name),
      result: serializeResultValue(result),
    },
  }
}

function mediaCard(id: string, props: MediaBlockProps): MessageFlowCardDescriptor {
  return { id, type: 'media_block', props: { ...props } }
}

function rawCard(id: string, title: string, value: unknown): MessageFlowCardDescriptor {
  return { id, type: 'raw_json', props: { title, value } }
}

function assertNever(value: never): never {
  throw new Error(`未实现的 endpoint: ${String(value)}`)
}

function stringifyContent(value: unknown): string {
  if (typeof value === 'string') return value
  if (value == null) return ''
  return JSON.stringify(value, null, 2)
}

function stringValue(value: unknown): string | undefined {
  return typeof value === 'string' && value ? value : undefined
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null
}

function arrayOfRecords(value: unknown): Record<string, unknown>[] {
  return Array.isArray(value) ? value.filter(isRecord) : []
}
