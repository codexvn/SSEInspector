import assert from 'node:assert/strict'
import fs from 'node:fs/promises'
import path from 'node:path'
import os from 'node:os'
import zlib from 'node:zlib'
import { Worker } from 'node:worker_threads'
import { createHash } from 'node:crypto'
import type { RecorderToMainMessage } from '../src/recorder/protocol'
import 'reflect-metadata'
import { DataSource } from 'typeorm'
import { RequestEntity } from '../src/entity/RequestEntity'
import { ToolCall } from '../src/entity/ToolCall'
import { ResponseDecoder } from '../src/recorder/response-decoder'

/** 验证超过原有 128 MiB 限制的响应可以分段解压至结束。 */
async function assertLargeCompressedResponse(): Promise<void> {
  const expectedBytes = 129 * 1024 * 1024
  const compressed = zlib.gzipSync(Buffer.alloc(expectedBytes, 97))
  const decoder = new ResponseDecoder('gzip')
  let decodedBytes = 0
  for (let offset = 0; offset < compressed.length; offset += 4096) {
    decodedBytes += (await decoder.write(compressed.subarray(offset, offset + 4096))).length
  }
  decodedBytes += (await decoder.finish()).length
  assert.equal(decoder.error, undefined)
  assert.equal(decodedBytes, expectedBytes)
}

/** 旧库启动时只新增压缩原文表，不重建或清空已有请求表。 */
async function assertLegacyDatabase(): Promise<void> {
  const rootDir = process.cwd()
  const dbPath = path.join(os.tmpdir(), `sse-inspector-legacy-${process.pid}-${Date.now()}.db`)
  const legacy = new DataSource({ type: 'better-sqlite3', database: dbPath, synchronize: true, entities: [RequestEntity, ToolCall] })
  await legacy.initialize()
  await legacy.getRepository(RequestEntity).save({ id: 'legacy-record', timestamp: new Date().toISOString(), method: 'POST', path: '/v1/responses', upstream_url: 'http://127.0.0.1:1/v1/responses', api_type: 'openai', api_endpoint: 'openai-responses', response_body: 'legacy content' })
  const before = (await legacy.query("SELECT rootpage FROM sqlite_master WHERE type='table' AND name='requests'"))[0].rootpage
  await legacy.destroy()
  const worker = new Worker(path.join(rootDir, 'bin', 'recorder-worker.js'), {
    stdout: true, stderr: true,
    workerData: { dev: false, rootDir, config: { upstreamUrl: 'http://127.0.0.1:1', port: 0, dbPath, configured: true } },
  })
  await waitForMessage(worker, message => message.type === 'ready')
  worker.postMessage({ type: 'shutdown' })
  await new Promise<void>((resolve, reject) => {
    worker.once('exit', code => code === 0 ? resolve() : reject(new Error(`Recorder Worker 退出码异常: ${code}`)))
    worker.once('error', reject)
  })
  const Database = require('better-sqlite3') as typeof import('better-sqlite3')
  const db = new Database(dbPath, { readonly: true })
  const after = db.prepare("SELECT rootpage FROM sqlite_master WHERE type='table' AND name='requests'").get() as { rootpage: number }
  const row = db.prepare('SELECT response_body FROM requests WHERE id = ?').get('legacy-record') as { response_body: string }
  assert.equal(after.rootpage, before, '升级不应重建大型请求表')
  assert.equal(row.response_body, 'legacy content')
  assert.ok(db.prepare("SELECT name FROM sqlite_master WHERE type='table' AND name='raw_responses'").get())
  db.close()
  await Promise.all([fs.rm(dbPath, { force: true }), fs.rm(`${dbPath}-wal`, { force: true }), fs.rm(`${dbPath}-shm`, { force: true })])
}

