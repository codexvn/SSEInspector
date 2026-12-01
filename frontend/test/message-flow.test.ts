import assert from 'node:assert/strict'
import { buildGroups } from '../src/message-flow'
import { mediaFromContentPart, serializeResultValue } from '../src/media-block'
import { buildResponseCards } from '../src/response-flow'

const LONG_BASE64 = `${'A'.repeat(160)}=`
const LONG_ENCRYPTED = 'x'.repeat(5476)

// Anthropic 请求：图片与文档块渲染为多模态卡片，直接给出 base64 与体积。
const anthropicGroups = buildGroups({
  model: 'claude',
  messages: [{
    role: 'user',
    content: [
      { type: 'text', text: '看一下' },
      { type: 'image', source: { type: 'base64', media_type: 'image/png', data: 'aGVsbG8=' } },
      { type: 'document', title: 'spec.pdf', source: { type: 'base64', media_type: 'application/pdf', data: 'JVBERi0=' } },
    ],
  }],
}, 'anthropic-messages')

assert.deepEqual(anthropicGroups[1].cards.map(card => card.type), ['user_message', 'media_block', 'media_block'])
const imageCard = anthropicGroups[1].cards[1].props
assert.equal(imageCard.kind, 'image')
assert.equal(imageCard.mediaType, 'image/png')
assert.equal(imageCard.base64, 'aGVsbG8=')
assert.equal(imageCard.sizeBytes, 5)
const documentCard = anthropicGroups[1].cards[2].props
assert.equal(documentCard.kind, 'document')
assert.equal(documentCard.filename, 'spec.pdf')
assert.equal(documentCard.mediaType, 'application/pdf')

// Anthropic 工具结果内含图片：完整保留数据，并追加图片卡片。
const toolResultGroups = buildGroups({
  messages: [{
    role: 'user',
    content: [{
      type: 'tool_result',
      tool_use_id: 'call_1',
      content: [
        { type: 'text', text: '截图如下' },
        { type: 'image', source: { type: 'base64', media_type: 'image/png', data: LONG_BASE64 } },
      ],
    }],
  }],
}, 'anthropic-messages')
const toolResultCards = toolResultGroups[1].cards
assert.deepEqual(toolResultCards.map(card => card.type), ['tool_call_result', 'media_block'])
const toolResultText = serializeResultValue(toolResultCards[0].props.result)
assert.ok(toolResultText.includes('截图如下'))
assert.ok(toolResultText.includes(LONG_BASE64))
assert.equal(JSON.parse(toolResultText)[1].source.data, LONG_BASE64)

// Anthropic 服务端工具与 MCP 块：请求与响应两侧都可识别。
const mcpGroups = buildGroups({
  messages: [{
    role: 'assistant',
    content: [
      { type: 'mcp_tool_use', id: 'call_2', name: 'webReader', server_name: 'web_reader', input: { url: 'https://example.com' } },
      { type: 'mcp_tool_result', tool_use_id: 'call_2', content: [{ type: 'text', text: '正文' }], is_error: false },
      { type: 'redacted_thinking', data: 'opaque' },
    ],
  }],
}, 'anthropic-messages')
assert.deepEqual(mcpGroups[1].cards.map(card => card.type), ['tool_call_request', 'tool_call_result', 'raw_json'])
assert.ok(serializeResultValue(mcpGroups[1].cards[1].props.result).includes('正文'))
assert.equal(mcpGroups[1].cards[2].props.title, '脱敏思考块（加密数据）')
assert.deepEqual(mcpGroups[1].cards[2].props.value, { type: 'redacted_thinking', data: 'opaque' })

// Responses 请求：完整显示密文；可读摘要与密文同时存在时，两者均保留。
const reasoningGroups = buildGroups({
  input: [
    { type: 'reasoning', id: 'rs_1', content: [], summary: [], encrypted_content: LONG_ENCRYPTED },
    { type: 'reasoning', id: 'rs_2', summary: [{ type: 'summary_text', text: '推理摘要' }] },
    { type: 'reasoning', id: 'rs_3', summary: [{ type: 'summary_text', text: '可读摘要' }], encrypted_content: LONG_ENCRYPTED },
  ],
}, 'openai-responses')
const reasoningCards = reasoningGroups.slice(1).flatMap(group => group.cards)
assert.deepEqual(reasoningCards.map(card => card.type), ['raw_json', 'assistant_thinking', 'assistant_thinking', 'raw_json'])
assert.equal(reasoningCards[0].props.title, '推理上下文（加密）')
assert.deepEqual(reasoningCards[0].props.value, { type: 'reasoning', id: 'rs_1', content: [], summary: [], encrypted_content: LONG_ENCRYPTED })
assert.equal(reasoningCards[1].props.text, '推理摘要')
assert.equal(reasoningCards[2].props.text, '可读摘要')
assert.deepEqual(reasoningCards[3].props.value, { type: 'reasoning', id: 'rs_3', summary: [{ type: 'summary_text', text: '可读摘要' }], encrypted_content: LONG_ENCRYPTED })

