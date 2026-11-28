import assert from 'node:assert/strict'
import { createRequire } from 'node:module'
import fs from 'node:fs'
import http from 'node:http'
import os from 'node:os'
import path from 'node:path'
import zlib from 'node:zlib'
import { once } from 'node:events'
import { Readable, Writable } from 'node:stream'
import { pipeline as streamPipeline } from 'node:stream/promises'
import express from 'express'
import type { CaptureMetadata } from '../src/recorder/protocol'
import { ApiEndpoint, ApiType } from '../src/types'
import { createContentDecoder } from '../src/proxy-compression'

interface CapturedLogEvent {
  level: 'info' | 'warn' | 'error'
  fields: Record<string, unknown>
  message: string
}

interface CaptureObservation {
  starts: CaptureMetadata[]
  requestChunks: Array<{ id: string; chunk: Buffer }>
  requestEnds: string[]
  responseStarts: Array<{ id: string; status: number; headers: Record<string, string>; streaming: boolean; clientEncoding?: string }>
  responseChunks: Array<{ id: string; chunk: Buffer }>
  completes: string[]
  closed: Array<{ id: string; status: number; reason: string }>
  failed: Array<{ id: string; status: number; error: string }>
}

const UUID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-8][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/i

const require = createRequire(__filename)
const clientPath = require.resolve('../src/recorder/client')

const captureObservation: CaptureObservation = {
  starts: [],
  requestChunks: [],
  requestEnds: [],
  responseStarts: [],
  responseChunks: [],
  completes: [],
  closed: [],
  failed: [],
}

const recorderMock = {
  beginCapture: (metadata: CaptureMetadata) => {
    captureObservation.starts.push(metadata)
  },
  captureRequestChunk: (id: string, chunk: Uint8Array) => {
    captureObservation.requestChunks.push({ id, chunk: Buffer.from(chunk) })
  },
  endCaptureRequest: (id: string) => {
    captureObservation.requestEnds.push(id)
  },
  beginCaptureResponse: (id: string, status: number, headers: Record<string, string>, streaming: boolean, clientEncoding?: string) => {
    captureObservation.responseStarts.push({ id, status, headers, streaming, clientEncoding })
  },
  captureResponseChunk: (id: string, chunk: Uint8Array) => {
    captureObservation.responseChunks.push({ id, chunk: Buffer.from(chunk) })
  },
  completeCapture: (id: string) => {
    captureObservation.completes.push(id)
  },
  closeCapture: (id: string, status: number, reason: string) => {
    captureObservation.closed.push({ id, status, reason })
  },
  failCapture: (id: string, status: number, error: string) => {
    captureObservation.failed.push({ id, status, error })
  },
  startRecorder: async () => {},
  stopRecorder: async () => {},
  recorderAvailable: () => true,
  onRecorderUiEvent: () => () => {},
  recorderRpc: async () => {},
}

// tsx 导出 getter 只读，必须在加载 proxy 前注入 mock 模块。
for (const key of Object.keys(require.cache)) {
  if (key.includes(`${path.sep}recorder${path.sep}client`) || /[\\/]proxy\.(ts|js)$/.test(key)) {
    delete require.cache[key]
  }
}
require.cache[clientPath] = {
  id: clientPath,
  filename: clientPath,
  loaded: true,
  exports: recorderMock,
} as NodeModule

const { setConfig } = require('../src/config') as typeof import('../src/config')
const { getEndpointDefinition } = require('../src/endpoints') as typeof import('../src/endpoints')
const { getLogger } = require('../src/logger') as typeof import('../src/logger')
const { handlePassthrough, handleProxy } = require('../src/proxy') as typeof import('../src/proxy')
const { getRoutingState, initRouting, replaceRoutingConfig } = require('../src/routing') as typeof import('../src/routing')

const proxyLogger = getLogger('proxy')
const originalLoggerMethods = {
  info: proxyLogger.info,
  warn: proxyLogger.warn,
  error: proxyLogger.error,
}
const logEvents: CapturedLogEvent[] = []
proxyLogger.info = captureLogMethod('info') as typeof proxyLogger.info
proxyLogger.warn = captureLogMethod('warn') as typeof proxyLogger.warn
proxyLogger.error = captureLogMethod('error') as typeof proxyLogger.error
const passthroughLogger = getLogger('passthrough')
const originalPassthroughLoggerMethods = {
  info: passthroughLogger.info,
  warn: passthroughLogger.warn,
  error: passthroughLogger.error,
}
const passthroughLogEvents: CapturedLogEvent[] = []
passthroughLogger.info = captureLogMethod('info', passthroughLogEvents) as typeof passthroughLogger.info
passthroughLogger.warn = captureLogMethod('warn', passthroughLogEvents) as typeof passthroughLogger.warn
passthroughLogger.error = captureLogMethod('error', passthroughLogEvents) as typeof passthroughLogger.error

async function main(): Promise<void> {
  const receivedBody: Buffer[] = []
  let firstUpstreamChunkAt = 0
  let upstreamRequestEndedAt = 0
  const responseBody = Buffer.from([0, 1, 2, 127, 128, 255])
  const compressedText = Buffer.from('上游压缩响应：hello')
  const compressedBody = zlib.gzipSync(compressedText)
  const compressionHeaders: Array<string | undefined> = []
  const requestEncodings: Array<string | undefined> = []
  const requestWireBodies: Buffer[] = []
  let streamUpstreamFinished = false
  let resolveCompressedClose!: () => void
  const compressedClosed = new Promise<void>(resolve => { resolveCompressedClose = resolve })
  let resolveCancelledUpstream!: () => void
  const cancelledUpstream = new Promise<void>(resolve => { resolveCancelledUpstream = resolve })
  let resolveAbortedUpload!: () => void
  const abortedUpload = new Promise<void>(resolve => { resolveAbortedUpload = resolve })

  const upstream = http.createServer((req, res) => {
    if (req.url?.includes('mode=no-body-response')) {
      req.resume()
      const status = Number(new URL(req.url, 'http://example.test').searchParams.get('status'))
      res.writeHead(status, { 'content-encoding': 'gzip' })
      res.end()
      return
    }
    if (req.url?.includes('mode=head-response')) {
      compressionHeaders.push(req.headers['accept-encoding'])
      req.resume()
      res.writeHead(200, { 'content-encoding': 'gzip', 'content-length': String(compressedBody.length) })
      res.end()
      return
    }
    if (req.url?.includes('mode=codec-response')) {
      req.resume()
      const algorithm = new URL(req.url, 'http://example.test').searchParams.get('codec')
      const encoded = algorithm === 'br' ? zlib.brotliCompressSync(compressedText) : zlib.deflateSync(compressedText)
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': algorithm ?? '' })
      res.end(encoded)
      return
    }
    if (req.url?.includes('mode=identity-stream')) {
      req.resume()
      res.writeHead(200, { 'content-type': 'text/event-stream' })
      res.write('data: first\n\n')
      setTimeout(() => { streamUpstreamFinished = true; res.end('data: second\n\n') }, 150)
      return
    }
    if (req.url?.includes('mode=compressed-request')) {
      const chunks: Buffer[] = []
      requestEncodings.push(req.headers['content-encoding'])
      req.on('data', chunk => chunks.push(Buffer.from(chunk)))
      req.on('end', () => {
        requestWireBodies.push(Buffer.concat(chunks))
        res.writeHead(200, { 'content-type': 'text/plain' })
        res.end('ok')
      })
      return
    }
    if (req.url?.includes('mode=upstream-drop')) {
      // 收到首段正文后立即断开，模拟上游在客户端上传完成前不可达
      req.once('data', () => req.socket.destroy())
      return
    }
    if (req.url?.includes('mode=layered-response')) {
      compressionHeaders.push(req.headers['accept-encoding'])
      req.resume()
      // 先 gzip 再 br，按 Content-Encoding 列表语义需要先解 br 再解 gzip
      const encoded = zlib.brotliCompressSync(zlib.gzipSync(compressedText))
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'gzip, br', 'content-length': String(encoded.length) })
      res.end(encoded)
      return
    }
    if (req.url?.includes('mode=identity-response')) {
      // 未压缩的普通响应，用于验证客户端协商条件不满足时的处理
      req.resume()
      res.writeHead(200, { 'content-type': 'text/plain', 'content-length': String(compressedText.length), etag: '"identity"', ...(req.url.includes('no-transform') ? { 'cache-control': 'no-transform' } : {}) })
      res.end(compressedText)
      return
    }
    if (req.url?.includes('mode=unknown-response')) {
      req.resume()
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'custom-codec' })
      res.end(compressedText)
      return
    }
    if (req.url?.includes('mode=unsolicited-206')) {
      req.resume()
      res.writeHead(206, { 'content-type': 'text/plain', 'content-encoding': 'gzip', 'content-range': `bytes 0-4/${compressedBody.length}`, 'content-length': '5' })
      res.end(compressedBody.subarray(0, 5))
      return
    }
    if (req.url?.includes('mode=zstd-response')) {
      compressionHeaders.push(req.headers['accept-encoding'])
      req.resume()
      const encoded = zlib.zstdCompressSync(compressedText)
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'zstd', 'content-length': String(encoded.length), ...(req.url.includes('no-transform') ? { 'cache-control': 'no-transform' } : {}) })
      res.end(encoded)
      return
    }
    if (req.url?.includes('mode=prefer-gzip-response')) {
      compressionHeaders.push(req.headers['accept-encoding'])
      req.resume()
      const gzipSelected = req.headers['accept-encoding']?.split(',').some(value => value.trim() === 'gzip')
      const algorithm = gzipSelected ? 'gzip' : 'zstd'
      const encoded = gzipSelected ? zlib.gzipSync(compressedText) : zlib.zstdCompressSync(compressedText)
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': algorithm })
      res.end(encoded)
      return
    }
    if (req.url?.includes('mode=compression-fast-close')) {
      req.resume()
      const body = zlib.gzipSync(Buffer.alloc(8 * 1024 * 1024, 97))
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'gzip', 'content-length': String(body.length) })
      res.end(body)
      return
    }
    if (req.url?.includes('mode=compression-invalid')) {
      req.resume()
      const damaged = Buffer.from(compressedBody)
      damaged[damaged.length - 8] ^= 1
      res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'gzip' })
      res.end(damaged)
      return
    }
    if (req.url?.includes('mode=compression-close')) {
      req.resume()
      const gzip = zlib.createGzip()
      res.writeHead(200, { 'content-type': 'text/event-stream', 'content-encoding': 'gzip' })
      res.once('close', () => { gzip.destroy(); resolveCompressedClose() })
      gzip.pipe(res)
      gzip.write('data: first\n\n')
      gzip.flush(zlib.constants.Z_SYNC_FLUSH)
      return
    }
    if (req.url?.includes('mode=compression-stream')) {
      req.resume()
      const gzip = zlib.createGzip()
      res.writeHead(200, { 'content-type': 'text/event-stream', 'content-encoding': 'gzip' })
      gzip.pipe(res)
      gzip.write('data: first\n\n')
      gzip.flush(zlib.constants.Z_SYNC_FLUSH, () => {
        setTimeout(() => { streamUpstreamFinished = true; gzip.end('data: second\n\n') }, 150)
      })
      return
    }
    if (req.url?.includes('mode=compression')) {
      compressionHeaders.push(req.headers['accept-encoding'])
      req.resume()
      req.on('end', () => {
        if (req.headers['accept-encoding'] === 'gzip') {
          res.writeHead(200, { 'content-type': 'text/plain', 'content-encoding': 'gzip', 'content-length': String(compressedBody.length), etag: '"compressed"', ...(req.url?.includes('no-transform') ? { 'cache-control': 'no-transform' } : {}) })
          res.end(compressedBody)
        } else {
          res.writeHead(200, { 'content-type': 'text/plain' })
          res.end(compressedText)
        }
      })
      return
    }
    if (req.url?.includes('mode=upload-abort')) {
      req.once('aborted', resolveAbortedUpload)
      req.once('close', () => {
        if (!req.complete) resolveAbortedUpload()
      })
      req.resume()
      return
    }
    if (req.url?.includes('mode=client-close')) {
      req.resume()
      req.on('end', () => {
        res.writeHead(200, { 'content-type': 'text/event-stream' })
        res.write(`data: ${JSON.stringify({ type: 'response.completed', response: { status: 'completed', output: [] } })}\n\n`)
        res.once('close', resolveCancelledUpstream)
      })
      return
    }
    req.on('data', (chunk: Buffer) => {
      if (!firstUpstreamChunkAt) firstUpstreamChunkAt = Date.now()
      receivedBody.push(chunk)
    })
    req.on('end', () => {
      upstreamRequestEndedAt = Date.now()
      res.writeHead(201, {
        'content-type': 'application/octet-stream',
        'content-length': String(responseBody.length),
        'x-byte-test': 'preserved',
      })
      res.end(responseBody)
    })
  })
  upstream.listen(0, '127.0.0.1')
  await once(upstream, 'listening')
  const upstreamPort = (upstream.address() as { port: number }).port

  setConfig({
    upstreamUrl: `http://127.0.0.1:${upstreamPort}`,
    port: 0,
    dbPath: 'unused.db',
  })

  const app = express()
  app.post('/v1/responses', (req, res) => {
    void handleProxy(req, res, getEndpointDefinition('openai-responses'))
  })
  app.head('/v1/responses', (req, res) => {
    void handleProxy(req, res, getEndpointDefinition('openai-responses'))
  })
  app.get('/v1/responses', (req, res) => {
    void handleProxy(req, res, getEndpointDefinition('openai-responses'))
  })
  app.post('/v1/alpha/search', (req, res) => {
    void handlePassthrough(req, res)
  })
  // 精确命中规则前缀的路径（剥离为 / 的场景）也需要透传入口
  app.post('/v1/alpha', (req, res) => {
    void handlePassthrough(req, res)
  })
  const proxy = app.listen(0, '127.0.0.1')
  await once(proxy, 'listening')
  const proxyPort = (proxy.address() as { port: number }).port

  const uploadStartedAt = Date.now()
  const result = await new Promise<{ status: number; headers: http.IncomingHttpHeaders; body: Buffer }>((resolve, reject) => {
    const request = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: '/v1/responses?trace=raw',
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        'content-length': '10',
      },
    }, response => {
      const chunks: Buffer[] = []
      response.on('data', (chunk: Buffer) => chunks.push(chunk))
      response.on('end', () => resolve({
        status: response.statusCode ?? 0,
        headers: response.headers,
        body: Buffer.concat(chunks),
      }))
    })
    request.on('error', reject)
    request.write('12345')
    setTimeout(() => request.end('67890'), 100)
  })

  assert.ok(firstUpstreamChunkAt >= uploadStartedAt, '上游应在请求体上传期间收到首个 chunk')
  assert.ok(firstUpstreamChunkAt < upstreamRequestEndedAt, '代理不应等待完整请求体后再连接上游')
  assert.equal(Buffer.concat(receivedBody).toString(), '1234567890')
  assert.equal(result.status, 201)
  assert.equal(result.headers['x-byte-test'], 'preserved')
  assert.deepEqual(result.body, responseBody, '非流式响应不得 JSON 重编码或改变字节')

  const aiCapture = captureObservation.starts.find(start => start.path === '/v1/responses')
  assert.ok(aiCapture, 'AI 路径应触发 capture.start')
  assert.ok(UUID_RE.test(aiCapture.id), 'AI capture id 应为 UUID')
  assert.equal(aiCapture.apiType, ApiType.OpenAI)
  assert.equal(aiCapture.apiEndpoint, ApiEndpoint.OpenAIResponses)
  assert.ok(
    captureObservation.requestChunks.some(item => item.id === aiCapture.id),
    'AI 路径应观察 request chunk',
  )
  assert.ok(
    captureObservation.responseChunks.some(item => item.id === aiCapture.id),
    'AI 路径应观察 response chunk',
  )
  assert.ok(captureObservation.completes.includes(aiCapture.id), 'AI 路径应 completeCapture')

  // 请求压缩不改变录制内容，已压缩的请求应原样透传。
  const featureDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sse-proxy-new-compression-'))
  initRouting({ cliUpstream: `http://127.0.0.1:${upstreamPort}`, filePath: path.join(featureDir, 'routing.json') })
  const options = { request: 'zstd' as const, response: ['zstd' as const, 'gzip' as const], returnCompressed: false }
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: options, routes: [] })
  const sendPayload = (body: Buffer, headers: http.OutgoingHttpHeaders = {}) => new Promise<number>((resolve, reject) => {
    const framing = headers['transfer-encoding'] ? {} : { 'content-length': String(body.length) }
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compressed-request', method: 'POST', headers: { ...framing, ...headers } }, response => {
      response.resume(); response.on('end', () => resolve(response.statusCode ?? 0)); response.on('error', reject)
    })
    req.on('error', reject); req.end(body)
  })
  const payload = Buffer.from('请求正文 compression test')
  assert.equal(await sendPayload(payload), 200)
  assert.equal(requestEncodings.at(-1), 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(requestWireBodies.at(-1)!), payload)
  const requestCapture = captureObservation.starts.at(-1)!
  assert.deepEqual(Buffer.concat(captureObservation.requestChunks.filter(item => item.id === requestCapture.id).map(item => item.chunk)), payload)
  const encodedPayload = zlib.gzipSync(payload)
  assert.equal(await sendPayload(encodedPayload, { 'content-encoding': 'gzip' }), 200)
  assert.equal(requestEncodings.at(-1), 'gzip')
  assert.deepEqual(requestWireBodies.at(-1), encodedPayload)
  assert.equal(await sendPayload(payload, { 'transfer-encoding': 'chunked' }), 200)
  assert.deepEqual(zlib.zstdDecompressSync(requestWireBodies.at(-1)!), payload)
  assert.equal(await sendPayload(Buffer.alloc(0), { 'transfer-encoding': 'chunked' }), 200)
  assert.equal(requestEncodings.at(-1), undefined)
  assert.equal(requestWireBodies.at(-1)?.length, 0)
  for (const algorithm of ['gzip', 'deflate', 'br'] as const) {
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, request: algorithm }, routes: [] })
    assert.equal(await sendPayload(payload), 200)
    const wire = requestWireBodies.at(-1)!
    const decoded = algorithm === 'gzip' ? zlib.gunzipSync(wire) : algorithm === 'br' ? zlib.brotliDecompressSync(wire) : zlib.inflateSync(wire)
    assert.deepEqual(decoded, payload)
  }
  assert.equal(await sendPayload(payload, { 'cache-control': 'no-transform' }), 409)
  // 上游在客户端上传完成前断开时，代理回 502 后必须关闭下游请求流；
  // 否则代理不再读取请求体，客户端写缓冲填满后会一直等待 drain，直到自身超时。
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, request: 'gzip' }, routes: [] })
  const bodiesBeforeUpstreamFailure = requestWireBodies.length
  let upstreamFailureStatus: number | undefined
  let upstreamUploadStopped = false
  await new Promise<void>((resolve, reject) => {
    const large = Buffer.alloc(8 * 1024 * 1024, 97)
    const req = http.request({
      host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=upstream-drop', method: 'POST',
      headers: { 'content-type': 'application/octet-stream', 'content-length': String(large.length) },
    }, response => {
      upstreamFailureStatus = response.statusCode
      response.resume()
      // 错误响应可能早于上传结束到达；连接随后关闭，客户端上传随之停止
      const deadline = Date.now() + 7000
      const check = () => {
        // 上传完成或连接被关闭都说明客户端没有停在等待 drain
        if (req.destroyed || req.writableFinished) { upstreamUploadStopped = true; resolve(); return }
        // 响应结束时连接可能仍在宽限期内，需要继续观察直到上传结束
        if (Date.now() > deadline) resolve()
        else setTimeout(check, 20)
      }
      check()
    })
    // 响应尚未到达就出错，说明错误响应没有送达客户端
    // 连接在错误响应送达后被关闭属于预期；此时上传已被中断，记录为已结束
    req.on('error', () => { if (upstreamFailureStatus === undefined) reject(new Error('客户端在收到错误响应前连接被重置')); else { upstreamUploadStopped = true; resolve() } })
    let offset = 0
    const writeNext = () => {
      while (offset < large.length) {
        const end = Math.min(offset + 64 * 1024, large.length)
        offset = end
        if (!req.write(large.subarray(end - 64 * 1024, end))) { req.once('drain', writeNext); return }
      }
      req.end()
    }
    writeNext()
    setTimeout(() => reject(new Error('上游中断用例超时')), 10000)
  })
  assert.equal(upstreamFailureStatus, 502, '上游中断时客户端必须先收到完整的 502 响应')
  assert.equal(upstreamUploadStopped, true, '客户端的上传必须能够结束，不能停在等待 drain')
