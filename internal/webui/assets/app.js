(function () {
  "use strict";

  const $ = (selector) => document.querySelector(selector);
  const INITIAL_PRELOAD_TARGET = 100;
  const playbackClientId = "bxg-web-" + (window.crypto && window.crypto.randomUUID ? window.crypto.randomUUID() : Math.random().toString(36).slice(2));
  let playbackHeartbeatTimer = 0;
  let playerControlsTimer = 0;
  let settingsRefreshTimer = 0;
  let routeBStartupAbortController = null;
  let routeBStartupPromise = null;
  let routeBPlaybackDisposer = null;
  const PLAYBACK_BACKEND_STORAGE_KEY = "beixiaoguo.web.playback-backend.v1";
  const PLAYBACK_QUALITY_STORAGE_KEY = "beixiaoguo.web.default-quality.v1";
  const PLAYBACK_SPEED_STORAGE_KEY = "beixiaoguo.web.default-speed.v1";
  const AUTOPLAY_NEXT_STORAGE_KEY = "beixiaoguo.web.autoplay-next.v1";
  const EPISODE_TRANSITION_STORAGE_KEY="beixiaoguo.web.episode-transition.v1";
  let episodeCacheModulePromise=null,routeBStandbySession=null,routeBStandbyController=null,routeBStandbyPromise=null,routeBStandbyGeneration=0;
  let preloadAbortController=null,standbyArmedForRequestId=0,proxyPrewarmArmedForRequestId=0;
  const proxyPrewarmCache=new Map(),proxyPrewarmInFlight=new Map();
  const routeBMaterialCache=new Map();
  const STANDBY_LEAD_SECONDS=18,PROXY_PREWARM_LEAD_SECONDS=25;
  let deferredInstallPrompt = null;

  function getPlaybackBackend() {
    try {
      return localStorage.getItem(PLAYBACK_BACKEND_STORAGE_KEY) === "route-b" ? "route-b" : "proxy";
    } catch (_) {
      return "proxy";
    }
  }

  function savePlaybackBackend(value) {
    const normalized = value === "route-b" ? "route-b" : "proxy";
    try { localStorage.setItem(PLAYBACK_BACKEND_STORAGE_KEY, normalized); } catch (_) {}
    return normalized;
  }

  const ALLOWED_DEFAULT_QUALITIES = ["best", "1080p", "720p"];
  const ALLOWED_DEFAULT_SPEEDS = [0.5, 0.75, 1, 1.25, 1.5, 2, 2.5, 3];

  function readPlaybackPreferences() {
    let quality = "best", speed = 1, autoplayNext = true;
    try {
      const storedQuality = localStorage.getItem(PLAYBACK_QUALITY_STORAGE_KEY);
      const storedSpeed = Number(localStorage.getItem(PLAYBACK_SPEED_STORAGE_KEY));
      if (ALLOWED_DEFAULT_QUALITIES.includes(storedQuality)) quality = storedQuality;
      if (ALLOWED_DEFAULT_SPEEDS.includes(storedSpeed)) speed = storedSpeed;
      autoplayNext = localStorage.getItem(AUTOPLAY_NEXT_STORAGE_KEY) !== "false";
    } catch (_) {}
    return {quality, speed, autoplayNext};
  }

  let playbackPrefs = readPlaybackPreferences();

  function savePlaybackPreferences(changes) {
    const next = Object.assign({}, playbackPrefs, changes || {});
    if (!ALLOWED_DEFAULT_QUALITIES.includes(next.quality)) next.quality = "best";
    if (!ALLOWED_DEFAULT_SPEEDS.includes(Number(next.speed))) next.speed = 1;
    next.speed = Number(next.speed);
    next.autoplayNext = next.autoplayNext !== false;
    playbackPrefs = next;
    try {
      localStorage.setItem(PLAYBACK_QUALITY_STORAGE_KEY, next.quality);
      localStorage.setItem(PLAYBACK_SPEED_STORAGE_KEY, String(next.speed));
      localStorage.setItem(AUTOPLAY_NEXT_STORAGE_KEY, next.autoplayNext ? "true" : "false");
    } catch (_) {}
    return playbackPrefs;
  }


  const DEFAULT_TRANSITION_PREFS=Object.freeze({mode:"default",fullEpisodePreload:true,ramBudgetMiB:512,episodeCapMiB:64,
    schemeA:{next:2,previous:1,ahead:80,back:60,gops:3},schemeB:{next:2,previous:1,ahead:60,back:30,gops:3}});
  const RAM_BUDGETS=[128,256,512,768,1024],EPISODE_CAPS=[16,32,64,128],PRELOAD_COUNTS=[0,1,2,3,4,5,6],
    PREVIOUS_COUNTS=[0,1,2],AHEAD_SECONDS=[30,60,80,120],BACK_SECONDS=[15,30,60,90],STARTUP_GOPS=[1,2,3,4,6];
  function enumValue(v,a,d){const n=Number(v);return a.includes(n)?n:d;}
  function normalizeTransitionPrefs(v){v=v&&typeof v==="object"?v:{};const a=v.schemeA&&typeof v.schemeA==="object"?v.schemeA:{},b=v.schemeB&&typeof v.schemeB==="object"?v.schemeB:{};
    return {mode:["default","a","b"].includes(v.mode)?v.mode:"default",fullEpisodePreload:v.fullEpisodePreload!==false,
      ramBudgetMiB:enumValue(v.ramBudgetMiB,RAM_BUDGETS,512),episodeCapMiB:enumValue(v.episodeCapMiB,EPISODE_CAPS,64),
      schemeA:{next:enumValue(a.next,PRELOAD_COUNTS,2),previous:enumValue(a.previous,PREVIOUS_COUNTS,1),ahead:enumValue(a.ahead,AHEAD_SECONDS,80),back:enumValue(a.back,BACK_SECONDS,60),gops:enumValue(a.gops,STARTUP_GOPS,3)},
      schemeB:{next:enumValue(b.next,PRELOAD_COUNTS,2),previous:enumValue(b.previous,PREVIOUS_COUNTS,1),ahead:enumValue(b.ahead,AHEAD_SECONDS,60),back:enumValue(b.back,BACK_SECONDS,30),gops:enumValue(b.gops,STARTUP_GOPS,3)}};
  }
  function readTransitionPrefs(){try{return normalizeTransitionPrefs(JSON.parse(localStorage.getItem(EPISODE_TRANSITION_STORAGE_KEY)||"{}"));}catch(_){return normalizeTransitionPrefs(DEFAULT_TRANSITION_PREFS);}}
  let transitionPrefs=readTransitionPrefs();
  function effectiveTransitionMode(){return transitionPrefs.mode;}
  function effectiveTransitionSettings(){return effectiveTransitionMode()==="b"?transitionPrefs.schemeB:transitionPrefs.schemeA;}
  function episodeCacheKey(ep,quality){return String(ep&&ep.id||"")+"|"+String(quality||"best").trim().toLowerCase();}
  function routeBMaterialKey(ep,quality){return String(ep&&ep.id||"")+"|"+String(quality||"best").trim().toLowerCase();}
  function routeBMaterialExpiryMs(info){
    const raw=Number(info&&info.expires_at_unix);
    if(!Number.isFinite(raw)||raw<=0)return 0;
    const expiry=raw>1e12?raw:raw*1000;
    return Number.isFinite(expiry)?expiry:0;
  }
  function cloneRouteBMaterial(info){
    return Object.assign({},info,{backup_sources:Array.isArray(info&&info.backup_sources)?info.backup_sources.slice():[]});
  }
  function dropRouteBMaterial(ep,quality){
    const key=routeBMaterialKey(ep,quality),entry=routeBMaterialCache.get(key);
    if(entry){for(const [k,v] of routeBMaterialCache)if(v===entry)routeBMaterialCache.delete(k);}
    else routeBMaterialCache.delete(key);
  }
  function cacheRouteBMaterial(ep,requestedQuality,info){
    if(!ep||!ep.id||!info||!info.protected||!/^[a-fA-F0-9]{32}$/.test(String(info.clear_key_hex||"")))return false;
    const expiresAtMs=routeBMaterialExpiryMs(info);
    if(expiresAtMs<=Date.now()+60000)return false;
    const entry={info:cloneRouteBMaterial(info),expiresAtMs};
    const qualities=new Set([requestedQuality,info.quality||requestedQuality]);
    for(const quality of qualities)routeBMaterialCache.set(routeBMaterialKey(ep,quality),entry);
    while(routeBMaterialCache.size>24){
      const oldest=routeBMaterialCache.values().next().value;
      for(const [key,value] of routeBMaterialCache)if(value===oldest)routeBMaterialCache.delete(key);
    }
    return true;
  }
  function peekRouteBMaterial(ep,quality){
    const key=routeBMaterialKey(ep,quality),entry=routeBMaterialCache.get(key);
    if(!entry)return null;
    if(entry.expiresAtMs<=Date.now()+60000){dropRouteBMaterial(ep,quality);return null;}
    routeBMaterialCache.delete(key);routeBMaterialCache.set(key,entry);
    return cloneRouteBMaterial(entry.info);
  }
  function takeRouteBMaterial(ep,quality){
    const info=peekRouteBMaterial(ep,quality);
    if(info)dropRouteBMaterial(ep,quality);
    return info;
  }
  async function getEpisodeCache(){if(!episodeCacheModulePromise)episodeCacheModulePromise=import("/assets/episode-cache.js?v=0.1.57").then(m=>{m.configure({ramBudgetMiB:transitionPrefs.ramBudgetMiB,episodeLimitMiB:transitionPrefs.episodeCapMiB});return m;}).catch(e=>{episodeCacheModulePromise=null;recordDebugEvent("playback.episode-cache.load-failed","warn",{error:String(e&&e.message||e)},"playback");throw e;});
    const m=await episodeCacheModulePromise;m.configure({ramBudgetMiB:transitionPrefs.ramBudgetMiB,episodeLimitMiB:transitionPrefs.episodeCapMiB});return m;}
  function updateTransitionSettingsVisibility(){const mode=$("#pref-transition-mode")?$("#pref-transition-mode").value:transitionPrefs.mode;const a=$("#transition-scheme-a-settings"),b=$("#transition-scheme-b-settings");if(a)a.hidden=mode==="b";if(b)b.hidden=mode!=="b";}
  function readTransitionForm(){const old=transitionPrefs;return normalizeTransitionPrefs({mode:$("#pref-transition-mode")?.value||old.mode,
    fullEpisodePreload:$("#pref-full-episode-preload")?$("#pref-full-episode-preload").checked:old.fullEpisodePreload,
    ramBudgetMiB:$("#pref-ram-budget-mib")?.value||old.ramBudgetMiB,episodeCapMiB:$("#pref-episode-cap-mib")?.value||old.episodeCapMiB,
    schemeA:{next:$("#pref-a-preload-next")?.value||old.schemeA.next,previous:$("#pref-a-retain-previous")?.value||old.schemeA.previous,ahead:$("#pref-a-buffer-ahead")?.value||old.schemeA.ahead,back:$("#pref-a-back-buffer")?.value||old.schemeA.back,gops:$("#pref-a-startup-gops")?.value||old.schemeA.gops},
    schemeB:{next:$("#pref-b-preload-next")?.value||old.schemeB.next,previous:$("#pref-b-retain-previous")?.value||old.schemeB.previous,ahead:$("#pref-b-buffer-ahead")?.value||old.schemeB.ahead,back:$("#pref-b-back-buffer")?.value||old.schemeB.back,gops:$("#pref-b-startup-gops")?.value||old.schemeB.gops}});}
  function fillTransitionForm(){const p=transitionPrefs,values={"#pref-transition-mode":p.mode,"#pref-ram-budget-mib":String(p.ramBudgetMiB),"#pref-episode-cap-mib":String(p.episodeCapMiB),
    "#pref-a-preload-next":String(p.schemeA.next),"#pref-a-retain-previous":String(p.schemeA.previous),"#pref-a-buffer-ahead":String(p.schemeA.ahead),"#pref-a-back-buffer":String(p.schemeA.back),"#pref-a-startup-gops":String(p.schemeA.gops),
    "#pref-b-preload-next":String(p.schemeB.next),"#pref-b-retain-previous":String(p.schemeB.previous),"#pref-b-buffer-ahead":String(p.schemeB.ahead),"#pref-b-back-buffer":String(p.schemeB.back),"#pref-b-startup-gops":String(p.schemeB.gops)};
    Object.entries(values).forEach(([s,v])=>{const e=$(s);if(e)e.value=v;});const full=$("#pref-full-episode-preload");if(full)full.checked=p.fullEpisodePreload;updateTransitionSettingsVisibility();void updateEpisodeCacheStatus();}
  function saveTransitionPrefs(){transitionPrefs=readTransitionForm();try{localStorage.setItem(EPISODE_TRANSITION_STORAGE_KEY,JSON.stringify(transitionPrefs));}catch(_){}
    updateTransitionSettingsVisibility();abortEpisodePreloads();standbyArmedForRequestId=0;proxyPrewarmArmedForRequestId=0;void stopRouteBStandby();void getEpisodeCache().then(m=>{m.configure({ramBudgetMiB:transitionPrefs.ramBudgetMiB,episodeLimitMiB:transitionPrefs.episodeCapMiB});return updateEpisodeCacheStatus();}).catch(()=>{});
    const p=state.playback;if(p.index>=0&&(p.activeBackend||getPlaybackBackend())==="route-b")void scheduleEpisodePreloads(p.index,p.requestId);
    showToast("本机 RAM 与切集方案已保存");}
  async function updateEpisodeCacheStatus(){const el=$("#browser-cache-status");if(!el)return;if(getPlaybackBackend()!=="route-b"){el.textContent="当前为 N1 兼容代理路线：方案 A 在片尾预热 N1 解析/CENC 布局，方案 B 在片尾预载下一集首帧；浏览器整集 RAM 缓存仅用于 Route B。";return;}
    try{const m=await getEpisodeCache(),s=m.stats();el.textContent="剧集 RAM："+formatBytes(s.usedBytes)+" / "+s.budgetMiB+" MiB；完整缓存 "+s.episodeCount+" 集；单集上限 "+s.episodeCapMiB+" MiB；正在预热 "+s.inFlight+" 集。";
    }catch(_){el.textContent="RAM 缓存未初始化；Route B 仍可使用普通 Range 流播放。"}}
  function routeBMediaCandidates(info){return [info&&info.src].concat(Array.isArray(info&&info.backup_sources)?info.backup_sources:[]).map(raw=>{try{const u=new URL(String(raw||""),window.location.origin);if(u.protocol!=="https:"||u.origin===window.location.origin||u.username||u.password)return null;return u;}catch(_){return null;}}).filter((u,i,a)=>u&&a.findIndex(x=>x.href===u.href)===i);}
  async function getRouteBMaterial(ep,quality,signal){const q=new URLSearchParams({quality:String(quality||"best"),transport:"route-b"});return request("/api/v1/play/"+encodeURIComponent(ep.id)+"?"+q.toString(),signal?{signal}:{});}
  async function preloadEpisodeBody(ep,quality,info,signal){if(!transitionPrefs.fullEpisodePreload||getPlaybackBackend()!=="route-b"||!info||!info.protected||!ep||!ep.id)return {ok:false,reason:"preload-unavailable"};
    const urls=routeBMediaCandidates(info);if(!urls.length)return {ok:false,reason:"no-https-source"};const m=await getEpisodeCache(),key=episodeCacheKey(ep,info.quality||quality),result=await m.preload({cacheKey:key,urls:urls.map(u=>u.href),signal});
    recordDebugEvent("playback.episode-cache.preload",result.ok?"info":"debug",{episode_number:Number(ep.number)||null,bytes:Number(result.totalBytes)||0,ok:!!result.ok,reason:String(result.reason||"")},"playback");void updateEpisodeCacheStatus();return result;}
  function abortEpisodePreloads(){
    const controller=preloadAbortController;
    preloadAbortController=null;
    if(controller)try{controller.abort();}catch(_){}
  }
  function proxyPrewarmKey(ep,quality){return String(ep&&ep.id||"")+"|"+String(quality||"best").trim().toLowerCase();}
  function clearProxyPrewarmCache(){
    proxyPrewarmCache.clear();
    for(const entry of proxyPrewarmInFlight.values())try{entry.controller.abort();}catch(_){}
    proxyPrewarmInFlight.clear();
  }
  function cancelProxyPrewarmsExcept(episodeID,quality){
    const keep=String(episodeID||"")+"|"+String(quality||"best").trim().toLowerCase();
    for(const key of proxyPrewarmCache.keys())if(key!==keep)proxyPrewarmCache.delete(key);
    for(const [key,entry] of proxyPrewarmInFlight){
      if(key!==keep){try{entry.controller.abort();}catch(_){}proxyPrewarmInFlight.delete(key);}
    }
  }
  function takeValidProxyPrewarm(ep,quality){
    const key=proxyPrewarmKey(ep,quality),entry=proxyPrewarmCache.get(key);
    if(!entry)return null;
    if(entry.expiresAtMs>0&&entry.expiresAtMs<=Date.now()+60000){proxyPrewarmCache.delete(key);return null;}
    proxyPrewarmCache.delete(key);
    recordDebugEvent("playback.proxy.prewarm-used","info",{episode_number:Number(ep&&ep.number)||null,quality:String(quality||"best")},"playback");
    return entry.info;
  }
  function raceWithAbort(promise,signal){
    if(!signal)return Promise.resolve(promise);
    if(signal.aborted)return Promise.reject(Object.assign(new Error("aborted"),{name:"AbortError"}));
    return new Promise((resolve,reject)=>{
      let settled=false;
      const cleanup=()=>signal.removeEventListener("abort",onAbort);
      const onAbort=()=>{
        if(settled)return;
        settled=true;cleanup();
        reject(Object.assign(new Error("aborted"),{name:"AbortError"}));
      };
      signal.addEventListener("abort",onAbort,{once:true});
      Promise.resolve(promise).then(value=>{
        if(settled)return;
        settled=true;cleanup();resolve(value);
      },error=>{
        if(settled)return;
        settled=true;cleanup();reject(error);
      });
    });
  }
  async function prewarmProxyEpisode(index,quality,requestId,signal){
    const p=state.playback,ep=p.episodes[index];
    if(!ep||!ep.id||ep.playable===false||(signal&&signal.aborted))return null;
    const q=String(quality||"best"),key=proxyPrewarmKey(ep,q);
    const cached=proxyPrewarmCache.get(key);
    if(cached){
      if(cached.expiresAtMs>0&&cached.expiresAtMs<=Date.now()+60000)proxyPrewarmCache.delete(key);
      else return cached.info;
    }
    const existing=proxyPrewarmInFlight.get(key);
    if(existing){
      // A caller can abandon its wait without cancelling the shared request.
      try{return await raceWithAbort(existing.promise,signal);}
      catch(_){return null;}
    }
    const controller=new AbortController();
    const relayAbort=()=>controller.abort();
    if(signal){
      if(signal.aborted)return null;
      signal.addEventListener("abort",relayAbort,{once:true});
    }
    const task=(async()=>{
      const query=new URLSearchParams({quality:q});
      query.set("prewarm","1");
      const info=await request("/api/v1/play/"+encodeURIComponent(ep.id)+"?"+query.toString(),{signal:controller.signal});
      const current=state.playback.episodes[state.playback.index];
      if(controller.signal.aborted||(requestId!==state.playback.requestId&&String(current&&current.id||"")!==String(ep.id)))return null;
      const expiresAtMs=parseStandbyExpiryMs(info);
      if(proxyPrewarmCache.size>=6){
        const oldest=proxyPrewarmCache.keys().next().value;
        if(oldest)proxyPrewarmCache.delete(oldest);
      }
      if(info&&info.src){
        proxyPrewarmCache.set(key,{info,episodeID:String(ep.id),expiresAtMs});
      }
      recordDebugEvent("playback.proxy.prewarm-ready","info",{episode_number:Number(ep.number)||index+1,quality:info&&info.quality||q},"playback");
      return info;
    })().catch(e=>{
      if(!controller.signal.aborted&&(!e||e.name!=="AbortError"))recordDebugEvent("playback.proxy.prewarm-failed","debug",{
        episode_number:Number(ep.number)||index+1,error:String(e&&e.message||e)
      },"playback");
      return null;
    }).finally(()=>{
      const latest=proxyPrewarmInFlight.get(key);
      if(latest&&latest.promise===task)proxyPrewarmInFlight.delete(key);
      if(signal)signal.removeEventListener("abort",relayAbort);
    });
    proxyPrewarmInFlight.set(key,{promise:task,controller,episodeID:String(ep.id),requestId});
    try{return await raceWithAbort(task,signal);}
    catch(_){return null;}
  }
  function resetStandbyToStart(video){
    if(!video)return;
    let target=0;
    try{
      if(video.buffered&&video.buffered.length>0){
        const start=Number(video.buffered.start(0));
        if(Number.isFinite(start)&&start>0&&start<1.5)target=start;
      }
    }catch(_){}
    try{if(Math.abs((Number(video.currentTime)||0)-target)>0.05)video.currentTime=target;}catch(_){}
  }
  function waitWarmVideoFirstFrame(video,signal,timeoutMs,pokeMutedPlay){
    if(video&&video.readyState>=2){
      try{video.pause();}catch(_){}
      resetStandbyToStart(video);
      return Promise.resolve();
    }
    return new Promise((resolve,reject)=>{
      let timer=0,pokeTimer=0,settled=false;
      const cleanup=()=>{
        if(timer)window.clearTimeout(timer);
        if(pokeTimer)window.clearTimeout(pokeTimer);
        if(typeof video.removeEventListener==="function"){
          video.removeEventListener("loadeddata",onReady);
          video.removeEventListener("canplay",onReady);
          video.removeEventListener("playing",onPlaying);
          video.removeEventListener("error",onError);
        }
        if(signal)signal.removeEventListener("abort",onAbort);
      };
      const finish=(error)=>{
        if(settled)return;
        settled=true;cleanup();
        if(error)reject(error);
        else{
          try{video.pause();}catch(_){}
          resetStandbyToStart(video);
          resolve();
        }
      };
      const onReady=()=>{if(video.readyState>=2)finish();};
      const onPlaying=()=>{
        // The fallback play poke is permitted only for proxy streams on mobile;
        // any emitted frame is immediately stopped and rewound while still hidden.
        if(video.id!=="web-player"){
          try{video.pause();}catch(_){}
          resetStandbyToStart(video);
          if(video.readyState>=2)finish();
        }
      };
      const onError=()=>finish(new Error("下一集首帧预加载失败"));
      const onAbort=()=>finish(Object.assign(new Error("aborted"),{name:"AbortError"}));
      video.addEventListener("loadeddata",onReady);
      video.addEventListener("canplay",onReady);
      video.addEventListener("playing",onPlaying);
      video.addEventListener("error",onError);
      if(signal){
        if(signal.aborted){onAbort();return;}
        signal.addEventListener("abort",onAbort,{once:true});
      }
      if(pokeMutedPlay&&/Android|iPhone|iPad|iPod/i.test(String(navigator.userAgent||""))){
        pokeTimer=window.setTimeout(()=>{
          if(settled||(signal&&signal.aborted)||video.id==="web-player"||video.readyState>=2)return;
          try{
            const playResult=video.play();
            if(playResult&&typeof playResult.then==="function"){
              playResult.then(()=>{
                if(video.id!=="web-player"){
                  try{video.pause();}catch(_){}
                  resetStandbyToStart(video);
                  if(video.readyState>=2)finish();
                }
              }).catch(()=>{});
            }
          }catch(_){}
        },1500);
      }
      timer=window.setTimeout(()=>finish(new Error("下一集首帧预加载超时")),timeoutMs||15000);
    });
  }
  function canUseDualVideoSwap(video){
    return !!video&&!isPlayerSystemFullscreen($("#playback-panel"),video)&&!isPictureInPictureActive(video);
  }
  async function warmEpisodeBody(index,quality,signal){
    const ep=state.playback.episodes[index];
    if(!ep||!ep.id||ep.playable===false||!transitionPrefs.fullEpisodePreload||
       (state.playback.activeBackend||getPlaybackBackend())!=="route-b"||(signal&&signal.aborted))return;
    let info=null;
    try{
      const m=await getEpisodeCache();
      if(m.has(episodeCacheKey(ep,quality))){
        recordDebugEvent("playback.episode-cache.preload-skipped","debug",{episode_number:Number(ep.number)||index+1,reason:"already-cached"},"playback");
        return;
      }
      info=peekRouteBMaterial(ep,quality)||await getRouteBMaterial(ep,quality,signal);
      if(info&&typeof info==="object")cacheRouteBMaterial(ep,quality,info);
      if(signal&&signal.aborted){if(info&&typeof info==="object")info.clear_key_hex="";return;}
      const bodyKey=episodeCacheKey(ep,info&&info.quality||quality);
      if(m.has(bodyKey)){
        if(info&&typeof info==="object")info.clear_key_hex="";
        recordDebugEvent("playback.episode-cache.preload-skipped","debug",{episode_number:Number(ep.number)||index+1,reason:"already-cached"},"playback");
        return;
      }
      // The encrypted body is stored in RAM; PlayInfo remains in the bounded memory-only material cache.
      if(info&&typeof info==="object")info.clear_key_hex="";
      await preloadEpisodeBody(ep,quality,info,signal);
      if(info&&typeof info==="object"){info.src="";if(Array.isArray(info.backup_sources))info.backup_sources=[];}
    }catch(e){
      if(info&&typeof info==="object")info.clear_key_hex="";
      if(e&&e.name==="AbortError")return;
      recordDebugEvent("playback.episode-cache.preload-failed","debug",{
        episode_number:Number(ep.number)||index+1,error:String(e&&e.message||e)
      },"playback");
    }
  }
  async function scheduleEpisodePreloads(index,requestId){
    if(requestId!==state.playback.requestId||(state.playback.activeBackend||getPlaybackBackend())!=="route-b"||
       effectiveTransitionMode()==="default")return;
    abortEpisodePreloads();
    const controller=new AbortController();
    preloadAbortController=controller;
    const m=await getEpisodeCache().catch(()=>null);
    if(!m||controller.signal.aborted||requestId!==state.playback.requestId)return;
    const p=state.playback,opts=effectiveTransitionSettings(),q=p.quality||"best",keep=[];
    for(let i=Math.max(0,index-opts.previous);i<=index;i++){
      const ep=p.episodes[i];if(ep&&ep.id)keep.push(episodeCacheKey(ep,q));
    }
    m.retain(keep);
    const targets=[];
    for(let n=1;n<=opts.next;n++){const next=index+n;if(next>=p.episodes.length)break;targets.push(next);}
    for(let i=Math.max(0,index-opts.previous);i<index;i++)targets.push(i);
    for(const i of targets){
      if(controller.signal.aborted||requestId!==state.playback.requestId)break;
      await warmEpisodeBody(i,q,controller.signal);
    }
    if(transitionPrefs.fullEpisodePreload&&!controller.signal.aborted)recordDebugEvent("playback.episode-cache.schedule","info",{
      mode:effectiveTransitionMode(),nextEpisodes:opts.next,previousEpisodes:opts.previous
    },"playback");
  }
  async function stopRouteBStandby(){
    routeBStandbyGeneration++;
    const controller=routeBStandbyController;
    routeBStandbyController=null;
    if(controller)try{controller.abort();}catch(_){}
    const pending=routeBStandbyPromise;
    routeBStandbyPromise=null;
    if(pending)try{await pending;}catch(_){}
    const session=routeBStandbySession;
    routeBStandbySession=null;
    if(session&&session.session&&typeof session.session.stop==="function")try{await session.session.stop({restoreOriginal:false});}catch(_){}
    const warm=$("#web-player-warm");
    if(warm&&warm.id!=="web-player"){
      try{warm.pause();}catch(_){}
      warm.onerror=null;
      warm.removeAttribute("crossorigin");
      warm.removeAttribute("src");
      warm.preload="none";
      try{warm.load();}catch(_){}
      warm.muted=true;
      warm.setAttribute("aria-hidden","true");
      warm.tabIndex=-1;
    }
  }
  function parseStandbyExpiryMs(info){
    if(!info)return 0;
    const unix=Number(info.expires_at_unix)||0;
    if(unix>0)return unix>1e12?unix:unix*1000;
    const parsed=info.expires_at?Date.parse(info.expires_at):0;
    return Number.isFinite(parsed)?parsed:0;
  }
  async function prepareProxyStandby(index,requestId){
    if(effectiveTransitionMode()!=="b"||!transitionPrefs.schemeB.next)return;
    const p=state.playback,ep=p.episodes[index],backend=p.activeBackend||getPlaybackBackend();
    if(!ep||!ep.id||ep.playable===false||backend!=="proxy"||requestId!==p.requestId)return;
    await stopRouteBStandby();
    if(requestId!==state.playback.requestId)return;
    const generation=routeBStandbyGeneration,controller=new AbortController();
    routeBStandbyController=controller;
    const task=(async()=>{
      const warm=$("#web-player-warm");
      if(!warm||warm.id==="web-player")throw new Error("第二播放器不存在");
      const quality=state.playback.quality||"best";
      const info=await prewarmProxyEpisode(index,quality,requestId,controller.signal);
      if(!info||!info.src||!String(info.src).startsWith("/api/v1/media/"))throw new Error("N1 代理未返回有效的本机媒体会话");
      if(controller.signal.aborted||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId)return;
      proxyPrewarmCache.delete(proxyPrewarmKey(ep,quality));
      warm.muted=true;
      warm.playsInline=true;
      warm.onerror=null;
      warm.removeAttribute("crossorigin");
      warm.preload="auto";
      warm.src=info.src;
      warm.load();
      await waitWarmVideoFirstFrame(warm,controller.signal,15000,true);
      if(controller.signal.aborted||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId)return;
      try{warm.pause();}catch(_){}
      resetStandbyToStart(warm);
      routeBStandbySession={
        backend:"proxy",index,episodeId:String(ep.id),quality:String(info.quality||quality),
        expiresAtMs:parseStandbyExpiryMs(info),info,session:null,video:warm,generation
      };
      recordDebugEvent("playback.proxy.standby-ready","info",{episode_number:ep.number||index+1,first_frame_ready:true},"playback");
    })();
    routeBStandbyPromise=task;
    try{await task;}
    catch(e){
      if(!controller.signal.aborted&&generation===routeBStandbyGeneration)recordDebugEvent("playback.proxy.standby-failed","warn",{
        episode_number:ep.number||index+1,error:String(e&&e.message||e)
      },"playback");
    }finally{
      if(routeBStandbyPromise===task)routeBStandbyPromise=null;
      if(routeBStandbyController===controller)routeBStandbyController=null;
    }
  }
  async function prepareRouteBStandby(index,requestId){
    if((state.playback.activeBackend||getPlaybackBackend())!=="route-b"||
       effectiveTransitionMode()!=="b"||!transitionPrefs.schemeB.next)return;
    const p=state.playback,ep=p.episodes[index],quality=p.quality||"best";
    if(!ep||!ep.id||ep.playable===false||requestId!==p.requestId)return;
    await stopRouteBStandby();
    if(requestId!==state.playback.requestId)return;
    const generation=routeBStandbyGeneration,controller=new AbortController();
    routeBStandbyController=controller;
    let standbyFailed=false,standbyEntry=null;
    const task=(async()=>{
      const opts=transitionPrefs.schemeB,warm=$("#web-player-warm");
      if(!warm||warm.id==="web-player")throw new Error("第二播放器不存在");
      warm.muted=true;
      warm.playsInline=true;
      warm.onerror=null;
      warm.removeAttribute("crossorigin");
      warm.removeAttribute("src");
      warm.preload="auto";
      warm.load();
      const info=peekRouteBMaterial(ep,quality)||await getRouteBMaterial(ep,quality,controller.signal);
      if(controller.signal.aborted||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId)return;
      // An unprotected MP4 is intentionally served through the same-origin proxy.
      if(info&&!info.protected&&String(info.src||"").startsWith("/api/v1/media/")){
        warm.removeAttribute("crossorigin");
        warm.src=info.src;
        warm.load();
        await waitWarmVideoFirstFrame(warm,controller.signal,15000,true);
        if(controller.signal.aborted||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId)return;
        try{warm.pause();}catch(_){}
        resetStandbyToStart(warm);
        routeBStandbySession={
          backend:"proxy",index,episodeId:String(ep.id),quality:String(info.quality||quality),
          expiresAtMs:parseStandbyExpiryMs(info),info,session:null,video:warm,generation
        };
        recordDebugEvent("playback.proxy.standby-ready","info",{episode_number:ep.number||index+1,first_frame_ready:true,clear_stream:true},"playback");
        return;
      }
      if(!info||!info.protected||!/^[a-fA-F0-9]{32}$/.test(String(info.clear_key_hex||""))){
        if(info&&typeof info==="object")info.clear_key_hex="";
        throw new Error("下一集没有可用的 Route B CENC 播放材料");
      }
      if(!cacheRouteBMaterial(ep,quality,info)){
        info.clear_key_hex="";
        throw new Error("下一集 Route B 播放材料有效期不足 60 秒或缺少有效的 expires_at_unix");
      }
      const urls=routeBMediaCandidates(info);
      if(!urls.length){info.clear_key_hex="";throw new Error("下一集没有可用的 HTTPS Range 地址");}
      let key=String(info.clear_key_hex);
      // Remove the key from the response object before any more asynchronous work.
      info.clear_key_hex="";
      warm.crossOrigin="anonymous";
      const route=await import("/assets/route-b.js?v=0.1.57");
      const cacheKey=episodeCacheKey(ep,info.quality||quality);
      let failure="下一集首帧预热失败",ready=null;
      try{
        for(const url of urls){
          if(controller.signal.aborted||generation!==routeBStandbyGeneration)break;
          try{
            const session=await route.runRouteBContinuous(warm,{
              url:url.href,keyHex:key,episodeNumber:ep.number||index+1,episodeId:ep.id,cacheKey,
              mediaHost:url.hostname,codec:String(info.codec||""),expiresAt:Number(info.expires_at_unix)||0
            },event=>{
              if(!event||!event.event)return;
              const failed=event.event==="playback.cenc.route-b.continuous.failed";
              if(failed){
                standbyFailed=true;
                if(standbyEntry)standbyEntry.failed=true;
              }
              const promoted=!!(standbyEntry&&standbyEntry.promoted);
              recordDebugEvent(event.event,event.level||(failed?"error":"info"),{
                episode_number:ep.number||index+1,standby:!promoted,promoted,media_host:url.hostname,
                detail:event.detail||{}
              },"playback");
              if(!failed)return;
              if(generation!==routeBStandbyGeneration||(!promoted&&requestId!==state.playback.requestId))return;
              if(promoted){
                const active=state.playback;
                if(!standbyEntry.fallbackStarted&&active.index===index&&active.activeBackend==="route-b"&&
                   String(active.episodes[active.index]&&active.episodes[active.index].id||"")===String(ep.id)){
                  standbyEntry.fallbackStarted=true;
                  const current=$("#web-player");
                  recordDebugEvent("playback.route-b.promoted-standby-fallback","error",{
                    episode_number:ep.number||index+1,reason:String(event.detail&&event.detail.failureClass||"Route B standby failed"),
                    current_time:Number(current&&current.currentTime)||0
                  },"playback");
                  void startPlayback(index,active.quality||quality,Math.max(0,Number(current&&current.currentTime)||0),true);
                }
                return;
              }
              if(routeBStandbySession===standbyEntry)routeBStandbySession=null;
              dropRouteBMaterial(ep,quality);
              if(!controller.signal.aborted)controller.abort();
              if(standbyEntry&&standbyEntry.session&&typeof standbyEntry.session.stop==="function"){
                void standbyEntry.session.stop({restoreOriginal:false});
              }
              if(warm&&warm.id!=="web-player"){
                try{warm.pause();}catch(_){}
                warm.onerror=null;
                warm.removeAttribute("crossorigin");
                warm.removeAttribute("src");
                warm.preload="none";
                try{warm.load();}catch(_){}
                warm.muted=true;
                warm.setAttribute("aria-hidden","true");
                warm.tabIndex=-1;
              }
            },{
              startTime:0,signal:controller.signal,allowConcurrent:true,startupGopCount:opts.gops,
              bufferAheadSeconds:opts.ahead,backBufferSeconds:opts.back
            });
            if(controller.signal.aborted||standbyFailed||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId){
              await session.stop({restoreOriginal:false});
              return;
            }
            ready=session;
            break;
          }catch(e){
            failure=String(e&&e.message||e||failure);
            if(controller.signal.aborted||standbyFailed)return;
          }
        }
        if(!ready)throw new Error(failure);
        await waitWarmVideoFirstFrame(warm,controller.signal,15000,false);
        if(controller.signal.aborted||standbyFailed||generation!==routeBStandbyGeneration||requestId!==state.playback.requestId){
          await ready.stop({restoreOriginal:false});
          return;
        }
        try{warm.pause();}catch(_){}
        resetStandbyToStart(warm);
        const safeInfo=Object.assign({},info,{clear_key_hex:"",src:"",backup_sources:[]});
        info.src="";
        if(Array.isArray(info.backup_sources))info.backup_sources=[];
        standbyEntry={
          backend:"route-b",index,episodeId:String(ep.id),quality:String(info.quality||quality),
          expiresAtMs:parseStandbyExpiryMs(info),info:safeInfo,session:ready,video:warm,generation,
          failed:false,promoted:false,fallbackStarted:false
        };
        routeBStandbySession=standbyEntry;
        recordDebugEvent("playback.route-b.standby-ready","info",{
          episode_number:ep.number||index+1,first_frame_ready:warm.readyState>=2
        },"playback");
      }finally{
        key="";
      }
    })();
    routeBStandbyPromise=task;
    try{await task;}
    catch(e){
      if(generation===routeBStandbyGeneration&&(!standbyEntry||!standbyEntry.promoted)){
        if(routeBStandbySession===standbyEntry)routeBStandbySession=null;
        dropRouteBMaterial(ep,quality);
        if(!controller.signal.aborted)controller.abort();
        const warm=$("#web-player-warm");
        if(warm&&warm.id!=="web-player"){
          try{warm.pause();}catch(_){}
          warm.onerror=null;
          warm.removeAttribute("crossorigin");
          warm.removeAttribute("src");
          warm.preload="none";
          try{warm.load();}catch(_){}
          warm.muted=true;
          warm.setAttribute("aria-hidden","true");
          warm.tabIndex=-1;
        }
      }
      if(!controller.signal.aborted&&generation===routeBStandbyGeneration)recordDebugEvent("playback.route-b.standby-failed","warn",{
        episode_number:ep.number||index+1,error:String(e&&e.message||e)
      },"playback");
    }finally{
      if(routeBStandbyPromise===task)routeBStandbyPromise=null;
      if(routeBStandbyController===controller)routeBStandbyController=null;
    }
  }
  function remainingWallSeconds(video){
    if(!video||!Number.isFinite(video.duration)||video.duration<=0)return Infinity;
    const current=Math.max(0,Number(video.currentTime)||0),rate=Math.max(0.25,Math.min(4,Number(video.playbackRate)||1));
    return Math.max(0,(video.duration-current)/rate);
  }
  function maybeScheduleNearEndPrewarm(video){
    if(!video||video.id!=="web-player"||video.paused||video.ended)return;
    const p=state.playback;
    if(p.index<0||!playbackPrefs.autoplayNext)return;
    const mode=effectiveTransitionMode();
    if(mode==="default")return;
    const nextIndex=findPlayableEpisode(p.index,1);
    if(nextIndex<0)return;
    const remaining=remainingWallSeconds(video);
    if(!Number.isFinite(remaining))return;
    const backend=p.activeBackend||getPlaybackBackend();
    if(backend==="proxy"&&remaining<=PROXY_PREWARM_LEAD_SECONDS&&proxyPrewarmArmedForRequestId!==p.requestId){
      proxyPrewarmArmedForRequestId=p.requestId;
      void prewarmProxyEpisode(nextIndex,p.quality||"best",p.requestId);
    }
    const current=Math.max(0,Number(video.currentTime)||0),duration=Number(video.duration)||0;
    const standbyEligible=duration>0&&current>=Math.max(3,duration*0.5);
    if(mode==="b"&&standbyEligible&&transitionPrefs.schemeB.next>0&&remaining<=STANDBY_LEAD_SECONDS&&
       standbyArmedForRequestId!==p.requestId&&canUseDualVideoSwap(video)){
      standbyArmedForRequestId=p.requestId;
      if(backend==="route-b")void prepareRouteBStandby(nextIndex,p.requestId);
      else if(backend==="proxy")void prepareProxyStandby(nextIndex,p.requestId);
    }
  }
  async function promoteRouteBStandby(index){
    const session=routeBStandbySession,p=state.playback,ep=p.episodes[index];
    if(!session||session.failed||!ep||session.index!==index||session.generation!==routeBStandbyGeneration)return false;
    if(session.episodeId&&String(ep.id)!==session.episodeId)return false;
    if(session.expiresAtMs>0&&session.expiresAtMs<=Date.now()+30000){
      await stopRouteBStandby();
      return false;
    }
    const dialog=$("#detail-dialog"),old=$("#web-player"),next=session.video;
    if(!dialog||!dialog.open||!old||!next||next.id==="web-player"||!canUseDualVideoSwap(old))return false;
    if(session.backend==="route-b"&&(!session.session||typeof session.session.stop!=="function"))return false;
    if(!next.readyState||next.readyState<2){await stopRouteBStandby();return false;}
    const expectedRequestId=p.requestId,expectedSeriesId=p.seriesId,expectedEpisodeId=String(ep.id),generation=session.generation;
    routeBStandbySession=null;
    routeBStandbyController=null;
    const previousDisposer=routeBPlaybackDisposer;
    routeBPlaybackDisposer=null;
    if(previousDisposer)try{await previousDisposer();}catch(_){}
    const stillCurrent=()=>{
      const current=p.episodes[index];
      return dialog.open&&p.requestId===expectedRequestId&&p.seriesId===expectedSeriesId&&
        String(current&&current.id||"")===expectedEpisodeId&&generation===routeBStandbyGeneration&&
        !session.failed&&!(session.expiresAtMs>0&&session.expiresAtMs<=Date.now()+30000);
    };
    if(!stillCurrent()){
      if(session.session&&typeof session.session.stop==="function")try{await session.session.stop({restoreOriginal:false});}catch(_){}
      try{next.pause();next.removeAttribute("src");next.load();next.muted=true;next.setAttribute("aria-hidden","true");next.tabIndex=-1;}catch(_){}
      return false;
    }
    try{old.pause();}catch(_){}
    old.onerror=null;
    old.removeAttribute("crossorigin");
    old.removeAttribute("src");
    old.preload="none";
    old.classList.add("player-warm-video");
    old.setAttribute("aria-hidden","true");
    old.tabIndex=-1;
    try{old.load();}catch(_){}
    next.classList.remove("player-warm-video");
    next.removeAttribute("aria-hidden");
    next.removeAttribute("tabindex");
    next.onerror=null;
    old.id="web-player-retired";
    next.id="web-player";
    old.id="web-player-warm";
    old.muted=true;
    resetStandbyToStart(next);
    next.muted=false;
    next.playbackRate=state.playback.speed||1;
    if(session.backend==="route-b"&&session.session){
      if(typeof session.session.promote==="function")session.session.promote();
      routeBPlaybackDisposer=()=>session.session.stop({restoreOriginal:false});
    }
    p.index=index;
    p.requestId++;
    standbyArmedForRequestId=0;
    proxyPrewarmArmedForRequestId=0;
    abortEpisodePreloads();
    p.quality=session.quality;
    p.activeBackend=session.backend;
    session.promoted=true;
    dropRouteBMaterial(ep,session.quality);
    saveLastEpisode(p.seriesId,ep.number||index+1);
    if(String(window.location.hash||"").startsWith("#/series/"))setWatchRoute(p.seriesId,ep.number||index+1,true);
    renderEpisodeRanges(p.episodes,index);
    updateMediaSessionMetadata();
    setMediaSessionPlaybackState("paused");
    const caption=$("#player-caption"),status=$("#playback-status"),quality=$("#player-quality");
    if(caption)caption.textContent=p.seriesTitle+" · 第 "+(ep.number||index+1)+" 集";
    if(quality&&Array.isArray(session.info&&session.info.available_qualities)){
      quality.innerHTML=session.info.available_qualities.map(item=>'<option value="'+escapeHTML(item.label)+'">'+escapeHTML(item.label)+(item.codec?" · "+escapeHTML(item.codec):"")+'</option>').join("");
      if(!quality.options.length)quality.innerHTML='<option value="best">自动</option>';
      quality.value=p.quality;
    }
    if(status)status.textContent=session.backend==="route-b"?"方案 B 已完成 Route B 双播放器首帧交接。":"方案 B 已完成 N1 代理双播放器首帧交接。";
    try{await next.play();syncPlaybackStatus("正在播放");}
    catch(_){if(status)status.textContent="下一集首帧已就绪，请点击播放键继续。";}
    updateEpisodeButtons();
    if(p.activeBackend==="route-b")void scheduleEpisodePreloads(index,p.requestId);
    return true;
  }

  function fillLocalPreferencesForm() {
    const backend = $("#playback-backend");
    const quality = $("#pref-quality");
    const speed = $("#pref-speed");
    const autoplay = $("#pref-autoplay-next");
    if (backend) backend.value = getPlaybackBackend();
    if (quality) quality.value = playbackPrefs.quality;
    if (speed) speed.value = String(playbackPrefs.speed);
    if (autoplay) autoplay.checked = playbackPrefs.autoplayNext;
    fillTransitionForm();
  }

  async function stopRouteBPlayback() {
    if (routeBStartupAbortController) {
      routeBStartupAbortController.abort();
      routeBStartupAbortController = null;
    }
    const pending = routeBStartupPromise;
    routeBStartupPromise = null;
    if (pending) {
      try { await pending; } catch (_) {}
    }
    const disposer = routeBPlaybackDisposer;
    routeBPlaybackDisposer = null;
    if (disposer) {
      try { await disposer(); } catch (_) {}
    }
  }
  function todayDateKey() {
    const now = new Date();
    return String(now.getFullYear()) + String(now.getMonth() + 1).padStart(2, "0") + String(now.getDate()).padStart(2, "0");
  }

  const state = {
    view: "discover",
    cursor: "",
    hasMore: false,
    busy: false,
    items: [],
    pageCount: 0,
    discoverChannel: "推荐",
    searchType: "all",
    rankContent: "all",
    rankBoard: "",
    rankContents: [],
    newDate: todayDateKey(),
    newDates: [],
    favorites: loadFavorites(),
    toastTimer: 0,
    listController: null,
    viewCache: Object.create(null),
    activeViewKey: "",
    loadSequence: 0,
    autoLoadScheduled: false,
    detailRequestId: 0,
    playback: {seriesId:"",seriesTitle:"",seriesCover:"",seriesArtworkDataURL:"",episodes:[],index:-1,quality:playbackPrefs.quality,speed:playbackPrefs.speed,requestId:0,temporaryBoost:false}
  };

  const navLabels = {
    discover: ["为你精选", "发现好剧", "从这里开始，找到下一部喜欢的故事。"],
    rank: ["人气风向", "排行榜", "看看大家最近都在追什么。"],
    new: ["每日上新", "新剧上线", "最近更新的短剧与新鲜故事。"],
    hot: ["正在热议", "热搜榜", "看看当下大家都在搜什么。"],
    mine: ["留住喜欢", "我的收藏", "收藏的故事都在这里。"],
    search: ["搜索结果", "找到这些", "换个关键词，发现更多好故事。"]
  };

  function escapeHTML(value) {
    return String(value == null ? "" : value).replace(/[&<>"']/g, function (ch) {
      return {"&":"&amp;","<":"&lt;",">":"&gt;",'"':"&quot;","'":"&#39;"}[ch];
    });
  }

  function safeImage(value) {
    const url = String(value || "");
    return /^\/api\/v1\/images\/[a-f0-9]{32}$/i.test(url) ? url : "";
  }

  function loadFavorites() {
    try {
      const parsed = JSON.parse(localStorage.getItem("beixiaoguo.favorites") || "[]");
      return Array.isArray(parsed) ? parsed : [];
    } catch (_) {
      return [];
    }
  }

  function saveFavorites() {
    try {
      localStorage.setItem("beixiaoguo.favorites", JSON.stringify(state.favorites));
    } catch (_) {
      showToast("浏览器存储空间不可用，收藏未能保存");
    }
  }

  function setPlaybackActivity(playing) {
    const payload = JSON.stringify({client_id:playbackClientId,playing:!!playing});
    try {
      fetch("/api/v1/playback/activity", {
        method:"POST",
        headers:{"Content-Type":"application/json"},
        body:payload,
        keepalive:!playing
      }).catch(() => {});
    } catch (_) {}
    window.clearInterval(playbackHeartbeatTimer);
    playbackHeartbeatTimer = 0;
    if (playing) {
      playbackHeartbeatTimer = window.setInterval(() => {
        fetch("/api/v1/playback/activity", {
          method:"POST",
          headers:{"Content-Type":"application/json"},
          body:payload
        }).catch(() => {});
      }, 15000);
    }
  }

  function showToast(message) {
    const el = $("#toast");
    if (!el) return;
    el.textContent = message;
    el.dataset.toastOpen = "1";
    if (typeof el.showPopover === "function") {
      try {
        if (!el.matches(":popover-open")) el.showPopover();
      } catch (_) {}
    } else {
      // Older Safari versions do not implement Popover. Place fallback inside
      // the active dialog, where it is not hidden by the modal top layer.
      const activeDialog = document.querySelector("dialog[open]");
      if (activeDialog && typeof activeDialog.appendChild === "function" && el.parentElement !== activeDialog) {
        activeDialog.appendChild(el);
      } else if (!activeDialog && document.body && typeof document.body.appendChild === "function" && el.parentElement !== document.body) {
        document.body.appendChild(el);
      }
      el.dataset.fallbackOpen = "1";
    }
    el.classList.add("show");
    window.clearTimeout(state.toastTimer);
    state.toastTimer = window.setTimeout(() => {
      el.classList.remove("show");
      delete el.dataset.toastOpen;
      if (typeof el.hidePopover === "function") {
        try { el.hidePopover(); } catch (_) {}
      } else {
        delete el.dataset.fallbackOpen;
      }
    }, 2600);
  }

  async function request(path, options) {
    options=options||{};
    const headers=Object.assign({"Accept":"application/json"},options.headers||{}),method=String(options.method||"GET").toUpperCase();
    for(let attempt=0;attempt<2;attempt++){
      if(options.signal&&options.signal.aborted){const aborted=new Error("request aborted");aborted.name="AbortError";throw aborted;}
      const started=Date.now();let response;
      try{response=await fetch(path,Object.assign({},options,{headers}));}
      catch(e){recordDebugEvent("network.fetch-failed","error",{method,path:debugPath(path),duration_ms:Date.now()-started,error:String(e&&e.message||e)},"network");throw e;}
      let payload;
      try{payload=await response.json();}
      catch(e){recordDebugEvent("network.invalid-json","error",{method,path:debugPath(path),status:response.status,error:String(e&&e.message||e)},"network");throw new Error("服务端返回无效 JSON（HTTP "+response.status+"）");}
      recordDebugEvent("network.response",response.ok?"info":"error",{method,path:debugPath(path),status:response.status,duration_ms:Date.now()-started,content_type:response.headers.get("content-type")||"",retry_after:response.headers.get("retry-after")||"",error_code:payload&&payload.error?payload.error.code||"":""},"network");
      if(response.ok)return payload;
      const err=payload&&payload.error?payload.error:{};
      if(err.code==="REQUEST_QUEUE_FULL"&&attempt===0){const wait=Number(response.headers.get("Retry-After"))||2;await new Promise((resolve)=>window.setTimeout(resolve,Math.min(5,wait)*1000));continue;}
      throw new Error(err.message||("HTTP "+response.status));
    }
    throw new Error("片库请求繁忙，请稍后重试");
  }

  function normalize(item) {
    return {
      id: item.id || item.series_id || item.seriesId || item.actor_id || item.actorId || "",
      title: item.title || item.name || "未命名短剧",
      cover_url: item.cover_url || item.coverUrl || "",
      description: item.description || "",
      episode_count: item.episode_count || item.episodeCount || 0,
      heat: item.heat || item.search_score || item.score || "",
      tag: item.tag || "",
      raw: item
    };
  }

  function setHeading(view) {
    const labels = navLabels[view] || navLabels.discover;
    $("#section-kicker").textContent = labels[0];
    $("#section-title").textContent = labels[1];
    $("#section-subtitle").textContent = labels[2];
    document.querySelectorAll(".nav-item").forEach((button) => {
      button.classList.toggle("active", button.dataset.view === view);
    });
    $("#welcome").hidden = view !== "discover";
  }

  function formatBytes(value) {
    const bytes = Number(value) || 0;
    if (bytes < 1024) return bytes + " B";
    if (bytes < 1024 * 1024) return (bytes / 1024).toFixed(1) + " KiB";
    if (bytes < 1024 * 1024 * 1024) return (bytes / 1024 / 1024).toFixed(1) + " MiB";
    return (bytes / 1024 / 1024 / 1024).toFixed(2) + " GiB";
  }

  const DEBUG_EVENT_LIMIT = 400;
  const debugState = {enabled:false, tab:"overview", events:[], images:new Map(), server:null, renderID:0};

  function debugPath(value) {
    try {
      const base=(window.location&&window.location.origin)||"http://127.0.0.1";
      const u=new URL(String(value||""),base);
      let path=u.pathname||"/";
      if(path.startsWith("/api/v1/images/")) path="/api/v1/images/:token";
      else if(path.startsWith("/api/v1/media/")) path="/api/v1/media/:token";
      else if(path.startsWith("/api/v1/play/")) path="/api/v1/play/:episodeID";
      else if(path.startsWith("/api/v1/series/")) {
        const rest=path.slice("/api/v1/series/".length), slash=rest.indexOf("/");
        path="/api/v1/series/:id"+(slash>=0?rest.slice(slash):"");
      }
      return u.origin!==base ? u.origin+"/…" : path;
    } catch (_) { return String(value||"").split("?")[0].slice(0,180); }
  }

  function debugRedact(value,key,depth) {
    key=String(key||""); depth=Number(depth)||0;
    if(/clear.?key|content.?key|authorization|cookie|signature|password|secret|token/i.test(key)) return "[REDACTED]";
    if(depth>7) return "[DEPTH_LIMIT]";
    if(value==null||typeof value==="boolean"||typeof value==="number") return value;
    if(typeof value==="string") {
      let s=value.replace(/https?:\/\/[^\s"'<>]+/gi,(raw)=>debugPath(raw));
      return s.length>600?s.slice(0,600)+"…":s;
    }
    if(Array.isArray(value)) return value.slice(0,300).map((v)=>debugRedact(v,"",depth+1));
    if(typeof value==="object") { const o={}; Object.entries(value).slice(0,120).forEach(([k,v])=>o[k]=debugRedact(v,k,depth+1)); return o; }
    return String(value);
  }

  let debugRenderDebounce = 0;

  function recordDebugEvent(event,level,detail,category) {
    if(!debugState.enabled) return;
    debugState.events.unshift({at:new Date().toISOString(),category:category||(/image/i.test(event)?"images":/route-b|playback|cenc|mse|video/i.test(event)?"playback":/request|network|http/i.test(event)?"network":"ui"),event:String(event||"event"),level:level||"info",detail:debugRedact(detail||{},"",0)});
    if(debugState.events.length>DEBUG_EVENT_LIMIT) debugState.events.length=DEBUG_EVENT_LIMIT;
    const drawer=$("#debug-drawer");
    if(drawer && !drawer.hidden && !debugRenderDebounce) {
      debugRenderDebounce=window.setTimeout(() => {
        debugRenderDebounce=0;
        // Background events redraw locally only; server diagnostics are fetched on demand.
        void renderDebugPanel(false);
      }, 450);
    }
  }

  function applyDebugMode(enabled, syncInput) {
    debugState.enabled=!!enabled;
    if($("#debug-toggle-button")) $("#debug-toggle-button").hidden=!debugState.enabled;
    if($("#watch-debug-button")) $("#watch-debug-button").hidden=!debugState.enabled;
    const settingsDialog=$("#settings-dialog");
    const shouldSyncInput=syncInput===true || !settingsDialog || !settingsDialog.open;
    if(shouldSyncInput && $("#debug-mode-enabled")) $("#debug-mode-enabled").checked=debugState.enabled;
    if(document.body&&document.body.classList) document.body.classList.toggle("debug-enabled",debugState.enabled);
    if(!debugState.enabled) {
      debugState.events=[];
      debugState.images.clear();
      debugState.server=null;
      closeDebugDrawer();
    }
    if($("#debug-summary")) $("#debug-summary").textContent=debugState.enabled?"已启用 · RAM 环形日志 · 脱敏":"Debug 已关闭";
  }

  function browserSnapshot() {
    const nav=window.navigator||{},video=$("#web-player");
    const ranges=(r)=>{const out=[];try{for(let i=0;i<r.length&&i<30;i++)out.push([Number(r.start(i).toFixed(3)),Number(r.end(i).toFixed(3))]);}catch(_){}return out;};
    const connection=nav.connection||nav.mozConnection||nav.webkitConnection||{};
    return debugRedact({
      captured_at:new Date().toISOString(),version:document.querySelector(".footer b")?.textContent||"unknown",
      page:debugPath(window.location&&window.location.href||"/"),
      browser:{user_agent:nav.userAgent||"",platform:nav.platform||"",language:nav.language||"",standalone:isStandaloneApp()},
      device:{hardware_concurrency:nav.hardwareConcurrency||null,device_memory_gib:nav.deviceMemory||null,max_touch_points:nav.maxTouchPoints||0},
      network:{effective_type:connection.effectiveType||"",rtt_ms:connection.rtt||null,downlink_mbps:connection.downlink||null,save_data:!!connection.saveData},
      viewport:{width:window.innerWidth||null,height:window.innerHeight||null,dpr:window.devicePixelRatio||1},
      playback:video?{series_id:state.playback.seriesId||"",series_title:state.playback.seriesTitle||"",episode_index:state.playback.index,episode_number:state.playback.episodes[state.playback.index]?.number||state.playback.index+1,backend:state.playback.activeBackend||getPlaybackBackend(),quality:state.playback.quality,speed:state.playback.speed,source:debugPath(video.currentSrc||video.src||""),paused:!!video.paused,ended:!!video.ended,current_time:Number((video.currentTime||0).toFixed(3)),duration:Number.isFinite(video.duration)?Number(video.duration.toFixed(3)):null,ready_state:video.readyState,network_state:video.networkState,media_error_code:video.error?.code||0,media_error_message:video.error?.message||"",video_width:video.videoWidth||0,video_height:video.videoHeight||0,playback_rate:video.playbackRate||1,buffered:ranges(video.buffered),cross_origin:video.crossOrigin||""}:null
    },"",0);
  }

  async function fetchDebugServerReport() {
    const response=await fetch("/api/v1/debug/report?limit=300",{cache:"no-store",headers:{"Accept":"application/json"}});
    const data=await response.json();
    if(!response.ok) throw new Error(data?.error?.message||("HTTP "+response.status));
    debugState.server=data;
    return data;
  }

  function buildDebugReport(markdown) {
    const report=debugRedact({generated_at:new Date().toISOString(),browser:browserSnapshot(),local_events:debugState.events.slice(0,DEBUG_EVENT_LIMIT),image_failures:Array.from(debugState.images.values()).slice(-250),server_report:debugState.server},"",0);
    if(!markdown) return JSON.stringify(report,null,2);
    return ["# 贝小果 Debug 诊断报告","","生成时间："+report.generated_at,"","## 浏览器 / 播放器","",JSON.stringify(report.browser,null,2),"","## 图片失败",JSON.stringify(report.image_failures,null,2),"","## 前端事件",JSON.stringify(report.local_events,null,2),"","## N1 服务端",JSON.stringify(report.server_report,null,2)].join("\n");
  }

  async function renderDebugPanel(refreshServer) {
    const output=$("#debug-output"); if(!output||!debugState.enabled)return;
    const id=++debugState.renderID,tab=debugState.tab;
    if($("#debug-summary"))$("#debug-summary").textContent="前端事件 "+debugState.events.length+" · 图片失败 "+debugState.images.size;
    if(refreshServer!==false && (tab==="overview"||tab==="server"||tab==="images")) {
      try { await fetchDebugServerReport(); }
      catch(e) { debugState.server={error:String(e&&e.message||e)}; }
    }
    if(id!==debugState.renderID||$("#debug-drawer").hidden)return;
    let value;
    if(tab==="overview")value={browser:browserSnapshot(),recent_events:debugState.events.slice(0,80),recent_image_failures:Array.from(debugState.images.values()).slice(-25),server:debugState.server};
    else if(tab==="playback")value={playback:browserSnapshot().playback,events:debugState.events.filter(e=>e.category==="playback").slice(0,300)};
    else if(tab==="network")value={events:debugState.events.filter(e=>e.category==="network").slice(0,300)};
    else if(tab==="images")value={local_failures:Array.from(debugState.images.values()).slice(-250),server_image_events:debugState.server?.image_events||[],stats:debugState.server?.images||{}};
    else if(tab==="browser")value=browserSnapshot(); else value=debugState.server||{error:"尚无服务端报告"};
    output.textContent=JSON.stringify(debugRedact(value,"",0),null,2);
  }

  function openDebugDrawer(tab) {
    if(!debugState.enabled){showToast("请先在设置中启用 Debug 诊断模式");return;}
    if(tab)debugState.tab=tab;
    const drawer=$("#debug-drawer");
    drawer.hidden=false;
    if(typeof drawer.showModal==="function"&&!drawer.open) drawer.showModal();
    drawer.querySelectorAll("[data-debug-tab]").forEach(b=>b.classList.toggle("active",b.dataset.debugTab===debugState.tab));
    void renderDebugPanel(true);
  }

  function closeDebugDrawer() {
    const drawer=$("#debug-drawer");
    if(!drawer)return;
    if(drawer.open&&typeof drawer.close==="function")drawer.close();
    drawer.hidden=true;
  }

  async function copyDebugReport() {
    // Keep legacy clipboard access in the click gesture and place the fallback
    // textarea inside the open modal dialog (body is inert behind showModal()).
    const text=buildDebugReport(true);
    let copied=false;
    const nav=window.navigator||{};
    if(window.isSecureContext && nav.clipboard && typeof nav.clipboard.writeText==="function") {
      try {
        await nav.clipboard.writeText(text);
        copied=true;
      } catch (_) {}
    }
    if(!copied) {
      const drawer=$("#debug-drawer");
      const host=(drawer&&drawer.open)?drawer:document.body;
      const area=document.createElement("textarea");
      area.value=text;
      area.setAttribute("readonly","");
      area.style.cssText="position:fixed;left:0;top:0;width:2px;height:2px;opacity:0.01;z-index:2147483647;";
      host.appendChild(area);
      try {
        area.focus({preventScroll:true});
        area.select();
        area.setSelectionRange(0,text.length);
        copied=!!(document.execCommand&&document.execCommand("copy"));
      } catch (_) {
        copied=false;
      } finally {
        area.remove();
      }
    }
    const button=$("#debug-copy");
    if(copied) {
      if(button) {
        const old=button.textContent;
        button.textContent="已复制 ✓";
        window.setTimeout(()=>{button.textContent=old;},1800);
      }
      if($("#debug-summary"))$("#debug-summary").textContent="报告已复制到剪贴板（"+formatBytes(text.length)+"）";
      showToast("Debug 报告已复制到剪贴板");
    } else {
      if($("#debug-summary"))$("#debug-summary").textContent="浏览器未允许复制；请使用「导出 MD」或「导出 TXT」";
      showToast("复制失败或被浏览器限制，请点击「导出 MD」或「导出 TXT」");
    }
  }

  function exportDebugReport(markdown) {
    const blob=new Blob([buildDebugReport(!!markdown)],{type:markdown?"text/markdown;charset=utf-8":"text/plain;charset=utf-8"});
    const url=URL.createObjectURL(blob),a=document.createElement("a");
    a.href=url;
    a.download="beixiaoguo-debug-"+new Date().toISOString().replace(/[:.]/g,"-")+(markdown?".md":".txt");
    a.style.display="none";
    document.body.appendChild(a);a.click();a.remove();
    window.setTimeout(()=>URL.revokeObjectURL(url),1000);
    showToast(markdown?"已导出 Debug Markdown 报告":"已导出 Debug TXT 报告");
  }

  async function clearDebugReport() {
    if(!debugState.enabled)return;
    try {const r=await fetch("/api/v1/debug/clear",{method:"POST",cache:"no-store"});const d=await r.json();if(!r.ok)throw new Error(d?.error?.message||("HTTP "+r.status));}
    catch(e){showToast("清空服务端记录失败："+String(e&&e.message||e));return;}
    debugState.events=[];debugState.images.clear();debugState.server=null;await renderDebugPanel();showToast("已清空服务端与当前浏览器诊断记录");
  }

  async function probeFailedImage(url,title,attempts) {
    const item={time:new Date().toISOString(),title:String(title||""),source:debugPath(url),attempts:Number(attempts)||0,status:0,content_type:"",proxy_error:"",retry_after:""};
    try {const r=await fetch(url,{method:"HEAD",cache:"no-store"});item.status=r.status;item.content_type=r.headers.get("content-type")||"";item.proxy_error=r.headers.get("x-bxg-image-error")||"";item.retry_after=r.headers.get("retry-after")||"";item.content_length=r.headers.get("content-length")||"";if(r.ok&&item.content_type.includes("image/heic"))item.proxy_error=item.proxy_error||"BROWSER_CANNOT_DECODE_HEIC";}
    catch(e){item.proxy_error="NETWORK_ERROR";item.message=String(e&&e.message||e);}
    if (debugState.enabled) {
      debugState.images.set(item.source+"|"+item.title,debugRedact(item,"",0));
      while(debugState.images.size>250)debugState.images.delete(debugState.images.keys().next().value);
      recordDebugEvent("image.probe",item.status>=400?"error":"warn",item,"images");
    }
    return item;
  }

  async function recoverImageFromSeries(image,oldSource,placeholder) {
    const id=image.dataset.seriesId||(image.closest?.(".series-card")?.dataset.id)||"";
    if(!id||image.dataset.seriesRefreshTried==="1")return;
    image.dataset.seriesRefreshTried="1";
    try {
      const result=await request("/api/v1/series/"+encodeURIComponent(id)+"/detail"),series=result.series||result,fresh=safeImage(series.cover_url||series.coverUrl);
      if(!fresh||fresh===oldSource||!placeholder.isConnected)return;
      const replacement=document.createElement("img");replacement.loading="lazy";replacement.decoding="async";replacement.alt=image.alt||series.title||"";
      replacement.dataset.seriesId=id;replacement.dataset.originalSrc=fresh;replacement.src=fresh+(fresh.includes("?")?"&":"?")+"_bxg_source_refresh="+Date.now();
      placeholder.replaceWith(replacement);recordDebugEvent("image.source-refreshed","info",{series_id:id,source:debugPath(fresh)},"images");
    } catch(e){recordDebugEvent("image.source-refresh-failed","warn",{series_id:id,error:String(e&&e.message||e)},"images");}
  }

  function fillSettingsForm(settings) {
    const fields = {
      "preheat-enabled":"preheat_enabled",
      "preheat-startup":"preheat_on_startup",
      "preheat-hourly":"preheat_hourly",
      "preheat-items":"preheat_items",
      "idle-seconds":"idle_seconds",
      "image-ram-mib":"image_ram_mib",
      "image-disk-gib":"image_disk_gib",
      "image-ram-idle-hours":"image_ram_idle_hours",
      "image-disk-retention-days":"image_disk_retention_days",
      "api-ram-mib":"api_ram_mib",
      "api-max-entries":"api_max_entries",
      "debug-mode-enabled":"debug_enabled"
    };
    Object.keys(fields).forEach((id) => {
      const input = $("#" + id);
      if (!input) return;
      const key = fields[id];
      if (input.type === "checkbox") input.checked = !!settings[key];
      else input.value = settings[key];
    });
  }

  function readSettingsForm() {
    return {
      preheat_enabled:$("#preheat-enabled").checked,
      preheat_on_startup:$("#preheat-startup").checked,
      preheat_hourly:$("#preheat-hourly").checked,
      preheat_items:Number($("#preheat-items").value),
      idle_seconds:Number($("#idle-seconds").value),
      image_ram_mib:Number($("#image-ram-mib").value),
      image_disk_gib:Number($("#image-disk-gib").value),
      image_ram_idle_hours:Number($("#image-ram-idle-hours").value),
      image_disk_retention_days:Number($("#image-disk-retention-days").value),
      api_ram_mib:Number($("#api-ram-mib").value),
      api_max_entries:Number($("#api-max-entries").value),
      debug_enabled:$("#debug-mode-enabled").checked
    };
  }

  function renderSettingsLive(data) {
    const status=data.preheat||{};
    const cache=data.cache||{};
    const converter=cache.heic_converter||{};
    const started=status.started_at?new Date(status.started_at).toLocaleString():"尚未运行";
    const next=status.next_run_at?new Date(status.next_run_at).toLocaleString():"等待调度";
    const preheatText=[
      "预热状态："+(status.running?"运行中 · "+(status.phase||"")+(status.current?" · "+status.current:""):(status.phase||"空闲")),
      "目录 API："+(status.api_pages||0)+" 页 · 作品条目 "+(status.items_ready||0),
      "封面："+(status.images_done||0)+" / "+(status.images_total||0)+" · 失败 "+(status.images_failed||0),
      "API 失败/超时："+(status.api_failed||0)+" · 跳过轮次："+(status.skipped||0),
      "上次开始："+started,
      "下次计划："+next,
      "结果："+(status.last_result||"等待首次预热"),
      "",
      "图片 RAM："+formatBytes(cache.image_ram_bytes)+" / "+formatBytes(cache.image_ram_limit_bytes)+" · "+(cache.image_ram_entries||0)+" 张",
      "图片闪存："+formatBytes(cache.image_disk_bytes)+" / "+formatBytes(cache.image_disk_limit_bytes)+" · "+(cache.image_disk_entries||0)+" 张"+
        (cache.image_disk_free_bytes?"（文件系统剩余 "+formatBytes(cache.image_disk_free_bytes)+"）":""),
      "API RAM："+formatBytes(cache.api_bytes)+" · "+(cache.api_entries||0)+" 条",
      "HEIC 转码工具："+(converter.available?("检测到 "+converter.tool+" · "+(converter.path||"路径未知")+"（解码支持需实测）"):"未检测到 heif-convert / ffmpeg / ImageMagick")
    ];
    preheatText.push("","Debug 诊断："+((data.settings||{}).debug_enabled?"已开启 · RAM 环形日志":"已关闭"));
    $("#settings-live").textContent=preheatText.join("\n");
    // Polling is status-only: it must not overwrite the user's unsaved checkbox.
    if(data.settings)applyDebugMode(data.settings.debug_enabled,false);
  }

  async function refreshSettings(fillForm) {
    const data = await request("/api/v1/settings");
    if (fillForm) fillSettingsForm(data.settings || {});
    renderSettingsLive(data);
  }

  async function openSettings() {
    const dialog = $("#settings-dialog");
    if (!dialog.open) dialog.showModal();
    $("#settings-live").textContent = "正在读取缓存状态…";
    try {
      await refreshSettings(true);
      fillLocalPreferencesForm();
      window.clearInterval(settingsRefreshTimer);
      settingsRefreshTimer = window.setInterval(() => {
        if (dialog.open) refreshSettings(false).catch(() => {});
      }, 5000);
    } catch (error) {
      $("#settings-live").textContent = error.message || "读取设置失败";
    }
  }

  function handleGridImageError(event) {
    const image=event.target;
    if(!image||image.tagName!=="IMG"||image.dataset.bxgRecoveryBusy==="1")return;
    const attempts=Number(image.dataset.retryCount)||0;
    const source=image.dataset.originalSrc||image.getAttribute("src")||image.src||"";
    recordDebugEvent("image.load-error","warn",{title:image.alt||"",source:debugPath(source),attempts,natural_width:image.naturalWidth||0,natural_height:image.naturalHeight||0,series_id:image.dataset.seriesId||(typeof image.closest==="function"&&image.closest(".series-card")?.dataset.id)||""},"images");
    if (attempts < 2 && source) {
      image.dataset.originalSrc = source;
      image.dataset.retryCount = String(attempts + 1);
      const separator = source.includes("?") ? "&" : "?";
      // Keep the first retry short and the second past Retry-After: 2.
      const delay = attempts === 0 ? 1200 : 2800;
      window.setTimeout(() => {
        if (!image.isConnected) return;
        image.src = source + separator + "_bxg_retry=" + (attempts + 1) + "_" + Date.now();
      }, delay);
      return;
    }
    const placeholder = document.createElement("div");
    placeholder.className = "poster-placeholder";
    placeholder.textContent = "贝";
    if (typeof placeholder.setAttribute === "function") placeholder.setAttribute("aria-label", "封面加载失败");
    image.dataset.bxgRecoveryBusy = "1";
    image.replaceWith(placeholder);
    // A failed decode with HTTP 200 (notably HEIC) does not need a new series
    // detail request. Refresh the source only if the image token is truly gone.
    void probeFailedImage(source, image.alt, attempts).then((result) => {
      if (result && result.status === 404 && result.proxy_error === "TOKEN_NOT_FOUND") {
        void recoverImageFromSeries(image, source, placeholder);
      }
    });
  }

  function renderCards(items, append) {
    const grid = $("#series-grid");
    if (!items.length) {
      if (append && grid.querySelector(".series-card")) return;
      grid.innerHTML = '<div class="empty-state">这里暂时没有内容，试试刷新或换个关键词。</div>';
      return;
    }
    const markup = items.map((item) => {
      const data = normalize(item);
      const cover = safeImage(data.cover_url);
      const fav = state.favorites.some((entry) => entry.id === data.id);
      const tag = data.tag ? '<span class="poster-tag">' + escapeHTML(data.tag) + '</span>' : "";
      return '<article class="series-card" tabindex="0" role="button" data-id="' + escapeHTML(data.id) + '" aria-label="查看 ' + escapeHTML(data.title) + '">' +
        '<div class="poster-wrap">' +
        (cover ? '<img loading="lazy" decoding="async" data-series-id="' + escapeHTML(data.id) + '" src="' + escapeHTML(cover) + '" data-original-src="' + escapeHTML(cover) + '" alt="' + escapeHTML(data.title) + '">' : '<div class="poster-placeholder">贝</div>') +
        tag + (fav ? '<span class="poster-tag favorite-tag">♥</span>' : "") +
        '</div><h3 class="card-title">' + escapeHTML(data.title) + '</h3>' +
        '<div class="card-meta">' + escapeHTML(data.episode_count ? data.episode_count + " 集" : data.heat || "短剧") + '</div>' +
        '</article>';
    }).join("");
    if (append) {
      const empty = grid.querySelector(".empty-state");
      if (empty) empty.remove();
      grid.insertAdjacentHTML("beforeend", markup);
    } else {
      grid.innerHTML = markup;
    }
  }

  function renderHero(items) {
    const el = $("#hero");
    const first = items.length ? normalize(items[0]) : null;
    if (!first || !safeImage(first.cover_url)) {
      el.hidden = true;
      return;
    }
    el.hidden = false;
    el.innerHTML = '<div class="feature-inner"><img loading="lazy" data-series-id="' + escapeHTML(first.id) + '" data-original-src="' + escapeHTML(safeImage(first.cover_url)) + '" src="' + escapeHTML(safeImage(first.cover_url)) + '" alt="' + escapeHTML(first.title) + '">' +
      '<div class="feature-text"><div class="feature-label">TODAY’S PICK</div><h3>' + escapeHTML(first.title) + '</h3>' +
      '<p>' + escapeHTML(first.description || (first.episode_count ? first.episode_count + " 集 · 点开查看详情" : "点开查看剧集详情")) + '</p></div></div>';
  }

  function setStatus(message, isError) {
    const el = $("#status");
    el.textContent = message || "";
    el.classList.toggle("error", !!isError);
  }

  function setBusy(busy) {
    state.busy = busy;
    $("#refresh-button").disabled = busy;
    $("#load-more").disabled = busy;
    $("#load-more").textContent = busy ? "正在加载…" : "加载更多";
    renderPagination();
  }

  const discoverChannels = [
    ["推荐", "推荐"], ["真人剧", "真人剧"], ["漫剧", "漫剧"],
    ["找剧", "找剧"], ["电影", "电影"], ["小说", "小说"]
  ];
  const searchTypes = [
    ["all", "全部"], ["short", "真人剧"], ["comic", "漫剧"],
    ["ai", "AI漫剧"], ["film", "影视剧"], ["unwatched", "未看过"]
  ];

  function tagRow(label, kind, options) {
    if (!options || !options.length) return "";
    return '<div class="filter-row"><span class="filter-label">' + escapeHTML(label) + '</span><div class="filter-list">' +
      options.map((option) => '<button type="button" class="filter-tag' + (option.active ? " active" : "") +
        '" data-filter-kind="' + escapeHTML(kind) + '" data-filter-value="' + escapeHTML(option.value) +
        '" aria-pressed="' + (option.active ? "true" : "false") + '">' + escapeHTML(option.label) + '</button>').join("") +
      '</div></div>';
  }

  function formatDateTag(value) {
    const raw = String(value || "");
    const match = raw.match(/^(\d{4})-?(\d{2})-?(\d{2})$/);
    if (!match) return raw;
    const year = Number(match[1]), month = Number(match[2]), day = Number(match[3]);
    const dayValue = Date.UTC(year, month - 1, day);
    const now = new Date();
    const todayValue = Date.UTC(now.getFullYear(), now.getMonth(), now.getDate());
    const delta = Math.round((dayValue - todayValue) / 86400000);
    if (delta === 0) return "今天";
    if (delta === -1) return "昨天";
    if (delta === 1) return "明天";
    return month + "/" + day;
  }

  function renderFilterTags() {
    const container = $("#filter-tags");
    if (!container) return;
    const rows = [];
    if (state.view === "discover") {
      rows.push(tagRow("频道", "channel", discoverChannels.map(([value, label]) => ({
        value, label, active: state.discoverChannel === value
      }))));
    } else if (state.view === "search") {
      rows.push(tagRow("类型", "search-type", searchTypes.map(([value, label]) => ({
        value, label, active: state.searchType === value
      }))));
    } else if (state.view === "rank" && state.rankContents.length) {
      rows.push(tagRow("类型", "rank-content", state.rankContents.map((content) => ({
        value: content.id, label: content.name, active: content.id === state.rankContent
      }))));
      const selectedContent = state.rankContents.find((item) => item.id === state.rankContent) ||
        state.rankContents.find((item) => item.selected) || state.rankContents[0];
      if (selectedContent && Array.isArray(selectedContent.boards) && selectedContent.boards.length) {
        rows.push(tagRow("榜单", "rank-board", selectedContent.boards.map((board) => ({
          value: board.id, label: board.name, active: board.id === state.rankBoard
        }))));
      }
    } else if (state.view === "new" && state.newDates.length) {
      rows.push(tagRow("日期", "new-date", state.newDates.map((value) => ({
        value, label: formatDateTag(value), active: String(value) === String(state.newDate)
      }))));
    }
    container.innerHTML = rows.join("");
    container.hidden = rows.length === 0;
  }

  function renderPagination() {
    const info = $("#pagination-tag");
    const more = $("#load-more");
    if (!info || !more) return;
    const paged = ["discover", "search", "rank", "new"].includes(state.view);
    if (!paged || !state.items.length) {
      info.hidden = true;
      more.hidden = true;
      return;
    }
    let label = "已载入 " + state.items.length + " 部";
    if (state.pageCount > 0) label += " · 第 " + state.pageCount + " 页";
    if (state.hasMore && state.items.length < INITIAL_PRELOAD_TARGET) label += " · 首批预载 " + state.items.length + "/" + INITIAL_PRELOAD_TARGET;
    if (state.busy) label += " · 加载中";
    else if (state.hasMore) label += " · 向下滚动自动加载";
    else label += " · 已加载完毕";
    info.textContent = label;
    info.hidden = false;
    more.hidden = !state.hasMore;
  }

  function viewCacheKey(view) {
    if (view === "search") return "search:" + $("#search-input").value.trim() + ":" + state.searchType;
    if (view === "discover") return "discover:" + state.discoverChannel;
    if (view === "rank") return "rank:" + (state.rankContent || "all") + ":" + (state.rankBoard || "default");
    if (view === "new") return "new:" + (state.newDate || todayDateKey());
    return view;
  }

  function saveActiveView() {
    if (!state.activeViewKey || state.view === "mine" || !state.items.length) return;
    state.viewCache[state.activeViewKey] = {
      items: state.items.slice(),
      cursor: state.cursor,
      hasMore: state.hasMore,
      pageCount: state.pageCount,
      discoverChannel: state.discoverChannel,
      searchType: state.searchType,
      rankContent: state.rankContent,
      rankBoard: state.rankBoard,
      rankContents: state.rankContents.slice(),
      newDate: state.newDate,
      newDates: state.newDates.slice(),
      scrollY: window.scrollY,
      savedAt: Date.now()
    };
    const keys = Object.keys(state.viewCache);
    if (keys.length > 12) {
      keys.sort((a, b) => state.viewCache[a].savedAt - state.viewCache[b].savedAt);
      delete state.viewCache[keys[0]];
    }
  }

  // Keep speculative catalogue paging out of the way while the watch dialog owns the screen.
  function scheduleAutoLoad(view, key, delay) {
    window.setTimeout(() => {
      const watchDialog = $("#detail-dialog");
      if (watchDialog && watchDialog.open) return;
      if (state.view === view && state.activeViewKey === key && !state.busy && state.hasMore &&
          (state.items.length < INITIAL_PRELOAD_TARGET || isNearPageEnd())) {
        loadView(view, true);
      }
    }, delay == null ? 40 : delay);
  }

  function restoreView(view, key, cached) {
    state.view = view;
    state.activeViewKey = key;
    state.items = cached.items.slice();
    state.cursor = cached.cursor;
    state.hasMore = cached.hasMore;
    state.pageCount = cached.pageCount || (cached.items.length ? 1 : 0);
    state.discoverChannel = cached.discoverChannel || state.discoverChannel;
    state.searchType = cached.searchType || "all";
    state.rankContent = cached.rankContent || "all";
    state.rankBoard = cached.rankBoard || "";
    state.rankContents = Array.isArray(cached.rankContents) ? cached.rankContents.slice() : [];
    state.newDate = cached.newDate || state.newDate || todayDateKey();
    state.newDates = Array.isArray(cached.newDates) ? cached.newDates.slice() : [];
    setHeading(view);
    renderFilterTags();
    renderCards(state.items);
    if (view === "discover") renderHero(state.items);
    else $("#hero").hidden = true;
    renderPagination();
    setStatus("已从页面缓存恢复 · " + state.items.length + " 部");
    window.requestAnimationFrame(() => window.scrollTo({top:cached.scrollY || 0,behavior:"auto"}));
    if (state.hasMore && state.items.length < INITIAL_PRELOAD_TARGET) scheduleAutoLoad(view, key, 40);
  }

  async function loadView(view, append, force) {
    if (append && state.busy) return;
    let listController = state.listController;
    if (!append) {
      if (listController) listController.abort();
      listController = new AbortController();
      state.listController = listController;
    } else if (!listController) {
      listController = new AbortController();
      state.listController = listController;
    }
    if (!append) {
      const key = viewCacheKey(view);
      if (state.activeViewKey && state.activeViewKey !== key && state.view !== view) saveActiveView();
      state.loadSequence++;
      state.busy = false;
      setBusy(false);
      state.view = view;
      state.activeViewKey = key;
      setHeading(view);
      renderFilterTags();

      if (view === "mine") {
        state.cursor = "";
        state.hasMore = false;
        state.pageCount = 0;
        state.items = [];
        renderCards(state.favorites);
        $("#hero").hidden = true;
        renderFilterTags();
        renderPagination();
        setStatus(state.favorites.length ? "收藏保存在当前浏览器，不会上传到 N1。" : "还没有收藏的短剧。打开剧集详情即可收藏。");
        return;
      }

      const cached = state.viewCache[key];
      if (!force && cached) {
        restoreView(view, key, cached);
        return;
      }
      state.cursor = "";
      state.hasMore = false;
      state.pageCount = 0;
      state.items = [];
      $("#hero").hidden = true;
      $("#series-grid").innerHTML = "";
      renderPagination();
    }

    const loadID = ++state.loadSequence;
    const activeKey = state.activeViewKey;
    setBusy(true);
    setStatus(append ? "正在加载下一页…" : "正在连接片库…");
    let loadSucceeded = false;
    try {
      let data;
      let items = [];
      let endpoint = "";
      if (view === "discover") {
        const params = new URLSearchParams();
        params.set("channel", state.discoverChannel || "推荐");
        if (append && state.cursor) params.set("cursor", state.cursor);
        endpoint = "/api/v1/discover?" + params.toString();
        data = await request(endpoint, {signal:listController.signal});
        items = data.items || [];
      } else if (view === "search") {
        const params = new URLSearchParams();
        params.set("q", $("#search-input").value.trim());
        if (append && state.cursor) params.set("cursor", state.cursor);
        if (state.searchType && state.searchType !== "all") params.set("type", state.searchType);
        endpoint = "/api/v1/search?" + params.toString();
        data = await request(endpoint, {signal:listController.signal});
        items = data.items || [];
      } else if (view === "new") {
        const params = new URLSearchParams();
        params.set("date", state.newDate || todayDateKey());
        if (append && state.cursor) params.set("cursor", state.cursor);
        endpoint = "/api/v1/new-releases?" + params.toString();
        data = await request(endpoint, {signal:listController.signal});
        items = data.items || [];
      } else if (view === "rank") {
        const params = new URLSearchParams();
        if (state.rankContent && state.rankContent !== "all") params.set("content", state.rankContent);
        if (state.rankBoard) params.set("board", state.rankBoard);
        if (append && state.cursor) params.set("cursor", state.cursor);
        endpoint = "/api/v1/rank" + (params.toString() ? "?" + params.toString() : "");
        data = await request(endpoint, {signal:listController.signal});
        items = data.items || [];
      } else if (view === "hot") {
        data = await request("/api/v1/hot-search", {signal:listController.signal});
        const boards = (data.boards || []).flatMap((board) => board.items || []);
        items = (data.guesses || []).concat(boards);
      }
      if (loadID !== state.loadSequence || activeKey !== state.activeViewKey) return;

      const mapped = items.map(normalize).filter((item) => item.id);
      const previousCount = append ? state.items.length : 0;
      const combined = append ? state.items.concat(mapped) : mapped;
      const seen = new Set();
      state.items = combined.filter((item) => {
        if (!item.id || seen.has(item.id)) return false;
        seen.add(item.id);
        return true;
      });
      const addedCount = state.items.length - previousCount;
      state.pageCount = append ? state.pageCount + 1 : 1;
      state.cursor = data.cursor || data.next_cursor || "";
      state.hasMore = !!data.has_more && !!state.cursor;
      if (append && addedCount === 0) state.hasMore = false;

      if (view === "rank") {
        if (Array.isArray(data.contents)) {
          state.rankContents = data.contents.filter((content) => content && content.id && content.name !== "演员");
        }
        if (data.content) state.rankContent = data.content;
        if (data.board) state.rankBoard = data.board;
        state.activeViewKey = viewCacheKey(view);
      } else if (view === "new") {
        if (Array.isArray(data.dates)) state.newDates = data.dates.map((value) => String(value).replace(/-/g, ""));
        if (data.date) state.newDate = String(data.date).replace(/-/g, "");
        state.activeViewKey = viewCacheKey(view);
      }

      renderFilterTags();
      renderCards(append ? state.items.slice(previousCount) : state.items, append);
      if (!append && view === "discover") renderHero(state.items);
      renderPagination();
      let statusMessage = state.items.length
        ? ("已载入 " + state.items.length + " 部" + (state.pageCount > 1 ? " · 第 " + state.pageCount + " 页" : ""))
        : "暂无内容";
      if (state.items.length < INITIAL_PRELOAD_TARGET && state.hasMore) statusMessage += " · 正在准备首批 " + INITIAL_PRELOAD_TARGET + " 部";
      setStatus(statusMessage);
      saveActiveView();
      loadSucceeded = true;
    } catch (error) {
      if (loadID !== state.loadSequence || activeKey !== state.activeViewKey) return;
      if (error && error.name === "AbortError") return;
      setStatus(error.message || "加载失败", true);
      if (!append) $("#series-grid").innerHTML = '<div class="empty-state">片库暂时没有响应。<br>请检查 N1 网络后点击刷新。</div>';
    } finally {
      if (loadID === state.loadSequence) {
        setBusy(false);
        renderPagination();
        // Build a useful random-pick pool before waiting for the viewer to scroll.
        // Each page renders immediately; at 100 items, resume near-bottom loading.
        const scheduledView = state.view;
        const scheduledKey = state.activeViewKey;
        if (loadSucceeded && state.hasMore &&
            (state.items.length < INITIAL_PRELOAD_TARGET || isNearPageEnd())) {
          scheduleAutoLoad(scheduledView, scheduledKey, 40);
        }
      }
    }
  }

  function isNearPageEnd() {
    const remaining = document.documentElement.scrollHeight - (window.scrollY + window.innerHeight);
    return remaining <= Math.max(750, window.innerHeight * 0.85);
  }

  function maybeAutoLoadMore() {
    if (!state.hasMore || state.busy || !["discover", "search", "rank", "new"].includes(state.view)) return;
    if (isNearPageEnd()) loadView(state.view, true);
  }
  function beginTemporaryBoost() {
    const video = $("#web-player");
    if (!video || video.paused || video.ended || state.playback.index < 0) return false;
    if (state.playback.temporaryBoost) return true;
    state.playback.temporaryBoost = true;
    video.playbackRate = 2;
    syncPlaybackStatus();
    ["#player-hold-speed", "#pip-hold-speed"].forEach((selector) => {
      const button = $(selector);
      if (button) button.classList.add("holding");
    });
    const indicator = $("#player-speed-indicator");
    if (indicator) indicator.hidden = false;
    return true;
  }

  function endTemporaryBoost() {
    if (!state.playback.temporaryBoost) return;
    state.playback.temporaryBoost = false;
    const video = $("#web-player");
    if (video) video.playbackRate = Number(state.playback.speed) || 1;
    syncPlaybackStatus();
    ["#player-hold-speed", "#pip-hold-speed"].forEach((selector) => {
      const button = $(selector);
      if (button) button.classList.remove("holding");
    });
    const indicator = $("#player-speed-indicator");
    if (indicator) indicator.hidden = true;
  }

  function bindHoldToAccelerate(button) {
    if (!button || button.dataset.holdBound === "true") return;
    button.dataset.holdBound = "true";
    let pressed = false;
    const start = (event) => {
      if (event && event.type === "pointerdown" && event.button !== undefined && event.button !== 0) return;
      if (pressed) return;
      pressed = true;
      beginTemporaryBoost();
      if (event && event.pointerId !== undefined && button.setPointerCapture) {
        try { button.setPointerCapture(event.pointerId); } catch (_) {}
      }
      if (event && event.type === "keydown" && event.preventDefault) event.preventDefault();
    };
    const stop = () => {
      if (!pressed) return;
      pressed = false;
      endTemporaryBoost();
    };
    button.addEventListener("pointerdown", start);
    ["pointerup", "pointercancel", "lostpointercapture", "pointerleave", "blur"].forEach((type) => button.addEventListener(type, stop));
    button.addEventListener("keydown", (event) => {
      if ((event.code === "Space" || event.code === "Enter") && !event.repeat) start(event);
    });
    button.addEventListener("keyup", (event) => {
      if (event.code === "Space" || event.code === "Enter") stop();
    });
    button.addEventListener("contextmenu", (event) => event.preventDefault());
  }

  function syncPlaybackStatus(phase) {
    const video = $("#web-player");
    const status = $("#playback-status");
    if (!video || !status || state.playback.index < 0) return;
    const previous = String(status.textContent || "");
    if (!phase && !/^(正在播放|已暂停)/.test(previous)) return;
    const currentPhase = phase || (video.paused ? "已暂停" : "正在播放");
    const rate = Number.isFinite(Number(video.playbackRate)) ? Number(video.playbackRate) : 1;
    const rateLabel = String(Number(rate.toFixed(2)));
    status.textContent = currentPhase + " · " + (state.playback.quality || "自动") + " · " + rateLabel + "×";
  }

  function getMediaSession() {
    const nav = window.navigator || {};
    return nav.mediaSession || null;
  }

  function buildMediaSessionArtwork(artworkURL) {
    const playback = state.playback;
    const artwork = [];
    const coverImage = $("#detail-content .detail-hero img");
    const width = coverImage ? Number(coverImage.naturalWidth) || 0 : 0;
    const height = coverImage ? Number(coverImage.naturalHeight) || 0 : 0;

    // Re-encode the already displayed same-origin cover as a small, square JPEG.
    // iOS lock-screen artwork decoders are more reliable with a concrete image
    // payload, explicit dimensions and a widely supported MIME type.
    if (!playback.seriesArtworkDataURL && coverImage && coverImage.complete && width > 0 && height > 0) {
      try {
        const canvasSize = 512;
        const canvas = document.createElement("canvas");
        canvas.width = canvasSize;
        canvas.height = canvasSize;
        const context = canvas.getContext("2d");
        if (context) {
          context.fillStyle = "#10131a";
          context.fillRect(0, 0, canvasSize, canvasSize);
          const scale = Math.min(canvasSize / width, canvasSize / height);
          const drawWidth = width * scale;
          const drawHeight = height * scale;
          context.drawImage(
            coverImage,
            (canvasSize - drawWidth) / 2,
            (canvasSize - drawHeight) / 2,
            drawWidth,
            drawHeight
          );
          const dataURL = canvas.toDataURL("image/jpeg", 0.9);
          if (typeof dataURL === "string" && dataURL.indexOf("data:image/jpeg;base64,") === 0) {
            playback.seriesArtworkDataURL = dataURL;
          }
        }
      } catch (_) {}
    }

    if (playback.seriesArtworkDataURL) {
      artwork.push({
        src: playback.seriesArtworkDataURL,
        sizes: "512x512",
        type: "image/jpeg"
      });
    }

    // Keep an absolute N1-proxy URL as a fallback for browsers which prefer
    // fetching artwork themselves, with the actual dimensions when available.
    if (artworkURL) {
      const origin = String(window.location && window.location.origin || "");
      const absoluteURL = origin && artworkURL.charAt(0) === "/"
        ? origin + artworkURL
        : artworkURL;
      const fallback = {src:absoluteURL};
      if (width > 0 && height > 0) fallback.sizes = width + "x" + height;
      artwork.push(fallback);
    }
    return artwork;
  }

  function updateMediaSessionMetadata() {
    const session = getMediaSession();
    if (!session || typeof window.MediaMetadata !== "function" || state.playback.index < 0) return;
    const playback = state.playback;
    const episode = playback.episodes[playback.index] || {};
    const episodeNumber = episode.number || playback.index + 1;
    const artworkURL = safeImage(playback.seriesCover);
    const metadata = {
      title: playback.seriesTitle || "贝小果短剧",
      artist: "第 " + episodeNumber + " 集 · 贝小果",
      album: "贝小果短剧",
      artwork: buildMediaSessionArtwork(artworkURL)
    };
    try {
      session.metadata = new window.MediaMetadata(metadata);
      if (typeof session.setPositionState === "function") session.setPositionState();
    } catch (_) {}
  }

  function updateMediaSessionPositionState() {
    const session = getMediaSession();
    const video = $("#web-player");
    if (!session || typeof session.setPositionState !== "function" || !video) return;
    const duration = Number(video.duration);
    const position = Number(video.currentTime);
    const playbackRate = Number(video.playbackRate) || 1;
    if (!Number.isFinite(duration) || duration <= 0 || !Number.isFinite(position)) return;
    try {
      session.setPositionState({
        duration,
        position: Math.max(0, Math.min(position, duration)),
        playbackRate
      });
    } catch (_) {}
  }

  function setMediaSessionPlaybackState(value) {
    const session = getMediaSession();
    if (!session || !["none", "paused", "playing"].includes(value)) return;
    try { session.playbackState = value; } catch (_) {}
    if (value === "playing") updateMediaSessionPositionState();
  }

  function clearMediaSession() {
    const session = getMediaSession();
    if (!session) return;
    try { session.metadata = null; } catch (_) {}
    try { session.playbackState = "none"; } catch (_) {}
    try {
      if (typeof session.setPositionState === "function") session.setPositionState();
    } catch (_) {}
  }

  function installMediaSessionActionHandlers() {
    const session = getMediaSession();
    if (!session || typeof session.setActionHandler !== "function") return;
    const handlers = {
      play: () => {
        const video = $("#web-player");
        if (!video) return;
        const result = video.play();
        if (result && typeof result.catch === "function") result.catch(() => {});
      },
      pause: () => {
        const video = $("#web-player");
        if (video) video.pause();
      },
      stop: () => stopPlayback(),
      previoustrack: () => changeEpisode(-1),
      nexttrack: () => changeEpisode(1),
      seekto: (details) => {
        const video = $("#web-player");
        const seekTime = Number(details && details.seekTime);
        if (!video || !Number.isFinite(seekTime)) return;
        try {
          if (details.fastSeek && typeof video.fastSeek === "function") video.fastSeek(seekTime);
          else video.currentTime = seekTime;
          updateMediaSessionPositionState();
        } catch (_) {}
      },
      seekbackward: (details) => {
        const video = $("#web-player");
        if (!video) return;
        const offset = Number(details && details.seekOffset) || 10;
        try {
          video.currentTime = Math.max(0, (Number(video.currentTime) || 0) - Math.max(0, offset));
          updateMediaSessionPositionState();
        } catch (_) {}
      },
      seekforward: (details) => {
        const video = $("#web-player");
        if (!video) return;
        const offset = Number(details && details.seekOffset) || 10;
        try {
          const duration = Number(video.duration);
          const target = (Number(video.currentTime) || 0) + Math.max(0, offset);
          video.currentTime = Number.isFinite(duration) && duration > 0 ? Math.min(duration, target) : target;
          updateMediaSessionPositionState();
        } catch (_) {}
      }
    };
    Object.entries(handlers).forEach(([action, handler]) => {
      try { session.setActionHandler(action, handler); } catch (_) {}
    });
  }

  function isIOSDevice() {
    const nav = window.navigator || {};
    return /iPhone|iPad|iPod/i.test(nav.userAgent || "") ||
      (nav.platform === "MacIntel" && nav.maxTouchPoints > 1);
  }

  function isPictureInPictureActive(video) {
    return !!video && (
      document.pictureInPictureElement === video ||
      video.webkitPresentationMode === "picture-in-picture"
    );
  }

  function supportsPictureInPicture(video) {
    if (!video) return false;
    // WebKit's capability probe is more reliable than the standard flag in iOS Home Screen apps.
    if (typeof video.webkitSupportsPresentationMode === "function") {
      try { return video.webkitSupportsPresentationMode("picture-in-picture"); }
      catch (_) { return false; }
    }
    return !!(document.pictureInPictureEnabled && typeof video.requestPictureInPicture === "function");
  }

  function syncPictureInPictureButton() {
    const button = $("#player-pip");
    const video = $("#web-player");
    if (!button || !video) return;
    const supported = supportsPictureInPicture(video);
    const active = isPictureInPictureActive(video);
    const standaloneIOSBlocked = isIOSDevice() && isStandaloneApp() &&
      typeof video.webkitSupportsPresentationMode === "function" && !supported;
    button.hidden = !supported && !standaloneIOSBlocked;
    button.textContent = active ? "退出画中画" : (supported ? "画中画" : "画中画不可用");
    button.classList.toggle("unavailable", !supported);
    button.setAttribute("aria-disabled", String(!supported));
    button.title = supported
      ? (active ? "退出画中画" : "将当前视频缩放为系统悬浮小窗")
      : "iOS 主屏幕网页 App 当前不支持画中画，请从 Safari 标签页打开贝小果";
  }

  async function togglePictureInPicture() {
    const video = $("#web-player");
    if (!video) return;
    if (!supportsPictureInPicture(video)) {
      showToast("iOS 主屏幕网页 App 当前不支持画中画；请在 Safari 标签页打开贝小果后播放。");
      return;
    }
    try {
      if (video.webkitPresentationMode === "picture-in-picture" &&
          typeof video.webkitSetPresentationMode === "function") {
        video.webkitSetPresentationMode("inline");
      } else if (document.pictureInPictureElement === video && typeof document.exitPictureInPicture === "function") {
        await document.exitPictureInPicture();
      } else if (typeof video.webkitSetPresentationMode === "function") {
        video.webkitSetPresentationMode("picture-in-picture");
      } else if (typeof video.requestPictureInPicture === "function") {
        await video.requestPictureInPicture();
      } else {
        showToast("当前浏览器不支持画中画");
      }
    } catch (error) {
      const message = error && error.name === "NotSupportedError"
        ? "当前运行模式不支持画中画，请从 Safari 标签页打开贝小果。"
        : "无法进入画中画：" + (error && error.message ? error.message : "浏览器拒绝了请求");
      showToast(message);
    }
    syncPictureInPictureButton();
    syncPictureInPictureHoldButton();
  }

  function syncPictureInPictureHoldButton() {
    const video = $("#web-player");
    const button = $("#pip-hold-speed");
    if (!button) return;
    button.hidden = !isPictureInPictureActive(video);
  }

  function isStandaloneApp() {
    const nav = window.navigator || {};
    return !!((window.matchMedia && window.matchMedia("(display-mode: standalone)").matches) || nav.standalone === true);
  }

  function openInstallGuide() {
    const dialog = $("#install-dialog");
    const content = $("#install-dialog-content");
    if (!dialog || !content) return;
    const nav = window.navigator || {};
    const userAgent = nav.userAgent || "";
    const isIOS = /iPhone|iPad|iPod/i.test(userAgent) || (nav.platform === "MacIntel" && nav.maxTouchPoints > 1);
    if (isStandaloneApp()) {
      content.innerHTML = '<h2>贝小果已独立运行</h2><p>你正在使用独立窗口打开贝小果。之后直接点主屏幕上的贝小果图标即可，无需回到浏览器输入地址。</p>';
    } else if (isIOS) {
      content.innerHTML = '<h2>把贝小果添加到主屏幕</h2><ol class="install-steps"><li>用 <strong>Safari</strong> 打开当前贝小果页面。</li><li>点击分享按钮（方框向上箭头）。</li><li>选择<strong>“添加到主屏幕”</strong>。</li><li>若看到<strong>“作为网页 App 打开”</strong>，请开启后再点“添加”。</li></ol><p class="install-note">以后从主屏幕图标启动，贝小果会以独立窗口打开，不再显示 Safari 地址栏和底部工具栏。iOS 系统状态栏仍可能显示。</p>';
    } else {
      content.innerHTML = '<h2>把贝小果添加到桌面</h2><ol class="install-steps"><li>打开浏览器右上角菜单。</li><li>选择<strong>“安装应用”</strong>或<strong>“添加到主屏幕”</strong>。</li><li>确认后，从桌面上的贝小果图标启动。</li></ol><p class="install-note">若浏览器没有“安装应用”选项，当前连接可能使用 HTTP。部分浏览器要求 HTTPS 才能安装为独立应用；仍可尝试添加网页快捷方式。</p>';
    }
    if (!dialog.open) dialog.showModal();
  }

  function setupInstallPrompt() {
    const button = $("#install-app-button");
    if (!button) return;
    if (isStandaloneApp()) button.textContent = "已添加到桌面";
    window.addEventListener("beforeinstallprompt", (event) => {
      event.preventDefault();
      deferredInstallPrompt = event;
      button.textContent = "安装应用";
    });
    window.addEventListener("appinstalled", () => {
      deferredInstallPrompt = null;
      button.textContent = "已添加到桌面";
      showToast("贝小果已安装到桌面");
    });
    button.addEventListener("click", async () => {
      if (deferredInstallPrompt) {
        const promptEvent = deferredInstallPrompt;
        deferredInstallPrompt = null;
        try {
          await promptEvent.prompt();
          const choice = await promptEvent.userChoice;
          if (choice && choice.outcome === "accepted") {
            button.textContent = "等待安装";
            showToast("请按浏览器提示完成安装");
            return;
          }
        } catch (_) {}
      }
      openInstallGuide();
    });
  }

  function stopPlayback() {
    saveCurrentProgress(true);
    cancelCastPickerRequest(false);
    state.playback.requestId++;
    standbyArmedForRequestId=0;
    proxyPrewarmArmedForRequestId=0;
    abortEpisodePreloads();
    clearProxyPrewarmCache();
    routeBMaterialCache.clear();
    endTemporaryBoost();
    setPlaybackActivity(false);
    stopRouteBPlayback().catch(() => {});
    stopRouteBStandby().catch(() => {});
    if(episodeCacheModulePromise)episodeCacheModulePromise.then(m=>m.clear()).catch(()=>{});
    const warm=$("#web-player-warm");if(warm&&warm.id!=="web-player"){try{warm.pause();warm.removeAttribute("src");warm.load();warm.muted=true;}catch(_){}}
    const video = $("#web-player");
    const pipButton = $("#pip-hold-speed");
    if (pipButton) pipButton.hidden = true;
    if (!video) { clearMediaSession(); return; }
    video.onerror = null;
    video.removeAttribute("crossorigin");
    video.pause();
    video.removeAttribute("src");
    video.load();
    clearMediaSession();
  }

  function clearFullscreenPlayerControlsTimer() {
    if (playerControlsTimer) window.clearTimeout(playerControlsTimer);
    playerControlsTimer = 0;
  }

  function showFullscreenPlayerControls(delay) {
    const panel = $("#playback-panel");
    if (!panel || !panel.classList.contains("web-fullscreen")) return;
    panel.classList.add("player-controls-visible");
    clearFullscreenPlayerControlsTimer();
    playerControlsTimer = window.setTimeout(() => {
      playerControlsTimer = 0;
      if (panel.classList.contains("web-fullscreen")) {
        panel.classList.remove("player-controls-visible");
      }
    }, delay == null ? 3500 : delay);
  }

  function getPlayerFullscreenElement() {
    return document.fullscreenElement || document.webkitFullscreenElement ||
      document.mozFullScreenElement || document.msFullscreenElement || null;
  }

  function isNativeVideoFullscreen(video) {
    return !!(video && (video.webkitDisplayingFullscreen || video.webkitIsFullScreen));
  }

  function isPlayerSystemFullscreen(panel, video) {
    const element = getPlayerFullscreenElement();
    return element === panel || element === video || isNativeVideoFullscreen(video);
  }

  function syncSystemFullscreenButton() {
    const panel = $("#playback-panel");
    const video = $("#web-player");
    const button = $("#player-fullscreen");
    const closeButton = $("#player-close");
    if (!panel || !button) return;
    const active = isPlayerSystemFullscreen(panel, video);
    if (!getPlayerFullscreenElement() && !isNativeVideoFullscreen(video)) panel.classList.remove("manual-fullscreen");
    button.textContent = active ? "退出系统全屏" : "系统全屏";
    button.setAttribute("aria-pressed", active ? "true" : "false");
    if (closeButton) closeButton.textContent = active || panel.classList.contains("web-fullscreen") ? "退出全屏" : "返回片库";
  }

  async function exitPlayerSystemFullscreen(video) {
    if (isNativeVideoFullscreen(video) && typeof video.webkitExitFullscreen === "function") {
      video.webkitExitFullscreen();
      return;
    }
    const exit = document.exitFullscreen || document.webkitExitFullscreen ||
      document.mozCancelFullScreen || document.msExitFullscreen;
    if (typeof exit === "function") {
      await exit.call(document);
      return;
    }
    if (video && typeof video.webkitExitFullscreen === "function") {
      video.webkitExitFullscreen();
      return;
    }
    throw new Error("当前浏览器没有可用的系统全屏退出接口");
  }

  async function requestPlayerFullscreen(element) {
    const request = element && (element.requestFullscreen || element.webkitRequestFullscreen ||
      element.mozRequestFullScreen || element.msRequestFullscreen);
    if (typeof request !== "function") throw new Error("Fullscreen API unavailable");
    const result = request.call(element);
    if (result && typeof result.then === "function") await result;
  }

  async function togglePlayerSystemFullscreen() {
    const panel = $("#playback-panel");
    const video = $("#web-player");
    if (!panel || !video) return;
    if (isPlayerSystemFullscreen(panel, video)) {
      try {
        await exitPlayerSystemFullscreen(video);
      } catch (_) {
        showToast("退出系统全屏失败，请使用浏览器的退出手势或 Esc");
      }
      syncSystemFullscreenButton();
      return;
    }

    const userAgent = window.navigator && window.navigator.userAgent || "";
    if (/iPhone|iPod/i.test(userAgent) && typeof video.webkitEnterFullscreen === "function") {
      try {
        if (video.webkitSupportsFullscreen === false) throw new Error("视频暂不支持原生全屏");
        video.webkitEnterFullscreen();
        syncSystemFullscreenButton();
      } catch (_) {
        showToast("当前视频暂不支持系统全屏，请使用网页全屏");
      }
      return;
    }

    try {
      await requestPlayerFullscreen(panel);
      syncSystemFullscreenButton();
      return;
    } catch (_) {}

    // Some browsers reject fullscreen on an element inside a modal dialog.
    // Fall back to the video element so the browser can still provide native fullscreen.
    try {
      await requestPlayerFullscreen(video);
      syncSystemFullscreenButton();
      return;
    } catch (_) {}

    // Older iOS/WebKit builds expose only the video-specific fullscreen API.
    if (typeof video.webkitEnterFullscreen === "function") {
      try {
        if (video.webkitSupportsFullscreen === false) throw new Error("视频暂不支持原生全屏");
        video.webkitEnterFullscreen();
        syncSystemFullscreenButton();
        return;
      } catch (_) {}
    }
    showToast("当前浏览器无法进入系统全屏，请使用网页全屏");
  }

  function setPlayerWebFullscreen(enabled) {
    const panel = $("#playback-panel");
    const dialog = $("#detail-dialog");
    const button = $("#player-web-fullscreen");
    const closeButton = $("#player-close");
    const episodeNav = panel ? panel.querySelector(".player-nav") : null;
    if (!panel || !dialog || !button) return;

    clearFullscreenPlayerControlsTimer();
    panel.classList.remove("player-controls-visible");

    // Set the DOM hidden flag too: stale/overridden CSS must not keep the
    // episode buttons visible or reserve space in web fullscreen.
    if (episodeNav) episodeNav.hidden = Boolean(enabled);

    if (enabled) {
      if (document.fullscreenElement === panel && document.exitFullscreen) {
        const exitResult = document.exitFullscreen();
        if (exitResult && typeof exitResult.catch === "function") exitResult.catch(() => {});
      }
      panel.classList.add("web-fullscreen");
      dialog.classList.add("player-web-fullscreen");
    } else {
      panel.classList.remove("web-fullscreen");
      dialog.classList.remove("player-web-fullscreen");
    }
    button.textContent = enabled ? "退出网页全屏" : "网页全屏";
    button.setAttribute("aria-pressed", enabled ? "true" : "false");
    if (closeButton) closeButton.textContent = enabled ? "退出全屏" : "返回片库";
  }

  function parseSeasonNumber(raw) {
    const value = String(raw || "");
    if (/^\d+$/.test(value)) return Number(value);
    const digits = {"零":0,"〇":0,"一":1,"二":2,"两":2,"三":3,"四":4,"五":5,"六":6,"七":7,"八":8,"九":9};
    let total = 0, current = 0;
    for (const ch of value) {
      if (ch === "十") { total += Math.max(current, 1) * 10; current = 0; }
      else if (ch === "百") { total += Math.max(current, 1) * 100; current = 0; }
      else current = digits[ch] || 0;
    }
    return total + current;
  }

  function normalizeSeasons(input) {
    const seasons = (Array.isArray(input) ? input : []).filter((season) => season && (season.series_id || season.seriesId)).map((season) => {
      let index = Number(season.index) || 0;
      if (index <= 0) {
        const re = /第\s*([0-9一二两三四五六七八九十百零〇]+)\s*[季部]/g;
        let match;
        let last = "";
        while ((match = re.exec(String(season.title || ""))) !== null) last = match[1];
        if (last) index = parseSeasonNumber(last);
      }
      return Object.assign({}, season, {series_id:String(season.series_id || season.seriesId), index});
    });
    const used = new Set();
    let missing = -1;
    let distinct = true;
    seasons.forEach((season, i) => {
      if (season.index <= 0 && missing === -1) missing = i;
      else if (season.index <= 0) distinct = false;
      else if (used.has(season.index)) distinct = false;
      used.add(season.index);
    });
    if (missing >= 0 && distinct && !used.has(1)) seasons[missing].index = 1;
    const seen = new Set();
    const sequential = seasons.every((season) => season.index > 0 && !seen.has(season.index) && (seen.add(season.index), true));
    if (sequential) seasons.sort((a, b) => a.index - b.index);
    else seasons.forEach((season, i) => { season.index = i + 1; });
    return seasons;
  }

  async function loadSeasonChoices(id, detailRequestID) {
    try {
      const album = await request("/api/v1/series/" + encodeURIComponent(id) + "/seasons");
      if (detailRequestID !== state.detailRequestId || state.playback.seriesId !== id) return;
      const seasons = normalizeSeasons(album.seasons || []);
      const section = $("#season-section");
      const list = $("#season-list");
      if (!section || !list) return;
      if (seasons.length <= 1) { section.hidden = true; return; }
      $("#season-count").textContent = seasons.length + " 季";
      list.innerHTML = seasons.map((season) => {
        const active = season.series_id === id;
        const episodeCount = Number(season.episode_count) || 0;
        const disabled = episodeCount <= 0;
        return '<button type="button" class="season-chip' + (active ? ' active' : '') +
          '" data-series-id="' + escapeHTML(season.series_id) + '" aria-pressed="' + (active ? "true" : "false") + '"' +
          (disabled ? ' disabled title="该季暂未上线或没有可用剧集"' : '') + '>第 ' + season.index + ' 季' +
          (episodeCount > 0 ? '<small>' + episodeCount + ' 集</small>' : '') + '</button>';
      }).join("");
      list.addEventListener("click", (event) => {
        const button = event.target.closest(".season-chip");
        if (!button || button.disabled || button.dataset.seriesId === id) return;
        openDetail(button.dataset.seriesId);
      });
    } catch (error) {
      if (detailRequestID !== state.detailRequestId || state.playback.seriesId !== id) return;
      const section = $("#season-section");
      const list = $("#season-list");
      if (!section || !list) return;
      $("#season-count").textContent = "载入失败";
      list.innerHTML = '<span class="season-load-error">季列表暂时载入失败</span><button id="season-retry" class="season-retry" type="button">重试</button>';
      $("#season-retry").addEventListener("click", () => loadSeasonChoices(id, detailRequestID));
      console.warn("[seasons] load failed", error);
    }
  }

  let watchHistoryEntry = false;
  let closingFromPopstate = false;
  let browseScrollY = 0;

  function parseWatchRoute() {
    const match=String(window.location.hash||"").match(/^#\/series\/([^/?#]+)(?:\?ep=(\d+))?/);
    if(!match)return null;
    try{return {id:decodeURIComponent(match[1]),episode:Number(match[2])||0};}
    catch(_){return {id:match[1],episode:Number(match[2])||0};}
  }

  function setWatchRoute(id,episode,replace) {
    if(!window.history||!window.history.pushState)return;
    const hash="#/series/"+encodeURIComponent(id)+(Number(episode)>0?"?ep="+Number(episode):"");
    const inWatch=String(window.location.hash||"").startsWith("#/series/");
    const prior=window.history.state&&typeof window.history.state==="object"?window.history.state:{};
    if(replace||inWatch) {
      window.history.replaceState(Object.assign({},prior,{bxgWatch:true,seriesId:String(id),episode:Number(episode)||0}),"",hash);
    } else {
      browseScrollY=window.scrollY||0;
      window.history.pushState({bxgWatch:true,seriesId:String(id),episode:Number(episode)||0},"",hash);
      watchHistoryEntry=true;
    }
  }

  function saveLastEpisode(id,number) {
    try{localStorage.setItem("beixiaoguo.last-episode:"+id,String(Number(number)||1));}catch(_){}
  }
  function getLastEpisode(id) {
    try{return Number(localStorage.getItem("beixiaoguo.last-episode:"+id))||0;}catch(_){return 0;}
  }
  function getSavedProgress(id,episodeID) {
    try{return Math.max(0,Number(localStorage.getItem("beixiaoguo.progress:"+id+":"+episodeID))||0);}catch(_){return 0;}
  }
  let lastProgressSavedAt=0;
  function saveCurrentProgress(force) {
    const video=$("#web-player"),p=state.playback;
    if(!video||p.index<0||!p.seriesId||!Number.isFinite(video.currentTime))return;
    if(!force) {
      if(video.paused)return;
      const now=Date.now();if(now-lastProgressSavedAt<8000)return;lastProgressSavedAt=now;
    } else {
      lastProgressSavedAt=Date.now();
    }
    const ep=p.episodes[p.index];if(!ep||!ep.id)return;
    try {
      localStorage.setItem("beixiaoguo.progress:"+p.seriesId+":"+ep.id,String(Math.floor(Math.max(0,video.currentTime))));
      saveLastEpisode(p.seriesId,ep.number||p.index+1);
    } catch(_){}
  }

  function renderEpisodeRanges(episodes,activeIndex) {
    const tabs=$("#episode-range-tabs"),grid=$("#detail-content .episode-grid");
    if(!grid)return;
    const pageSize=30,pageCount=Math.max(1,Math.ceil((episodes||[]).length/pageSize));
    const selectedPage=Math.max(0,Math.min(pageCount-1,Math.floor(Math.max(0,activeIndex)/pageSize)));
    const paint=(page)=>{
      const start=page*pageSize,chunk=(episodes||[]).slice(start,start+pageSize);
      grid.innerHTML=chunk.map((ep,offset)=>{
        const index=start+offset,number=ep.number||index+1;
        return '<button class="episode-chip'+((index===state.playback.index||(state.playback.index<0&&index===activeIndex))?' playing':'')+'" type="button" data-episode-id="'+escapeHTML(ep.id)+'" data-episode-number="'+escapeHTML(number)+'"'+(ep.playable===false?' disabled title="当前分集不可播放"':'')+'>第 '+escapeHTML(number)+' 集</button>';
      }).join("");
      if(tabs)tabs.querySelectorAll("button").forEach((button,index)=>button.classList.toggle("active",index===page));
      const count=$("#watch-ep-count");if(count)count.textContent=(episodes||[]).length+" 集";
      const scroller=$("#episode-scroll");if(scroller)scroller.scrollTop=0;
    };
    if(tabs){
      tabs.hidden=pageCount<=1;
      tabs.innerHTML=pageCount<=1?"":Array.from({length:pageCount},(_,page)=>{
        const first=page*pageSize+1,last=Math.min((episodes||[]).length,(page+1)*pageSize);
        return '<button type="button" class="debug-tab'+(page===selectedPage?' active':'')+'" data-episode-page="'+page+'">'+first+"–"+last+"</button>";
      }).join("");
      tabs.onclick=(event)=>{const button=event.target.closest("[data-episode-page]");if(button)paint(Number(button.dataset.episodePage)||0);};
    }
    paint(selectedPage);
  }

  async function openDetail(id, requestedEpisode, fromRoute) {
    if (!id) return;
    requestedEpisode=Number(requestedEpisode)||0;
    if(!fromRoute)setWatchRoute(id,requestedEpisode,false);
    const detailRequestID = ++state.detailRequestId;
    stopPlayback();
    const dialog = $("#detail-dialog");
    const body = $("#detail-content");
    body.innerHTML = '<div class="empty-state">正在载入剧集详情…</div>';
    if (!dialog.open) dialog.showModal();
    try {
      const detail = await request("/api/v1/series/" + encodeURIComponent(id) + "/detail");
      if (detailRequestID !== state.detailRequestId) return;
      const series = detail.series || {};
      const episodes = detail.episodes || [];
      const hasMultiSeason = !!(series.is_multi_season || series.related_album_id);
      const title = series.title || "贝小果短剧";
      const cover = safeImage(series.cover_url || series.coverUrl);
      const fav = state.favorites.some((entry) => entry.id === id);
      $("#detail-dialog").classList.add("watch-mode");
      if(document.body&&document.body.classList) document.body.classList.add("in-watch-view");
      state.playback = {seriesId:id,seriesTitle:title,seriesCover:cover,seriesArtworkDataURL:"",episodes:episodes,index:-1,quality:playbackPrefs.quality,speed:playbackPrefs.speed,requestId:0,temporaryBoost:false};
      const explicitEpisodeIndex = requestedEpisode > 0 ? episodes.findIndex((ep,index) =>
        ep && ep.playable !== false && ep.id && Number(ep.number || index + 1) === requestedEpisode
      ) : -1;
      const savedEpisodeNumber = requestedEpisode > 0 ? requestedEpisode : getLastEpisode(id);
      let initialIndex = savedEpisodeNumber > 0 ? episodes.findIndex((ep,index) =>
        ep && ep.playable !== false && ep.id && Number(ep.number || index + 1) === savedEpisodeNumber
      ) : -1;
      if (initialIndex < 0) initialIndex = findPlayableEpisode(-1, 1);
      const initialEpisode = initialIndex >= 0 ? episodes[initialIndex] : null;
      const initialProgress = initialEpisode ? getSavedProgress(id, initialEpisode.id) : 0;
      body.innerHTML =
        '<div class="watch-page">' +
          '<header class="watch-topbar">' +
          '<button id="watch-back" class="subtle-button" type="button">← 返回片库</button>' +
          '<div class="watch-topbar-title"><h2 id="watch-title">' + escapeHTML(title) + '</h2>' +
          '<span id="watch-subtitle" class="detail-meta">' + escapeHTML((series.right_text || series.subtitles || "贝小果片库") + " · " + episodes.length + " 集") + '</span></div>' +
          '<button id="watch-debug-button" class="player-action"' + (debugState.enabled ? "" : " hidden") + ' type="button">Debug</button>' +
          '<button id="favorite-toggle" class="player-action watch-favorite" type="button">' + (fav ? "♥ 已收藏" : "♡ 收藏") + '</button></header>' +
          '<div class="watch-layout">' +
            '<section class="watch-stage-col">' +
              '<section id="playback-panel" class="playback-panel">' +
                '<div class="player-toolbar"><span id="player-caption">' + escapeHTML(title + " · 选择剧集") + '</span>' +
                '<label class="quality-control">画质 <select id="player-quality" aria-label="画质"><option value="best">自动</option></select></label>' +
                '<label class="quality-control">倍速 <select id="player-speed" aria-label="播放速度">' +
                '<option value="0.5">0.5×</option><option value="0.75">0.75×</option><option value="1" selected>1×</option>' +
                '<option value="1.25">1.25×</option><option value="1.5">1.5×</option><option value="2">2×</option>' +
                '<option value="2.5">2.5×</option><option value="3">3×</option></select></label>' +
                '<button id="player-cast" class="player-action" type="button" title="接力到其他设备">接力</button>' +
                '<button id="player-pip" class="player-action" type="button" hidden>画中画</button>' +
                '<button id="player-web-fullscreen" class="player-action" type="button" aria-pressed="false">网页全屏</button>' +
                '<button id="player-fullscreen" class="player-action" type="button">系统全屏</button>' +
                '<button id="player-close" class="player-close" type="button">返回片库</button></div>' +
                '<div id="player-stage" class="player-stage">' +
                  '<video id="web-player" controls playsinline webkit-playsinline disableRemotePlayback x-webkit-airplay="deny" preload="metadata"' +
                  (cover ? ' poster="' + escapeHTML(cover) + '"' : '') + '></video>' +
                  '<video id="web-player-warm" class="player-warm-video" controls playsinline webkit-playsinline disableRemotePlayback x-webkit-airplay="deny" muted preload="none" aria-hidden="true" tabindex="-1"></video>' +
                  '<button id="player-idle-overlay" class="player-idle-overlay" type="button"' + (episodes.length ? "" : " disabled") + '>选择集数，立即开始播放</button>' +
                '</div>' +
                '<div class="player-nav"><button id="player-prev" type="button">上一集</button><button id="player-next" type="button">下一集</button></div>' +
                '<div id="playback-status" class="playback-status" role="status">选择集数开始播放</div>' +
              '</section>' +
            '</section>' +
            '<aside class="watch-sidebar">' +
              '<div class="detail-hero watch-series-card">' +
                (cover ? '<img data-series-id="' + escapeHTML(id) + '" data-original-src="' + escapeHTML(cover) + '" src="' + escapeHTML(cover) + '" alt="' + escapeHTML(title) + '">' : '<div class="poster-placeholder detail-placeholder">贝</div>') +
                '<div class="detail-copy"><div class="detail-meta">' + escapeHTML(series.right_text || series.subtitles || "贝小果片库") + '</div>' +
                '<h2>' + escapeHTML(title) + '</h2><p>' + escapeHTML(series.description || "暂无简介") + '</p></div></div>' +
              '<section id="season-section" class="season-section"' + (hasMultiSeason ? "" : " hidden") + '><div class="season-header"><h3 class="season-heading">选择季数</h3><span id="season-count" class="detail-meta">' + (hasMultiSeason ? "正在载入…" : "") + '</span></div><div id="season-list" class="season-list">' + (hasMultiSeason ? '<span class="season-loading">正在载入全部季…</span>' : "") + '</div></section>' +
              '<div class="episode-panel-head"><h3 class="episode-heading">选集 <small id="watch-ep-count" class="detail-meta">' + episodes.length + ' 集</small></h3><div id="episode-range-tabs" class="episode-range-tabs" hidden></div></div>' +
              '<div id="episode-scroll" class="episode-scroll"><div class="episode-grid"></div></div>' +
              '<div class="watch-description"><div class="detail-meta">播放说明</div><p>支持 0.5–3 倍速、按住临时 2×、上下滑切集和自动连播。选集区域独立滚动，播放器不会被长剧集目录推走。</p></div>' +
            '</aside>' +
          '</div>' +
        '</div>';

      const detailCoverImage = body.querySelector(".detail-hero img");
      if (detailCoverImage) {
        detailCoverImage.addEventListener("load", () => {
          if (state.playback.seriesId === id && state.playback.index >= 0) updateMediaSessionMetadata();
        }, {once:true});
      }
      if (hasMultiSeason) loadSeasonChoices(id, detailRequestID);
      $("#watch-back").addEventListener("click", () => $("#detail-dialog").close());
      $("#watch-debug-button").addEventListener("click", () => openDebugDrawer("playback"));
      $("#favorite-toggle").addEventListener("click", () => toggleFavorite(normalize(series)));
      body.querySelector(".episode-grid").addEventListener("click", (event) => {
        const button = event.target.closest(".episode-chip");
        if (!button || button.disabled) return;
        const index = episodes.findIndex((ep) => String(ep.id) === button.dataset.episodeId);
        if (index >= 0) playEpisodeAt(index);
      });
      const idleOverlay = $("#player-idle-overlay");
      if (idleOverlay && initialEpisode) {
        const epNumber = initialEpisode.number || initialIndex + 1;
        if (initialProgress > 5) {
          const mins = Math.floor(initialProgress / 60);
          const secs = String(Math.floor(initialProgress % 60)).padStart(2, "0");
          idleOverlay.textContent = "▶ 继续播放 第 " + epNumber + " 集（" + mins + ":" + secs + "）";
        } else {
          idleOverlay.textContent = "▶ 开始播放 第 " + epNumber + " 集";
        }
      }
      idleOverlay.addEventListener("click", () => {
        if (state.playback.index >= 0) startPlayback(state.playback.index, state.playback.quality, 0);
        else if (initialIndex >= 0) playEpisodeAt(initialIndex, initialProgress > 5 ? initialProgress : 0);
      });
      renderEpisodeRanges(episodes, initialIndex);
      $("#player-close").addEventListener("click", async () => {
        const panel = $("#playback-panel");
        const video = $("#web-player");
        if (isPlayerSystemFullscreen(panel, video)) {
          await exitPlayerSystemFullscreen(video).catch(() => {});
          syncSystemFullscreenButton();
          return;
        }
        if (panel.classList.contains("web-fullscreen")) {
          setPlayerWebFullscreen(false);
          return;
        }
        $("#detail-dialog").close();
      });
      $("#player-prev").addEventListener("click", () => changeEpisode(-1));
      $("#player-next").addEventListener("click", () => changeEpisode(1));
      $("#player-cast").addEventListener("click", openCastPicker);
      bindHoldToAccelerate($("#pip-hold-speed"));
      $("#player-pip").addEventListener("click", togglePictureInPicture);
      syncPictureInPictureButton();
      $("#player-web-fullscreen").addEventListener("click", () => {
        const panel = $("#playback-panel");
        setPlayerWebFullscreen(!panel.classList.contains("web-fullscreen"));
      });
      $("#player-speed").addEventListener("change", (event) => {
        state.playback.speed = Number(event.target.value) || 1;
        savePlaybackPreferences({speed:state.playback.speed});
        $("#web-player").playbackRate = state.playback.temporaryBoost ? 2 : state.playback.speed;
        syncPlaybackStatus();
      });
      $("#player-quality").addEventListener("change", () => {
        const video = $("#web-player");
        const position = Number.isFinite(video.currentTime) ? video.currentTime : 0;
        const quality = $("#player-quality").value;
        if(ALLOWED_DEFAULT_QUALITIES.includes(quality)) savePlaybackPreferences({quality});
        startPlayback(state.playback.index, quality, position);
      });
      const video = $("#web-player");
      bindPromotedVideoEvents(video);
      bindPromotedVideoEvents($("#web-player-warm"));

      let touchStart = null;
      let touchMoved = false;
      let touchBoosted = false;
      let holdTimer = 0;
      const stage = $("#player-stage");
      const toolbar = $("#playback-panel .player-toolbar");
      stage.addEventListener("click", () => showFullscreenPlayerControls());
      toolbar.addEventListener("pointerdown", () => showFullscreenPlayerControls(5000));
      toolbar.addEventListener("focusin", () => showFullscreenPlayerControls(8000));
      stage.addEventListener("touchstart", (event) => {
        if (event.touches.length !== 1) return;
        const touch = event.touches[0];
        touchStart = {x:touch.clientX,y:touch.clientY};
        touchMoved = false;
        touchBoosted = false;
        window.clearTimeout(holdTimer);
        holdTimer = window.setTimeout(() => {
          if (touchStart && !touchMoved) touchBoosted = beginTemporaryBoost();
        }, 230);
      }, {passive:true});
      stage.addEventListener("touchmove", (event) => {
        if (!touchStart || !event.touches.length) return;
        const dx = event.touches[0].clientX - touchStart.x;
        const dy = event.touches[0].clientY - touchStart.y;
        if (Math.abs(dx) > 14 || Math.abs(dy) > 14) {
          touchMoved = true;
          window.clearTimeout(holdTimer);
          if (touchBoosted) endTemporaryBoost();
          touchBoosted = false;
        }
      }, {passive:true});
      stage.addEventListener("touchend", (event) => {
        window.clearTimeout(holdTimer);
        if (!touchStart || !event.changedTouches.length) return;
        const dx = event.changedTouches[0].clientX - touchStart.x;
        const dy = event.changedTouches[0].clientY - touchStart.y;
        const wasBoosted = touchBoosted;
        touchStart = null;
        touchBoosted = false;
        if (wasBoosted) {
          endTemporaryBoost();
          return;
        }
        if (!touchMoved) {
          showFullscreenPlayerControls();
          return;
        }
        if (Math.abs(dy) < 55 || Math.abs(dy) < Math.abs(dx) * 1.25) return;
        changeEpisode(dy < 0 ? 1 : -1);
      }, {passive:true});
      stage.addEventListener("touchcancel", () => {
        window.clearTimeout(holdTimer);
        touchStart = null;
        touchMoved = false;
        if (touchBoosted) endTemporaryBoost();
        touchBoosted = false;
      }, {passive:true});
      stage.addEventListener("contextmenu", (event) => event.preventDefault());
      $("#player-fullscreen").addEventListener("click", togglePlayerSystemFullscreen);
      syncSystemFullscreenButton();
      if (explicitEpisodeIndex >= 0 && initialIndex === explicitEpisodeIndex) {
        playEpisodeAt(initialIndex, initialProgress > 5 ? initialProgress : 0);
      }
    } catch (error) {
      if (detailRequestID !== state.detailRequestId) return;
      body.innerHTML = '<div class="empty-state">' + escapeHTML(error.message || "详情载入失败") +
        '<div class="detail-retry-wrap"><button id="detail-retry" class="load-more" type="button">重试加载</button></div></div>';
      $("#detail-retry").addEventListener("click", () => openDetail(id, requestedEpisode, true));
    }
  }


  function bindPromotedVideoEvents(v){
    if(!v||v.dataset.bxgPlaybackEvents==="1")return;
    v.dataset.bxgPlaybackEvents="1";
    const active=()=>v.id==="web-player";
    v.addEventListener("playing",()=>{
      if(!active()){try{v.pause();}catch(_){}resetStandbyToStart(v);return;}
      setPlaybackActivity(true);syncPlaybackStatus("正在播放");setMediaSessionPlaybackState("playing");
    });
    v.addEventListener("pause",()=>{if(active()){saveCurrentProgress(true);endTemporaryBoost();setPlaybackActivity(false);syncPlaybackStatus();setMediaSessionPlaybackState("paused");}});
    v.addEventListener("ratechange",()=>{if(active()){syncPlaybackStatus();updateMediaSessionPositionState();}});
    v.addEventListener("timeupdate",()=>{
      if(!active()){
        if(!v.paused){try{v.pause();}catch(_){}resetStandbyToStart(v);}
        return;
      }
      updateMediaSessionPositionState();saveCurrentProgress();maybeScheduleNearEndPrewarm(v);
    });
    v.addEventListener("durationchange",()=>{if(active())updateMediaSessionPositionState();});
    v.addEventListener("seeked",()=>{if(active()){saveCurrentProgress(true);updateMediaSessionPositionState();maybeScheduleNearEndPrewarm(v);}});
    v.addEventListener("loadedmetadata",()=>{if(active()){syncPictureInPictureButton();updateMediaSessionPositionState();}});
    v.addEventListener("enterpictureinpicture",()=>{if(active()){syncPictureInPictureButton();syncPictureInPictureHoldButton();}});
    v.addEventListener("leavepictureinpicture",()=>{if(active()){endTemporaryBoost();syncPictureInPictureButton();syncPictureInPictureHoldButton();}});
    v.addEventListener("webkitpresentationmodechanged",()=>{if(active()){syncPictureInPictureButton();syncPictureInPictureHoldButton();}});
    v.addEventListener("webkitbeginfullscreen",()=>{if(active())syncSystemFullscreenButton();});
    v.addEventListener("webkitendfullscreen",()=>{if(active())syncSystemFullscreenButton();});
    v.addEventListener("ended",()=>handlePlaybackVideoEnded(v));
    v.addEventListener("error",()=>{
      const isActive=active(),e=v.error;
      if(isActive){endTemporaryBoost();setPlaybackActivity(false);setMediaSessionPlaybackState("paused");}
      recordDebugEvent(isActive?"playback.video-error":"playback.standby-video-error",isActive?"error":"debug",{
        media_error_code:e&&e.code||0,media_error_message:e&&e.message||"",ready_state:v.readyState,network_state:v.networkState,
        video_width:v.videoWidth||0,video_height:v.videoHeight||0,current_time:Number(v.currentTime)||0,
        backend:state.playback.activeBackend||getPlaybackBackend(),active:isActive
      },"playback");
      if(!isActive||v.onerror)return;
      if(state.playback.activeBackend==="route-b"){
        const index=state.playback.index,quality=state.playback.quality,time=Math.max(0,Number(v.currentTime)||0);
        showToast("Route B 播放出错，正在自动回退 N1 兼容代理");
        void startPlayback(index,quality,time,true);
      }else{
        const status=$("#playback-status");
        if(status)status.textContent="播放遇到媒体错误；可点击重试或切换画质。";
      }
    });
  }

  function handlePlaybackVideoEnded(v){
    if(!v||v.id!=="web-player")return;
    endTemporaryBoost();
    setPlaybackActivity(false);
    setMediaSessionPlaybackState("paused");
    if(state.playback.index<0)return;
    const nextIndex=findPlayableEpisode(state.playback.index,1);
    if(nextIndex>=0&&playbackPrefs.autoplayNext){
      showToast("本集播放完毕，自动播放下一集");
      const backend=state.playback.activeBackend||getPlaybackBackend(),standby=routeBStandbySession;
      if(effectiveTransitionMode()==="b"&&standby&&standby.index===nextIndex&&canUseDualVideoSwap(v)){
        const expectedRequestId=state.playback.requestId,expectedSeriesId=state.playback.seriesId;
        void promoteRouteBStandby(nextIndex).then(promoted=>{
          if(!promoted&&$("#detail-dialog")?.open&&state.playback.requestId===expectedRequestId&&state.playback.seriesId===expectedSeriesId)playEpisodeAt(nextIndex);
        }).catch(error=>{
          recordDebugEvent("playback.route-b.promote-failed","warn",{error:String(error&&error.message||error)},"playback");
          if($("#detail-dialog")?.open&&state.playback.requestId===expectedRequestId&&state.playback.seriesId===expectedSeriesId)playEpisodeAt(nextIndex);
        });
      }else playEpisodeAt(nextIndex);
    }else if(nextIndex>=0)$("#playback-status").textContent="本集已结束 · 自动连播已关闭";
    else $("#playback-status").textContent="本剧已播放完毕";
  }

  function findPlayableEpisode(from, direction) {
    const episodes = state.playback.episodes || [];
    for (let index = from + direction; index >= 0 && index < episodes.length; index += direction) {
      if (episodes[index] && episodes[index].playable !== false && episodes[index].id) return index;
    }
    return -1;
  }

  function changeEpisode(direction) {
    const index = findPlayableEpisode(state.playback.index, direction);
    if (index < 0) {
      showToast(direction > 0 ? "已经是最后一集" : "已经是第一集");
      return;
    }
    playEpisodeAt(index);
  }

  function playEpisodeAt(index,resumeAt){
    cancelCastPickerRequest(false);
    const episode=state.playback.episodes[index];
    if(!episode||episode.playable===false||!episode.id)return;
    const activeBackend=state.playback.activeBackend||getPlaybackBackend();
    if(!(Number(resumeAt)>0)&&effectiveTransitionMode()==="b"&&routeBStandbySession&&
       routeBStandbySession.index===index&&canUseDualVideoSwap($("#web-player"))){
      const expectedRequestId=state.playback.requestId,expectedSeriesId=state.playback.seriesId;
      void promoteRouteBStandby(index).then(promoted=>{
        if(!promoted&&$("#detail-dialog")?.open&&state.playback.requestId===expectedRequestId&&state.playback.seriesId===expectedSeriesId)
          void startPlayback(index,state.playback.quality,0,activeBackend==="proxy");
      }).catch(error=>{
        recordDebugEvent("playback.route-b.promote-failed","warn",{error:String(error&&error.message||error)},"playback");
        if($("#detail-dialog")?.open&&state.playback.requestId===expectedRequestId&&state.playback.seriesId===expectedSeriesId)
          void startPlayback(index,state.playback.quality,0,activeBackend==="proxy");
      });
      return;
    }
    state.playback.index=index;
    saveLastEpisode(state.playback.seriesId,episode.number||index+1);
    if(String(window.location.hash||"").startsWith("#/series/"))setWatchRoute(state.playback.seriesId,episode.number||index+1,true);
    renderEpisodeRanges(state.playback.episodes,index);
    startPlayback(index,state.playback.quality,Math.max(0,Number(resumeAt)||0));
  }

  async function startPlayback(index, quality, resumeAt, forceProxy) {
    const playback = state.playback;
    const episode = playback.episodes[index];
    if (!episode || !episode.id) return;
    playback.index = index;
    updateMediaSessionMetadata();
    setMediaSessionPlaybackState("paused");
    const requestID = ++playback.requestId;
    abortEpisodePreloads();
    cancelProxyPrewarmsExcept(episode.id,quality||playback.quality||"best");
    standbyArmedForRequestId=0;
    proxyPrewarmArmedForRequestId=0;
    const episodeNumber = episode.number || index + 1;
    const panel = $("#playback-panel");
    const video = $("#web-player");
    const status = $("#playback-status");
    const caption = $("#player-caption");
    const qualitySelect = $("#player-quality");
    const speedSelect = $("#player-speed");
    const backend = forceProxy ? "proxy" : getPlaybackBackend();
    let fallbackStarted = false;
    const autoFallbackToProxy = (reason) => {
      if (backend !== "route-b" || forceProxy || fallbackStarted || requestID !== playback.requestId) return false;
      fallbackStarted = true;
      recordDebugEvent("playback.route-b.auto-fallback", "warn", {
        reason:String(reason || "Route B failed"), episode_number:episodeNumber,
        time:Number(video.currentTime)||0, requested_quality:quality || playback.quality
      }, "playback");
      showToast("Route B 当前分集不兼容，已自动切回 N1 代理继续播放");
      void startPlayback(index, quality, Math.max(0, Number(video.currentTime) || Number(resumeAt) || 0), true);
      return true;
    };
    playback.activeBackend = backend;
    panel.hidden = false;
    const idleOverlay = $("#player-idle-overlay");
    if (idleOverlay) idleOverlay.hidden = true;
    recordDebugEvent("playback.start", "info", {
      episode_number:episodeNumber, quality:quality || playback.quality || "best",
      backend, resume_at:Number(resumeAt)||0
    }, "playback");
    caption.textContent = playback.seriesTitle + " · 第 " + episodeNumber + " 集";
    status.textContent = "正在解析播放地址…";
    endTemporaryBoost();

    try {
      await stopRouteBStandby();
      await stopRouteBPlayback();
      if (requestID !== playback.requestId) return;
      video.onerror = null;
      video.pause();
      video.removeAttribute("src");
      video.removeAttribute("crossorigin");
      video.load();

      const chosen = quality || playback.quality || "best";
      let info = backend === "proxy" ? takeValidProxyPrewarm(episode, chosen)
        : backend === "route-b" ? takeRouteBMaterial(episode, chosen) : null;
      if(!info&&backend==="proxy"){
        const prewarmKey=proxyPrewarmKey(episode,chosen),pending=proxyPrewarmInFlight.get(prewarmKey);
        if(pending){
          const candidate=await pending.promise;
          proxyPrewarmCache.delete(prewarmKey);
          const expires=parseStandbyExpiryMs(candidate);
          if(candidate&&(expires===0||expires>Date.now()+60000))info=candidate;
        }
        if(requestID!==playback.requestId)return;
      }
      if(!info){
        if(backend==="route-b"){
          info=await getRouteBMaterial(episode,chosen);
        }else{
          const playQuery=new URLSearchParams({quality:chosen});
          info=await request("/api/v1/play/"+encodeURIComponent(episode.id)+"?"+playQuery.toString());
        }
      }
      if(requestID!==playback.requestId)return;
      playback.quality = info.quality || chosen;
      qualitySelect.innerHTML = (info.available_qualities || []).map((item) =>
        '<option value="' + escapeHTML(item.label) + '">' + escapeHTML(item.label) + (item.codec ? " · " + escapeHTML(item.codec) : "") + '</option>'
      ).join("");
      if (!qualitySelect.options.length) qualitySelect.innerHTML = '<option value="best">自动</option>';
      qualitySelect.value = playback.quality;
      speedSelect.value = String(playback.speed || 1);

      const target = Math.max(0, Number(resumeAt) || 0);
      video.onerror = () => {
        const code = video.error ? video.error.code : 0;
        recordDebugEvent("playback.media-element-error", "error", {
          media_error_code:code, ready_state:video.readyState, network_state:video.networkState,
          current_time:Number(video.currentTime)||0, duration:Number(video.duration)||0,
          width:video.videoWidth, height:video.videoHeight, backend
        }, "playback");
        if (autoFallbackToProxy("HTMLMediaElement error " + code)) return;
        status.textContent = backend === "route-b"
          ? "Route B 播放中断（媒体错误 " + code + "）；请查看 Debug 诊断。"
          : "浏览器无法播放此视频（媒体错误 " + code + "）。可查看 Debug 诊断或尝试切换画质。";
        if (idleOverlay) { idleOverlay.hidden = false; idleOverlay.textContent = status.textContent; }
      };

      if (info.protected && backend === "route-b") {
        const keyHex = String(info.clear_key_hex || "");
        if (!/^[a-fA-F0-9]{32}$/.test(keyHex)) {
          throw new Error("Route B 未取得有效的 16 字节 CENC 密钥；请切回 N1 兼容代理路线。");
        }
        const candidates = [info.src].concat(Array.isArray(info.backup_sources) ? info.backup_sources : [])
          .map((raw) => {
            try {
              const url = new URL(String(raw || ""), window.location.origin);
              if (url.protocol !== "https:" || url.origin === window.location.origin ||
                  url.username || url.password) return null;
              return url;
            } catch (_) {
              return null;
            }
          })
          .filter((url, index, all) => url && all.findIndex((candidate) => candidate.href === url.href) === index);
        if (!candidates.length) {
          throw new Error("Route B 未取得有效的 HTTPS 上游地址；请切回 N1 兼容代理路线。");
        }
        video.crossOrigin = "anonymous";
        status.textContent = "Route B 正在启动浏览器 Range/WASM 解密和双轨 MSE…";
        const routeBModule = await import("/assets/route-b.js?v=0.1.57");
        if (requestID !== playback.requestId) return;

        let session = null;
        let lastFailure = "MSE startup failed";
        for (const mediaURL of candidates) {
          const controller = new AbortController();
          routeBStartupAbortController = controller;
          const startupPromise = routeBModule.runRouteBContinuous(video, {
            url: mediaURL.href,
            keyHex,
            episodeNumber,
            episodeId:episode.id,
            cacheKey:episodeCacheKey(episode,info.quality || chosen),
            mediaHost: mediaURL.hostname,
            codec: String(info.codec || ""),
            expiresAt: Number(info.expires_at_unix) || 0
          }, (event) => {
            if (!event || !event.event) return;
            recordDebugEvent(event.event, event.level || (event.event.endsWith(".failed") ? "error" : "info"), {
              episode_number:episodeNumber, media_host:mediaURL.hostname, detail:event.detail || {}
            }, "playback");
            if (event.event === "playback.cenc.route-b.continuous.ready") {
              status.textContent = "Route B 已建立双轨连续缓冲，正在开始播放…";
            } else if (event.event === "playback.cenc.route-b.continuous.failed") {
              const kind = String(event.detail && event.detail.failureClass || "未知错误");
              status.textContent = "Route B 初始化失败（" + kind + "），正在自动回退到 N1 代理…";
              autoFallbackToProxy("Route B: " + kind);
            }
          }, {startTime:target,signal:controller.signal,startupGopCount:effectiveTransitionSettings().gops,bufferAheadSeconds:effectiveTransitionSettings().ahead,backBufferSeconds:effectiveTransitionSettings().back});
          routeBStartupPromise = startupPromise;
          try {
            session = await startupPromise;
          } catch (error) {
            if (controller.signal.aborted) throw error;
            lastFailure = String(error && error.message || error || lastFailure);
            session = null;
          } finally {
            if (routeBStartupPromise === startupPromise) routeBStartupPromise = null;
            if (routeBStartupAbortController === controller) routeBStartupAbortController = null;
          }
          if (controller.signal.aborted) {
            if (requestID !== playback.requestId) return;
            throw new Error("Route B 启动已取消");
          }
          if (requestID !== playback.requestId) {
            if (session && typeof session.stop === "function") await session.stop({ restoreOriginal: false });
            return;
          }
          if (session && session.ok === true && typeof session.stop === "function") break;
          lastFailure = String(session && (session.failureClass || session.verdictCode) || lastFailure);
          session = null;
        }
        if (!session) {
          throw new Error("Route B 连续播放初始化失败：" + lastFailure + "。已尝试主源及可用备源。");
        }
        routeBPlaybackDisposer = () => session.stop({ restoreOriginal: false });
        status.textContent = "Route B 已就绪，浏览器正在直接读取上游媒体。";
      } else {
        playback.activeBackend = "proxy";
        video.removeAttribute("crossorigin");
        if (target > 0) {
          video.addEventListener("loadedmetadata", () => {
            if (requestID !== playback.requestId) return;
            try { video.currentTime = Math.min(target, Math.max(0, video.duration - 1)); } catch (_) {}
          }, { once: true });
        }
        status.textContent = "已取得 " + (info.quality || "自动") + " 播放流" +
          (info.protected ? " · N1 正在按需解密" : " · 明文 MP4") + "。正在连接视频…";
        video.src = info.src;
        video.load();
      }
      video.playbackRate = playback.speed || 1;
      try {
        await video.play();
        if (requestID === playback.requestId) syncPlaybackStatus("正在播放");
      } catch (_) {
        if (requestID === playback.requestId) {
          status.textContent = "播放地址已就绪，点击视频播放键开始。";
          setMediaSessionPlaybackState("paused");
        }
      }
      updateEpisodeButtons();if(requestID===playback.requestId&&playback.activeBackend==="route-b")void scheduleEpisodePreloads(index,requestID);
    } catch (error) {
      if (requestID !== playback.requestId) return;
      recordDebugEvent("playback.start-failed", "error", {
        episode_number:episodeNumber, backend, error:String(error && error.message || error)
      }, "playback");
      if (autoFallbackToProxy(error && error.message || error)) return;
      if (backend === "route-b") await stopRouteBPlayback();
      status.textContent = error.message || "播放初始化失败";
      if (idleOverlay) { idleOverlay.hidden = false; idleOverlay.textContent = status.textContent; }
      showToast(error.message || "播放初始化失败");
    }
  }

  function updateEpisodeButtons() {
    const playback = state.playback;
    const previous = $("#player-prev");
    const next = $("#player-next");
    if (previous) previous.disabled = findPlayableEpisode(playback.index, -1) < 0;
    if (next) next.disabled = findPlayableEpisode(playback.index, 1) < 0;
    document.querySelectorAll(".episode-chip").forEach((button) => {
      button.classList.toggle("playing", button.dataset.episodeId === String(playback.episodes[playback.index]?.id || ""));
    });
  }

  let castPickerSequence = 0;
  let castAbortController = null;
  let castResumePlayback = null;

  function cancelCastPickerRequest(resumePlayback) {
    castPickerSequence++;
    if (castAbortController) {
      try { castAbortController.abort(); } catch (_) {}
      castAbortController = null;
    }
    const resume = castResumePlayback;
    castResumePlayback = null;
    if (resumePlayback && typeof resume === "function") {
      try { resume(); } catch (_) {}
    }
  }

  function getHandoffSenderIdentity() {
    const ua = navigator.userAgent || "";
    const isIPad = /iPad/.test(ua) || (navigator.platform === "MacIntel" && navigator.maxTouchPoints > 1);
    const isIPhone = /iPhone|iPod/.test(ua);
    const isAndroid = /Android/i.test(ua);
    const platform = isIPad || isIPhone ? "ios" : (isAndroid ? "android" : "web");
    const sender_device_type = isIPad ? "tablet" : "phone";
    const sender_name = isIPad ? "iPad 浏览器" : (isIPhone ? "iPhone 浏览器" : (isAndroid ? "Android 浏览器" : "桌面浏览器"));
    let sender_device_id = "";
    try {
      sender_device_id = localStorage.getItem("beixiaoguo.handoff.deviceID") || "";
      if (!sender_device_id) {
        sender_device_id = globalThis.crypto?.randomUUID?.() || ("web-" + Date.now().toString(36) + "-" + Math.random().toString(36).slice(2));
        localStorage.setItem("beixiaoguo.handoff.deviceID", sender_device_id);
      }
    } catch (_) {
      sender_device_id = globalThis.crypto?.randomUUID?.() || ("web-" + Date.now().toString(36));
    }
    return { sender_name, sender_device_id, sender_device_type, sender_platform: platform };
  }

  function clampHandoffPositionSeconds(position, duration) {
    const pos = Number(position);
    if (!Number.isFinite(pos) || pos <= 0) return 0;
    const dur = Number(duration);
    if (Number.isFinite(dur) && dur > 2 && pos >= dur - 1.5) return Math.max(0, dur - 2);
    return pos;
  }

  async function openCastPicker() {
    cancelCastPickerRequest(true);
    const playback = state.playback;
    const episode = playback.episodes[playback.index];
    if (!episode || !playback.seriesId) {
      showToast("请先播放一集，再发起设备接力");
      return;
    }
    const targetSeriesId = playback.seriesId;
    const targetEpisodeId = String(episode.id || "");
    const targetEpisodeNumber = Number(episode.number) || playback.index + 1;
    const targetSeriesTitle = String(playback.seriesTitle || "").slice(0, 120);
    const dialog = $("#cast-dialog");
    const content = $("#cast-dialog-content");
    const controller = new AbortController();
    const seq = ++castPickerSequence;
    castAbortController = controller;
    const isSameActiveEpisode = () => {
      const current = state.playback.episodes[state.playback.index];
      return state.playback.seriesId === targetSeriesId &&
        String(current && current.id || "") === targetEpisodeId;
    };
    content.innerHTML = '<div class="empty-state">正在搜索局域网内可接力的设备…</div>';
    if (!dialog.open) dialog.showModal();
    try {
      const result = await request("/api/v1/tv/devices", { signal: controller.signal });
      if (seq !== castPickerSequence || controller.signal.aborted || !dialog.open || !isSameActiveEpisode()) return;
      const devices = result.devices || [];
      if (!devices.length) {
        content.innerHTML = '<div class="cast-empty">' + escapeHTML(result.message || "没有发现可接力设备。请在目标设备开启接力播放，并确保它与 N1 位于同一局域网。") + '</div>';
        return;
      }
      content.innerHTML = devices.map((device) => {
        const subParts = [
          device.manufacturer,
          device.model && device.model !== device.name ? device.model : "",
          device.code ? "编号 " + device.code : ""
        ].filter(Boolean);
        return '<button type="button" class="cast-device" data-device-id="' + escapeHTML(device.device_id) + '">' +
          '<span class="cast-tv-icon">' + (device.device_type === "tablet" ? "📲" : (device.device_type === "phone" ? "📱" : "▣")) + '</span><span><strong>' +
          escapeHTML(device.name || (device.device_type === "tablet" ? "平板" : (device.device_type === "phone" ? "手机" : "电视"))) + '</strong>' +
          '<small>' + escapeHTML(subParts.join(" · ")) + '</small></span><span class="cast-chevron">›</span></button>';
      }).join("");
      content.querySelectorAll(".cast-device").forEach((button) => {
        button.addEventListener("click", async () => {
          if (button.disabled || seq !== castPickerSequence || controller.signal.aborted || !isSameActiveEpisode()) return;
          content.querySelectorAll("button").forEach((item) => { item.disabled = true; });
          button.classList.add("sending");
          const video = $("#web-player");
          const wasPlaying = !!(video && !video.paused && !video.ended);
          const position = clampHandoffPositionSeconds(video && video.currentTime, video && video.duration);
          const resumeIfNeeded = () => {
            if (!wasPlaying || !isSameActiveEpisode()) return;
            const currentVideo = $("#web-player");
            if (currentVideo && currentVideo.paused) {
              const pending = currentVideo.play();
              if (pending && typeof pending.catch === "function") pending.catch(() => {});
            }
          };
          castResumePlayback = resumeIfNeeded;
          if (wasPlaying && video) { try { video.pause(); } catch (_) {} }
          try {
            const reply = await request("/api/v1/tv/handoff", {
              method: "POST",
              headers: { "Content-Type": "application/json" },
              signal: controller.signal,
              body: JSON.stringify({
                device_id: button.dataset.deviceId,
                series_id: targetSeriesId,
                series_title: targetSeriesTitle,
                episode: targetEpisodeNumber,
                position_ms: Math.floor(position * 1000),
                ...getHandoffSenderIdentity()
              })
            });
            if (seq !== castPickerSequence || controller.signal.aborted || !dialog.open || !isSameActiveEpisode()) return;
            if (reply.device_id) button.dataset.deviceId = reply.device_id;
            if (reply.accepted) {
              if (isSameActiveEpisode()) {
                const currentVideo = $("#web-player");
                if (currentVideo) currentVideo.pause();
              }
              castResumePlayback = null;
              const peerName = reply.device_name || "目标设备";
              const title = reply.series_title ? "《" + reply.series_title + "》" : "";
              const episodeText = reply.episode ? "第 " + reply.episode + " 集" : "";
              showToast(reply.message || ("接力成功：" + peerName + " 已开始播放 " + title + episodeText));
              dialog.close();
            } else {
              resumeIfNeeded();
              if (castResumePlayback === resumeIfNeeded) castResumePlayback = null;
              content.querySelectorAll(".cast-device").forEach((item) => {
                item.disabled = false;
                item.classList.remove("sending");
              });
              showToast(reply.message || "目标设备没有接受播放任务");
            }
          } catch (error) {
            if (error && error.name === "AbortError") return;
            if (seq !== castPickerSequence || !dialog.open || !isSameActiveEpisode()) return;
            resumeIfNeeded();
            if (castResumePlayback === resumeIfNeeded) castResumePlayback = null;
            content.querySelectorAll(".cast-device").forEach((item) => {
              item.disabled = false;
              item.classList.remove("sending");
            });
            showToast(error.message || "设备接力失败");
          }
        });
      });
    } catch (error) {
      if (error && error.name === "AbortError") return;
      if (seq !== castPickerSequence || !dialog.open || !isSameActiveEpisode()) return;
      content.innerHTML = '<div class="cast-empty">' + escapeHTML(error.message || "设备搜索失败") + '</div>';
    }
  }

  $("#cast-dialog").addEventListener("close", () => {
    cancelCastPickerRequest(true);
  });

  function toggleFavorite(item) {
    const index = state.favorites.findIndex((entry) => entry.id === item.id);
    if (index >= 0) {
      state.favorites.splice(index, 1);
      showToast("已从收藏移除");
    } else {
      state.favorites.unshift(item);
      showToast("已加入收藏");
    }
    saveFavorites();
    if ($("#detail-dialog").open) {
      const button = $("#favorite-toggle");
      if (button) button.textContent = state.favorites.some((entry) => entry.id === item.id) ? "♥ 已收藏" : "♡ 收藏这部剧";
    }
    if (state.view === "mine") renderCards(state.favorites);
  }

  document.querySelectorAll(".nav-item").forEach((button) => {
    button.addEventListener("click", () => loadView(button.dataset.view, false));
  });
  $("#search-form").addEventListener("submit", (event) => {
    event.preventDefault();
    if (!$("#search-input").value.trim()) return;
    saveActiveView();
    state.searchType = "all";
    loadView("search", false, true);
  });
  $("#refresh-button").addEventListener("click", () => loadView(state.view, false, true));
  $("#load-more").addEventListener("click", () => loadView(state.view, true));
  $("#filter-tags").addEventListener("click", (event) => {
    const button = event.target.closest(".filter-tag");
    if (!button) return;
    const kind = button.dataset.filterKind;
    const value = button.dataset.filterValue;
    if (!kind || value == null) return;
    const changing =
      (kind === "channel" && value !== state.discoverChannel) ||
      (kind === "search-type" && value !== state.searchType) ||
      (kind === "rank-content" && value !== state.rankContent) ||
      (kind === "rank-board" && value !== state.rankBoard) ||
      (kind === "new-date" && value !== state.newDate);
    if (changing) saveActiveView();
    if (kind === "channel" && value !== state.discoverChannel) {
      state.discoverChannel = value;
      loadView("discover", false, true);
    } else if (kind === "search-type" && value !== state.searchType) {
      state.searchType = value;
      loadView("search", false, true);
    } else if (kind === "rank-content" && value !== state.rankContent) {
      state.rankContent = value;
      state.rankBoard = "";
      loadView("rank", false, true);
    } else if (kind === "rank-board" && value !== state.rankBoard) {
      state.rankBoard = value;
      loadView("rank", false, true);
    } else if (kind === "new-date" && value !== state.newDate) {
      state.newDate = value;
      loadView("new", false, true);
    }
  });
  window.addEventListener("scroll", () => {
    if (state.autoLoadScheduled) return;
    state.autoLoadScheduled = true;
    window.requestAnimationFrame(() => {
      state.autoLoadScheduled = false;
      maybeAutoLoadMore();
    });
  }, {passive:true});
  window.addEventListener("resize", maybeAutoLoadMore, {passive:true});
  // Capture load failures for catalogue, hero and detail images, not just grid cards.
  document.addEventListener("error", handleGridImageError, true);
  document.addEventListener("load",(event)=>{const image=event.target;if(image&&image.tagName==="IMG"&&debugState.enabled)recordDebugEvent("image.loaded","info",{title:image.alt||"",source:debugPath(image.currentSrc||image.src),width:image.naturalWidth,height:image.naturalHeight},"images");},true);
  $("#series-grid").addEventListener("click", (event) => {
    const card = event.target.closest(".series-card");
    if (card) openDetail(card.dataset.id);
  });
  $("#series-grid").addEventListener("keydown", (event) => {
    if (event.key !== "Enter" && event.key !== " ") return;
    const card = event.target.closest(".series-card");
    if (card) {
      event.preventDefault();
      openDetail(card.dataset.id);
    }
  });
  $("#dialog-close").addEventListener("click", () => $("#detail-dialog").close());
  $("#detail-dialog").addEventListener("close", () => {
    stopPlayback();
    setPlayerWebFullscreen(false);
    $("#detail-dialog").classList.remove("watch-mode");
    if(document.body&&document.body.classList) document.body.classList.remove("in-watch-view");
    if(closingFromPopstate) {
      closingFromPopstate=false;
      watchHistoryEntry=false;
    } else if(watchHistoryEntry&&window.history&&window.history.state&&window.history.state.bxgWatch) {
      watchHistoryEntry=false;
      window.history.back();
    } else if(String(window.location.hash||"").startsWith("#/series/")&&window.history&&window.history.replaceState) {
      window.history.replaceState({},"",(window.location.pathname||"/")+(window.location.search||""));
      watchHistoryEntry=false;
    }
    window.requestAnimationFrame(()=>window.scrollTo({top:browseScrollY||0,behavior:"auto"}));
    if(state.hasMore && state.items.length < INITIAL_PRELOAD_TARGET) {
      scheduleAutoLoad(state.view, state.activeViewKey, 200);
    }
  });
  window.addEventListener("popstate",()=>{
    const route=parseWatchRoute();
    if(route) {
      watchHistoryEntry=false;
      if(!$("#detail-dialog").open||state.playback.seriesId!==route.id) void openDetail(route.id,route.episode,true);
      else if(route.episode>0) {
        const index=state.playback.episodes.findIndex((ep,i)=>Number(ep.number)===route.episode||(!ep.number&&i+1===route.episode));
        if(index>=0&&index!==state.playback.index) playEpisodeAt(index);
      }
    } else if($("#detail-dialog").open) {
      watchHistoryEntry=false;
      closingFromPopstate=true;
      $("#detail-dialog").close();
    }
  });
  $("#detail-dialog").addEventListener("cancel", (event) => {
    const dialog = $("#detail-dialog");
    if (!dialog.classList.contains("player-web-fullscreen")) return;
    event.preventDefault();
    setPlayerWebFullscreen(false);
  });
  document.addEventListener("fullscreenchange", syncSystemFullscreenButton);
  document.addEventListener("webkitfullscreenchange", syncSystemFullscreenButton);
  $("#detail-dialog").addEventListener("click", (event) => {
    if (event.target === $("#detail-dialog")) $("#detail-dialog").close();
  });
  $("#install-dialog-close").addEventListener("click", () => $("#install-dialog").close());
  $("#install-dialog").addEventListener("click", (event) => {
    if (event.target === $("#install-dialog")) $("#install-dialog").close();
  });
  setupInstallPrompt();
  installMediaSessionActionHandlers();
  bindHoldToAccelerate($("#pip-hold-speed"));
  document.addEventListener("visibilitychange", syncPictureInPictureHoldButton);
  window.addEventListener("focus", syncPictureInPictureHoldButton);
  window.addEventListener("blur", endTemporaryBoost);
  document.addEventListener("fullscreenchange", () => {
    if (document.fullscreenElement) endTemporaryBoost();
  });
  $("#cast-dialog-close").addEventListener("click", () => $("#cast-dialog").close());
  const playbackBackendSelect = $("#playback-backend");
  playbackBackendSelect.value = getPlaybackBackend();
  fillLocalPreferencesForm();
  playbackBackendSelect.addEventListener("change", () => {
    const value = savePlaybackBackend(playbackBackendSelect.value);
    playbackBackendSelect.value = value;
    void stopRouteBStandby();abortEpisodePreloads();standbyArmedForRequestId=0;proxyPrewarmArmedForRequestId=0;clearProxyPrewarmCache();void updateEpisodeCacheStatus();showToast(value==="route-b"?"已选择 Route B 浏览器直连；本机整集 RAM 与切集方案下一集起生效":"已选择 N1 兼容代理路线；浏览器整集缓存仅供 Route B 使用");
  });
  $("#settings-button").addEventListener("click", openSettings);
  $("#debug-toggle-button").addEventListener("click",()=>{const drawer=$("#debug-drawer");if(drawer.open)closeDebugDrawer();else openDebugDrawer(debugState.tab);});
  $("#debug-close").addEventListener("click",closeDebugDrawer);
  $("#debug-drawer").addEventListener("close",()=>{$("#debug-drawer").hidden=true;});
  $("#debug-drawer").addEventListener("click",(event)=>{if(event.target===$("#debug-drawer"))closeDebugDrawer();});
  $("#debug-refresh").addEventListener("click",()=>{void renderDebugPanel(true);});
  $("#debug-copy").addEventListener("click",()=>{void copyDebugReport();});
  $("#debug-export-txt").addEventListener("click",()=>exportDebugReport(false));
  $("#debug-export-md").addEventListener("click",()=>exportDebugReport(true));
  $("#debug-clear").addEventListener("click",()=>{void clearDebugReport();});
  $("#debug-drawer").querySelector(".debug-tabs").addEventListener("click",(event)=>{const b=event.target.closest("[data-debug-tab]");if(!b)return;debugState.tab=b.dataset.debugTab||"overview";$("#debug-drawer").querySelectorAll("[data-debug-tab]").forEach(x=>x.classList.toggle("active",x===b));void renderDebugPanel();});
  $("#settings-close").addEventListener("click", () => {
    $("#settings-dialog").close();
    window.clearInterval(settingsRefreshTimer);
  });
  $("#settings-dialog").addEventListener("close", () => window.clearInterval(settingsRefreshTimer));
  $("#settings-form").addEventListener("submit", async (event) => {
    event.preventDefault();
    const submit = $("#settings-form button[type='submit']");
    submit.disabled = true;
    try {
      const saved=await request("/api/v1/settings",{method:"PUT",headers:{"Content-Type":"application/json"},body:JSON.stringify(readSettingsForm())});
      await refreshSettings(true);
      showToast("设置已保存并立即生效");
      if(saved.settings&&saved.settings.debug_enabled){$("#settings-dialog").close();openDebugDrawer("overview");}
    } catch (error) {
      showToast(error.message || "保存设置失败");
    } finally {
      submit.disabled = false;
    }
  });
  $("#preheat-now").addEventListener("click", async () => {
    const button = $("#preheat-now");
    button.disabled = true;
    try {
      await request("/api/v1/preheat/run", {method:"POST"});
      showToast("已提交立即预热任务");
      await refreshSettings();
    } catch (error) {
      showToast(error.message || "启动预热失败");
    } finally {
      button.disabled = false;
    }
  });
  $("#pref-quality").addEventListener("change", () => {
    const prefs=savePlaybackPreferences({quality:$("#pref-quality").value});
    state.playback.quality=prefs.quality;
    showToast("默认画质已保存："+prefs.quality);
  });
  $("#pref-speed").addEventListener("change", () => {
    const prefs=savePlaybackPreferences({speed:Number($("#pref-speed").value)});
    state.playback.speed=prefs.speed;
    const video=$("#web-player");
    if(video) {
      video.playbackRate=state.playback.temporaryBoost?2:prefs.speed;
      syncPlaybackStatus();
    }
    showToast("默认倍速已保存为 "+prefs.speed+"×");
  });
  $("#pref-autoplay-next").addEventListener("change", () => {
    const prefs=savePlaybackPreferences({autoplayNext:$("#pref-autoplay-next").checked});
    showToast(prefs.autoplayNext?"已开启自动连播":"已关闭自动连播");
  });
  ["#pref-transition-mode","#pref-ram-budget-mib","#pref-episode-cap-mib","#pref-full-episode-preload","#pref-a-preload-next","#pref-a-retain-previous","#pref-a-buffer-ahead","#pref-a-back-buffer","#pref-a-startup-gops","#pref-b-preload-next","#pref-b-retain-previous","#pref-b-buffer-ahead","#pref-b-back-buffer","#pref-b-startup-gops"].forEach(sel=>{const el=$(sel);if(el)el.addEventListener("change",saveTransitionPrefs);});
  $("#clear-local-episode-cache").addEventListener("click",async()=>{try{const m=await getEpisodeCache();m.clear();await updateEpisodeCacheStatus();showToast("已清空本机剧集 RAM");}catch(_){showToast("剧集 RAM 缓存尚未建立");}});

  const cacheScopeLabels={
    images_ram:"图片 RAM 缓存",
    images_disk:"图片闪存缓存",
    images_all:"全部图片缓存（RAM + 闪存）",
    api:"API 文字缓存",
    all:"全部 N1 缓存（图片 + API）"
  };
  document.querySelectorAll("[data-clear-cache]").forEach((button) => {
    button.addEventListener("click", async () => {
      const scope=button.dataset.clearCache;
      const label=cacheScopeLabels[scope]||scope;
      if(!window.confirm("确定清空「"+label+"」？不会删除浏览器收藏或本机播放进度。"))return;
      button.disabled=true;
      try {
        const result=await request("/api/v1/cache/clear",{
          method:"POST",
          headers:{"Content-Type":"application/json"},
          body:JSON.stringify({scope})
        });
        renderSettingsLive(result);
        await refreshSettings(false);
        showToast("已清空"+label);
      } catch(error) {
        showToast(error.message||("清理"+label+"失败；请刷新缓存状态核对"));
      } finally {
        button.disabled=false;
      }
    });
  });

  $("#preheat-stop").addEventListener("click", async () => {
    const button=$("#preheat-stop");
    button.disabled=true;
    try {
      const result=await request("/api/v1/preheat/stop",{method:"POST"});
      await refreshSettings(false);
      showToast(result.stopped?"已发送停止当前预热指令":"当前没有运行中的预热任务");
    } catch(error) {
      showToast(error.message||"停止预热失败");
    } finally {
      button.disabled=false;
    }
  });

  $("#settings-open-debug").addEventListener("click", () => {
    if(!debugState.enabled) {
      showToast("请先勾选「启用 Debug 诊断模式」并保存 N1 参数");
      return;
    }
    $("#settings-dialog").close();
    openDebugDrawer("overview");
  });

  $("#settings-restore-defaults").addEventListener("click", () => {
    fillSettingsForm({
      preheat_enabled:true, preheat_on_startup:true, preheat_hourly:true,
      preheat_items:100, idle_seconds:180,
      image_ram_mib:224, image_disk_gib:4,
      image_ram_idle_hours:168, image_disk_retention_days:90,
      api_ram_mib:64, api_max_entries:4096, debug_enabled:false
    });
    showToast("已填入默认 N1 参数；点击「保存 N1 参数」生效");
  });

  $("#clear-local-view-cache").addEventListener("click", () => {
    state.viewCache=Object.create(null);
    state.activeViewKey="";
    showToast("已清空本机页面列表记忆缓存");
  });
  $("#clear-local-progress").addEventListener("click", () => {
    if(!window.confirm("清空此浏览器的续播集数与播放进度？收藏列表会保留。"))return;
    try {
      Object.keys(localStorage).forEach((key) => {
        if(key.startsWith("beixiaoguo.progress:")||key.startsWith("beixiaoguo.last-episode:")) localStorage.removeItem(key);
      });
      showToast("已清空本机观看进度，收藏已保留");
    } catch (_) {
      showToast("本机存储清理失败");
    }
  });

  $("#reset-anonymous-device").addEventListener("click", async () => {
    const button = $("#reset-anonymous-device");
    const status = $("#identity-reset-status");
    if (!window.confirm(
      "更换当前 N1 服务进程的匿名身份？连接到此 N1 进程的其他浏览器也会使用新身份。不会删除收藏、观看历史、播放进度、缓存或应用设置。若注册失败，SDK 会尝试恢复原身份。"
    )) return;
    button.disabled = true;
    status.textContent = "正在更换当前 N1 服务进程匿名身份…";
    try {
      const result = await request("/api/v1/identity/reset", {method:"POST"});
      clearProxyPrewarmCache();
      await stopRouteBStandby();
      status.textContent = result.message || "匿名设备更换成功";
      showToast("N1 服务匿名身份已更换");
    } catch (error) {
      status.textContent = error.message || "匿名身份更换失败；请检查网络后重试";
      showToast(status.textContent);
    } finally {
      button.disabled = false;
    }
  });
  window.addEventListener("pagehide",()=>{saveCurrentProgress(true);cancelCastPickerRequest(false);setPlaybackActivity(false);abortEpisodePreloads();proxyPrewarmArmedForRequestId=0;clearProxyPrewarmCache();routeBMaterialCache.clear();stopRouteBPlayback().catch(()=>{});stopRouteBStandby().catch(()=>{});if(episodeCacheModulePromise)episodeCacheModulePromise.then(m=>m.clear()).catch(()=>{});});

  fetch("/api/v1/settings",{cache:"no-store",headers:{"Accept":"application/json"}}).then(r=>r.ok?r.json():null).then(d=>{if(d&&d.settings)applyDebugMode(d.settings.debug_enabled);}).catch(()=>{});
  const startupRoute=parseWatchRoute();
  if(startupRoute) {
    watchHistoryEntry=false;
    browseScrollY=window.scrollY||0;
    loadView("discover",false);
    void openDetail(startupRoute.id,startupRoute.episode,true);
  } else loadView("discover", false);
})();
