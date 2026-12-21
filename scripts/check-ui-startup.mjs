import assert from "node:assert/strict";
import fs from "node:fs";
import vm from "node:vm";

const source = fs.readFileSync(new URL("../internal/webui/assets/app.js", import.meta.url), "utf8");
const cssSource = fs.readFileSync(new URL("../internal/webui/assets/app.css", import.meta.url), "utf8");
const indexSource = fs.readFileSync(new URL("../internal/webui/index.html", import.meta.url), "utf8");
const manifestSource = fs.readFileSync(new URL("../internal/webui/manifest.webmanifest", import.meta.url), "utf8");
const releaseVersion = fs.readFileSync(new URL("../VERSION", import.meta.url), "utf8").trim();
const mainSource = fs.readFileSync(new URL("../cmd/beixiaoguo/main.go", import.meta.url), "utf8");
assert.ok(mainSource.includes('var version = "' + releaseVersion + '"'), "Go fallback version must match VERSION");
assert.ok(indexSource.includes("/assets/app.css?v=" + releaseVersion), "CSS cache key must match VERSION");
assert.ok(indexSource.includes("/assets/app.js?v=" + releaseVersion), "JS cache key must match VERSION");
assert.ok(indexSource.includes("<span>贝小果 <b>" + releaseVersion + "</b></span>"), "Visible page version must match VERSION");
const routeBSource = fs.readFileSync(new URL("../internal/webui/assets/route-b.js", import.meta.url), "utf8");
assert.ok(indexSource.includes('id="playback-backend"'), "Settings must expose the playback backend selector");
assert.ok(indexSource.includes('value="proxy" selected'), "N1 proxy playback must remain the default");
assert.ok(indexSource.includes('value="route-b"'), "Route B must be selectable as an alternative");
for (const id of ["pref-transition-mode","pref-full-episode-preload","pref-ram-budget-mib","pref-episode-cap-mib","pref-a-preload-next","pref-b-preload-next","pref-a-retain-previous","pref-b-retain-previous","clear-local-episode-cache"]) assert.ok(indexSource.includes('id="' + id + '"'), "Missing browser RAM/preload setting " + id);
assert.ok(indexSource.includes('value="b">方案 B：双播放器 + 第一帧接力</option>'), "Settings must expose Scheme B first-frame handoff");
assert.ok(source.includes('transport:"route-b"') && source.includes("getRouteBMaterial"), "The browser must explicitly request Route B playback material");
assert.ok(source.includes("runRouteBContinuous"), "The player must invoke Route B continuous playback");
assert.ok(routeBSource.includes("export async function runRouteBContinuous"), "The imported Route B module must expose continuous playback");
const episodeCacheSource = fs.readFileSync(new URL("../internal/webui/assets/episode-cache.js", import.meta.url), "utf8");
assert.ok(source.includes('import("/assets/episode-cache.js?v=' + releaseVersion + '")'), "app.js must cache-bust episode-cache.js with VERSION");
assert.ok(episodeCacheSource.includes("globalThis.__BXG_EPISODE_RAM_CACHE") && episodeCacheSource.includes("Range:"), "Episode cache must store encrypted Range bytes in browser RAM");
assert.ok(episodeCacheSource.includes("function has("), "Episode cache must expose a RAM-presence check");
assert.ok(source.includes("routeBMaterialCache") && source.includes("takeRouteBMaterial"), "Route B PlayInfo must be retained and reused only in memory");
assert.ok(routeBSource.includes("let stopSession = null;") && routeBSource.includes("stopSession = async function stopSession"), "Continuous Route B failure cleanup must reach its stop function");
assert.ok(routeBSource.includes("tail-gop-buffer-tolerated") && routeBSource.includes("appendedRecord.generation === generation"), "Route B must close MSE when the final GOP has a terminal buffer-edge mismatch");
assert.ok(routeBSource.includes("__BXG_EPISODE_RAM_CACHE") && routeBSource.includes("allowConcurrent"), "Route B must use whole-episode RAM cache and parallel standby session");
assert.ok(source.includes("promoteRouteBStandby") && source.includes("first_frame_ready:true"), "Scheme B must promote a prepared next-episode player");
assert.match(source, /function maybeScheduleNearEndPrewarm/, "Standby must be scheduled near the end of the active episode");
assert.ok(source.includes('query.set("prewarm","1")'), "The proxy route must request lightweight server-side prewarming");
assert.ok(source.includes("playback.proxy.prewarm-ready"), "Proxy prewarm readiness must be diagnosable");
assert.ok(source.includes("playback.proxy.standby-ready"), "Proxy Scheme B must report first-frame readiness");
assert.doesNotMatch(source, /startMutedStandbyPlayback/, "Standby videos must never free-run muted playback in the background");
assert.match(source, /function resetStandbyToStart/, "Standby videos must stay paused at the start timestamp before promotion");
assert.match(source, /proxyPrewarmArmedForRequestId/, "Near-end proxy prewarming must be armed once per episode to avoid timeupdate storms");
assert.match(source, /session\.expiresAtMs>0&&session\.expiresAtMs<=Date\.now\(\)\+30000/, "Scheme B promotion must reject expired standby sessions");
assert.match(source, /raceWithAbort\(existing\.promise,signal\)/, "Cancelling a standby wait must not abort the shared proxy prewarm request");
assert.match(source, /if\(isActive\)\{endTemporaryBoost\(\);setPlaybackActivity\(false\);setMediaSessionPlaybackState\("paused"\);\}/, "Media errors must stop playback heartbeat and Media Session state");
assert.ok(fs.readFileSync(new URL("../internal/webui/assets/app.js", import.meta.url), "utf8").includes('x-webkit-airplay="deny"'), "Both player elements must disable AirPlay");
assert.match(source, /fillLocalPreferencesForm\(\);/, "Local preferences must be hydrated at page startup");
assert.ok(fs.readFileSync(new URL("../internal/api/server.go", import.meta.url), "utf8").includes("PrepareProxyPrewarm"), "The proxy play endpoint must expose lightweight prewarming");
assert.ok(fs.readFileSync(new URL("../internal/media/service.go", import.meta.url), "utf8").includes("func parseRequestedHeight"), "Missing quality labels must support resolution fallback");
const mediaServiceSource = fs.readFileSync(new URL("../internal/media/service.go", import.meta.url), "utf8");
assert.match(mediaServiceSource, /if stream\.Width < stream\.Height/, "Portrait stream quality tiers must use the short edge");
const cencProbeSource = fs.readFileSync(new URL("../internal/webui/assets/cenc-probe.js", import.meta.url), "utf8");
const wasmLifecycleSource = fs.readFileSync(new URL("../internal/webui/assets/wasm-runtime-lifecycle.js", import.meta.url), "utf8");
assert.ok(source.includes("/assets/route-b.js?v=" + releaseVersion), "app.js must cache-bust route-b.js with VERSION");
assert.ok(routeBSource.includes("./cenc-probe.js?v=" + releaseVersion), "route-b.js must cache-bust cenc-probe.js with VERSION");
assert.ok(routeBSource.includes("./wasm-runtime-lifecycle.js?v=" + releaseVersion), "route-b.js must cache-bust wasm-runtime-lifecycle.js with VERSION");
assert.ok(routeBSource.includes("/assets/wasm_exec.js?v=" + releaseVersion), "route-b.js must cache-bust wasm_exec.js with VERSION");
assert.ok(routeBSource.includes("/assets/cenc-range.wasm?v=" + releaseVersion), "route-b.js must cache-bust cenc-range.wasm with VERSION");
assert.ok(cencProbeSource.length > 0 && wasmLifecycleSource.length > 0, "Route B support modules must be present");
assert.match(cssSource, /\.settings-live\s*\{[^}]*white-space:\s*pre-line/, "Settings live status must preserve line breaks");
assert.match(cssSource, /\.settings-fields\s*\{[^}]*display:\s*grid/, "Settings fields must use a grid layout");
for (const selector of [".settings-button", ".settings-dialog", ".settings-form", ".settings-section", ".settings-check", ".settings-hint", ".settings-actions", ".settings-primary", ".settings-secondary", ".detail-retry-wrap"]) {
  assert.ok(cssSource.includes(selector), "Missing CSS rules for " + selector);
}