assert.equal(requestWireBodies.length, bodiesBeforeUpstreamFailure, '上游中断时请求体不得被当作已送达')
  const upstreamFailureCapture = captureObservation.failed.at(-1)
  assert.ok(upstreamFailureCapture?.error.includes('upstream_error'), '上游连接失败必须记录为上游方向错误')
  replaceRoutingConfig({ defaultUpstream: null, routes: [] })
  fs.rmSync(featureDir, { recursive: true, force: true })

  // 仅启用选项后改变上游协商；需要解压时保持录制字节为上游原文。
  const fetchCompression = (headers: http.OutgoingHttpHeaders = {}, suffix = '', mode = 'compression', method = 'POST') => new Promise<{ status: number; headers: http.IncomingHttpHeaders; body: Buffer }>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: `/v1/responses?mode=${mode}${suffix}`, method, headers }, response => {
      const chunks: Buffer[] = []
      response.on('data', chunk => chunks.push(Buffer.from(chunk)))
      response.on('end', () => resolve({ status: response.statusCode ?? 0, headers: response.headers, body: Buffer.concat(chunks) }))
      response.on('error', reject)
    })
    req.on('error', reject)
    req.end()
  })
  const disabled = await fetchCompression()
  assert.equal(compressionHeaders.at(-1), undefined)
  assert.deepEqual(disabled.body, compressedText, '关闭选项时上游应返回未压缩内容')
  const compressionDir = fs.mkdtempSync(path.join(os.tmpdir(), 'sse-proxy-compression-'))
  const compressionFile = path.join(compressionDir, 'routing.json')
  initRouting({ cliUpstream: `http://127.0.0.1:${upstreamPort}`, filePath: compressionFile })
  // 不向上游协商时，上游仍可能主动压缩；客户端未声明时按选定策略处理。
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, response: [] }, routes: [] })
  const unsolicitedZstd = await fetchCompression({}, '', 'zstd-response')
  assert.equal(compressionHeaders.at(-1), undefined)
  assert.equal(unsolicitedZstd.headers['content-encoding'], undefined)
  assert.deepEqual(unsolicitedZstd.body, compressedText)
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, response: [], returnCompressed: true }, routes: [] })
  const unsolicitedPassthrough = await fetchCompression({}, '', 'zstd-response')
  assert.equal(compressionHeaders.at(-1), undefined)
  assert.equal(unsolicitedPassthrough.headers['content-encoding'], 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(unsolicitedPassthrough.body), compressedText)
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: options, routes: [] })
  const zstdDecoded = await fetchCompression({}, '', 'zstd-response')
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip')
  assert.deepEqual(zstdDecoded.body, compressedText)
  assert.equal(zstdDecoded.headers['content-encoding'], undefined)
  for (const algorithm of ['br', 'deflate']) {
    const decoded = await fetchCompression({}, `&codec=${algorithm}`, 'codec-response')
    assert.deepEqual(decoded.body, compressedText)
    assert.equal(decoded.headers['content-encoding'], undefined)
  }
  const identity = await fetchCompression({ 'accept-encoding': 'identity' })
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip')
  assert.equal(identity.headers['content-encoding'], undefined)
  assert.deepEqual(identity.body, compressedText)
  const emptyAcceptEncoding = await fetchCompression({ 'accept-encoding': '' })
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip', '上游协商独立于客户端请求头')
  assert.equal(emptyAcceptEncoding.headers['content-encoding'], undefined)
  assert.deepEqual(emptyAcceptEncoding.body, compressedText)
  const clientCompressed = await fetchCompression({ 'accept-encoding': 'zstd, gzip;q=0.5' })
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip')
  assert.equal(clientCompressed.headers['content-encoding'], 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(clientCompressed.body), compressedText)
  // 上游编码与客户端能力不匹配时，按客户端接受的算法流式重新编码。
  const transcoded = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'zstd-response')
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip')
  assert.equal(transcoded.headers['content-encoding'], 'gzip')
  assert.deepEqual(zlib.gunzipSync(transcoded.body), compressedText)
  const transcodedCapture = captureObservation.starts.at(-1)!
  assert.deepEqual(zlib.zstdDecompressSync(Buffer.concat(captureObservation.responseChunks.filter(item => item.id === transcodedCapture.id).map(item => item.chunk))), compressedText)
  const transcodedHeaders = captureObservation.responseStarts.find(item => item.id === transcodedCapture.id)!
  assert.equal(transcodedHeaders.headers['content-encoding'], 'zstd')
  assert.equal(transcodedHeaders.clientEncoding, 'gzip')
  const transcodedToBr = await fetchCompression({ 'accept-encoding': 'gzip;q=0, br;q=1' }, '', 'zstd-response')
  assert.equal(transcodedToBr.headers['content-encoding'], 'br')
  assert.deepEqual(zlib.brotliDecompressSync(transcodedToBr.body), compressedText)
  const decodedForIdentity = await fetchCompression({ 'accept-encoding': 'identity' }, '', 'zstd-response')
  assert.equal(decodedForIdentity.headers['content-encoding'], undefined)
  assert.deepEqual(decodedForIdentity.body, compressedText)
  const decodedForEmptyHeader = await fetchCompression({ 'accept-encoding': '' }, '', 'zstd-response')
  assert.equal(decodedForEmptyHeader.headers['content-encoding'], undefined)
  assert.deepEqual(decodedForEmptyHeader.body, compressedText)
  const compressionRequired = await fetchCompression({ 'accept-encoding': 'gzip, identity;q=0' }, '', 'identity-response')
  assert.equal(compressionRequired.headers['content-encoding'], 'gzip')
  assert.deepEqual(zlib.gunzipSync(compressionRequired.body), compressedText)
  const headResponse = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'head-response', 'HEAD')
  assert.equal(compressionHeaders.at(-1), 'zstd, gzip', 'HEAD 必须与 GET 使用相同的上游协商')
  assert.equal(headResponse.headers['content-encoding'], 'gzip', 'HEAD 应保留客户端接受的上游编码')
  assert.equal(headResponse.body.length, 0)
  const getIdentity = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'identity-response', 'GET')
  const headIdentity = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'identity-response', 'HEAD')
  assert.equal(getIdentity.headers['content-encoding'], 'gzip', 'GET 应按客户端声明压缩上游未压缩的响应')
  assert.equal(headIdentity.headers['content-encoding'], getIdentity.headers['content-encoding'], 'HEAD 的编码应与 GET 一致')
  assert.equal(headIdentity.headers['content-length'], undefined, 'HEAD 不得保留转换前的长度')
  assert.equal(headIdentity.headers.etag, undefined, 'HEAD 不得保留转换前的校验值')
  assert.match(String(headIdentity.headers.vary), /accept-encoding/i)
  assert.equal(headIdentity.body.length, 0)
  const headTranscoded = await fetchCompression({ 'accept-encoding': 'br' }, '', 'zstd-response', 'HEAD')
  assert.equal(headTranscoded.headers['content-encoding'], 'br', 'HEAD 应提供转换后的响应编码')
  assert.equal(headTranscoded.headers['content-length'], undefined)
  assert.equal(headTranscoded.body.length, 0)
  const headBlocked = await fetchCompression({ 'accept-encoding': 'gzip' }, '&no-transform', 'identity-response', 'HEAD')
  assert.equal(headBlocked.headers['content-encoding'], undefined)
  assert.equal(headBlocked.headers['content-length'], String(compressedText.length))
  for (const status of [204, 205, 304]) {
    const noBody = await fetchCompression({ 'accept-encoding': 'gzip' }, `&status=${status}`, 'no-body-response')
    assert.equal(noBody.status, status)
    assert.equal(noBody.headers['content-encoding'], 'gzip')
    assert.equal(noBody.body.length, 0)
    const headNoBody = await fetchCompression({ 'accept-encoding': 'gzip' }, `&status=${status}`, 'no-body-response', 'HEAD')
    assert.equal(headNoBody.status, status)
    assert.equal(headNoBody.body.length, 0)
    const noBodyWithRejectedEncodings = await fetchCompression({ 'accept-encoding': 'identity;q=0' }, `&status=${status}`, 'no-body-response')
    assert.equal(noBodyWithRejectedEncodings.status, status, '无正文响应无需选择内容编码')
    assert.equal(noBodyWithRejectedEncodings.body.length, 0)
  }
  // 旧版 Node.js 不支持 zstd 时，仍可使用同一配置中其他可用算法。
  const zstdCompress = Object.getOwnPropertyDescriptor(zlib, 'createZstdCompress')!
  const zstdDecompress = Object.getOwnPropertyDescriptor(zlib, 'createZstdDecompress')!
  try {
    Object.defineProperty(zlib, 'createZstdCompress', { ...zstdCompress, value: undefined })
    Object.defineProperty(zlib, 'createZstdDecompress', { ...zstdDecompress, value: undefined })
    assert.equal(getRoutingState().zstdAvailable, false, '设置页必须能够识别运行时不支持 zstd')
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, response: ['gzip', 'zstd'] }, routes: [] })
    const supportedCodec = await fetchCompression({ 'accept-encoding': 'gzip' })
    assert.equal(supportedCodec.status, 200)
    assert.equal(compressionHeaders.at(-1), 'gzip', '不支持 zstd 时应只向上游声明可用编码')
    assert.deepEqual(zlib.gunzipSync(supportedCodec.body), compressedText)
    const clientAcceptsZstd = await fetchCompression({ 'accept-encoding': 'zstd, identity;q=0' }, '', 'zstd-response')
    assert.equal(clientAcceptsZstd.status, 200)
    assert.equal(compressionHeaders.at(-1), 'zstd, identity;q=0', '客户端只接受 zstd 时应避免协商其他编码')
    assert.equal(clientAcceptsZstd.headers['content-encoding'], 'zstd')
    assert.deepEqual(clientAcceptsZstd.body, zlib.zstdCompressSync(compressedText))
    const restrictedOffer = await fetchCompression({ 'accept-encoding': 'zstd, identity;q=0' }, '', 'prefer-gzip-response')
    assert.equal(compressionHeaders.at(-1), 'zstd, identity;q=0', '必须避免上游选择客户端不接受的编码')
    assert.equal(restrictedOffer.status, 200)
    assert.equal(restrictedOffer.headers['content-encoding'], 'zstd')
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, response: ['zstd'] }, routes: [] })
    const unsupportedCodec = await fetchCompression({ 'accept-encoding': 'gzip' })
    assert.equal(unsupportedCodec.status, 503)
    const onlyZstd = await fetchCompression({ 'accept-encoding': 'zstd, identity;q=0' }, '', 'zstd-response')
    assert.equal(onlyZstd.status, 200, '客户端接受 zstd 时不需要代理编解码')
    assert.equal(onlyZstd.headers['content-encoding'], 'zstd')
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, response: ['zstd'], returnCompressed: true }, routes: [] })
    const undeclaredPassthrough = await fetchCompression({}, '', 'zstd-response')
    assert.equal(undeclaredPassthrough.status, 200, '客户端未声明且允许透传时不需要代理编解码')
    assert.equal(undeclaredPassthrough.headers['content-encoding'], 'zstd')
  } finally {
    Object.defineProperty(zlib, 'createZstdCompress', zstdCompress)
    Object.defineProperty(zlib, 'createZstdDecompress', zstdDecompress)
    replaceRoutingConfig({ defaultUpstream: null, defaultCompression: options, routes: [] })
  }
  assert.equal(getRoutingState().zstdAvailable, true)
  const customAccepted = await fetchCompression({ 'accept-encoding': 'custom-codec' }, '', 'unknown-response')
  assert.equal(customAccepted.headers['content-encoding'], 'custom-codec')
  assert.deepEqual(customAccepted.body, compressedText)
  // 使用真实 Pino 方法，验证 502 日志不会因丢失 logger 上下文而使进程退出。
  const mockedError = proxyLogger.error
  proxyLogger.error = originalLoggerMethods.error
  let customRejected: Awaited<ReturnType<typeof fetchCompression>>
  try {
    customRejected = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'unknown-response')
  } finally {
    proxyLogger.error = mockedError
  }
  assert.equal(customRejected.status, 502, '上游编码无法解码时不能交付客户端不接受的内容')
  streamUpstreamFinished = false
  const identityStream = await new Promise<{ firstBeforeEnd: boolean; body: string }>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=identity-stream', method: 'POST', headers: { 'accept-encoding': 'gzip' } }, response => {
      assert.equal(response.headers['content-encoding'], 'gzip')
      const decoder = zlib.createGunzip()
      let firstBeforeEnd = false
      let body = ''
      response.pipe(decoder)
      decoder.on('data', chunk => { firstBeforeEnd ||= !streamUpstreamFinished; body += chunk.toString() })
      decoder.on('end', () => resolve({ firstBeforeEnd, body }))
      decoder.on('error', reject)
    })
    req.on('error', reject); req.end()
  })
  assert.equal(identityStream.firstBeforeEnd, true)
  assert.equal(identityStream.body, 'data: first\n\ndata: second\n\n')
  streamUpstreamFinished = false
  const transcodedStream = await new Promise<{ firstBeforeEnd: boolean; body: string }>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compression-stream', method: 'POST', headers: { 'accept-encoding': 'br' } }, response => {
      assert.equal(response.headers['content-encoding'], 'br')
      const decoder = zlib.createBrotliDecompress()
      let firstBeforeEnd = false
      let body = ''
      response.pipe(decoder)
      decoder.on('data', chunk => { firstBeforeEnd ||= !streamUpstreamFinished; body += chunk.toString() })
      decoder.on('end', () => resolve({ firstBeforeEnd, body }))
      decoder.on('error', reject)
    })
    req.on('error', reject); req.end()
  })
  assert.equal(transcodedStream.firstBeforeEnd, true, '重新编码的 SSE 不能等到上游结束才输出')
  assert.equal(transcodedStream.body, 'data: first\n\ndata: second\n\n')
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, returnCompressed: true }, routes: [] })
  const zstdForwarded = await fetchCompression({}, '', 'zstd-response')
  assert.equal(zstdForwarded.headers['content-encoding'], 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(zstdForwarded.body), compressedText)
  // 客户端未声明编码时，透传模式不会将上游未压缩的响应再次压缩。
  const uncompressedForwarded = await fetchCompression({}, '', 'identity-response')
  assert.equal(uncompressedForwarded.headers['content-encoding'], undefined)
  assert.deepEqual(uncompressedForwarded.body, compressedText)
  replaceRoutingConfig({ defaultUpstream: null, defaultUpstreamCompression: true, routes: [] })
  const decoded = await fetchCompression()
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.deepEqual(decoded.body, compressedText, '客户端未指定编码时必须解压')
  assert.equal(decoded.headers['content-encoding'], undefined)
  assert.equal(decoded.headers['content-length'], undefined)
  assert.equal(decoded.headers.etag, undefined)
  assert.match(String(decoded.headers.vary), /accept-encoding/i)
  const decodedCapture = captureObservation.starts.at(-1)!
  assert.deepEqual(Buffer.concat(captureObservation.responseChunks.filter(item => item.id === decodedCapture.id).map(item => item.chunk)), compressedBody)
  const accepted = await fetchCompression({ 'accept-encoding': 'gzip' })
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.equal(accepted.headers['content-encoding'], 'gzip')
  assert.deepEqual(accepted.body, compressedBody)
  const prefersBr = await fetchCompression({ 'accept-encoding': 'gzip;q=0.2, br;q=1' })
  assert.equal(prefersBr.headers['content-encoding'], 'br')
  assert.deepEqual(zlib.brotliDecompressSync(prefersBr.body), compressedText)
  const prefersIdentity = await fetchCompression({ 'accept-encoding': 'gzip;q=0.2, identity;q=1' })
  assert.equal(prefersIdentity.headers['content-encoding'], undefined)
  assert.deepEqual(prefersIdentity.body, compressedText)
  const explicitlyRejected = await fetchCompression({ 'accept-encoding': 'gzip;q=0, identity;q=1' })
  assert.equal(compressionHeaders.at(-1), 'gzip', '上游使用独立的压缩协商')
  assert.equal(explicitlyRejected.headers['content-encoding'], undefined)
  assert.deepEqual(explicitlyRejected.body, compressedText)
  const clientIdentity = await fetchCompression({ 'accept-encoding': 'identity' })
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.equal(clientIdentity.headers['content-encoding'], undefined)
  assert.deepEqual(clientIdentity.body, compressedText)
  const clientMultiple = await fetchCompression({ 'accept-encoding': 'br, gzip' })
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.equal(clientMultiple.headers['content-encoding'], 'gzip')
  assert.deepEqual(zlib.gunzipSync(clientMultiple.body), compressedText)
  const acceptsWildcard = await fetchCompression({ 'accept-encoding': '*;q=0.5' })
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.equal(acceptsWildcard.headers['content-encoding'], 'gzip')
  assert.deepEqual(zlib.gunzipSync(acceptsWildcard.body), compressedText)
  const rejectsAvailable = await fetchCompression({ 'accept-encoding': 'gzip;q=0, identity;q=0' })
  assert.equal(compressionHeaders.at(-1), 'gzip')
  assert.equal(rejectsAvailable.status, 406, '客户端拒绝全部可用编码时不能返回不可接受的内容')
  await fetchCompression({ 'accept-encoding': 'identity', range: 'bytes=0-10' })
  assert.equal(compressionHeaders.at(-1), 'identity', '范围请求不得改变内容协商')
  await fetchCompression({ range: 'bytes=0-10' })
  assert.equal(compressionHeaders.at(-1), undefined, '未指定编码的范围请求也不得增加编码协商')
  const rangeMismatch = await fetchCompression({ 'accept-encoding': 'gzip', range: 'bytes=0-10' }, '', 'zstd-response')
  assert.equal(rangeMismatch.status, 502, '范围请求不能转换客户端不接受的上游编码')
  const requestedNoTransform = await fetchCompression({ 'cache-control': 'no-transform' }, '', 'zstd-response')
  assert.equal(requestedNoTransform.headers['content-encoding'], 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(requestedNoTransform.body), compressedText)
  const blockedMismatch = await fetchCompression({ 'accept-encoding': 'gzip' }, '&no-transform', 'zstd-response')
  assert.equal(blockedMismatch.status, 502, '上游禁止转换时不能交付客户端不接受的编码')
  const blockedAccepted = await fetchCompression({ 'accept-encoding': 'gzip;q=1, zstd;q=0.5' }, '&no-transform', 'zstd-response')
  assert.equal(blockedAccepted.headers['content-encoding'], 'zstd')
  assert.deepEqual(zlib.zstdDecompressSync(blockedAccepted.body), compressedText)
  const blockedIdentity = await fetchCompression({ 'accept-encoding': 'gzip' }, '&no-transform', 'identity-response')
  assert.equal(blockedIdentity.headers['content-encoding'], undefined)
  assert.deepEqual(blockedIdentity.body, compressedText)
  // 多层 Content-Encoding 需要按相反顺序全部解压，与录制侧的解码行为保持一致。
  const layered = await fetchCompression({}, '', 'layered-response')
  assert.equal(compressionHeaders.at(-1), 'gzip', '此处生效的是默认上游的 gzip 协商')
  assert.equal(layered.status, 200)
  assert.deepEqual(layered.body, compressedText, 'gzip 与 br 叠加编码的响应必须完整解压')
  assert.equal(layered.headers['content-encoding'], undefined)
  const layeredCapture = captureObservation.starts.at(-1)!
  assert.equal(captureObservation.failed.some(item => item.id === layeredCapture.id), false)
  assert.ok(captureObservation.completes.includes(layeredCapture.id))
  assert.equal(createContentDecoder('identity'), undefined, 'identity 不需要解码器')
  const layeredPassthrough = await fetchCompression({ 'accept-encoding': 'gzip, br' }, '', 'layered-response')
  assert.equal(layeredPassthrough.headers['content-encoding'], 'gzip, br')
  assert.deepEqual(zlib.gunzipSync(zlib.brotliDecompressSync(layeredPassthrough.body)), compressedText)
  const layeredTranscoded = await fetchCompression({ 'accept-encoding': 'gzip' }, '', 'layered-response')
  assert.equal(layeredTranscoded.headers['content-encoding'], 'gzip')
  assert.deepEqual(zlib.gunzipSync(layeredTranscoded.body), compressedText)
  // 多层解压面对慢客户端时必须保留背压，不能先把整份解压结果堆进内存。
  const expanded = Buffer.alloc(4 * 1024 * 1024, 97)
  const layeredBytes = zlib.brotliCompressSync(zlib.gzipSync(expanded))
  const layeredDecoder = createContentDecoder('gzip, br')!
  let receivedBytes = 0
  let maxBufferedBytes = 0
  const slowSink = new Writable({
    highWaterMark: 1024,
    write(chunk: Buffer, _encoding, callback) {
      receivedBytes += chunk.length
      setTimeout(() => {
        maxBufferedBytes = Math.max(maxBufferedBytes, layeredDecoder.readableLength)
        callback()
      }, 1)
    },
  })
  await streamPipeline(Readable.from([layeredBytes]), layeredDecoder, slowSink)
  assert.equal(receivedBytes, expanded.length)
  assert.ok(maxBufferedBytes < 1024 * 1024, `慢客户端导致解压缓冲过大：${maxBufferedBytes}`)
  const invalidLayeredDecoder = createContentDecoder('gzip, br')!
  await assert.rejects(streamPipeline(Readable.from([Buffer.from('invalid')]), invalidLayeredDecoder, new Writable({ write(_chunk, _encoding, callback) { callback() } })))
  // 客户端明确拒绝 identity 且没有可用编码时，不能回退到未压缩内容。
  const upstreamCallsBeforeRejection = compressionHeaders.length
  const identityRejected = await fetchCompression({ 'accept-encoding': 'identity;q=0' })
  assert.equal(compressionHeaders.length, upstreamCallsBeforeRejection + 1, '代理在收到上游响应后判断是否存在可交付的表示')
  assert.equal(identityRejected.status, 406)
  assert.equal(identityRejected.headers['content-encoding'], undefined)
  assert.ok(logEvents.some(event => event.level === 'warn' && event.fields.reason === 'not_acceptable' && event.fields.status === 406))
  const unsupportedOnly = await fetchCompression({ 'accept-encoding': 'zstd;q=0, *;q=0' })
  assert.equal(unsupportedOnly.status, 406)
  // 请求没有 Range 时上游主动返回 206，不能只解码其中一段，必须明确拒绝。
  const unsolicitedPartial = await fetchCompression({}, '', 'unsolicited-206')
  assert.equal(unsolicitedPartial.status, 502, '未请求范围却收到部分内容时不得交付残缺正文')
  // 客户端既拒绝未压缩又不接受任何可用编码，按 RFC 9110 返回 406。
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, returnCompressed: true }, routes: [] })
  // 使用真实 Pino 方法，验证 406 日志不会因丢失 logger 上下文而使进程退出。
  const mockedWarn = proxyLogger.warn
  proxyLogger.warn = originalLoggerMethods.warn
  let notAcceptable: Awaited<ReturnType<typeof fetchCompression>>
  try {
    notAcceptable = await fetchCompression({ 'accept-encoding': 'identity;q=0' }, '', 'identity-response')
  } finally {
    proxyLogger.warn = mockedWarn
  }
  assert.equal(notAcceptable.status, 406, '客户端拒绝未压缩且无可用编码时必须返回 406')
  assert.match(String(notAcceptable.headers.vary), /accept-encoding/i)
  assert.equal(captureObservation.failed.at(-1)?.status, 406, '录制必须反映客户端实际收到的 406')
  // 未声明时的处理方式不应改变客户端明确拒绝所有可用编码时的结果。
  replaceRoutingConfig({ defaultUpstream: null, defaultCompression: { ...options, returnCompressed: false }, routes: [] })
  const passedThrough = await fetchCompression({ 'accept-encoding': 'identity;q=0' }, '', 'identity-response')
  assert.equal(passedThrough.status, 406)
  replaceRoutingConfig({ defaultUpstream: null, defaultUpstreamCompression: true, routes: [] })
  const noTransform = await fetchCompression({}, '&no-transform')
  assert.equal(noTransform.status, 502, '上游禁止转换时不得擅自解压')
  streamUpstreamFinished = false
  const streamed = await new Promise<{ firstBeforeEnd: boolean; body: string }>((resolve, reject) => {
    let firstBeforeEnd = false
    let body = ''
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compression-stream', method: 'POST' }, response => {
      response.on('data', chunk => { firstBeforeEnd ||= !streamUpstreamFinished; body += chunk.toString() })
      response.on('end', () => resolve({ firstBeforeEnd, body }))
      response.on('error', reject)
    })
    req.on('error', reject)
    req.end()
  })
  assert.equal(streamed.firstBeforeEnd, true)
  assert.equal(streamed.body, 'data: first\n\ndata: second\n\n')
  const invalidClosed = await new Promise<boolean>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compression-invalid', method: 'POST' }, response => {
      response.on('data', () => {})
      response.once('aborted', () => resolve(true))
      response.once('end', () => resolve(false))
      response.once('error', () => resolve(true))
    })
    req.once('error', error => {
      if ((error as NodeJS.ErrnoException).code === 'ECONNRESET') resolve(true)
      else reject(error)
    })
    req.end()
  })
  assert.equal(invalidClosed, true, '上游压缩数据损坏时必须中止客户端响应')
  const invalidCapture = captureObservation.starts.at(-1)!
  assert.ok(captureObservation.failed.some(item => item.id === invalidCapture.id), 'gzip 校验失败应记录为失败')
  assert.ok(!captureObservation.completes.includes(invalidCapture.id), '上游结束不能早于解压管道标记完成')
  // 上游先发完压缩体，客户端在解压转发期间断开，不能记录为完整成功。
  await new Promise<void>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compression-fast-close', method: 'POST' }, response => {
      response.once('data', () => { response.destroy(); resolve() })
      response.once('error', reject)
    })
    req.once('error', reject)
    req.end()
  })
  const fastCloseCapture = captureObservation.starts.at(-1)!
  const deadline = Date.now() + 2000
  while (!captureObservation.closed.some(item => item.id === fastCloseCapture.id) && Date.now() < deadline) {
    await new Promise(resolve => setTimeout(resolve, 10))
  }
  assert.ok(captureObservation.closed.some(item => item.id === fastCloseCapture.id && item.reason === 'downstream_closed'))
  assert.ok(!captureObservation.completes.includes(fastCloseCapture.id), '客户端断开不能记录为完整响应')
  await new Promise<void>((resolve, reject) => {
    const req = http.request({ host: '127.0.0.1', port: proxyPort, path: '/v1/responses?mode=compression-close', method: 'POST' }, response => {
      response.once('data', () => { response.destroy(); resolve() })
      response.once('error', reject)
    })
    req.once('error', reject)
    req.end()
  })
  await Promise.race([compressedClosed, new Promise<never>((_resolve, reject) => setTimeout(() => reject(new Error('解压转发时客户端关闭后上游连接未关闭')), 2000))])
  replaceRoutingConfig({ defaultUpstream: null, defaultUpstreamCompression: false, routes: [
    { id: 'compression', name: '', enabled: true, prefix: '/v1/responses', upstream: `http://127.0.0.1:${upstreamPort}`, upstreamCompression: true },
  ] })
  const routeCompressed = await fetchCompression()
  assert.equal(compressionHeaders.at(-1), 'gzip', '规则开启后应立即请求压缩')
  assert.deepEqual(routeCompressed.body, compressedText)
  replaceRoutingConfig({ defaultUpstream: null, defaultUpstreamCompression: true, routes: [
    { id: 'compression', name: '', enabled: true, prefix: '/v1/responses', upstream: `http://127.0.0.1:${upstreamPort}`, upstreamCompression: false },
  ] })
  await fetchCompression({ 'accept-encoding': 'identity' })
  assert.equal(compressionHeaders.at(-1), 'identity', '规则关闭后不能继承默认上游的压缩设置')
  replaceRoutingConfig({ defaultUpstream: null, defaultUpstreamCompression: false, routes: [] })
  fs.rmSync(compressionDir, { recursive: true, force: true })

  await requestPassthrough(proxyPort)

  const passthroughCapture = captureObservation.starts.find(start => start.path === '/v1/alpha/search')
  assert.ok(passthroughCapture, 'passthrough 路径应触发 capture.start')
  assert.ok(UUID_RE.test(passthroughCapture.id), 'passthrough capture id 应为 UUID')
  assert.equal(passthroughCapture.apiType, ApiType.Passthrough)
  assert.equal(passthroughCapture.apiEndpoint, ApiEndpoint.Passthrough)
  assert.equal(passthroughCapture.method, 'POST')
  assert.ok(
    captureObservation.requestChunks.some(item => item.id === passthroughCapture.id),
    'passthrough 路径应观察 request chunk',
  )
  assert.ok(
    captureObservation.responseChunks.some(item => item.id === passthroughCapture.id),
    'passthrough 路径应观察 response chunk',
  )
  assert.ok(
    captureObservation.responseStarts.some(item => item.id === passthroughCapture.id && item.status === 201),
    'passthrough 路径应 beginCaptureResponse',
  )
  assert.ok(
    captureObservation.completes.includes(passthroughCapture.id),
    'passthrough 路径应 completeCapture',
  )

  await cancelStreamingResponse(proxyPort)
  await Promise.race([
    cancelledUpstream,
    new Promise<never>((_resolve, reject) => setTimeout(() => reject(new Error('客户端关闭后上游响应未被终止')), 2000)),
  ])

  await abortRequestUpload(proxyPort)
  await Promise.race([
    abortedUpload,
    new Promise<never>((_resolve, reject) => setTimeout(() => reject(new Error('客户端中断上传后上游请求未被终止')), 2000)),
  ])

  // ---- 多上游分流：规则命中走上游 B，未命中走默认，两者皆无时 503 ----
  const upstreamBSeen: string[] = []
  const upstreamB = http.createServer((req, res) => {
    upstreamBSeen.push(req.url ?? '')
    res.writeHead(202, { 'content-type': 'application/json', 'x-upstream-b': '1' })
    res.end('{"from":"b"}')
  })
  upstreamB.listen(0, '127.0.0.1')
  await once(upstreamB, 'listening')
  const upstreamBPort = (upstreamB.address() as { port: number }).port
  const upstreamAUrl = `http://127.0.0.1:${upstreamPort}`

  const routingFile = path.join(fs.mkdtempSync(path.join(os.tmpdir(), 'sse-proxy-routing-')), 'routing.json')
  initRouting({ cliUpstream: null, filePath: routingFile })
  replaceRoutingConfig({
    defaultUpstream: upstreamAUrl,
    routes: [
      { id: 'b1', name: 'beta 分流', enabled: true, prefix: '/v1/alpha', upstream: `http://127.0.0.1:${upstreamBPort}` },
    ],
  })

  // 命中规则：同一透传路径改走上游 B，命中前缀剥离后转发，记录的 upstreamUrl 指向 B
  const betaResult = await postJson(proxyPort, '/v1/alpha/search')
  assert.equal(betaResult.status, 202)
  assert.equal(betaResult.headers['x-upstream-b'], '1')
  assert.deepEqual(upstreamBSeen, ['/search'])
  const betaCapture = captureObservation.starts.filter(start => start.path === '/v1/alpha/search').at(-1)
  assert.ok(betaCapture, '分流请求应触发 capture.start')
  assert.ok(betaCapture.upstreamUrl.includes(`:${upstreamBPort}`), '记录的 upstreamUrl 应指向规则命中的上游')
  assert.ok(betaCapture.upstreamUrl.endsWith('/search'), '记录的 upstreamUrl 应为剥离前缀后的真实目标')

  // 前缀恰好等于路径：剥离为根路径 /
  const exactPrefix = await postJson(proxyPort, '/v1/alpha')
  assert.equal(exactPrefix.status, 202)
  assert.deepEqual(upstreamBSeen, ['/search', '/'])

  // 未命中规则：默认上游兜底（/v1/responses 不在 /v1/alpha 前缀内）
  const defaultResult = await postJson(proxyPort, '/v1/responses')
  assert.equal(defaultResult.status, 201)
  assert.deepEqual(upstreamBSeen, ['/search', '/'], '未命中路径不应到达上游 B')

  // 清空默认上游后未命中路径：503 明确拒绝，且不产生新录制
  const startsBeforeReject = captureObservation.starts.length
  replaceRoutingConfig({ defaultUpstream: null, routes: [] })
  const rejected = await postJson(proxyPort, '/v1/responses')
  assert.equal(rejected.status, 503)
  assert.ok(rejected.body.toString().includes('未匹配任何分流规则'), '拒绝响应应携带中文错误说明')
  assert.equal(captureObservation.starts.length, startsBeforeReject, '被拒绝请求不应产生录制')
  assert.ok(
    logEvents.some(event => event.level === 'warn' && event.message === 'no upstream resolved, rejecting request'),
    '拒绝路径应输出 warn 日志',
  )

  await Promise.all([
    new Promise<void>((resolve, reject) => proxy.close(error => error ? reject(error) : resolve())),
    new Promise<void>((resolve, reject) => upstream.close(error => error ? reject(error) : resolve())),
    new Promise<void>((resolve, reject) => upstreamB.close(error => error ? reject(error) : resolve())),
  ])

  assert.ok(logEvents.some(event => event.message === 'proxy request started' && event.fields.method === 'POST'))
  assert.ok(logEvents.some(event => event.message === 'proxy request ended' && event.fields.reason === 'upstream_complete'))
  assert.ok(logEvents.some(event => event.message === 'proxy request ended' && event.fields.reason === 'downstream_closed'))
  assert.equal(logEvents.filter(event => event.level === 'warn' && event.fields.reason === 'request_aborted').length, 1)
  assert.ok(logEvents.every(event => typeof event.fields.requestId === 'string' && event.fields.requestId !== '-'))
  assert.ok(logEvents.every(event => UUID_RE.test(String(event.fields.requestId))))
  const passthroughStarted = passthroughLogEvents.find(event => event.message === 'proxy request started')
  const passthroughEnded = passthroughLogEvents.find(
    event => event.message === 'proxy request ended' && event.fields.reason === 'upstream_complete',
  )
  assert.ok(passthroughStarted, 'passthrough 应输出 started 日志')
  assert.ok(passthroughEnded, 'passthrough 应输出 ended 日志')
  assert.ok(UUID_RE.test(String(passthroughStarted.fields.requestId)), 'passthrough started 日志应含真实 requestId')
  assert.ok(UUID_RE.test(String(passthroughEnded.fields.requestId)), 'passthrough ended 日志应含真实 requestId')
  assert.equal(passthroughStarted.fields.requestId, passthroughCapture.id)
  assert.equal(passthroughEnded.fields.requestId, passthroughCapture.id)

  console.log('proxy data plane tests passed')
}