async function runWorker(dev: boolean): Promise<void> {
  const rootDir = process.cwd()
  const mode = dev ? 'dev' : 'prod'
  const dbPath = path.join(os.tmpdir(), `sse-inspector-recorder-${mode}-${process.pid}-${Date.now()}.db`)
  const worker = new Worker(path.join(rootDir, 'bin', 'recorder-worker.js'), {
    stdout: true,
    stderr: true,
    env: {
      ...process.env,
      LOG_FORMAT: 'json',
      LOG_LEVEL: 'info',
    },
    workerData: {
      dev,
      rootDir,
      config: {
        upstreamUrl: 'http://127.0.0.1:1',
        port: 0,
        dbPath,
        configured: true,
      },
    },
  })
  const workerStdout: string[] = []
  const workerStderr: string[] = []
  worker.stdout?.on('data', chunk => workerStdout.push(String(chunk)))
  worker.stderr?.on('data', chunk => workerStderr.push(String(chunk)))

  await waitForMessage(worker, message => message.type === 'ready')
  worker.postMessage({
    type: 'rpc',
    correlationId: 1,
    method: 'requests.stats',
    args: [],
  })
  const result = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 1)
  assert.equal(result.type, 'rpc.result')
  assert.equal(result.ok, true)
  if (result.ok) assert.deepEqual(result.value, {
    total: 0,
    openai: 0,
    anthropic: 0,
    passthrough: 0,
    streaming: 0,
    error: 0,
  })

  // 通过真实 Worker 验证同步日志的写入与连续确认。
  const syncPayload = Buffer.from('worker-sync')
  worker.postMessage({
    type: 'rpc', correlationId: 1001, method: 'client-sync.commit',
    args: ['authenticated-client', [{
      epoch: 'epoch', requestId: 'request', sequence: 0, eventId: 'event',
      kind: 'request.body_chunk', metadata: '{}', payload: syncPayload,
      payloadSha256: createHash('sha256').update(syncPayload).digest('hex'),
    }]],
  })
  const syncResult = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 1001)
  assert.equal(syncResult.type, 'rpc.result')
  assert.equal(syncResult.ok, true)
  if (syncResult.ok) assert.deepEqual(syncResult.value, [{
    epoch: 'epoch', requestId: 'request', committedThrough: 0, missing: [],
  }])
  worker.postMessage({ type: 'rpc', correlationId: 1002, method: 'client-sync.status', args: [] })
  const syncStatus = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 1002)
  assert.equal(syncStatus.type, 'rpc.result')
  assert.equal(syncStatus.ok, true)
  if (syncStatus.ok) assert.deepEqual(syncStatus.value, [{ clientId: 'authenticated-client', pending: 1, completed: 0, failed: 0, lastSeenAt: null }])

  const captureId = `${mode}-capture`
  const requestBody = Buffer.from(JSON.stringify({ model: 'unknown', input: 'hello' }))
  const responseBody = Buffer.from(JSON.stringify({ id: 'response-1', object: 'response', output: [], usage: null }))
  // 分段耗时的确定性打点：t0 为请求起点，后续事件按固定偏移推进
  const t0 = Date.now();
  worker.postMessage({
    type: 'capture.start',
    metadata: {
      id: captureId,
      startedAt: t0,
      timestamp: new Date(t0).toISOString(),
      method: 'POST',
      path: '/v1/responses',
      upstreamUrl: 'http://127.0.0.1:1/v1/responses',
      requestHeaders: { 'content-type': 'application/json' },
      apiType: 'openai',
      apiEndpoint: 'openai-responses',
    },
  })
  worker.postMessage({ type: 'capture.request_chunk', id: captureId, chunk: Uint8Array.from(requestBody) })
  worker.postMessage({ type: 'capture.request_end', id: captureId, at: t0 + 100 })
  // 请求阶段（request_end 后、响应开始前）记录即入库：状态派生为 pending
  //（等待响应），列表无需等首包即可见；请求体此时已可解析
  worker.postMessage({ type: 'rpc', correlationId: 90, method: 'requests.detail', args: [captureId] })
  const pendingResult = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === 90,
  )
  assert.equal(pendingResult.type, 'rpc.result')
  assert.equal(pendingResult.ok, true)
  if (pendingResult.ok) {
    const pending = pendingResult.value as { state: string; requestBody: string; requestSentMs?: number; requestBytes?: number }
    assert.equal(pending.state, 'pending')
    assert.deepEqual(JSON.parse(pending.requestBody), { model: 'unknown', input: 'hello' })
    // pending 阶段即携带发送耗时与请求字节数（列表可显示发送指标）
    assert.equal(pending.requestSentMs, 100)
    assert.equal(pending.requestBytes, requestBody.byteLength)
  }
  worker.postMessage({
    type: 'capture.response_start',
    id: captureId,
    status: 200,
    headers: { 'content-type': 'application/json' },
    streaming: false,
    at: t0 + 900,
  })
  // 响应体拆两个 chunk 投递（中间隔 1500ms）：验证时间线偏移与字符区间
  worker.postMessage({ type: 'capture.response_chunk', id: captureId, chunk: Uint8Array.from(responseBody.subarray(0, 20)), at: t0 + 1000 })
  worker.postMessage({ type: 'capture.response_chunk', id: captureId, chunk: Uint8Array.from(responseBody.subarray(20)), at: t0 + 2500 })
  worker.postMessage({ type: 'capture.complete', id: captureId, at: t0 + 5000 })
  worker.postMessage({ type: 'rpc', correlationId: 2, method: 'requests.detail', args: [captureId] })
  const detailResult = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === 2,
  )
  assert.equal(detailResult.type, 'rpc.result')
  assert.equal(detailResult.ok, true)
  if (detailResult.ok) {
    const detail = detailResult.value as {
      state: string
      apiEndpoint: string
      requestBody: string
      responseBody: string
      responseChars?: number
      tokenBreakdown?: unknown
      requestSentMs?: number
      responseStartMs?: number
      firstChunkMs?: number
      durationMs: number
      requestBytes?: number
      responseBytes?: number
      responseChunkCount?: number
      responseChunkTimeline?: Array<[number, number, number, number]>
    }
    assert.equal(detail.state, 'done')
    assert.equal(detail.apiEndpoint, 'openai-responses')
    assert.deepEqual(JSON.parse(detail.requestBody), { model: 'unknown', input: 'hello' })
    assert.equal(detail.responseBody, responseBody.toString())
    // usage 缺失（usage: null）时速度兜底指标 = 响应字符数
    assert.equal(detail.responseChars, responseBody.toString().length)
    assert.equal(detail.tokenBreakdown, undefined)
    // 分段耗时按主线程打点结算：发送 100ms、响应头 900ms、首字 1000ms（首个 chunk）、总计 5000ms
    assert.equal(detail.requestSentMs, 100)
    assert.equal(detail.responseStartMs, 900)
    assert.equal(detail.firstChunkMs, 1000)
    assert.equal(detail.durationMs, 5000)
    assert.equal(detail.requestBytes, requestBody.byteLength)
    assert.equal(detail.responseBytes, responseBody.byteLength)
    // 流式统计：chunk 总数
    // 流式统计：chunk 总数
    assert.equal(detail.responseChunkCount, 2)
    // 时间线四元组：[距首 chunk 偏移, 原始字节, 解码后起始字符, 解码后结束字符]；
    // 字符区间用于详情页按区间从响应体切出单个 chunk 的内容
    assert.equal(detail.responseBody, responseBody.toString())
    assert.deepEqual(detail.responseChunkTimeline, [
      [0, 20, 0, 20],
      [1500, responseBody.byteLength - 20, 20, responseBody.toString().length],
    ])
    if (detail.responseChunkTimeline) {
      const [start, end] = [detail.responseChunkTimeline[1][2], detail.responseChunkTimeline[1][3]]
      assert.equal(detail.responseBody.slice(start, end), responseBody.toString().slice(20))
    }
  }

  await assertClientCloseCapture(worker, mode, true, 3)
  await assertClientCloseCapture(worker, mode, false, 4)
  await assertRequestAbortedCapture(worker, mode, 6)
  await assertPassthroughCapture(worker, mode, 5)
  await assertPassthroughClientClose(worker, mode, 7)
  const rawResponses = await assertCompressedResponses(worker, mode)
  await assertTimelineLimit(worker, mode)

  worker.postMessage({ type: 'shutdown' })
  await new Promise<void>((resolve, reject) => {
    worker.once('exit', code => code === 0 ? resolve() : reject(new Error(`Recorder Worker 退出码异常: ${code}`)))
    worker.once('error', reject)
  })
  const Database = require('better-sqlite3') as typeof import('better-sqlite3')
  const db = new Database(dbPath, { readonly: true })
  for (const [id, expected] of rawResponses) {
    const row = db.prepare('SELECT body FROM raw_responses WHERE request_id = ?').get(id) as { body: Buffer }
    assert.deepEqual(row.body, expected, '必须保存完整的压缩原始字节')
  }
  db.close()
  const workerLogs = workerStdout
    .join('')
    .split(/\r?\n/)
    .filter(line => line.startsWith('{'))
    .map(line => JSON.parse(line) as Record<string, unknown>)
  const incomplete = workerLogs.filter(log => log.msg === 'captured response is incomplete')
  assert.equal(incomplete.length, 1)
  assert.equal(incomplete[0].component, 'recorder-worker')
  assert.equal(incomplete[0].reason, 'downstream_closed')
  assert.equal(incomplete[0].status, 200)
  assert.equal(typeof incomplete[0].durationMs, 'number')
  assert.doesNotMatch(
    workerStdout.join('') + workerStderr.join(''),
    /请求体解码失败|非流式响应 JSON 解析失败/,
  )
  await Promise.all([
    fs.rm(dbPath, { force: true }),
    fs.rm(`${dbPath}-wal`, { force: true }),
    fs.rm(`${dbPath}-shm`, { force: true }),
  ])
}