const elements = new Map();
const listeners = new Map();
const documentListeners = new Map();
const requests = [];
const mediaSession = {
  metadata: null,
  playbackState: "none",
  handlers: new Map(),
  positionState: null,
  setActionHandler(action, handler) { this.handlers.set(action, handler); },
  setPositionState(state) { this.positionState = state || null; }
};
class MockMediaMetadata {
  constructor(init) { Object.assign(this, init); }
}

function getElement(selector) {
  if (elements.has(selector)) return elements.get(selector);
  const classes = new Set();
  const element = {
    selector,
    id: /^#[^\s]+$/.test(selector) ? selector.slice(1) : "",
    type: "text",
    value: "",
    checked: false,
    hidden: false,
    disabled: false,
    open: false,
    paused: true,
    playbackRate: 1,
    currentTime: 0,
    duration: 0,
    ended: false,
    complete: true,
    naturalWidth: 480,
    naturalHeight: 640,
    webkitPresentationMode: "inline",
    _pipSupported: true,
    textContent: "",
    innerHTML: "",
    dataset: {},
    options: [],
    webkitSupportsPresentationMode(mode) { return mode === "picture-in-picture" && this._pipSupported; },
    webkitSetPresentationMode(mode) {
      this.webkitPresentationMode = mode;
      const callback = listeners.get(this.selector)?.get("webkitpresentationmodechanged");
      if (callback) callback();
    },
    play() {
      this.paused = false;
      const callback = listeners.get(this.selector)?.get("playing");
      if (callback) callback();
      return Promise.resolve();
    },
    classList: {
      add(name) { classes.add(name); },
      remove(name) { classes.delete(name); },
      toggle(name, force) {
        const enabled = force === undefined ? !classes.has(name) : Boolean(force);
        if (enabled) classes.add(name);
        else classes.delete(name);
        return enabled;
      },
      contains(name) { return classes.has(name); }
    },
    setAttribute(name, value) {
      if (!this.attributes) this.attributes = {};
      this.attributes[name] = String(value);
    },
    addEventListener(type, handler) {
      if (!listeners.has(selector)) listeners.set(selector, new Map());
      listeners.get(selector).set(type, handler);
    },
    querySelector(selector) { return getElement(this.selector + " " + selector); },
    querySelectorAll() { return []; },
    showModal() { this.open = true; },
    close() { this.open = false; },
    pause() {
      this.paused = true;
      const callback = listeners.get(this.selector)?.get("pause");
      if (callback) callback();
    },
    load() {},
    removeAttribute() {},
    insertAdjacentHTML() {},
    scrollIntoView() {}
  };
  elements.set(selector, element);
  return element;
}

