#!/usr/bin/env bash
# 前端模块必须能按 ESM 解析且兼容 iOS 14 / Safari 14.0（iOS 14.0-14.4）：
# - import 语法错误会让整页 JS 停止执行（导航渲染了但设备下拉框空白）；
# - 顶层 await Safari 14 不支持，模块解析直接失败、登录按钮无响应，
#   页面主体统一放进 async 函数，语言包用 i18nReady Promise 等待；
# - replaceChildren 无参 iOS 14.0-14.4 静默无效；
# - 逻辑赋值/.at()/hasOwn/structuredClone/私有字段/class fields/lookbehind/
#   Promise.any/blob.arrayBuffer 等 Safari 14.0 解析或运行时不支持。
# 扫描范围：webassets/js/**.js + webassets/**.html 内联脚本。
# 不扫第三方 lib（webassets/lib，如 wavesurfer/leaflet）：其内部兼容由调用方
# 绕开（如 recordings.js 自解码 peaks 跳过 WaveSurfer 的 arrayBuffer/decode），
# lib 本身为转译后代码，升级 lib 时人工复核其语法/API 面。
# CI 的 web-check job 跑本脚本，docker/android/spk job needs 它 gate 发布。
set -euo pipefail
cd "$(dirname "$0")/.."
node --no-warnings --experimental-vm-modules <<'NODE'
const fs = require('fs');
const path = require('path');
const vm = require('vm');
let fail = 0;
const report = (file, line, msg) => { console.error(`${file}:${line}: ${msg}`); fail = 1; };

// 去掉注释与字符串字面量（保留换行与列位，模板字面量保留 ${} 内代码，
// 正则字面量保留内容以便检出 lookbehind、但抹掉其中的 {} ; 防干扰深度扫描），
// 避免注释/文案里提及禁词误报。
function strip(src) {
  const out = src.split('');
  const blank = i => { if (out[i] !== '\n') out[i] = ' '; };
  let i = 0;
  const tplStack = []; // 模板 ${} 的花括号深度
  let prevSig = ''; // 上一个有效字符/词，判断 / 是正则还是除法
  const regexAllowed = () => prevSig === '' || '(,=:[!&|?{};+-*%<>^~'.includes(prevSig) ||
    ['return', 'typeof', 'case', 'in', 'of', 'new', 'delete', 'void', 'instanceof', 'yield', 'await', 'do', 'else'].includes(prevSig);
  while (i < src.length) {
    const c = src[i], n = src[i + 1] || '';
    if (c === '/' && n === '/') { while (i < src.length && src[i] !== '\n') blank(i++); continue; }
    if (c === '/' && n === '*') { blank(i++); blank(i++); while (i < src.length && !(src[i] === '*' && src[i + 1] === '/')) blank(i++); blank(i++); blank(i++); continue; }
    if (c === "'" || c === '"') {
      const q = c; blank(i++);
      while (i < src.length && src[i] !== q && src[i] !== '\n') { if (src[i] === '\\') blank(i++); if (i < src.length) blank(i++); }
      if (src[i] === q) blank(i++);
      prevSig = 'x'; continue;
    }
    if (c === '`') {
      blank(i++);
      while (i < src.length && src[i] !== '`') {
        if (src[i] === '\\') { blank(i++); if (i < src.length) blank(i++); continue; }
        if (src[i] === '$' && src[i + 1] === '{') { blank(i++); blank(i++); tplStack.push(1); break; }
        blank(i++);
      }
      if (src[i] === '`') { blank(i++); prevSig = 'x'; }
      continue;
    }
    if (c === '}' && tplStack.length && tplStack[tplStack.length - 1] === 1) {
      // 回到模板字面量文本部分
      tplStack.pop(); blank(i++);
      while (i < src.length && src[i] !== '`') {
        if (src[i] === '\\') { blank(i++); if (i < src.length) blank(i++); continue; }
        if (src[i] === '$' && src[i + 1] === '{') { blank(i++); blank(i++); tplStack.push(1); break; }
        blank(i++);
      }
      if (src[i] === '`') { blank(i++); prevSig = 'x'; }
      continue;
    }
    if (c === '{' && tplStack.length) tplStack[tplStack.length - 1]++;
    if (c === '}' && tplStack.length) tplStack[tplStack.length - 1]--;
    if (c === '/' && regexAllowed()) {
      i++; let inClass = false;
      while (i < src.length && src[i] !== '\n') {
        const ch = src[i];
        if (ch === '\\') { i += 2; continue; }
        if (ch === '[') inClass = true;
        else if (ch === ']') inClass = false;
        else if (ch === '/' && !inClass) { i++; break; }
        if ('{};'.includes(ch)) blank(i);
        i++;
      }
      while (i < src.length && /[a-z]/i.test(src[i])) i++; // flags
      prevSig = 'x'; continue;
    }
    if (/[A-Za-z_$]/.test(c)) {
      let j = i; while (j < src.length && /[\w$]/.test(src[j])) j++;
      prevSig = src.slice(i, j); i = j; continue;
    }
    if (!/\s/.test(c)) prevSig = c;
    i++;
  }
  return out.join('');
}

