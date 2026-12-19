import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange, i18nReady } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
import { onWake } from '../features/ws.js';

// iOS 14 / Safari 14 不支持顶层 await：页面主体放进 async 函数执行，
// 先等语言包就绪再执行，保持原顶层 await 的初始化顺序。
(async () => {
  await i18nReady;
mountNav('serveraddr');
let data=null; const drafts={}; let globalBusy=false;
// 地址输入框显隐乐观更新：拨动开关立即反映，不等客户端实际上报；失败回滚，30 秒未追上以实际上报为准。
const addrOptimistic=new Map(); const addrPending=new Set();
// 行显示状态（含乐观更新），全局按钮禁用判定与行开关共用同一口径。
function addrShown(d){
  const opt=addrOptimistic.get(d.id);
  if(opt&&((d.addrInputActual??d.addrInputShow)===opt.shown||Date.now()-opt.at>30000))addrOptimistic.delete(d.id);
  return addrOptimistic.get(d.id)?.shown??d.addrInputActual??d.addrInputShow;
}
function render(){
  const tb=$('#addrDevices'); tb.textContent = '';
  const devs=data?.devices||[];
  const gb=$('#addrGlobalBtn'), gi=$('#addrGlobal');
  if(gb){gb.disabled=globalBusy||!devs.length; if(gi)gi.disabled=globalBusy||!devs.length;}
  // 全局全部按钮：全部同状态禁用同向（全显示禁用显示全部、全隐藏禁用隐藏全部），不一致都可用。
  const addrStates=devs.map(addrShown);
  const gs=$('#addrGlobalShow'), gh=$('#addrGlobalHide');
  if(gs)gs.disabled=globalBusy||!addrStates.length||addrStates.every(Boolean);
  if(gh)gh.disabled=globalBusy||!addrStates.length||addrStates.every(s=>!s);
  if(!devs.length){tb.innerHTML='<tr><td colspan="5" class="text-secondary">'+esc(t('empty'))+'</td></tr>';}
  devs.forEach(d=>{
    const tr=document.createElement('tr');
    tr.innerHTML='<td class="text-break">'+esc(d.name||d.id)+'</td><td>'+(d.online ? '<span class="badge text-bg-success">' + t('status_online') + '</span>' : '<span class="badge text-bg-secondary">' + t('status_offline') + '</span>')+'</td><td class="text-break">'+esc(d.serverAddr||'-')+'</td>';
    const td1=document.createElement('td');
    // 地址输入框显隐开关（与设备管理开机自启同款）：checked=显示；乐观值优先（拨动立即生效），
    // 否则按客户端实际显隐：确认保存临时隐藏时实际隐藏，拨开再次开启。
    const shown=addrShown(d);
    const wrap=document.createElement('div'); wrap.className='form-check form-switch m-0';
    const b=document.createElement('input'); b.className='form-check-input'; b.type='checkbox'; b.setAttribute('role','switch');
    b.checked=!!shown; b.disabled=!d.online||addrPending.has(d.id);
    b.title=!d.online?t('err_device_offline'):t('addr_input'); b.setAttribute('aria-label',t('addr_input'));
    b.onchange=async()=>{if(addrPending.has(d.id))return;addrPending.add(d.id);addrOptimistic.set(d.id,{shown:!shown,at:Date.now()});render();
      try{await postData('/api/serveraddr',{id:d.id,addrInput:!shown});await load();}
      catch(e){addrOptimistic.delete(d.id);$('#addrMsg').textContent=friendlyError(e);}
      finally{addrPending.delete(d.id);render();}};
    wrap.appendChild(b); td1.appendChild(wrap); tr.appendChild(td1);
    // flex 放 td 内 div：td 本身 display:flex 在 iOS 14 老 WebKit 会破坏 table-cell 列宽计算。
    const td2=document.createElement('td');
    const row=document.createElement('div'); row.className='d-flex gap-2';
    const inp=document.createElement('input'); inp.className='form-control form-control-sm'; inp.placeholder='https://example.com:23676'; inp.value=drafts[d.id]??d.serverAddr??''; inp.oninput=()=>{drafts[d.id]=inp.value;};
    inp.style.minWidth='0'; // flex 子项默认 min-width:auto，长地址会把按钮顶出列外
    inp.disabled=!d.online; if(!d.online)inp.title=t('err_device_offline');
    const btn=document.createElement('button'); btn.className='btn btn-sm btn-outline-primary text-nowrap'; btn.textContent=t('addr_apply'); btn.disabled=!d.online; if(!d.online)btn.title=t('err_device_offline');
    btn.style.flex='none';
    btn.onclick=async()=>{if(!confirm(t('addr_confirm')))return;try{const r=await postData('/api/serveraddr',{id:d.id,serverAddr:inp.value});$('#addrMsg').textContent=t(r.sent?'addr_sent':'addr_pending');delete drafts[d.id];await load();}catch(e){$('#addrMsg').textContent=friendlyError(e);}};
    row.append(inp,btn); td2.appendChild(row); tr.appendChild(td2); tb.appendChild(tr);
  });
  const cb=$('#addrChanges'); cb.textContent = '';
  const ch=data?.changes||[];
  if(!ch.length){cb.innerHTML='<tr><td colspan="5" class="text-secondary">'+esc(t('empty'))+'</td></tr>';return;}
  const names=Object.fromEntries(devs.map(d=>[d.id,d.name||d.id]));
  ch.forEach(c=>{const tr=document.createElement('tr');
    tr.innerHTML='<td>'+esc(fmtDateTime(c.createdAt))+'</td><td class="text-break">'+esc(names[c.deviceId]||c.deviceId)+'</td><td class="text-break">'+esc(c.oldAddr||'-')+'</td><td class="text-break">'+esc(c.newAddr)+'</td><td>'+esc(t(c.source==='server'?'addr_src_server':'addr_src_client'))+'</td>';
    cb.appendChild(tr);});
}
async function load(){try{data=await getData('/api/serveraddr');render();}catch(e){$('#addrMsg').textContent=friendlyError(e);}}
$('#addrGlobalBtn').onclick=async()=>{
  const inp=$('#addrGlobal'), addr=inp.value.trim(); if(!addr||globalBusy)return;
  const devs=data?.devices||[], online=devs.filter(d=>d.online).length;
  if(!confirm(t('addr_global_confirm',addr,devs.length,online,devs.length-online)))return;
  globalBusy=true; render();
  try{const r=await postData('/api/serveraddr',{all:true,serverAddr:addr});
    $('#addrMsg').textContent=t('addr_global_sent',r.total,r.sent,r.offline); inp.value=''; await load();}
  catch(e){$('#addrMsg').textContent=friendlyError(e);}
  finally{globalBusy=false; render();}
};
async function globalAddrInput(shown){
  if(globalBusy)return; globalBusy=true;
  (data?.devices||[]).forEach(d=>addrOptimistic.set(d.id,{shown,at:Date.now()})); render();
  try{const r=await postData('/api/serveraddr',{all:true,addrInput:shown});
    $('#addrMsg').textContent=t('global_result',r.total,r.sent,r.offline); await load();}
  catch(e){addrOptimistic.clear(); $('#addrMsg').textContent=friendlyError(e);}
  finally{globalBusy=false; render();}
}
$('#addrGlobalShow').onclick=()=>globalAddrInput(true);
$('#addrGlobalHide').onclick=()=>globalAddrInput(false);
  await initI18n(); onLangChange(render); await load(); setInterval(()=>{if(!document.activeElement?.matches('#addrDevices input,#addrGlobal'))load();},5000);
onWake(() => { if (!document.activeElement?.matches('#addrDevices input,#addrGlobal')) void load(); }); // 唤醒强制刷新，正在编辑不覆盖
})();