/** 超过时间线上限后，已记录的最后一个片段不得吸收后续内容。 */
async function assertTimelineLimit(worker: Worker, mode: string): Promise<void> {
  const id = `${mode}-timeline-limit`
  const at = Date.now()
  worker.postMessage({ type: 'capture.start', metadata: { id, startedAt: at, timestamp: new Date(at).toISOString(), method: 'POST', path: '/timeline', upstreamUrl: 'http://127.0.0.1:1/timeline', requestHeaders: {}, apiType: 'passthrough', apiEndpoint: 'passthrough' } })
  worker.postMessage({ type: 'capture.request_end', id, at })
  worker.postMessage({ type: 'capture.response_start', id, status: 200, headers: { 'content-type': 'text/plain' }, streaming: false, at })
  for (let i = 0; i < 10001; i++) worker.postMessage({ type: 'capture.response_chunk', id, chunk: Uint8Array.of(97), at: at + i })
  worker.postMessage({ type: 'capture.complete', id, at: at + 10001 })
  worker.postMessage({ type: 'rpc', correlationId: 800, method: 'requests.detail', args: [id] })
  const result = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 800)
  assert.equal(result.type, 'rpc.result')
  assert.equal(result.ok, true)
  if (result.ok) {
    const detail = result.value as { responseBody: string; responseChunkCount: number; responseChunkTimeline: Array<[number, number, number, number]> }
    assert.equal(detail.responseBody.length, 10001)
    assert.equal(detail.responseChunkCount, 10001)
    assert.equal(detail.responseChunkTimeline.length, 10000)
    assert.deepEqual(detail.responseChunkTimeline.at(-1)?.slice(2), [9999, 10000])
  }
}