const FORBIDDEN = [
  [/\breplaceChildren\b/, 'replaceChildren (iOS 14.0-14.4 无参静默无效)'],
  [/\|\|=|&&=|\?\?=/, '逻辑赋值 ||= &&= ??='],
  [/\.at\s*\(|prototype\.at\b/, 'Array.prototype.at'],
  [/\bObject\.hasOwn\b/, 'Object.hasOwn'],
  [/\bstructuredClone\b/, 'structuredClone'],
  [/\bfindLast(?:Index)?\b/, 'findLast/findLastIndex'],
  [/\btoSorted\b|\btoReversed\b|\btoSpliced\b|\.with\s*\(/, 'toSorted/toReversed/toSpliced/Array.prototype.with'],
  [/\bAbortSignal\.timeout\b/, 'AbortSignal.timeout'],
  [/\bPromise\.any\b/, 'Promise.any'],
  [/\bPromise\.withResolvers\b|\bArray\.fromAsync\b|\bObject\.groupBy\b|\bMap\.groupBy\b/, 'Promise.withResolvers/fromAsync/groupBy'],
  [/\bWeakRef\b|\bFinalizationRegistry\b|\bAggregateError\b/, 'WeakRef/FinalizationRegistry/AggregateError'],
  [/\.replaceAll\s*\(/, 'String.prototype.replaceAll'],
  [/\.arrayBuffer\s*\(/, 'blob/response.arrayBuffer()（14.5+，用 FileReader）'],
  [/\(\?<[=!]/, '正则 lookbehind (?<= (?<!'],
  [/#[A-Za-z_$]/, '私有字段/方法 #name'],
  [/\bstatic\s*\{/, 'static 初始化块'],
];

function checkForbidden(file, code, lineOffset) {
  const lines = code.split('\n');
  lines.forEach((line, idx) => {
    for (const [re, name] of FORBIDDEN) {
      if (re.test(line)) report(file, lineOffset + idx + 1, `Forbidden for iOS 14 (${name}): ${line.trim().slice(0, 120)}`);
    }
  });
  checkClassFields(file, code, lineOffset);
}

// class fields（Safari 14.1+）：class 体深度 1 处 `name =` / `name;` /
// `static name =` 且不是方法（后跟括号）/getter/setter/async 方法。
function checkClassFields(file, code, lineOffset) {
  const re = /\bclass\b[^{]*\{/g;
  let m;
  while ((m = re.exec(code))) {
    let depth = 1, i = re.lastIndex;
    const startLine = code.slice(0, i).split('\n').length - 1;
    let lineStart = i, lineNo = startLine;
    const checkLine = (text, no) => {
      const t = text.trim();
      const fm = t.match(/^(?:static\s+)?([A-Za-z_$][\w$]*)\s*(=|;)/);
      if (fm && !['static', 'get', 'set', 'async', 'constructor'].includes(fm[1])) {
        report(file, lineOffset + no + 1, `Forbidden for iOS 14 (class field ${fm[1]}): ${t.slice(0, 120)}`);
      }
    };
    let segStart = i;
    while (i < code.length && depth > 0) {
      const c = code[i];
      if (c === '{') depth++;
      else if (c === '}') depth--;
      if (depth === 1 && (c === '\n' || c === ';')) {
        checkLine(code.slice(segStart, i), lineNo);
        segStart = i + 1;
      }
      if (c === '\n') lineNo++;
      i++;
    }
  }
}

// 顶层 await 扫描：花括号分函数体/非函数体（块、对象、class 体），
// await 不在任何函数体内即顶层（覆盖缩进顶层、export default await、
// 括号 await、顶层块内 await）；表达式体 async 箭头 `async () => await x`
// 以箭头作用域覆盖到同层 , ; ) ] 为止，不误报。
function checkTopLevelAwait(file, code, lineOffset) {
  const stack = []; // {kind:'fn'|'block'|'class'} 花括号帧
  const arrows = []; // {depth: 括号+花括号总深度} 表达式箭头帧
  let paren = 0, bracket = 0;
  let pendingFnBrace = false; // 已见 function/=>/方法签名，下一 { 是函数体
  let pendingClassBrace = false;
  let prevWord = '', prevChar = '';
  const parenStack = []; // 每层括号前的词，判方法签名 name(...) {
  const lines = code.split('\n');
  let lineNo = 0;
  const tokens = code.matchAll(/[A-Za-z_$][\w$]*|=>|\S/g);
  let lastIndex = 0;
  for (const tm of tokens) {
    const tok = tm[0];
    lineNo += code.slice(lastIndex, tm.index).split('\n').length - 1;
    lastIndex = tm.index;
    const inFn = stack.some(f => f.kind === 'fn') || arrows.length > 0;
    if (tok === 'await' && prevChar !== '.') {
      // 属性名 {await: 1} / 标签不算：看下一个有效字符
      const rest = code.slice(tm.index + 5).match(/^\s*(\S)/);
      if (!rest || rest[1] !== ':') {
        if (!inFn) report(file, lineOffset + lineNo + 1, `Top-level await not allowed (iOS 14): ${(lines[lineNo] || '').trim().slice(0, 120)}`);
      }
    }
    if (tok === 'function') pendingFnBrace = true;
    else if (tok === 'class' && prevChar !== '.') pendingClassBrace = true;
    else if (tok === '=>') {
      // 下一 token 是 { 则函数体帧，否则表达式箭头帧
      const rest = code.slice(tm.index + 2).match(/^\s*(\S)/);
      if (rest && rest[1] === '{') pendingFnBrace = true;
      else arrows.push({ paren, bracket, brace: stack.length });
    } else if (tok === '(') { parenStack.push(prevWord); paren++; }
    else if (tok === ')') {
      paren--;
      const before = parenStack.pop() || '';
      // name(...) { 且 name 非控制流关键字 => 方法/函数体；
      // function 声明已由 pendingFnBrace 覆盖，这里补对象/class 方法与 getter。
      const rest = code.slice(tm.index + 1).match(/^\s*(\S)/);
      if (rest && rest[1] === '{' && before &&
          !['if', 'for', 'while', 'switch', 'catch', 'with', 'return'].includes(before)) {
        pendingFnBrace = true;
      }
    } else if (tok === '[') bracket++;
    else if (tok === ']') bracket--;
    else if (tok === '{') {
      const kind = pendingFnBrace ? 'fn' : pendingClassBrace ? 'class' : 'block';
      stack.push({ kind });
      pendingFnBrace = false; pendingClassBrace = false;
    } else if (tok === '}') {
      stack.pop();
      while (arrows.length && arrows[arrows.length - 1].brace > stack.length) arrows.pop();
    } else if (tok === ',' || tok === ';') {
      while (arrows.length) {
        const a = arrows[arrows.length - 1];
        if (a.paren === paren && a.bracket === bracket && a.brace === stack.length) arrows.pop();
        else break;
      }
    }
    if (tok === ')' || tok === ']') {
      while (arrows.length) {
        const a = arrows[arrows.length - 1];
        if (a.paren > paren || a.bracket > bracket) arrows.pop();
        else break;
      }
    }
    if (/^[A-Za-z_$]/.test(tok)) prevWord = tok; else if (tok !== '.') prevWord = '';
    prevChar = tok.length === 1 ? tok : '';
  }
}

function checkCode(file, src, isModule, lineOffset = 0) {
  try {
    if (isModule) new vm.SourceTextModule(src);
    else new vm.Script(src);
  } catch (e) {
    report(file, lineOffset + 1, `JS syntax error: ${e.message}`);
  }
  const code = strip(src);
  checkForbidden(file, code, lineOffset);
  if (isModule) checkTopLevelAwait(file, code, lineOffset);
}

function walk(dir, exts, out = []) {
  for (const ent of fs.readdirSync(dir, { withFileTypes: true })) {
    const p = path.join(dir, ent.name);
    if (ent.isDirectory()) walk(p, exts, out);
    else if (exts.includes(path.extname(ent.name))) out.push(p);
  }
  return out;
}

for (const f of walk('webassets/js', ['.js'])) {
  checkCode(f, fs.readFileSync(f, 'utf8'), true);
}
// 内联脚本：无 src 的 <script>，type=module 按模块、其余按经典脚本。
for (const f of walk('webassets', ['.html'])) {
  const html = fs.readFileSync(f, 'utf8');
  const re = /<script\b([^>]*)>([\s\S]*?)<\/script>/gi;
  let m;
  while ((m = re.exec(html))) {
    const attrs = m[1];
    if (/\bsrc\s*=/.test(attrs)) continue;
    if (!m[2].trim()) continue;
    const isModule = /type\s*=\s*["']module["']/.test(attrs);
    const lineOffset = html.slice(0, m.index).split('\n').length - 1;
    checkCode(f + ' (inline)', m[2], isModule, lineOffset);
  }
}
// i18n JSON 合法性
for (const f of walk('webassets/i18n', ['.json'])) {
  try { JSON.parse(fs.readFileSync(f, 'utf8')); }
  catch (e) { report(f, 1, `Invalid JSON: ${e.message}`); }
}
process.exit(fail);
NODE