const window = {
  crypto: { randomUUID: () => "startup-smoke" },
  innerHeight: 800,
  scrollY: 0,
  navigator: { userAgent: "iPhone", platform: "iPhone", maxTouchPoints: 5, standalone: false, mediaSession },
  location: { origin: "http://127.0.0.1:8780", href:"http://127.0.0.1:8780/", pathname:"/", search:"", hash:"" },
  history: { state:null, pushState(state) { this.state=state; }, replaceState(state) { this.state=state; }, back() {} },
  MediaMetadata: MockMediaMetadata,
  setTimeout() { return 1; },
  clearTimeout() {},
  setInterval() { return 2; },
  clearInterval() {},
  requestAnimationFrame(callback) { callback(); },
  scrollTo() {},
  addEventListener() {}
};
const document = {
  body: getElement("body"),
  querySelector: getElement,
  querySelectorAll() { return []; },
  documentElement: { scrollHeight: 1200 },
  pictureInPictureEnabled: true,
  pictureInPictureElement: null,
  fullscreenElement: null,
  webkitFullscreenElement: null,
  exitFullscreen: null,
  webkitExitFullscreen: null,
  addEventListener(type, handler) {
    if (!documentListeners.has(type)) documentListeners.set(type, []);
    documentListeners.get(type).push(handler);
  },
  createElement(tag) {
    if (String(tag).toLowerCase() === "canvas") {
      return {
        width: 0,
        height: 0,
        getContext(kind) {
          assert.equal(kind, "2d", "Media artwork must use a 2D canvas");
          return { fillRect() {}, drawImage() {} };
        },
        toDataURL(type, quality) {
          assert.equal(this.width, 512, "Lock-screen artwork canvas must be 512px wide");
          assert.equal(this.height, 512, "Lock-screen artwork canvas must be 512px tall");
          assert.equal(type, "image/jpeg", "Lock-screen artwork must be encoded as JPEG");
          assert.equal(quality, 0.9, "Lock-screen artwork JPEG quality must remain bounded");
          return "data:image/jpeg;base64,c21va2U=";
        }
      };
    }
    return { tagName: String(tag).toUpperCase(), className: "", textContent: "" };
  }
};
const localStorage = {
  getItem() { return null; },
  setItem() {}
};
async function fetch(path) {
  const url = String(path);
  requests.push(url);
  let payload;
  if (url === "/api/v1/settings") {
    payload = { settings: {}, cache: {}, preheat: {} };
  } else if (/^\/api\/v1\/series\/[^/]+\/detail$/.test(url)) {
    payload = {
      series: { id: "7100000000000101", title: "Startup Smoke Series", cover_url: "/api/v1/images/0123456789abcdef0123456789abcdef" },
      episodes: [
        { id: "7100000000000201", number: 1, playable: true },
        { id: "7100000000000202", number: 2, playable: true }
      ]
    };
  } else if (url.startsWith("/api/v1/play/")) {
    payload = { quality: "1080P", available_qualities: [{ label: "1080P" }], src: "/api/v1/media/mock", protected: true };
  } else {
    payload = { items: [], cursor: "", has_more: false };
  }
  return {
    ok: true,
    status: 200,
    headers: { get() { return null; } },
    json: async () => payload
  };
}

vm.runInNewContext(source, {
  document,
  window,
  localStorage,
  fetch,
  AbortController,
  URL,
  URLSearchParams
});

await new Promise((resolve) => setImmediate(resolve));
assert.ok(
  requests.some((url) => url.startsWith("/api/v1/discover?channel=")),
  "Opening the page must request the initial Discover list without a manual refresh"
);

