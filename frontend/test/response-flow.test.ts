import assert from 'node:assert/strict'
import { buildResponseCards } from '../src/response-flow'
import { extractTextParts } from '../src/protocol-content'
import { assertApiRecord } from '../src/api'

assert.throws(
  () => assertApiRecord({ apiType: 'openai', path: '/v1/responses' }, '测试记录'),
  /缺少合法 apiEndpoint/,
)
assert.throws(
  () => assertApiRecord({ apiEndpoint: 'openai-responses', apiType: 'anthropic', path: '/v1/responses' }, '测试记录'),
  /不一致/,
)

const responsesCards = buildResponseCards({
  output_text: '不应重复显示',
  reasoning_text: '不应重复显示',
  output: [
    { type: 'message', content: [
      { type: 'output_text', text: '第一段' },
      { type: 'output_text', text: '第二段' },
      { type: 'refusal', refusal: '拒绝内容' },
    ] },
    { type: 'reasoning', summary: [{ type: 'summary_text', text: '推理摘要' }] },
    { type: 'custom_tool_call', id: 'item_1', call_id: 'call_1', name: 'shell', input: 'echo ok' },
    { type: 'compaction', id: 'cmp_1', encrypted_content: 'opaque' },
  ],
}, 'openai-responses')

assert.deepEqual(responsesCards.map(card => card.type), [
  'assistant_text',
  'assistant_text',
  'assistant_refusal',
  'assistant_thinking',
  'tool_call',
  'raw_item',
])
assert.equal(responsesCards.filter(card => card.type === 'assistant_text').length, 2)
const toolCard = responsesCards.find(card => card.type === 'tool_call')
assert.deepEqual(toolCard, {
  id: 'responses-tool-2',
  type: 'tool_call',
  callId: 'call_1',
  name: 'shell',
  arguments: 'echo ok',
})

// 响应中的加密推理和压缩上下文保留原始值，包括同时存在的可读摘要。
const encrypted = 'x'.repeat(5476)
const rawReasoning = { type: 'reasoning', id: 'rs_1', content: [], encrypted_content: encrypted }
const summarizedReasoning = { type: 'reasoning', summary: [{ type: 'summary_text', text: '可读摘要' }], encrypted_content: encrypted }
const compaction = { type: 'compaction', encrypted_content: encrypted }
const encryptedCards = buildResponseCards({ output: [rawReasoning, summarizedReasoning, compaction] }, 'openai-responses')
assert.deepEqual(encryptedCards.map(card => card.type), ['raw_item', 'assistant_thinking', 'raw_item', 'raw_item'])
assert.deepEqual(encryptedCards[0].type === 'raw_item' && encryptedCards[0].value, rawReasoning)
assert.deepEqual(encryptedCards[2].type === 'raw_item' && encryptedCards[2].value, summarizedReasoning)
assert.deepEqual(encryptedCards[3].type === 'raw_item' && encryptedCards[3].value, compaction)

const redactedBlock = { type: 'redacted_thinking', data: encrypted }
const redactedCards = buildResponseCards({ content: [redactedBlock] }, 'anthropic-messages')
assert.deepEqual(redactedCards[0].type === 'raw_item' && redactedCards[0].value, redactedBlock)

const fallbackCards = buildResponseCards({ output: [], output_text: 'fallback text', reasoning_text: 'fallback reasoning' }, 'openai-responses')
assert.deepEqual(fallbackCards.map(card => card.type), ['assistant_thinking', 'assistant_text'])

const rawCards = buildResponseCards({ output: [] }, 'openai-responses')
assert.equal(rawCards[0].type, 'raw_item')

const userTextParts = extractTextParts([
  { type: 'input_text', text: '第一块' },
  { type: 'input_image', image_url: 'https://example.com/image.png' },
  { type: 'input_text', text: '第二块' },
])
assert.deepEqual(userTextParts, ['第一块', '第二块'])

console.log('response flow tests passed')
