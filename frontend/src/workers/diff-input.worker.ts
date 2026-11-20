/// <reference lib="webworker" />

import { tryParseJson } from '../body-presentation'

export interface DiffInput {
  oldValue: unknown
  newValue: unknown
  requestBody: boolean
}

export interface DiffText {
  oldText: string
  newText: string
  identical: boolean
}

/** 请求体在存储时统一编码为 JSON，字符串字面量对应原始文本。 */
function formatInput(value: unknown, requestBody: boolean): string {
  if (value == null) return ''
  if (typeof value !== 'string') return JSON.stringify(value, null, 2)
  const parsed = tryParseJson(value)
  if (parsed === undefined) return value
  if (requestBody && typeof parsed === 'string') return parsed
  return JSON.stringify(parsed, null, 2)
}

// 在后台准备两侧模型，避免打开大请求时在主线程解析和格式化 JSON。
self.onmessage = ({ data }: MessageEvent<DiffInput>) => {
  const { oldValue, newValue, requestBody } = data
  const oldText = formatInput(oldValue, requestBody)
  const newText = formatInput(newValue, requestBody)
  self.postMessage({ oldText, newText, identical: oldText === newText } satisfies DiffText)
}