/** 压缩响应必须在完成前可见，且错误数据不能使 Worker 退出。 */
async function assertCompressedResponses(worker: Worker, mode: string): Promise<Array<[string, Buffer]>> {
  const sse = 'data: {"id":"chat-1","object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"你好"},"finish_reason":null}]}\n\ndata: [DONE]\n\n'
  const json = JSON.stringify({ id: 'response-compressed', object: 'response', output: [] })
  const cases = [
    { encoding: 'gzip', text: sse, body: zlib.gzipSync(Buffer.from(sse)), streaming: true },
    { encoding: 'gzip', text: json, body: zlib.gzipSync(Buffer.from(json)), streaming: false },
    { encoding: 'deflate', text: json, body: zlib.deflateSync(Buffer.from(json)), streaming: false },
    { encoding: 'deflate', text: json, body: zlib.deflateRawSync(Buffer.from(json)), streaming: false },
    { encoding: 'br', text: json, body: zlib.brotliCompressSync(Buffer.from(json)), streaming: false },
    { encoding: 'gzip, br', text: json, body: zlib.brotliCompressSync(zlib.gzipSync(Buffer.from(json))), streaming: false },
    { encoding: 'gzip', text: '', body: Buffer.from('invalid gzip'), streaming: false, broken: true },
    { encoding: 'gzip', text: '', body: zlib.gzipSync(Buffer.from(json)).subarray(0, -5), streaming: false, broken: true },
  ]
  if (typeof zlib.zstdCompressSync === 'function') {
    cases.push({ encoding: 'zstd', text: json, body: zlib.zstdCompressSync(Buffer.from(json)), streaming: false })
  }
  const rawResponses: Array<[string, Buffer]> = []
  for (const [index, item] of cases.entries()) {
    const id = `${mode}-compressed-${index}`
    const at = Date.now()
    const endpoint = item.streaming ? 'openai-chat' : 'openai-responses'
    const requestPath = item.streaming ? '/v1/chat/completions' : '/v1/responses'
    worker.postMessage({ type: 'capture.start', metadata: { id, startedAt: at, timestamp: new Date(at).toISOString(), method: 'POST', path: requestPath, upstreamUrl: `http://127.0.0.1:1${requestPath}`, requestHeaders: {}, apiType: 'openai', apiEndpoint: endpoint } })
    worker.postMessage({ type: 'capture.request_end', id, at })
    worker.postMessage({ type: 'capture.response_start', id, status: 200, headers: { 'content-encoding': item.encoding, 'content-type': item.streaming ? 'text/event-stream' : 'application/json' }, streaming: item.streaming, at })
    const split = item.streaming ? item.body.length - 8 : Math.floor(item.body.length / 2)
    worker.postMessage({ type: 'capture.response_chunk', id, chunk: Uint8Array.from(item.body.subarray(0, split)), at: at + 10 })
    if (item.streaming) {
      worker.postMessage({ type: 'rpc', correlationId: 200 + index, method: 'requests.detail', args: [id] })
      const live = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 200 + index)
      assert.equal(live.type, 'rpc.result')
      assert.equal(live.ok, true)
      if (live.ok) assert.equal((live.value as { streamText: string }).streamText, item.text)
    }
    worker.postMessage({ type: 'capture.response_chunk', id, chunk: Uint8Array.from(item.body.subarray(split)), at: at + 20 })
    worker.postMessage({ type: 'capture.complete', id, at: at + 30 })
    worker.postMessage({ type: 'rpc', correlationId: 300 + index, method: 'requests.detail', args: [id] })
    const result = await waitForMessage(worker, message => message.type === 'rpc.result' && message.correlationId === 300 + index)
    assert.equal(result.type, 'rpc.result')
    assert.equal(result.ok, true)
    if (result.ok) {
      const detail = result.value as { state: string; responseBody?: string; responseContent?: unknown; responseBytes: number; responseDecodedBytes?: number; error?: string; responseChunkTimeline: Array<[number, number, number, number]> }
      assert.equal(detail.responseBytes, item.body.length)
      if (item.broken) {
        assert.match(detail.error ?? '', /响应解压失败/)
      } else {
        assert.equal(detail.responseBody, item.text)
        assert.ok(detail.responseContent)
        assert.equal(detail.responseDecodedBytes, Buffer.byteLength(item.text))
        assert.equal(detail.responseChunkTimeline.at(-1)?.[3], item.text.length)
      }
    }
    rawResponses.push([id, item.body])
  }
  return rawResponses
}