// Responses 图片输入：data URI 解析出媒体类型与体积。
const imageInputGroups = buildGroups({
  input: [{
    role: 'user',
    content: [{ type: 'input_image', image_url: 'data:image/png;base64,aGVsbG8=', detail: 'auto' }],
  }],
}, 'openai-responses')
const imageInputCards = imageInputGroups[1].cards
assert.deepEqual(imageInputCards.map(card => card.type), ['media_block'])
assert.equal(imageInputCards[0].props.mediaType, 'image/png')
assert.equal(imageInputCards[0].props.sizeBytes, 5)
assert.equal(imageInputCards[0].props.detail, 'auto')

// Responses 代理消息与压缩上下文：保留完整文本和密文。
const agentGroups = buildGroups({
  input: [
    {
      type: 'agent_message',
      author: '/root/session0_research',
      recipient: '/root',
      content: [
        { type: 'input_text', text: '消息正文' },
        { type: 'encrypted_content', encrypted_content: 'y'.repeat(500) },
      ],
    },
    { type: 'compaction', id: 'cmp_1', encrypted_content: 'z'.repeat(5000) },
    { type: 'compaction_trigger' },
  ],
}, 'openai-responses')
const agentCards = agentGroups.slice(1).flatMap(group => group.cards)
assert.deepEqual(agentCards.map(card => card.type), ['assistant_text', 'raw_json', 'raw_json', 'raw_json'])
assert.equal(agentCards[0].props.text, '消息正文')
assert.equal(agentCards[1].props.title, '加密内容段')
assert.equal(agentCards[2].props.title, '压缩上下文段（加密）')
assert.deepEqual(agentCards[1].props.value, { type: 'encrypted_content', encrypted_content: 'y'.repeat(500) })
assert.deepEqual(agentCards[2].props.value, { type: 'compaction', id: 'cmp_1', encrypted_content: 'z'.repeat(5000) })
assert.equal(agentCards[3].props.title, '压缩触发标记')

// 多模态结构信息与工具结果不得截断长字符串、数组或嵌套字段。
const fullMedia = {
  type: 'input_image',
  image_url: 'data:image/png;base64,aGVsbG8=',
  encrypted_content: LONG_ENCRYPTED,
  nested: { one: { two: { three: { four: '深层内容' } } } },
  items: Array.from({ length: 12 }, (_, index) => index),
}
assert.deepEqual(mediaFromContentPart(fullMedia)?.meta, fullMedia)
assert.deepEqual(JSON.parse(serializeResultValue(fullMedia)), fullMedia)

// Anthropic 响应：服务端工具调用与结果为独立卡片。
const anthropicResponse = buildResponseCards({
  content: [
    { type: 'server_tool_use', id: 'call_3', name: 'web_search', input: { query: 'rag' } },
    { type: 'web_search_tool_result', tool_use_id: 'call_3', content: [{ type: 'web_search_result', title: '结果', url: 'https://example.com' }] },
    { type: 'image', source: { type: 'base64', media_type: 'image/png', data: 'aGVsbG8=' } },
  ],
}, 'anthropic-messages')
assert.deepEqual(anthropicResponse.map(card => card.type), ['tool_call', 'tool_result', 'media_block'])
const anthropicToolResult = anthropicResponse[1]
assert.equal(anthropicToolResult.type === 'tool_result' && anthropicToolResult.callId, 'call_3')

// Anthropic 错误响应与空响应不再落入「未识别」兜底。
const errorResponse = buildResponseCards(
  { type: 'error', error: { message: 'bad request', type: 'invalid_request_error' } },
  'anthropic-messages',
)
assert.equal(errorResponse[0].type, 'raw_item')
assert.equal(errorResponse[0].type === 'raw_item' && errorResponse[0].title, '上游错误: invalid_request_error')

const emptyResponse = buildResponseCards({ content: [], id: 'msg_1', role: 'assistant' }, 'anthropic-messages')
assert.equal(emptyResponse[0].type, 'raw_item')
assert.equal(emptyResponse[0].type === 'raw_item' && emptyResponse[0].title, '空响应内容（无 content 块）')

// Responses 图片生成结果渲染为图片预览。
const imageGeneration = buildResponseCards({
  output: [{ type: 'image_generation_call', id: 'ig_1', status: 'completed', result: 'aGVsbG8=' }],
}, 'openai-responses')
assert.equal(imageGeneration[0].type, 'media_block')
assert.equal(imageGeneration[0].type === 'media_block' && imageGeneration[0].props.kind, 'image')
assert.equal(imageGeneration[0].type === 'media_block' && imageGeneration[0].props.sizeBytes, 5)

