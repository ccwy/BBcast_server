#!/usr/bin/env bash
# 前端模块必须能按 ESM 解析且兼容 iOS 14 / Safari 14：
# - import 语法错误会让整页 JS 停止执行（导航渲染了但设备下拉框空白）；
# - 顶层 await Safari 14 不支持，模块解析直接失败、登录按钮无响应，
#   页面主体统一放进 async 函数，语言包用 i18nReady Promise 等待；
# - replaceChildren 无参 iOS 14.0-14.4 静默无效；
# - 逻辑赋值/.at()/hasOwn/structuredClone 等 Safari 14 解析或运行时不支持。
# CI 的 web-check job 跑本脚本（见 .github/workflows/build.yml）。
set -euo pipefail
cd "$(dirname "$0")/.."
fail=0
while IFS= read -r -d '' f; do
  if ! node --input-type=module --check < "$f"; then
    echo "JS syntax error: $f" >&2
    fail=1
  fi
  # 去掉行注释再查禁词，避免注释里提及禁词误报（字符串内仍可能误报，宁严勿漏）
  body=$(sed 's://.*$::' "$f")
  for pat in 'replaceChildren' '||=' '&&=' '??=' '\.at\(' 'Object\.hasOwn' 'structuredClone' 'findLast' 'toSorted' 'AbortSignal\.timeout'; do
    if printf '%s' "$body" | grep -Fn "$pat" >/dev/null; then
      echo "Forbidden for iOS 14 ($pat): $f" >&2
      printf '%s' "$body" | grep -Fn "$pat" >&2 || true
      fail=1
    fi
  done
  # 顶层 await：行首可选空白后 await，或赋值/导出后直接 await（函数内 await 有缩进且前有 async 上下文，靠页面约定+人工审查兜底）
  if printf '%s' "$body" | grep -nE '^[[:space:]]*await[[:space:](]|^(export[[:space:]]+)?(const|let|var)[[:space:]]+[^=]*=[[:space:]]*await[[:space:](]' >/dev/null; then
    # 函数体内 await 同样行首缩进：只报列 0 的 await 与顶层赋值 await
    if printf '%s' "$body" | grep -nE '^await[[:space:](]|^(export[[:space:]]+)?(const|let|var)[[:space:]]+[^=]*=[[:space:]]*await[[:space:](]' >/dev/null; then
      echo "Top-level await not allowed (iOS 14): $f" >&2
      printf '%s' "$body" | grep -nE '^await[[:space:](]|^(export[[:space:]]+)?(const|let|var)[[:space:]]+[^=]*=[[:space:]]*await[[:space:](]' >&2 || true
      fail=1
    fi
  fi
done < <(find webassets/js -name '*.js' -print0)
# i18n JSON 合法性
for f in webassets/i18n/*.json; do
  if ! node -e 'JSON.parse(require("fs").readFileSync(process.argv[1],"utf8"))' "$f"; then
    echo "Invalid JSON: $f" >&2
    fail=1
  fi
done
exit "$fail"
