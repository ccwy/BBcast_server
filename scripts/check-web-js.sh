#!/usr/bin/env bash
# 前端模块必须能按 ESM 解析：顶层 await、import 语法错误会让整页 JS 停止执行，
# 表现就是导航渲染了但设备下拉框空白。CI 里先跑这一层，避免只靠人工点页面发现。
set -euo pipefail
cd "$(dirname "$0")/.."
fail=0
while IFS= read -r -d '' f; do
  if ! node --input-type=module --check < "$f"; then
    echo "JS syntax error: $f" >&2
    fail=1
  fi
done < <(find webassets/js -name '*.js' -print0)
exit "$fail"
