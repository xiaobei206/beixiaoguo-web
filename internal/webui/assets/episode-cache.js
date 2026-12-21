// Browser-only cache for whole encrypted media bodies. URLs and keys are never retained.
const entries=new Map(),jobs=new Map();let pinned=new Set(),budgetBytes=512*1048576,episodeCapBytes=64*1048576,reservedBytes=0,active=0;
const waiters=[],CHUNK=1048576,EPISODE_CONCURRENCY=2,RANGE_CONCURRENCY=3;
function pick(v,allowed,fallback){const n=Number(v);return allowed.includes(n)?n:fallback;}
function usedBytes(){let n=0;for(const e of entries.values())n+=e.bytes.byteLength;return n;}
function erase(k){const e=entries.get(k);if(!e)return;try{e.bytes.fill(0);}catch{}entries.delete(k);pinned.delete(k);}
function trim(){while(true){let oversize="",victim="",oldest=Infinity;for(const[k,e]of entries)if(e.bytes.byteLength>episodeCapBytes){oversize=k;break;}
if(usedBytes()+reservedBytes<=budgetBytes&&!oversize)break;if(oversize)victim=oversize;else{for(const[k,e]of entries)if(!pinned.has(k)&&e.lastUsed<oldest){oldest=e.lastUsed;victim=k;}if(!victim)for(const[k,e]of entries)if(e.lastUsed<oldest){oldest=e.lastUsed;victim=k;}}
if(!victim)break;erase(victim);}}
function configure(o={}){budgetBytes=pick(o.ramBudgetMiB,[128,256,512,768,1024],512)*1048576;episodeCapBytes=pick(o.episodeLimitMiB,[16,32,64,128],64)*1048576;trim();return stats();}
function retain(keys){pinned=new Set((Array.isArray(keys)?keys:[]).map(String));trim();}
function has(key){const e=entries.get(String(key||""));if(!e)return false;e.lastUsed=Date.now();return true;}
function readRange(key,offset,count){const e=entries.get(String(key||"")),a=Number(offset),n=Number(count);if(!e||!Number.isSafeInteger(a)||!Number.isSafeInteger(n)||a<0||n<=0||a>e.total||n>e.total-a)return null;e.lastUsed=Date.now();return {bytes:e.bytes.slice(a,a+n),totalBytes:e.total};}
function stats(){return {episodeCount:entries.size,usedBytes:usedBytes(),reservedBytes,budgetBytes,episodeCapBytes,inFlight:jobs.size,budgetMiB:Math.round(budgetBytes/1048576),episodeCapMiB:Math.round(episodeCapBytes/1048576)};}
function clear(){for(const j of jobs.values())try{j.controller.abort();}catch{}for(const k of Array.from(entries.keys()))erase(k);pinned.clear();return stats();}
function parseCR(v){const m=String(v||"").trim().match(/^bytes\s+(\d+)-(\d+)\/(\d+)$/i);if(!m)return null;const start=Number(m[1]),end=Number(m[2]),total=Number(m[3]);if(![start,end,total].every(Number.isSafeInteger)||start<0||end<start||total<=end)return null;return {start,end,total};}
async function acquireSlot(){if(active<EPISODE_CONCURRENCY){active++;return;}await new Promise(resolve=>waiters.push(resolve));active++;}
function releaseSlot(){active=Math.max(0,active-1);const resolve=waiters.shift();if(resolve)resolve();}
function sources(value){return (Array.isArray(value)?value:[value]).map(raw=>{try{const u=new URL(String(raw||""));return u.protocol==="https:"&&!u.username&&!u.password?u.href:"";}catch{return "";}}).filter((u,i,a)=>u&&a.indexOf(u)===i);}
async function getRange(url,start,count,total,signal){const end=start+count-1;const response=await fetch(url,{method:"GET",mode:"cors",credentials:"omit",cache:"no-store",referrerPolicy:"no-referrer",headers:{Range:"bytes="+start+"-"+end},signal});
if(response.status!==206){try{await response.body?.cancel();}catch{}throw Error("range-http-"+response.status);}const cr=parseCR(response.headers.get("content-range"));if(!cr||cr.start!==start||cr.end!==end||(total&&cr.total!==total)){try{await response.body?.cancel();}catch{}throw Error("invalid-content-range");}
const body=await response.arrayBuffer();if(body.byteLength!==count)throw Error("range-body-length-mismatch");return {bytes:new Uint8Array(body),total:cr.total};}
function reserve(n,key){if(n<=0||n>episodeCapBytes||n>budgetBytes)return false;trim();while(usedBytes()+reservedBytes+n>budgetBytes){let candidate="",old=Infinity;for(const[k,e]of entries)if(k!==key&&!pinned.has(k)&&e.lastUsed<old){old=e.lastUsed;candidate=k;}if(!candidate)for(const[k,e]of entries)if(k!==key&&e.lastUsed<old){old=e.lastUsed;candidate=k;}if(!candidate)return false;erase(candidate);}reservedBytes+=n;return true;}
async function download(key,urls,signal){for(const url of urls){let body=null,reserved=false,total=0;try{if(signal.aborted)throw new DOMException("Aborted","AbortError");const probe=await getRange(url,0,1,0,signal);total=probe.total;
if(total>episodeCapBytes||total>budgetBytes){probe.bytes.fill(0);return {ok:false,reason:"episode-exceeds-cap",totalBytes:total};}if(!reserve(total,key)){probe.bytes.fill(0);return {ok:false,reason:"ram-budget-full",totalBytes:total};}
reserved=true;body=new Uint8Array(total);body[0]=probe.bytes[0];probe.bytes.fill(0);let next=1,failed=null;
const worker=async()=>{while(!failed){if(signal.aborted)throw new DOMException("Aborted","AbortError");const start=next;if(start>=total)return;next+=CHUNK;const n=Math.min(CHUNK,total-start);try{const part=await getRange(url,start,n,total,signal);body.set(part.bytes,start);part.bytes.fill(0);}catch(e){failed=e;throw e;}}};
await Promise.all(Array.from({length:Math.min(RANGE_CONCURRENCY,Math.max(1,Math.ceil((total-1)/CHUNK)))},worker));if(signal.aborted)throw new DOMException("Aborted","AbortError");
reservedBytes=Math.max(0,reservedBytes-total);reserved=false;if(entries.has(key))erase(key);entries.set(key,{bytes:body,total,lastUsed:Date.now()});body=null;trim();const ok=entries.has(key);return {ok,reason:ok?"":"evicted-by-budget",totalBytes:total};
}catch(error){if(body)try{body.fill(0);}catch{}if(error&&error.name==="AbortError")return {ok:false,reason:"aborted"};if(url===urls[urls.length-1])return {ok:false,reason:String(error&&error.message||error).slice(0,100)};}finally{if(reserved)reservedBytes=Math.max(0,reservedBytes-total);}}
return {ok:false,reason:"no-valid-source"};}
async function preload(o={}){const key=String(o.cacheKey||""),urlList=sources(o.urls);if(!key||!urlList.length)return {ok:false,reason:"missing-key-or-url"};if(entries.has(key)){entries.get(key).lastUsed=Date.now();return {ok:true,cached:true,totalBytes:entries.get(key).total};}if(jobs.has(key))return jobs.get(key).promise;
const controller=new AbortController(),external=o.signal||null,abort=()=>controller.abort();if(external){if(external.aborted)controller.abort();else external.addEventListener("abort",abort,{once:true});}
const task=(async()=>{await acquireSlot();try{if(controller.signal.aborted)return {ok:false,reason:"aborted"};return await download(key,urlList,controller.signal);}finally{releaseSlot();if(external)external.removeEventListener("abort",abort);}})();
jobs.set(key,{controller,promise:task});try{return await task;}finally{if(jobs.get(key)?.promise===task)jobs.delete(key);}}
const api={configure,retain,has,readRange,stats,clear,preload};try{globalThis.__BXG_EPISODE_RAM_CACHE=api;}catch{}
export {configure,retain,has,readRange,stats,clear,preload};export default api;
