#!/usr/bin/env bash
# 前端模块必须能按 ESM 解析：import 语法错误会让整页 JS 停止执行，
# 表现就是导航渲染了但设备下拉框空白。CI 里先跑这一层，避免只靠人工点页面发现。
# 另禁顶层 await：iOS 14 / Safari 14 不支持，模块解析直接失败、登录按钮无响应；
# 页面主体统一放进 async 函数，语言包用 i18nReady Promise 等待。
set -euo pipefail
cd "$(dirname "$0")/.."
fail=0
while IFS= read -r -d '' f; do
  if ! node --input-type=module --check < "$f"; then
    echo "JS syntax error: $f" >&2
    fail=1
  fi
  if grep -n 'replaceChildren' "$f" >/dev/null; then
    echo "replaceChildren not allowed (iOS 14.0-14.4 no-arg bug): $f" >&2
    grep -n 'replaceChildren' "$f" >&2 || true
    fail=1
  fi
  if grep -n '^await ' "$f" >/dev/null; then
    echo "Top-level await not allowed (iOS 14): $f" >&2
    grep -n '^await ' "$f" >&2 || true
    fail=1
  fi
done < <(find webassets/js -name '*.js' -print0)
exit "$fail"