async function assertPassthroughCapture(worker: Worker, mode: string, correlationId: number): Promise<void> {
  const captureId = `${mode}-passthrough`
  const requestBody = Buffer.from('plain-text-request-body', 'utf8')
  const responseBody = Buffer.from('not-json-response-body', 'utf8')
  worker.postMessage({
    type: 'capture.start',
    metadata: {
      id: captureId,
      startedAt: Date.now(),
      timestamp: new Date().toISOString(),
      method: 'GET',
      path: '/healthz',
      upstreamUrl: 'http://127.0.0.1:1/healthz',
      requestHeaders: { 'content-type': 'text/plain' },
      apiType: 'passthrough',
      apiEndpoint: 'passthrough',
    },
  })
  worker.postMessage({ type: 'capture.request_chunk', id: captureId, chunk: Uint8Array.from(requestBody) })
  worker.postMessage({ type: 'capture.request_end', id: captureId })
  worker.postMessage({
    type: 'capture.response_start',
    id: captureId,
    status: 200,
    headers: { 'content-type': 'text/plain' },
    streaming: false,
  })
  worker.postMessage({ type: 'capture.response_chunk', id: captureId, chunk: Uint8Array.from(responseBody) })
  worker.postMessage({ type: 'capture.complete', id: captureId })
  worker.postMessage({ type: 'rpc', correlationId, method: 'requests.detail', args: [captureId] })
  const detailResult = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === correlationId,
  )
  assert.equal(detailResult.type, 'rpc.result')
  assert.equal(detailResult.ok, true)
  if (!detailResult.ok) return
  const detail = detailResult.value as {
    state: string
    apiType: string
    apiEndpoint: string
    requestBody: string | null
    responseBody?: string
    responseContent: unknown
    apiUsage?: string
  }
  assert.equal(detail.state, 'done')
  assert.equal(detail.apiType, 'passthrough')
  assert.equal(detail.apiEndpoint, 'passthrough')
  assert.equal(JSON.parse(detail.requestBody ?? 'null'), 'plain-text-request-body')
  assert.equal(detail.responseBody, 'not-json-response-body')
  assert.equal(detail.responseContent, null)
  assert.equal(detail.apiUsage, undefined)

  const toolsCorrelationId = correlationId + 100
  worker.postMessage({ type: 'rpc', correlationId: toolsCorrelationId, method: 'tools.list', args: [captureId] })
  const toolsResult = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === toolsCorrelationId,
  )
  assert.equal(toolsResult.type, 'rpc.result')
  assert.equal(toolsResult.ok, true)
  if (toolsResult.ok) {
    assert.deepEqual(toolsResult.value, { toolCalls: [] })
  }
}

