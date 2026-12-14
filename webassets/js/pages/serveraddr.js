import { $, esc, fmtDateTime } from '../core/dom.js';
import { getData, postData, friendlyError } from '../core/remote.js';
import { initI18n, t, onLangChange } from '../core/i18n.js';
import { mountNav } from '../components/nav.js';
mountNav('serveraddr');
let data=null; const drafts={};
function render(){
  const tb=$('#addrDevices'); tb.replaceChildren();
  const devs=data?.devices||[];
  if(!devs.length){tb.innerHTML='<tr><td colspan="5" class="text-secondary">'+esc(t('empty'))+'</td></tr>';}
  devs.forEach(d=>{
    const tr=document.createElement('tr');
    tr.innerHTML='<td class="text-break">'+esc(d.name||d.id)+'</td><td>'+esc(d.online?t('cert_yes'):t('cert_no'))+'</td><td class="text-break">'+esc(d.serverAddr||'-')+'</td>';
    const td1=document.createElement('td');
    // 按客户端实际显隐渲染：服务端开启后客户端确认保存会临时隐藏，实际隐藏时按钮显示隐藏态，点击再次开启
    const shown=d.addrInputActual??d.addrInputShow;
    const b=document.createElement('button'); b.className='btn btn-sm '+(shown?'btn-success':'btn-outline-secondary');
    b.textContent=t(shown?'addr_shown':'addr_hidden');
    b.onclick=async()=>{try{await postData('/api/serveraddr',{id:d.id,addrInput:!shown});delete drafts[d.id];await load();}catch(e){$('#addrMsg').textContent=friendlyError(e);}};
    td1.appendChild(b); tr.appendChild(td1);
    const td2=document.createElement('td'); td2.className='d-flex gap-2';
    const inp=document.createElement('input'); inp.className='form-control form-control-sm'; inp.placeholder='https://example.com:23676'; inp.value=drafts[d.id]??d.serverAddr??''; inp.oninput=()=>{drafts[d.id]=inp.value;};
    const btn=document.createElement('button'); btn.className='btn btn-sm btn-primary text-nowrap'; btn.textContent=t('addr_apply');
    btn.onclick=async()=>{if(!confirm(t('addr_confirm')))return;try{await postData('/api/serveraddr',{id:d.id,serverAddr:inp.value});$('#addrMsg').textContent=t('addr_sent');delete drafts[d.id];await load();}catch(e){$('#addrMsg').textContent=friendlyError(e);}};
    td2.append(inp,btn); tr.appendChild(td2); tb.appendChild(tr);
  });
  const cb=$('#addrChanges'); cb.replaceChildren();
  const ch=data?.changes||[];
  if(!ch.length){cb.innerHTML='<tr><td colspan="5" class="text-secondary">'+esc(t('empty'))+'</td></tr>';return;}
  const names=Object.fromEntries(devs.map(d=>[d.id,d.name||d.id]));
  ch.forEach(c=>{const tr=document.createElement('tr');
    tr.innerHTML='<td>'+esc(fmtDateTime(c.createdAt))+'</td><td class="text-break">'+esc(names[c.deviceId]||c.deviceId)+'</td><td class="text-break">'+esc(c.oldAddr||'-')+'</td><td class="text-break">'+esc(c.newAddr)+'</td><td>'+esc(t(c.source==='server'?'addr_src_server':'addr_src_client'))+'</td>';
    cb.appendChild(tr);});
}
async function load(){try{data=await getData('/api/serveraddr');render();}catch(e){$('#addrMsg').textContent=friendlyError(e);}}
await initI18n(); onLangChange(render); await load(); setInterval(load,5000);