async function cancelStreamingResponse(proxyPort: number): Promise<void> {
  await new Promise<void>((resolve, reject) => {
    const request = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: '/v1/responses?mode=client-close',
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': '2' },
    }, response => {
      response.once('data', () => response.destroy())
      response.once('close', resolve)
      response.once('error', error => (error as NodeJS.ErrnoException).code === 'ECONNRESET' ? resolve() : reject(error))
    })
    request.once('error', reject)
    request.end('{}')
  })
}

async function requestPassthrough(proxyPort: number): Promise<void> {
  await new Promise<void>((resolve, reject) => {
    const request = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: '/v1/alpha/search',
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': '2' },
    }, response => {
      response.resume()
      response.once('end', resolve)
      response.once('error', reject)
    })
    request.once('error', reject)
    request.end('{}')
  })
}

async function abortRequestUpload(proxyPort: number): Promise<void> {
  await new Promise<void>(resolve => {
    const request = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: '/v1/responses?mode=upload-abort',
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': '10' },
    })
    request.once('error', () => resolve())
    request.write('12345')
    setTimeout(() => {
      request.destroy()
      resolve()
    }, 50)
  })
}

/** 分流场景复用的最小 POST：返回状态、头与响应体 */
async function postJson(
  proxyPort: number,
  requestPath: string,
): Promise<{ status: number; headers: http.IncomingHttpHeaders; body: Buffer }> {
  return new Promise((resolve, reject) => {
    const request = http.request({
      host: '127.0.0.1',
      port: proxyPort,
      path: requestPath,
      method: 'POST',
      headers: { 'content-type': 'application/json', 'content-length': '2' },
    }, response => {
      const chunks: Buffer[] = []
      response.on('data', (chunk: Buffer) => chunks.push(chunk))
      response.on('end', () => resolve({
        status: response.statusCode ?? 0,
        headers: response.headers,
        body: Buffer.concat(chunks),
      }))
    })
    request.once('error', reject)
    request.end('{}')
  })
}