async function assertPassthroughClientClose(worker: Worker, mode: string, correlationId: number): Promise<void> {
  const captureId = `${mode}-passthrough-client-close`
  const requestBody = Buffer.from('stream-req', 'utf8')
  const responseText = 'chunk-one\nchunk-two\n'
  worker.postMessage({
    type: 'capture.start',
    metadata: {
      id: captureId,
      startedAt: Date.now(),
      timestamp: new Date().toISOString(),
      method: 'GET',
      path: '/metrics',
      upstreamUrl: 'http://127.0.0.1:1/metrics',
      requestHeaders: { accept: 'text/plain' },
      apiType: 'passthrough',
      apiEndpoint: 'passthrough',
    },
  })
  worker.postMessage({ type: 'capture.request_chunk', id: captureId, chunk: Uint8Array.from(requestBody) })
  worker.postMessage({ type: 'capture.request_end', id: captureId })
  worker.postMessage({
    type: 'capture.response_start',
    id: captureId,
    status: 200,
    headers: { 'content-type': 'text/plain' },
    streaming: true,
  })
  worker.postMessage({
    type: 'capture.response_chunk',
    id: captureId,
    chunk: Uint8Array.from(Buffer.from(responseText)),
  })
  worker.postMessage({ type: 'capture.closed', id: captureId, status: 200, reason: 'downstream_closed' })
  worker.postMessage({ type: 'rpc', correlationId, method: 'requests.detail', args: [captureId] })
  const result = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === correlationId,
  )
  assert.equal(result.type, 'rpc.result')
  assert.equal(result.ok, true)
  if (!result.ok) return
  const detail = result.value as {
    state: string
    finished: string
    error?: string
    apiType: string
    apiEndpoint: string
    responseBody?: string
    responseContent: unknown
    apiUsage?: string
  }
  // 透传 client_close：有 response_start 即完成，不走 isTerminalSSE / incomplete warning
  assert.equal(detail.state, 'done')
  assert.equal(detail.finished, 'client_close')
  assert.equal(detail.error, undefined)
  assert.equal(detail.apiType, 'passthrough')
  assert.equal(detail.apiEndpoint, 'passthrough')
  assert.equal(detail.responseBody, responseText)
  assert.equal(detail.responseContent, null)
  assert.equal(detail.apiUsage, undefined)
}

async function assertRequestAbortedCapture(worker: Worker, mode: string, correlationId: number): Promise<void> {
  const captureId = `${mode}-request-aborted`
  worker.postMessage({
    type: 'capture.start',
    metadata: {
      id: captureId,
      startedAt: Date.now(),
      timestamp: new Date().toISOString(),
      method: 'POST',
      path: '/v1/responses',
      upstreamUrl: 'http://127.0.0.1:1/v1/responses',
      requestHeaders: { 'content-type': 'application/json' },
      apiType: 'openai',
      apiEndpoint: 'openai-responses',
    },
  })
  worker.postMessage({
    type: 'capture.request_chunk',
    id: captureId,
    chunk: Uint8Array.from(Buffer.from('{"model":')),
  })
  worker.postMessage({ type: 'capture.closed', id: captureId, status: 499, reason: 'request_aborted' })
  worker.postMessage({ type: 'rpc', correlationId, method: 'requests.detail', args: [captureId] })

  const result = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === correlationId,
  )
  assert.equal(result.type, 'rpc.result')
  assert.equal(result.ok, true)
  if (!result.ok) return
  const detail = result.value as {
    state: string
    finished: string
    error: string
    requestBody: string | null
    responseBody?: string
    responseContent: unknown
  }
  assert.equal(detail.state, 'error')
  assert.equal(detail.finished, 'client_close')
  assert.equal(detail.error, '客户端在请求上传完成前断开')
  assert.equal(detail.requestBody, null)
  assert.equal(detail.responseBody, undefined)
  assert.equal(detail.responseContent, null)
}

