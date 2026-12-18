#!/usr/bin/env bash
# 使用工程内 buildenv 中的 Go 工具链编译，不往系统目录写任何文件。
set -euo pipefail

ROOT="$(cd "$(dirname "$0")" && pwd)"
export PATH="$ROOT/buildenv/go/bin:$PATH"
export GOCACHE="$ROOT/buildenv/cache"
export GOMODCACHE="$ROOT/buildenv/pkg"
export GOPATH="$ROOT/buildenv/gopath"
export CGO_ENABLED=0

mkdir -p "$ROOT/dist"
cd "$ROOT"

echo "==> go build"
go build -trimpath -ldflags "-s -w" -o dist/probe-master ./cmd/master
go build -trimpath -ldflags "-s -w" -o dist/probe-agent  ./cmd/agent

ls -lh dist/probe-master dist/probe-agent
