#!/usr/bin/env bash
set -euo pipefail
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
cd "$ROOT"
mkdir -p bin
go build -buildvcs=false -o ./bin/mason-voice-input ./cmd/mason-voice-input
if command -v swiftc >/dev/null 2>&1; then
  swiftc ./cmd/mason-voice-hotkey/main.swift -o ./bin/mason-voice-hotkey
else
  echo "提示: 未找到 swiftc，已跳过 mason-voice-hotkey 编译"
fi
./bin/mason-voice-input setup "$@"
echo "安装完成: $ROOT/bin/mason-voice-input"
