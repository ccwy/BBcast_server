// 表格批量操作共享工具：多选框、全选同步、批量删除（循环单删）、回车搜索
import { t } from './i18n.js';

/** 行/卡片多选框 */
export function makeCheck(checked, onChange, disabled) {
  const c = document.createElement('input');
  c.type = 'checkbox';
  c.className = 'form-check-input';
  c.checked = !!checked;
  c.disabled = !!disabled;
  c.onclick = e => e.stopPropagation();
  c.onchange = () => onChange(c.checked);
  return c;
}

/** 同步表头全选框状态 */
export function syncSelectAll(el, total, selected) {
  if (!el) return;
  el.checked = total > 0 && selected >= total;
  el.indeterminate = selected > 0 && selected < total;
  el.disabled = total === 0;
}

/** 同步批量删除按钮：选中后可用，文案带数量 */
export function syncBatchBtn(btn, count) {
  if (!btn) return;
  btn.disabled = count === 0;
  btn.textContent = count > 0 ? t('batch_delete_n', count) : t('batch_delete');
}

/** 搜索框回车确认（不实时过滤） */
export function bindEnterSearch(input, fn) {
  if (!input) return;
  input.addEventListener('keydown', e => {
    if (e.key === 'Enter') { e.preventDefault(); fn(input.value.trim()); }
  });
}

/**
 * 批量删除：确认后逐个调用现有单删接口，失败汇总。
 * items: 选中项数组；delFn(item) 返回 Promise；返回 {ok, fail} 或 null（取消）
 */
export async function batchDelete(items, delFn) {
  if (!items.length) return null;
  if (!confirm(t('batch_delete_confirm', items.length))) return null;
  let ok = 0, fail = 0;
  for (const it of items) {
    try { await delFn(it); ok++; } catch (_) { fail++; }
  }
  return { ok, fail };
}

export function batchResultText(r) {
  if (!r) return '';
  return r.fail ? t('batch_delete_partial', r.ok, r.fail) : t('batch_delete_done', r.ok);
}