// Responses 联网搜索与配置更新：搜索调用渲染为工具卡片，配置更新保留结构化信息。
const webSearchGroups = buildGroups({
  input: [
    { type: 'web_search_call', id: 'ws_1', status: 'completed', action: { type: 'search', query: 'Servy CLI' } },
    { type: 'configuration_update', reasoning: { effort: 'max' } },
  ],
}, 'openai-responses')
const webSearchCards = webSearchGroups.slice(1).flatMap(group => group.cards)
assert.deepEqual(webSearchCards.map(card => card.type), ['tool_call_request', 'raw_json'])
assert.equal(webSearchCards[0].props.toolName, 'web_search')
assert.equal(webSearchCards[0].props.pairing, false)
assert.ok(String(webSearchCards[0].props.toolArgs).includes('Servy CLI'))
assert.equal(webSearchCards[1].props.title, '配置更新')

const webSearchResponse = buildResponseCards({
  output: [{
    type: 'web_search_call',
    id: 'ws_2',
    action: { type: 'search', query: '北京天气' },
    results: [{ type: 'web_search_result', title: '天气', url: 'https://example.com' }],
  }],
}, 'openai-responses')
assert.deepEqual(webSearchResponse.map(card => card.type), ['tool_call', 'tool_result'])
assert.equal(webSearchResponse[1].type === 'tool_result' && webSearchResponse[1].callId, 'ws_2')
assert.equal(webSearchResponse[1].type === 'tool_result' && webSearchResponse[1].pairing, false)

// Chat 内容部分中的音频、文件与图片分别渲染为多模态卡片。
const chatMediaGroups = buildGroups({
  messages: [{
    role: 'user',
    content: [
      { type: 'input_audio', input_audio: { data: 'UklGRg==', format: 'wav' } },
      { type: 'file', file: { filename: 'spec.pdf', file_data: 'data:application/pdf;base64,JVBERi0=' } },
      { type: 'input_image', image_url: 'https://example.com/a.png' },
    ],
  }],
}, 'openai-chat')
const chatMediaCards = chatMediaGroups[1].cards
assert.deepEqual(chatMediaCards.map(card => card.type), ['media_block', 'media_block', 'media_block'])
assert.equal(chatMediaCards[0].props.kind, 'audio')
assert.equal(chatMediaCards[0].props.mediaType, 'audio/wav')
assert.equal(chatMediaCards[0].props.sizeBytes, 4)
assert.equal(chatMediaCards[1].props.kind, 'document')
assert.equal(chatMediaCards[1].props.filename, 'spec.pdf')
assert.equal(chatMediaCards[2].props.src, 'https://example.com/a.png')

// Anthropic 文档的 text 与 content 来源渲染为文本卡片；空 base64 回退结构卡片。
const documentGroups = buildGroups({
  messages: [{
    role: 'user',
    content: [
      { type: 'document', title: '说明', source: { type: 'text', media_type: 'text/plain', data: '文档正文' } },
      { type: 'document', title: '组合', source: { type: 'content', content: [{ type: 'text', text: '嵌套内容' }] } },
      { type: 'image', source: { type: 'base64', media_type: 'image/png', data: '' } },
    ],
  }],
}, 'anthropic-messages')
const documentCards = documentGroups[1].cards
assert.deepEqual(documentCards.map(card => card.type), ['user_message', 'user_message', 'raw_json'])
assert.ok(String(documentCards[0].props.text).includes('文档正文'))
assert.ok(String(documentCards[1].props.text).includes('嵌套内容'))
assert.equal(documentCards[2].props.title, '无法识别的 image 块')

// 不受支持的图片地址只保留结构信息，不进入可点击链接。
const unsafeImageGroups = buildGroups({
  messages: [{ role: 'user', content: [{ type: 'image_url', image_url: { url: 'javascript:alert(1)' } }] }],
}, 'openai-chat')
const unsafeImage = unsafeImageGroups[1].cards[0]
assert.equal(unsafeImage.type, 'media_block')
assert.equal(unsafeImage.type === 'media_block' && unsafeImage.props.src, undefined)
assert.equal(unsafeImage.type === 'media_block' && unsafeImage.props.detail, '地址协议不受支持，仅显示结构信息')

// 图片生成结果兼容地址形态。
const imageUrlGeneration = buildResponseCards({
  output: [{ type: 'image_generation_call', id: 'ig_2', status: 'completed', result: 'https://example.com/generated.png' }],
}, 'openai-responses')
assert.equal(imageUrlGeneration[0].type, 'media_block')
assert.equal(imageUrlGeneration[0].type === 'media_block' && imageUrlGeneration[0].props.src, 'https://example.com/generated.png')

// Chat 响应的多模态内容部分不受文本提取影响，图片单独成卡。
const chatResponse = buildResponseCards({
  choices: [{ message: { content: [{ type: 'image_url', image_url: { url: 'https://example.com/a.png' } }] } }],
}, 'openai-chat')
assert.deepEqual(chatResponse.map(card => card.type), ['media_block'])

console.log('message flow tests passed')
