#!/usr/bin/env bash
# 文档一致性检查：
#   1. 文档里不得引用已删除/更名的 API（历史问题：packet.NewWithWs）
#   2. examples/* 必须可编译
#   3. Go Example 必须可运行（输出与注释一致）
set -euo pipefail

cd "$(dirname "$0")/.."

fail=0

# 1) 陈旧 API / 常量黑名单。新增删除或更名时在此追加。
stale_patterns=(
  "packet.NewWithWs"
  "DefaultAppendDataTimeout"
  "DefaultSplitSize = 63KB"
  "bytesChan"
  # node 兼容层清理后删除的 handler 适配器与旧入口（2026-12）
  "handleCmdOpenStream"
  "handleCmdPingDomain"
  "handleAckPingDomain"
  "handleAckSubscribePresence"
  "handleCmdNotifyPresence"
  "handleCmdPushStreamData"
  "handleAckPushStreamData"
  "handleCmdCloseStream"
  "handleAckCloseStream"
  "handleAckOpenStream"
  "dialPbuf"
  "bufferToFrame"
  "detachStream"
)

while IFS= read -r doc; do
  for pattern in "${stale_patterns[@]}"; do
    # -w keeps a pattern such as "handleAckOpenStream" from matching the
    # current "handleAckOpenStreamFrame" identifier.
    if grep -Fqw -- "$pattern" "$doc"; then
      echo "ERROR: $doc references stale API/const: $pattern" >&2
      fail=1
    fi
  done
done < <(git ls-files '*.md' 2>/dev/null || find . -name '*.md' -not -path './.git/*')

# 2) 示例程序必须可编译
if ! go build ./examples/...; then
  echo "ERROR: examples failed to build" >&2
  fail=1
fi

# 3) Example 函数必须通过（编译 + 输出匹配）
if ! go test -run '^Example' -count=1 ./...; then
  echo "ERROR: Go Example tests failed" >&2
  fail=1
fi

# 4) node 审阅地图必须覆盖全部生产文件。新增/删除 node/*.go 时同步更新地图。
map="docs/node_review_map_zh.md"
if [ -f "$map" ]; then
  while IFS= read -r file; do
    base="$(basename "$file")"
    if ! grep -Fq -- "$base" "$map"; then
      echo "ERROR: $map does not cover $file" >&2
      fail=1
    fi
  done < <(find node -maxdepth 1 -name '*.go' ! -name '*_test.go' | sort)
else
  echo "ERROR: missing $map" >&2
  fail=1
fi

if [ "$fail" -ne 0 ]; then
  exit 1
fi
echo "docs check passed"
