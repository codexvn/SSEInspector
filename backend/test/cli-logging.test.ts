import assert from 'node:assert/strict'
import path from 'node:path'
import { spawnSync } from 'node:child_process'

const { parseArgs, getHelpText } = require('../../bin/parse-args') as {
  parseArgs(argv: string[]): {
    options: { help: boolean; dev: boolean }
    errors: Array<{ code: string; message: string; argument?: string }>
  }
  getHelpText(): string
}

const parsed = parseArgs(['--dev', '--unknown'])
assert.equal(parsed.options.dev, true)
assert.equal(parsed.options.help, true)
assert.deepEqual(parsed.errors, [{
  code: 'unknown_argument',
  message: '未知参数: --unknown',
  argument: '--unknown',
}])
assert.match(getHelpText(), /sse-inspector - SSE Inspector & API Proxy/)

// 未指定管理端口必须在启动前报错，帮助信息仍可独立查看。
const missingWebPort = spawnSync(
  process.execPath,
  [path.join(process.cwd(), 'bin', 'sse-inspector.js'), '--dev', '--db-path', 'unused.db'],
  { cwd: process.cwd(), encoding: 'utf8', env: { ...process.env, LOG_FORMAT: 'json' } },
)
assert.equal(missingWebPort.status, 1)
assert.match(missingWebPort.stdout, /"argument":"--web-port"/)
assert.match(missingWebPort.stderr, /--web-port/)

for (const port of ['0', '65536', '3001x']) {
  const invalidPort = spawnSync(
    process.execPath,
    [path.join(process.cwd(), 'bin', 'sse-inspector.js'), '--dev', '--db-path', 'unused.db', '--host', '127.0.0.1', '--web-host', '127.0.0.1', '--web-port', port],
    { cwd: process.cwd(), encoding: 'utf8', env: { ...process.env, LOG_FORMAT: 'json' } },
  )
  assert.equal(invalidPort.status, 1)
  assert.match(invalidPort.stdout, /"argument":"--web-port"/)
}

for (const missingArgument of ['--host', '--web-host']) {
  const addressArgs = missingArgument === '--host' ? ['--web-host', '127.0.0.1'] : ['--host', '127.0.0.1']
  const result = spawnSync(
    process.execPath,
    [path.join(process.cwd(), 'bin', 'sse-inspector.js'), '--dev', '--db-path', 'unused.db', '--web-port', '3001', ...addressArgs],
    { cwd: process.cwd(), encoding: 'utf8', env: { ...process.env, LOG_FORMAT: 'json' } },
  )
  assert.equal(result.status, 1)
  assert.match(result.stdout, new RegExp(`"argument":"${missingArgument}"`))
}

const result = spawnSync(
  process.execPath,
  [path.join(process.cwd(), 'bin', 'sse-inspector.js'), '--dev', '--unknown'],
  {
    cwd: process.cwd(),
    encoding: 'utf8',
    env: {
      ...process.env,
      LOG_FORMAT: 'json',
      LOG_LEVEL: 'info',
    },
  },
)

assert.equal(result.status, 1)
const jsonLine = result.stdout.split(/\r?\n/).find(line => line.startsWith('{'))
assert.ok(jsonLine, `应输出 Pino JSON 日志，实际 stdout: ${result.stdout}`)
const log = JSON.parse(jsonLine) as Record<string, unknown>
assert.equal(log.component, 'cli')
assert.equal(log.level, 50)
assert.equal(log.msg, 'unknown CLI argument')
assert.equal(log.argument, '--unknown')
assert.doesNotMatch(result.stdout, /用法:/)
assert.match(result.stderr, /用法:/)

console.log('cli logging tests passed')
