#!/usr/bin/env bash
# 构建 Linux 客户端发布目录：可执行文件 + SQLCipher 运行时依赖。
# 用法：client/scripts/build-linux.sh [-o <输出目录>]
# 依赖：go、gcc、pkg-config、libsqlcipher-dev（提供 sqlcipher.pc 与 libsqlcipher.so）。
set -euo pipefail

repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
out_dir="$repo_root/dist/client-linux"

while getopts "o:" opt; do
  case "$opt" in
    o) out_dir="$OPTARG" ;;
    *) echo "用法：$0 [-o <输出目录>]" >&2; exit 2 ;;
  esac
done

if ! pkg-config --exists sqlcipher; then
  echo "缺少 libsqlcipher-dev：pkg-config 找不到 sqlcipher.pc" >&2
  exit 1
fi
if ! command -v patchelf >/dev/null; then
  echo "缺少 patchelf：无法设置 rpath" >&2
  exit 1
fi

mkdir -p "$out_dir"
out_dir="$(cd "$out_dir" && pwd)"

# go-sqlite3 默认自带 amalgamation 源码；libsqlite3 tag 改为链接系统 SQLCipher，
# 使 PRAGMA key 与 URI hexkey 生效。头文件和链接参数来自 pkg-config。
# 该驱动在 Linux 下硬编码 -lsqlite3，因此把 libsqlcipher 以 libsqlite3 的名字
# 放进独立的链接目录，与 Windows 上 SQLCipher 产物直接命名为 sqlite3.dll 的做法一致。
link_dir="$(mktemp -d)"
trap 'rm -rf "$link_dir"' EXIT
libcipher="$(ldconfig -p | awk '/libsqlcipher\.so\.1 / {print $NF; exit}')"
if [[ -z "$libcipher" ]]; then
  echo "找不到 libsqlcipher.so.1，请确认已安装 libsqlcipher1" >&2
  exit 1
fi
ln -s "$libcipher" "$link_dir/libsqlite3.so"

export CGO_ENABLED=1
export CGO_CFLAGS="$(pkg-config --cflags-only-I sqlcipher)"
export CGO_LDFLAGS="-L$link_dir -lsqlite3"
cd "$repo_root/client"
go build -tags libsqlite3 -ldflags "-s -w" -o "$out_dir/ssei-client" ./src

# 运行机器不一定安装 libsqlcipher1，随包携带并让可执行文件优先在自身目录查找。
soname="$(patchelf --print-soname "$libcipher")"
cp -L "$libcipher" "$out_dir/$soname"
patchelf --set-rpath '$ORIGIN' "$out_dir/ssei-client"

ls -la "$out_dir"
