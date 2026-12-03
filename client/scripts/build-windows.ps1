#!/usr/bin/env pwsh
# 构建Windows客户端发布目录：exe + SQLCipher 运行时依赖。
# 用法：pwsh client/scripts/build-windows.ps1 [-SqlcipherDir <dir>] [-OutDir <dir>]
param(
  [string]$SqlcipherDir = $env:SSEI_SQLCIPHER_DIR,
  [string]$OutDir = ""
)
$ErrorActionPreference = "Stop"
$repoRoot = Resolve-Path (Join-Path $PSScriptRoot "..\..")
if (-not $SqlcipherDir) { throw "需要 -SqlcipherDir 或环境变量 SSEI_SQLCIPHER_DIR 指向 SQLCipher 构建产物目录" }
if (-not (Test-Path (Join-Path $SqlcipherDir "sqlite3.dll"))) { throw "SQLCipher 目录缺少 sqlite3.dll" }
if (-not $OutDir) { $OutDir = Join-Path $repoRoot "dist\client" }
$OutDir = [IO.Path]::GetFullPath($OutDir)
New-Item -ItemType Directory -Force -Path $OutDir | Out-Null

$condaBin = "D:\Tools\Scoop\apps\miniconda3\current\Library\bin"
$crypto = Get-ChildItem $condaBin -Filter "libcrypto-3-x64.dll" -ErrorAction SilentlyContinue | Select-Object -First 1
if (-not $crypto) { throw "未找到 libcrypto-3-x64.dll，请确认 miniconda 路径" }

$env:CGO_CFLAGS = "-I$SqlcipherDir"
$env:CGO_LDFLAGS = "-L$SqlcipherDir"
Push-Location (Join-Path $repoRoot "client")
try {
  & go build -tags libsqlite3 -ldflags "-s -w" -o (Join-Path $OutDir "ssei-client.exe") ./src
  if ($LASTEXITCODE -ne 0) { throw "go build 失败" }
} finally { Pop-Location }
Copy-Item -LiteralPath (Join-Path $SqlcipherDir "sqlite3.dll") -Destination $OutDir -Force
Copy-Item -LiteralPath $crypto.FullName -Destination $OutDir -Force
Get-ChildItem $OutDir | Select-Object Name, Length