async function assertClientCloseCapture(
  worker: Worker,
  mode: string,
  terminal: boolean,
  correlationId: number,
): Promise<void> {
  const captureId = `${mode}-client-close-${terminal ? 'terminal' : 'partial'}`
  const requestBody = Buffer.from(JSON.stringify({ model: 'gpt-test', input: 'hello', stream: true }))
  const responseText = terminal
    ? `data: ${JSON.stringify({ type: 'response.completed', response: { id: captureId, status: 'completed', output: [], usage: { input_tokens: 2, output_tokens: 1 } } })}\n\n`
    : `data: ${JSON.stringify({ type: 'response.output_text.delta', output_index: 0, content_index: 0, delta: 'partial' })}\n\n`

  worker.postMessage({
    type: 'capture.start',
    metadata: {
      id: captureId,
      startedAt: Date.now(),
      timestamp: new Date().toISOString(),
      method: 'POST',
      path: '/v1/responses',
      upstreamUrl: 'http://127.0.0.1:1/v1/responses',
      requestHeaders: { 'content-type': 'application/json' },
      apiType: 'openai',
      apiEndpoint: 'openai-responses',
    },
  })
  worker.postMessage({ type: 'capture.request_chunk', id: captureId, chunk: Uint8Array.from(requestBody) })
  worker.postMessage({ type: 'capture.request_end', id: captureId })
  worker.postMessage({
    type: 'capture.response_start',
    id: captureId,
    status: 200,
    headers: { 'content-type': 'text/event-stream' },
    streaming: true,
  })
  worker.postMessage({ type: 'capture.response_chunk', id: captureId, chunk: Uint8Array.from(Buffer.from(responseText)) })
  worker.postMessage({ type: 'capture.closed', id: captureId, status: 200, reason: 'downstream_closed' })
  worker.postMessage({ type: 'rpc', correlationId, method: 'requests.detail', args: [captureId] })

  const result = await waitForMessage(
    worker,
    message => message.type === 'rpc.result' && message.correlationId === correlationId,
  )
  assert.equal(result.type, 'rpc.result')
  assert.equal(result.ok, true)
  if (!result.ok) return
  const detail = result.value as { state: string; finished: string; error?: string; responseBody: string }
  assert.equal(detail.state, terminal ? 'done' : 'error')
  assert.equal(detail.finished, 'client_close')
  assert.equal(detail.error, terminal ? undefined : '客户端在响应完成前断开')
  assert.equal(detail.responseBody, responseText)
}

function waitForMessage(
  worker: Worker,
  predicate: (message: RecorderToMainMessage) => boolean,
): Promise<RecorderToMainMessage> {
  return new Promise((resolve, reject) => {
    const timeout = setTimeout(() => {
      cleanup()
      reject(new Error('等待 Recorder Worker 消息超时'))
    }, 15000)
    const onMessage = (message: RecorderToMainMessage) => {
      if (message.type === 'fatal') {
        cleanup()
        reject(new Error(message.error))
        return
      }
      if (!predicate(message)) return
      cleanup()
      resolve(message)
    }
    const onError = (error: Error) => {
      cleanup()
      reject(error)
    }
    const onExit = (code: number) => {
      cleanup()
      reject(new Error(`Recorder Worker 等待消息期间退出: ${code}`))
    }
    const cleanup = () => {
      clearTimeout(timeout)
      worker.off('message', onMessage)
      worker.off('error', onError)
      worker.off('exit', onExit)
    }
    worker.on('message', onMessage)
    worker.on('error', onError)
    worker.on('exit', onExit)
  })
}

async function main(): Promise<void> {
  await assertLargeCompressedResponse()
  await runWorker(true)
  await fs.access(path.join(process.cwd(), 'dist', 'recorder', 'worker.js'))
  await runWorker(false)
  await assertLegacyDatabase()
  console.log('recorder worker dev/prod tests passed')
}

main().catch(error => {
  console.error(formatErrorChain(error))
  // 失败必须立即退出：未退出的 worker 线程会吊住事件循环，表现为测试挂起
  process.exit(1)
})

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