const settingsClick = listeners.get("#settings-button")?.get("click");
assert.equal(typeof settingsClick, "function", "The settings button must have a click handler");
await settingsClick();
assert.equal(getElement("#settings-dialog").open, true, "The settings dialog must open");
assert.ok(requests.includes("/api/v1/settings"), "Opening settings must request the runtime settings");

const beforeDetail = requests.length;
const gridClick = listeners.get("#series-grid")?.get("click");
assert.equal(typeof gridClick, "function", "Series grid must have a detail click handler");
gridClick({
  target: {
    closest(selector) {
      return selector === ".series-card"
        ? { dataset: { id: "7100000000000101" } }
        : null;
    }
  }
});
await new Promise((resolve) => setImmediate(resolve));
await new Promise((resolve) => setImmediate(resolve));
const detailRequests = requests.slice(beforeDetail).filter((url) => url.includes("/api/v1/series/7100000000000101"));
assert.equal(detailRequests.length, 1, "Opening a series must make a single combined detail request");
assert.ok(detailRequests[0].endsWith("/detail"), "Series detail must use the combined endpoint");
assert.ok(!detailRequests.some((url) => url.endsWith("/episodes")), "Series detail must not duplicate the upstream request for episodes");

const systemFullscreenClick = listeners.get("#player-fullscreen")?.get("click");
assert.equal(typeof systemFullscreenClick, "function", "The player must expose a system fullscreen control");
const fullscreenPanel = getElement("#playback-panel");
const fullscreenVideo = getElement("#web-player");
function dispatchDocumentEvent(type) {
  for (const handler of documentListeners.get(type) || []) handler();
}
fullscreenVideo.webkitSupportsFullscreen = true;
fullscreenVideo.webkitDisplayingFullscreen = false;
fullscreenVideo.webkitEnterFullscreen = function () {
  this.webkitDisplayingFullscreen = true;
  const handler = listeners.get("#web-player")?.get("webkitbeginfullscreen");
  if (handler) handler();
};
fullscreenVideo.webkitExitFullscreen = function () {
  this.webkitDisplayingFullscreen = false;
  const handler = listeners.get("#web-player")?.get("webkitendfullscreen");
  if (handler) handler();
};

// iPhone Safari supports native video fullscreen, not arbitrary element fullscreen.
window.navigator.userAgent = "iPhone";
await systemFullscreenClick();
assert.equal(fullscreenVideo.webkitDisplayingFullscreen, true, "iPhone must enter native video fullscreen");
assert.equal(getElement("#player-fullscreen").textContent, "退出系统全屏", "Native iPhone fullscreen must update the system fullscreen button");
await systemFullscreenClick();
assert.equal(fullscreenVideo.webkitDisplayingFullscreen, false, "The system fullscreen button must exit native iPhone fullscreen");
assert.equal(getElement("#player-fullscreen").textContent, "系统全屏", "Exiting native iPhone fullscreen must restore the button label");

// Desktop browsers use the standard Fullscreen API on the player panel.
window.navigator.userAgent = "Desktop Chrome";
fullscreenPanel.requestFullscreen = async function () {
  document.fullscreenElement = this;
  dispatchDocumentEvent("fullscreenchange");
};
document.exitFullscreen = async function () {
  document.fullscreenElement = null;
  dispatchDocumentEvent("fullscreenchange");
};
await systemFullscreenClick();
assert.equal(document.fullscreenElement, fullscreenPanel, "Desktop must request system fullscreen for the player panel");
assert.equal(getElement("#player-fullscreen").textContent, "退出系统全屏", "Desktop fullscreenchange must update the button");
await systemFullscreenClick();
assert.equal(document.fullscreenElement, null, "The desktop system fullscreen button must exit fullscreen");
assert.equal(getElement("#player-fullscreen").textContent, "系统全屏", "Exiting desktop fullscreen must restore the button label");

// If a browser rejects fullscreen on the panel, retry on the video element.
fullscreenPanel.requestFullscreen = async function () { throw new Error("panel fullscreen denied"); };
fullscreenVideo.requestFullscreen = async function () {
  document.fullscreenElement = this;
  dispatchDocumentEvent("fullscreenchange");
};
await systemFullscreenClick();
assert.equal(document.fullscreenElement, fullscreenVideo, "The video element must be a fallback when panel fullscreen is rejected");
await systemFullscreenClick();
assert.equal(document.fullscreenElement, null, "The video fullscreen fallback must be exit-able");

assert.doesNotMatch(source, /controlsList="nofullscreen"/, "Native video controls must retain their built-in fullscreen entry point");

