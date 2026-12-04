#!/usr/bin/env pwsh
# 构建Windows客户端发布目录：exe + SQLCipher 运行时依赖。
# 用法：pwsh client/scripts/build-windows.ps1 [-SqlcipherDir <dir>] [-LibcryptoDir <dir>] [-OutDir <dir>]
param(
  [string]$SqlcipherDir = $env:SSEI_SQLCIPHER_DIR,
  [string]$LibcryptoDir = $env:SSEI_LIBCRYPTO_DIR,
  [string]$OutDir = ""
)
$ErrorActionPreference = "Stop"
$repoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
if (-not $SqlcipherDir) { throw "需要 -SqlcipherDir 或环境变量 SSEI_SQLCIPHER_DIR 指向 SQLCipher 构建产物目录" }
if (-not (Test-Path (Join-Path $SqlcipherDir "sqlite3.dll"))) { throw "SQLCipher 目录缺少 sqlite3.dll" }
if (-not $LibcryptoDir) { throw "需要 -LibcryptoDir 或环境变量 SSEI_LIBCRYPTO_DIR 指向包含 libcrypto-3-x64.dll 的目录" }
if (-not (Test-Path (Join-Path $LibcryptoDir "libcrypto-3-x64.dll"))) { throw "libcrypto 目录缺少 libcrypto-3-x64.dll" }
if (-not $OutDir) { $OutDir = Join-Path $repoRoot "dist\client" }
$OutDir = [IO.Path]::GetFullPath($OutDir)
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$env:CGO_CFLAGS = "-I$SqlcipherDir"
$env:CGO_LDFLAGS = "-L$SqlcipherDir"
Push-Location (Join-Path $repoRoot "client")
try {
  & go build -tags libsqlite3 -ldflags "-s -w" -o (Join-Path $OutDir "ssei-client.exe") ./src
  if ($LASTEXITCODE -ne 0) { throw "go build 失败" }
} finally { Pop-Location }
Copy-Item -LiteralPath (Join-Path $SqlcipherDir "sqlite3.dll") -Destination $OutDir -Force
Copy-Item -LiteralPath (Join-Path $LibcryptoDir "libcrypto-3-x64.dll") -Destination $OutDir -Force
Get-ChildItem $OutDir | Select-Object Name, Length
