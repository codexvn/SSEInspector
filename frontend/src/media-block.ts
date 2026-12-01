/**
 * 多模态内容块（图片、文档、音频、视频、文件）的展示模型。
 * 从各协议的块结构中提取可预览来源：http(s) 地址或 base64 数据，
 * 并估算数据体积；结构信息保留原始字段，供用户按需查看。
 */

export type MediaBlockKind = 'image' | 'document' | 'audio' | 'video' | 'file'

export interface MediaBlockProps {
  kind: MediaBlockKind
  mediaType?: string
  filename?: string
  /** 可直接加载的地址：http(s) URL 或 data URI */
  src?: string
  /** 无 data URI 前缀的 base64 数据 */
  base64?: string
  /** 数据体积（字节），由 base64 长度估算 */
  sizeBytes?: number
  /** 附加说明，如 OpenAI 的 detail 参数 */
  detail?: string
  /** 原始结构信息，在展开时格式化。 */
  meta?: Record<string, unknown>
}

function estimateBase64Bytes(base64: string): number {
  const compact = base64.replace(/\s+/g, '')
  const padding = compact.endsWith('==') ? 2 : compact.endsWith('=') ? 1 : 0
  return Math.max(0, Math.floor(compact.length * 3 / 4) - padding)
}

function parseDataUri(value: string): { mediaType?: string; base64: string } | null {
  const match = /^data:([^;,]*)(?:;[^,]*)?;base64,(.*)$/s.exec(value)
  if (!match) return null
  return { mediaType: match[1] || undefined, base64: match[2] }
}

/** 只允许浏览器直接加载的协议，避免 javascript: 等地址进入链接属性。 */
function safeUrl(value: string): string | undefined {
  const trimmed = value.trim()
  return /^(https?:|data:)/i.test(trimmed) ? trimmed : undefined
}

function mediaKindOf(mediaType: string | undefined): MediaBlockKind {
  if (!mediaType) return 'file'
  if (mediaType.startsWith('image/')) return 'image'
  if (mediaType.startsWith('audio/')) return 'audio'
  if (mediaType.startsWith('video/')) return 'video'
  if (mediaType === 'application/pdf' || mediaType.startsWith('text/')) return 'document'
  return 'file'
}

function isRecord(value: unknown): value is Record<string, unknown> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

function stringValue(value: unknown): string | undefined {
  return typeof value === 'string' && value ? value : undefined
}

/** 工具结果保留完整字段和值，在卡片挂载时序列化。 */
export function serializeResultValue(value: unknown): string {
  if (typeof value === 'string') return value
  return JSON.stringify(value, null, 2) ?? ''
}

function dataUriMedia(uri: string, filename: string | undefined, kindHint: MediaBlockKind | undefined, meta: Record<string, unknown>, detail?: string): MediaBlockProps {
  const parsed = parseDataUri(uri)
  if (parsed) {
    const mediaType = parsed.mediaType
    return {
      kind: kindHint ?? mediaKindOf(mediaType),
      mediaType,
      filename,
      src: uri,
      sizeBytes: estimateBase64Bytes(parsed.base64),
      detail,
      meta,
    }
  }
  const safe = safeUrl(uri)
  return {
    kind: kindHint ?? 'file',
    filename,
    src: safe,
    detail: safe ? detail : '地址协议不受支持，仅显示结构信息',
    meta,
  }
}

/** Anthropic 的 image / document 块。text 来源与嵌套 content 不在此处理。 */
export function mediaFromAnthropicBlock(block: Record<string, unknown>): MediaBlockProps | null {
  const type = block.type
  if (type !== 'image' && type !== 'document') return null
  const source = isRecord(block.source) ? block.source : undefined
  if (!source) return null
  const kind: MediaBlockKind = type
  const mediaType = stringValue(source.media_type)
  const filename = stringValue(block.title)
  const meta = block
  if (source.type === 'base64' && typeof source.data === 'string' && source.data) {
    return {
      kind,
      mediaType,
      filename,
      base64: source.data,
      sizeBytes: estimateBase64Bytes(source.data),
      meta,
    }
  }
  if (source.type === 'url' && typeof source.url === 'string') {
    return dataUriMedia(source.url, filename, kind, meta)
  }
  if (source.type === 'file' && typeof source.file_id === 'string') {
    return {
      kind,
      mediaType,
      filename: filename ?? source.file_id,
      detail: `文件引用 ${source.file_id}`,
      meta,
    }
  }
  return null
}