const webFullscreenClick = listeners.get("#player-web-fullscreen")?.get("click");
assert.equal(typeof webFullscreenClick, "function", "The player must expose a separate web fullscreen control");
webFullscreenClick();
assert.equal(getElement("#playback-panel").classList.contains("web-fullscreen"), true, "Web fullscreen must use the CSS layout instead of the Fullscreen API");
assert.equal(getElement("#playback-panel .player-nav").hidden, true, "Entering web fullscreen must hide episode navigation in the DOM");
assert.equal(getElement("#playback-panel").classList.contains("player-controls-visible"), false, "Web fullscreen must initially hide the top controls");
const stageClick = listeners.get("#player-stage")?.get("click");
assert.equal(typeof stageClick, "function", "The video stage must reveal fullscreen controls on tap/click");
stageClick();
assert.equal(getElement("#playback-panel").classList.contains("player-controls-visible"), true, "Tapping the video stage must reveal fullscreen controls");
const stageTouchStart = listeners.get("#player-stage")?.get("touchstart");
const stageTouchEnd = listeners.get("#player-stage")?.get("touchend");
assert.equal(typeof stageTouchStart, "function", "The video stage must retain touch gesture handling");
stageTouchStart({ touches: [{ clientX: 12, clientY: 18 }] });
stageTouchEnd({ changedTouches: [{ clientX: 12, clientY: 18 }] });
assert.equal(getElement("#playback-panel").classList.contains("player-controls-visible"), true, "A mobile tap must reveal fullscreen controls without changing episodes");
assert.equal(getElement("#detail-dialog").classList.contains("player-web-fullscreen"), true, "The detail dialog must expand to the viewport");
assert.equal(getElement("#player-web-fullscreen").textContent, "退出网页全屏", "The web fullscreen control must offer an exit action");
let cancelPrevented = false;
const cancelFullscreen = listeners.get("#detail-dialog")?.get("cancel");
assert.equal(typeof cancelFullscreen, "function", "Escape handling must be bound to the detail dialog");
cancelFullscreen({ preventDefault() { cancelPrevented = true; } });
assert.equal(cancelPrevented, true, "Escape should exit web fullscreen without closing the series dialog");
assert.equal(getElement("#playback-panel").classList.contains("web-fullscreen"), false, "Escape must remove the web fullscreen panel class");
assert.equal(getElement("#playback-panel").classList.contains("player-controls-visible"), false, "Exiting web fullscreen must reset the top controls to hidden");
assert.equal(getElement("#playback-panel .player-nav").hidden, false, "Exiting web fullscreen must restore episode navigation");
assert.equal(getElement("#detail-dialog").classList.contains("player-web-fullscreen"), false, "Escape must restore the normal detail dialog");
webFullscreenClick();
assert.equal(getElement("#playback-panel").classList.contains("web-fullscreen"), true, "Web fullscreen can be entered repeatedly");
assert.equal(getElement("#playback-panel").classList.contains("player-controls-visible"), false, "Re-entering web fullscreen must start with controls hidden again");
webFullscreenClick();
assert.equal(getElement("#detail-dialog").classList.contains("player-web-fullscreen"), false, "Web fullscreen can be exited with its button");
assert.match(cssSource, /#detail-dialog\.player-web-fullscreen/, "Styles must expand the detail dialog to viewport size");
assert.match(cssSource, /#playback-panel\.web-fullscreen/, "Styles must lay out the controls in web fullscreen");
assert.match(cssSource, /#playback-panel:-webkit-full-screen/, "System fullscreen must also support the prefixed WebKit fullscreen pseudo-class");
assert.match(cssSource, /#web-player:fullscreen/, "Video-only system fullscreen fallback must fill the viewport");
assert.match(cssSource, /#playback-panel\.web-fullscreen \.player-toolbar\s*\{[\s\S]*?position:\s*absolute;/, "Fullscreen toolbar must overlay the video instead of reserving vertical space");
assert.match(cssSource, /#playback-panel\.web-fullscreen\.player-controls-visible \.player-toolbar/, "Fullscreen toolbar must appear only while the visible-controls state is active");
assert.match(cssSource, /#playback-panel\.web-fullscreen \.playback-status\s*\{\s*display:\s*none;/, "Fullscreen playback status must not reserve additional video height");
assert.match(cssSource, /\.player-nav\[hidden\]\s*\{\s*display:\s*none\s*!important;/, "Hidden episode navigation must not render even if styles conflict");
assert.match(cssSource, /#playback-panel\.web-fullscreen \.player-nav[^\{]*\{\s*display:\s*none\s*!important;/, "Web fullscreen must force-hide previous/next episode buttons");
assert.ok(indexSource.includes("/assets/app.css?v=" + releaseVersion), "The page template must cache-bust the updated stylesheet");
assert.ok(indexSource.includes("/assets/app.js?v=" + releaseVersion), "The page template must cache-bust the updated script");
assert.ok(indexSource.includes("<b>" + releaseVersion + "</b>"), "The visible footer version must match the release version");
const dialogCloseRule = cssSource.match(/\.dialog-close\s*\{([^}]*)\}/)?.[1] ?? "";
assert.match(dialogCloseRule, /-webkit-appearance:\s*none/, "Dialog close buttons must disable native WebKit button appearance");
assert.match(dialogCloseRule, /appearance:\s*none/, "Dialog close buttons must use normalized button appearance");
assert.match(dialogCloseRule, /display:\s*grid/, "Dialog close button content must be centered by layout, not font baseline");
assert.match(dialogCloseRule, /padding:\s*0/, "Dialog close buttons must have no native padding");
assert.match(dialogCloseRule, /width:\s*34px/, "Dialog close buttons must have a fixed circular width");
assert.match(dialogCloseRule, /height:\s*34px/, "Dialog close buttons must have a fixed circular height");
assert.match(dialogCloseRule, /border:\s*1px solid rgba\(241,106,138,\.72\)/, "The circular close button border must be pink");
const dialogCloseFocusRules = cssSource.match(/\.dialog-close:focus,\s*\.dialog-close:focus-visible\s*\{([^}]*)\}/)?.[1] ?? "";
assert.match(dialogCloseFocusRules, /outline:\s*none/, "The close button must not draw a square focus outline");
assert.match(dialogCloseFocusRules, /border-color:\s*#f16a8a/, "Keyboard or pointer focus must color the circle itself pink");
assert.doesNotMatch(cssSource, /\.dialog-close:focus-visible\s*\{\s*outline:\s*2px/, "The previous square outline must stay removed");
assert.match(cssSource, /\.dialog-close::before,\s*\.dialog-close::after\s*\{/, "The close icon must be drawn with centered CSS strokes");
assert.match(cssSource, /\.dialog-close::after\s*\{[^}]*rotate\(-45deg\)/s, "The close icon must have two crossing strokes");
const episodeGridClick = listeners.get("#detail-content .episode-grid")?.get("click");
assert.equal(typeof episodeGridClick, "function", "The series detail must expose episode selection");
episodeGridClick({
  target: {
    closest(selector) {
      return selector === ".episode-chip"
        ? { dataset: { episodeId: "7100000000000201" }, disabled: false }
        : null;
    }
  }
});
await new Promise((resolve) => setImmediate(resolve));
await new Promise((resolve) => setImmediate(resolve));
const video = getElement("#web-player");
const playbackStatus = getElement("#playback-status");
assert.equal(playbackStatus.textContent, "正在播放 · 1080P · 1×", "Playback status must show the initial actual quality and speed");
assert.equal(mediaSession.playbackState, "playing", "The Media Session must follow active video playback");
assert.equal(mediaSession.metadata?.title, "Startup Smoke Series", "Lock-screen metadata must show the series title");
assert.equal(mediaSession.metadata?.artist, "第 1 集 · 贝小果", "Lock-screen metadata must identify the current episode");
assert.equal(mediaSession.metadata?.album, "贝小果短剧", "Lock-screen metadata must identify the app");
assert.equal(mediaSession.metadata?.artwork?.[0]?.src, "data:image/jpeg;base64,c21va2U=", "Lock-screen artwork must publish a JPEG data image for iOS");
assert.equal(mediaSession.metadata?.artwork?.[0]?.sizes, "512x512", "Lock-screen artwork must advertise its exact square dimensions");
assert.equal(mediaSession.metadata?.artwork?.[0]?.type, "image/jpeg", "Lock-screen artwork must declare its JPEG MIME type");
assert.equal(mediaSession.metadata?.artwork?.[1]?.src, "http://127.0.0.1:8780/api/v1/images/0123456789abcdef0123456789abcdef", "Lock-screen artwork must retain an absolute N1-proxy fallback URL");
assert.equal(mediaSession.metadata?.artwork?.[1]?.sizes, "480x640", "The proxy fallback must report the loaded cover's real dimensions");
assert.ok(mediaSession.handlers.has("play") && mediaSession.handlers.has("pause"), "Lock-screen play and pause actions must be registered");
assert.ok(mediaSession.handlers.has("previoustrack") && mediaSession.handlers.has("nexttrack"), "Lock-screen previous/next actions must be registered");
assert.ok(mediaSession.handlers.has("seekto") && mediaSession.handlers.has("seekbackward") && mediaSession.handlers.has("seekforward"), "Lock-screen seek actions must be registered");
video.duration = 120;
video.currentTime = 12;
listeners.get("#web-player")?.get("timeupdate")?.();
assert.equal(mediaSession.positionState?.duration, 120, "Media Session must publish the video duration");
assert.equal(mediaSession.positionState?.position, 12, "Media Session must publish the current video position");
mediaSession.handlers.get("seekto")({seekTime:32});
assert.equal(video.currentTime, 32, "The lock-screen seek action must control the video position");
mediaSession.handlers.get("seekforward")({seekOffset:5});
assert.equal(video.currentTime, 37, "The lock-screen seek-forward action must move the video");
mediaSession.handlers.get("seekbackward")({seekOffset:5});
assert.equal(video.currentTime, 32, "The lock-screen seek-backward action must move the video");
mediaSession.handlers.get("pause")();
assert.equal(mediaSession.playbackState, "paused", "Lock-screen pause must update Media Session state");
await mediaSession.handlers.get("play")();
assert.equal(mediaSession.playbackState, "playing", "Lock-screen play must resume the same video");
const speedChange = listeners.get("#player-speed")?.get("change");
assert.equal(typeof speedChange, "function", "The speed selector must have a change handler");
speedChange({ target: { value: "3" } });
assert.equal(video.playbackRate, 3, "Selecting 3× must update the video playback rate");
listeners.get("#web-player")?.get("ratechange")?.();
assert.equal(playbackStatus.textContent, "正在播放 · 1080P · 3×", "Playback status must update immediately when speed changes");
const pipButton = getElement("#player-pip");
assert.equal(pipButton.hidden, false, "A supported browser must expose an explicit PiP button");
const pipClick = listeners.get("#player-pip")?.get("click");
assert.equal(typeof pipClick, "function", "The player must provide an explicit PiP action");
await pipClick();
assert.equal(video.webkitPresentationMode, "picture-in-picture", "The PiP action must enter WebKit picture-in-picture mode");
assert.equal(pipButton.textContent, "退出画中画", "The PiP action must reflect the active presentation mode");
assert.equal(getElement("#pip-hold-speed").hidden, false, "The page-level PiP speed helper must appear while PiP is active");
const pipHoldDown = listeners.get("#pip-hold-speed")?.get("pointerdown");
const pipHoldUp = listeners.get("#pip-hold-speed")?.get("pointerup");
assert.equal(typeof pipHoldDown, "function", "The PiP speed helper must be bound to hold acceleration");
pipHoldDown({ type: "pointerdown", pointerId: 1, button: 0 });
assert.equal(video.playbackRate, 2, "Holding the PiP helper must temporarily set 2×");
assert.equal(playbackStatus.textContent, "正在播放 · 1080P · 2×", "Status must reflect temporary 2× playback");
pipHoldUp();
assert.equal(video.playbackRate, 3, "Releasing the PiP helper must restore the selected 3× speed");
assert.equal(playbackStatus.textContent, "正在播放 · 1080P · 3×", "Status must reflect the restored selected speed");
await pipClick();
assert.equal(video.webkitPresentationMode, "inline", "The PiP action must exit back to inline playback");
mediaSession.handlers.get("nexttrack")();
await new Promise((resolve) => setImmediate(resolve));
await new Promise((resolve) => setImmediate(resolve));
assert.equal(mediaSession.metadata?.artist, "第 2 集 · 贝小果", "Lock-screen metadata must update when advancing to the next episode");
mediaSession.handlers.get("previoustrack")();
await new Promise((resolve) => setImmediate(resolve));
await new Promise((resolve) => setImmediate(resolve));
assert.equal(mediaSession.metadata?.artist, "第 1 集 · 贝小果", "Lock-screen metadata must update when returning to the previous episode");
window.navigator.userAgent = "iPhone";
window.navigator.standalone = true;
video._pipSupported = false;
listeners.get("#web-player")?.get("loadedmetadata")?.();
assert.equal(pipButton.hidden, false, "An iOS standalone app must explain unavailable PiP instead of silently omitting the control");
assert.equal(pipButton.textContent, "画中画不可用", "An unsupported iOS standalone app must label the PiP limitation");
await pipClick();
assert.match(getElement("#toast").textContent, /Safari 标签页/, "Unavailable iOS standalone PiP must explain the Safari workaround");
const holdDown = listeners.get("#player-hold-speed")?.get("pointerdown");
const holdUp = listeners.get("#player-hold-speed")?.get("pointerup");
assert.doesNotMatch(source, /id="player-hold-speed"/, "The player video toolbar should not add a visually intrusive hold-to-boost button");
assert.match(source, /stage\.addEventListener\("touchstart"/, "The video stage must listen for swipe gestures");
assert.match(source, /changeEpisode\(dy < 0 \? 1 : -1\)/, "Vertical swipes must change episodes");
assert.doesNotMatch(source, /if \(touchMoved \|\| Math\.abs\(dy\) < 55/, "Movement that cancels long-press must not also cancel swipe-to-change-episode");
assert.doesNotMatch(source, /上滑下一集|下滑上一集|临时 2× 倍速/, "The video should not show persistent gesture instructions or a temporary speed text overlay");
assert.ok(indexSource.includes('id="debug-mode-enabled"'), "Settings must expose the global Debug switch");
assert.ok(indexSource.includes('id="debug-drawer"'), "The page must include the Debug report drawer");
assert.ok(indexSource.includes('data-clear-cache="images_all"'), "Settings must expose clearing both image cache layers");
assert.ok(indexSource.includes('data-clear-cache="api"'), "Settings must expose API cache clearing");
assert.ok(indexSource.includes('id="preheat-stop"'), "Settings must expose stopping the active preheat run");
assert.ok(indexSource.includes('id="settings-open-debug"'), "Settings must expose a Debug panel shortcut");
assert.ok(indexSource.includes('id="toast" class="toast" popover="manual"'), "Toast must use the top-layer Popover when supported");
assert.match(source, /applyDebugMode\(data\.settings\.debug_enabled,\s*false\)/, "Settings polling must not overwrite the unsaved Debug checkbox");
assert.match(source, /void renderDebugPanel\(false\)/, "Background Debug events must not refetch the large server report each time");
assert.ok(fs.readFileSync(new URL("../internal/api/server.go", import.meta.url), "utf8").includes('POST /api/v1/cache/clear'), "N1 must expose cache maintenance");
assert.ok(fs.readFileSync(new URL("../internal/api/server.go", import.meta.url), "utf8").includes('POST /api/v1/preheat/stop'), "N1 must expose active preheat cancellation");

assert.ok(fs.readFileSync(new URL("../internal/api/server.go", import.meta.url), "utf8").includes('GET /api/v1/debug/images'), "N1 must expose the dedicated image diagnosis API");
assert.match(routeBSource, /bufferAheadSeconds: ROUTE_B_MOBILE \? 40 : 80/, "Route B must use the requested mobile/desktop forward buffers");
assert.match(routeBSource, /maxSessionRangeBytes: 1024 \* 1024 \* 1024/, "Route B must enforce a 1 GiB session range budget");
assert.match(source, /function browserSnapshot/, "Debug must capture browser and player state");
assert.match(source, /function probeFailedImage/, "Image failures must record HTTP status, MIME and proxy error type");
assert.match(source, /function recoverImageFromSeries/, "Broken old cover tokens must refresh the series detail");
assert.match(source, /function renderEpisodeRanges/, "Long episode lists must be rendered in groups");
assert.match(source, /playback\.route-b\.auto-fallback/, "Route B failures must trigger automatic proxy fallback");
assert.match(routeBSource, /prefetchNextGop\(index \+ 1, expectedGeneration\)/, "Route B must prefetch the next GOP");
assert.match(source, /function handleGridImageError/, "Catalogue images must have an automatic recovery handler");
assert.match(source, /data-original-src=/, "Catalogue cards must keep the original image URL for retry");
assert.match(source, /_bxg_retry=/, "A failed image must be retried with a fresh browser cache key");
assert.match(source, /const delay = attempts === 0 \? 1200 : 2800/, "Image retries must respect the queue Retry-After delay");
assert.match(source, /image\.replaceWith\(placeholder\)/, "An image that exhausts both retries must show the standard placeholder instead of a broken-image icon");
const imageErrorHandler = documentListeners.get("error")?.[0];
assert.equal(typeof imageErrorHandler, "function", "The document must capture load errors for all page images");
let imageFallback = null;
imageErrorHandler({
  target: {
    tagName: "IMG",
    dataset: { retryCount: "2", originalSrc: "/api/v1/images/0123456789abcdef0123456789abcdef" },
    replaceWith(value) { imageFallback = value; }
  }
});
assert.equal(imageFallback?.className, "poster-placeholder", "An image failure after both retries must replace the broken image with a placeholder");

const installClick = listeners.get("#install-app-button")?.get("click");
assert.equal(typeof installClick, "function", "Home page must expose an install/add-to-home-screen action");
await installClick();
assert.equal(getElement("#install-dialog").open, true, "The install action must open platform-specific installation guidance");
assert.match(manifestSource, /"display": "standalone"/, "Manifest must request standalone app display");
assert.match(manifestSource, /192x192/, "Manifest must include a 192px icon");
assert.match(manifestSource, /512x512/, "Manifest must include a 512px icon");
assert.match(source, /id="player-pip"/, "The player template must include a dedicated PiP action");
assert.match(source, /addEventListener\("ratechange"/, "Playback status must react to actual playback-rate changes");
listeners.get("#detail-dialog")?.get("close")?.();
assert.equal(mediaSession.metadata, null, "Closing the player must clear stale lock-screen metadata");
assert.equal(mediaSession.playbackState, "none", "Closing the player must release the Media Session");
assert.equal(mediaSession.positionState, null, "Closing the player must clear stale lock-screen position state");
assert.match(source, /navigator\.mediaSession|nav\.mediaSession/, "The player must integrate with the browser Media Session API");
assert.match(source, /new window\.MediaMetadata/, "The player must publish native lock-screen metadata");
assert.match(source, /return\s*\{\s*sender_name,\s*sender_device_id,\s*sender_device_type,\s*sender_platform:\s*platform\s*\}/,
  "Handoff sender identity must use snake_case keys matching Go tv.HandoffRequest");
assert.doesNotMatch(source, /return\s*\{\s*senderName,/,
  "camelCase sender keys fail Go DisallowUnknownFields() with HTTP 400");

console.log("UI smoke test passed: startup, settings, details, web fullscreen, PiP controls, Media Session metadata/actions/position, live playback speed status, swipe/hold separation, catalogue image retry/fallback, installation guide, and PWA manifest.");