main().catch(error => {
  console.error(formatErrorChain(error))
  // 失败路径上各 mock server 未关闭、事件循环不会自然排空，必须显式退出，
  // 否则失败表现为无限挂起
  process.exit(1)
}).finally(() => {
  proxyLogger.info = originalLoggerMethods.info
  proxyLogger.warn = originalLoggerMethods.warn
  proxyLogger.error = originalLoggerMethods.error
  passthroughLogger.info = originalPassthroughLoggerMethods.info
  passthroughLogger.warn = originalPassthroughLoggerMethods.warn
  passthroughLogger.error = originalPassthroughLoggerMethods.error
})

function captureLogMethod(level: CapturedLogEvent['level'], events = logEvents) {
  return (fieldsOrMessage: unknown, message?: string) => {
    events.push({
      level,
      fields: typeof fieldsOrMessage === 'object' && fieldsOrMessage !== null
        ? fieldsOrMessage as Record<string, unknown>
        : {},
      message: message ?? String(fieldsOrMessage),
    })
  }
}

function formatErrorChain(error: unknown): string {
  const messages: string[] = []
  let current: unknown = error
  while (current) {
    if (current instanceof Error) {
      messages.push(`${current.name}: ${current.message}`)
      current = current.cause
    } else {
      messages.push(String(current))
      break
    }
  }
  return messages.join(' -> ')
}