/** OpenAI Chat 的 image_url 内容部分。 */
function mediaFromImageUrlPart(part: Record<string, unknown>): MediaBlockProps | null {
  const imageUrl = isRecord(part.image_url) ? part.image_url : undefined
  const uri = stringValue(imageUrl?.url) ?? stringValue(part.image_url)
  if (!uri) return null
  const detail = stringValue(imageUrl?.detail)
  return dataUriMedia(uri, stringValue(part.filename), 'image', part, detail)
}

/** OpenAI Chat / Responses 的 file 与 input_file 内容部分。 */
function mediaFromFilePart(part: Record<string, unknown>): MediaBlockProps | null {
  const file = isRecord(part.file) ? part.file : undefined
  const source = file ?? part
  const filename = stringValue(source.filename) ?? stringValue(part.filename)
  const uri = stringValue(source.file_data) ?? stringValue(source.file_url)
  const fileId = stringValue(source.file_id)
  const meta = part
  if (uri) {
    if (parseDataUri(uri) || /^https?:/i.test(uri)) return dataUriMedia(uri, filename, undefined, meta)
    // 裸 base64 且无媒体类型：无法选择预览器，保留数据并标注体积
    return {
      kind: 'file',
      filename: filename ?? '未命名文件',
      base64: uri,
      sizeBytes: estimateBase64Bytes(uri),
      meta,
    }
  }
  return {
    kind: 'file',
    filename: filename ?? fileId ?? '未命名文件',
    detail: fileId ? `文件引用 ${fileId}` : '未附带文件数据',
    meta,
  }
}

/** OpenAI Chat / Responses 的 input_audio 内容部分。 */
function mediaFromAudioPart(part: Record<string, unknown>): MediaBlockProps | null {
  const audio = isRecord(part.input_audio) ? part.input_audio : undefined
  const data = stringValue(audio?.data)
  if (!data) return null
  const format = stringValue(audio?.format) ?? 'wav'
  const mediaType = {
    wav: 'audio/wav',
    mp3: 'audio/mpeg',
    flac: 'audio/flac',
    ogg: 'audio/ogg',
    webm: 'audio/webm',
  }[format] ?? `audio/${format}`
  return {
    kind: 'audio',
    mediaType,
    base64: data,
    sizeBytes: estimateBase64Bytes(data),
    meta: part,
  }
}

/** Responses API 的 input_image 内容部分（image_url 通常为字符串）。 */
function mediaFromInputImagePart(part: Record<string, unknown>): MediaBlockProps | null {
  const rawUrl = part.image_url
  const uri = typeof rawUrl === 'string'
    ? rawUrl
    : isRecord(rawUrl) ? stringValue(rawUrl.url) : undefined
  if (!uri) return null
  const detail = stringValue(part.detail) ?? (isRecord(rawUrl) ? stringValue(rawUrl.detail) : undefined)
  return dataUriMedia(uri, stringValue(part.filename), 'image', part, detail)
}

/** Responses API 图片生成结果。标准形态的 result 为裸 base64，兼容网关也可能返回地址。 */
export function mediaFromImageGeneration(output: Record<string, unknown>): MediaBlockProps | null {
  const data = stringValue(output.result)
  if (!data) return null
  if (/^(https?:|data:)/i.test(data)) {
    return dataUriMedia(data, undefined, 'image', output, stringValue(output.status))
  }
  return {
    kind: 'image',
    mediaType: 'image/png',
    base64: data,
    sizeBytes: estimateBase64Bytes(data),
    detail: stringValue(output.status),
    meta: output,
  }
}

/** 通用内容部分入口：按 part 形态分派到图片、文件或音频解析。 */
export function mediaFromContentPart(part: Record<string, unknown>): MediaBlockProps | null {
  const type = typeof part.type === 'string' ? part.type : ''
  if (type === 'input_image') return mediaFromInputImagePart(part)
  if (type === 'image_url' || part.image_url !== undefined) return mediaFromImageUrlPart(part)
  if (type === 'file' || type === 'input_file' || part.file !== undefined) return mediaFromFilePart(part)
  if (type === 'input_audio' || part.input_audio !== undefined) return mediaFromAudioPart(part)
  return null
}
