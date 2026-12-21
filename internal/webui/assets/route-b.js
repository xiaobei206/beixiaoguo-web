import { probeDirectMediaMetadata } from "./cenc-probe.js?v=0.1.57";
import { watchGoRuntimeExit } from "./wasm-runtime-lifecycle.js?v=0.1.57";

const ROUTE_B_MOBILE = typeof navigator !== "undefined" && /iPhone|iPad|iPod|Android/i.test(navigator.userAgent || "");
export const ROUTE_B_LIMITS = Object.freeze({
  maxRequests: 32,
  maxRangeBytes: 4 * 1024 * 1024,
  maxSingleRange: 4 * 1024 * 1024,
  maxMetadataMoovBytes: 2 * 1024 * 1024,
  mediaWindowBytes: 64 * 1024,
  maxMediaWindows: 4,
  maxSessionRequests: 8192,
  maxSessionRangeBytes: 1024 * 1024 * 1024,
  startupGopCount: ROUTE_B_MOBILE ? 2 : 3,
  bufferAheadSeconds: ROUTE_B_MOBILE ? 40 : 80,
  backBufferSeconds: ROUTE_B_MOBILE ? 30 : 90
});

let wasmRuntimePromise = null;
let wasmRuntimeGeneration = 0;
let wasmScriptPromise = null;
let activeRouteBPreflights = 0;
const MAX_ACTIVE_ROUTE_B_SESSIONS = 2;
let activeRouteBSessionStop = null;
const routeBFetchers = new Map();
let routeBFetchRouter = null;

function installRouteBFetchRouter() {
  if (routeBFetchRouter && globalThis.__BXG_CENC_FETCH_RANGE === routeBFetchRouter) return;
  const previous = typeof globalThis.__BXG_CENC_FETCH_RANGE === "function"
    ? globalThis.__BXG_CENC_FETCH_RANGE : null;
  const router = async (id, offset, count) => {
    const key = String(id || "");
    const fetcher = routeBFetchers.get(key);
    if (fetcher) return fetcher(offset, count);
    if (!key && previous) return previous(id, offset, count);
    throw routeBError("cenc-fetch-router-missing", "No active Route B fetcher for layout " + key);
  };
  router.__bxgRouteBRouter = true;
  router.__bxgPrevious = previous;
  routeBFetchRouter = router;
  globalThis.__BXG_CENC_FETCH_RANGE = router;
}

function restoreRouteBFetchRouterIfIdle() {
  if (routeBFetchers.size !== 0 || !routeBFetchRouter ||
      globalThis.__BXG_CENC_FETCH_RANGE !== routeBFetchRouter) return;
  if (typeof routeBFetchRouter.__bxgPrevious === "function") {
    globalThis.__BXG_CENC_FETCH_RANGE = routeBFetchRouter.__bxgPrevious;
  } else {
    delete globalThis.__BXG_CENC_FETCH_RANGE;
  }
  routeBFetchRouter = null;
}

function routeBError(failureClass, message, httpStatus) {
  const error = new Error(message);
  error.routeBFailureClass = failureClass;
  if (Number.isFinite(httpStatus)) error.routeBHttpStatus = httpStatus;
  return error;
}

export function parseContentRange(value) {
  const match = String(value || "").trim().match(/^bytes\s+(\d+)-(\d+)\/(\d+)$/i);
  if (!match) return null;
  const start = Number(match[1]), end = Number(match[2]), total = Number(match[3]);
  if (![start, end, total].every(Number.isSafeInteger) || start < 0 || end < start || total <= end) return null;
  return { start, end, total };
}

function readU32(bytes, offset) {
  if (!bytes || offset < 0 || offset + 4 > bytes.length) return null;
  return (((bytes[offset] << 24) >>> 0) + (bytes[offset + 1] << 16) +
    (bytes[offset + 2] << 8) + bytes[offset + 3]) >>> 0;
}

function readU64(bytes, offset) {
  if (!bytes || offset < 0 || offset + 8 > bytes.length) return null;
  const high = readU32(bytes, offset), low = readU32(bytes, offset + 4);
  const value = (BigInt(high) << 32n) | BigInt(low);
  return value <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(value) : null;
}

export function parseTopLevelBoxHeader(bytes, offset, totalBytes) {
  if (!bytes || bytes.length < 8 || !Number.isSafeInteger(offset) || offset < 0 ||
      !Number.isSafeInteger(totalBytes) || totalBytes <= offset) return { valid: false, reason: "short-box-header" };
  const size32 = readU32(bytes, 0);
  const type = String.fromCharCode(bytes[4], bytes[5], bytes[6], bytes[7]);
  if (!/^[\x20-\x7e]{4}$/.test(type)) return { valid: false, reason: "invalid-box-type" };
  let size = size32, headerBytes = 8;
  if (size32 === 1) {
    if (bytes.length < 16) return { valid: false, reason: "short-extended-size" };
    size = readU64(bytes, 8);
    if (size === null) return { valid: false, reason: "box-size-overflow" };
    headerBytes = 16;
  } else if (size32 === 0) {
    size = totalBytes - offset;
  }
  if (!Number.isSafeInteger(size) || size < headerBytes || size > totalBytes - offset) {
    return { valid: false, reason: "invalid-box-size" };
  }
  return {
    valid: true, type, offset, size, headerBytes,
    payloadOffset: offset + headerBytes, end: offset + size,
    payloadBytes: size - headerBytes
  };
}

export function availableMediaSourceConstructor() {
  if (typeof MediaSource === "function") return MediaSource;
  if (typeof ManagedMediaSource === "function") return ManagedMediaSource;
  return null;
}

export function summarizeMseSupport(MediaSourceCtor, videoCodec, audioCodec) {
  const available = !!(MediaSourceCtor && typeof MediaSourceCtor.isTypeSupported === "function");
  const check = (contentType) => {
    if (!available || !contentType) return null;
    try { return !!MediaSourceCtor.isTypeSupported(contentType); } catch { return false; }
  };
  const videoType = videoCodec ? 'video/mp4; codecs="' + videoCodec + '"' : "";
  const audioType = audioCodec ? 'audio/mp4; codecs="' + audioCodec + '"' : "";
  const combinedType = videoCodec && audioCodec
    ? 'video/mp4; codecs="' + videoCodec + "," + audioCodec + '"' : "";
  return {
    mediaSourceAvailable: available,
    videoCodec: videoCodec || "",
    audioCodec: audioCodec || "",
    videoSupported: check(videoType),
    audioSupported: check(audioType),
    combinedSupported: check(combinedType)
  };
}

function emitSafely(callback, event, level, detail) {
  try { callback({ event, level, detail: detail || {} }); } catch {}
}

async function ensureWasmScript() {
  if (typeof globalThis.Go === "function") return;
  if (!wasmScriptPromise) {
    wasmScriptPromise = new Promise((resolve, reject) => {
      const script = document.createElement("script");
      script.src = "/assets/wasm_exec.js?v=0.1.57";
      script.async = true;
      script.onload = () => typeof globalThis.Go === "function"
        ? resolve()
        : reject(routeBError("wasm-runtime-unavailable", "Go WASM runtime loaded without Go API"));
      script.onerror = () => reject(routeBError("wasm-runtime-load-failed", "Go WASM runtime script failed to load"));
      document.head.appendChild(script);
    }).catch((error) => {
      wasmScriptPromise = null;
      throw error;
    });
  }
  await wasmScriptPromise;
}

async function ensureCencWasm() {
  if (!wasmRuntimePromise) {
    const generation = ++wasmRuntimeGeneration;
    let generationPromise;
    const startupPromise = (async () => {
      await ensureWasmScript();
      const response = await fetch("/assets/cenc-range.wasm?v=0.1.57", {
        method: "GET", mode: "same-origin", credentials: "same-origin", cache: "force-cache", referrerPolicy: "no-referrer"
      });
      if (!response.ok) throw routeBError("cenc-wasm-http-error", "CENC WASM asset request failed", response.status);
      const binary = await response.arrayBuffer();
      if (binary.byteLength < 100000 || binary.byteLength > 12 * 1024 * 1024) throw routeBError("cenc-wasm-size-invalid", "CENC WASM asset size is outside the expected bounds");
      const go = new globalThis.Go();
      let readyTimer = null, resolveReady, rejectReady, readyResolved = false;
      const ready = new Promise((resolve, reject) => {
        resolveReady = resolve; rejectReady = reject;
        readyTimer = setTimeout(() => reject(routeBError("cenc-wasm-ready-timeout", "CENC WASM API readiness timed out")), 10000);
      });
      const readyCallback = () => { readyResolved = true; if (readyTimer !== null) clearTimeout(readyTimer); resolveReady(); };
      globalThis.__BXG_CENC_READY_CALLBACK = readyCallback;
      try {
        const instantiated = await WebAssembly.instantiate(binary, go.importObject);
        const instance = instantiated instanceof WebAssembly.Instance ? instantiated : instantiated.instance;
        if (!(instance instanceof WebAssembly.Instance)) throw routeBError("cenc-wasm-instantiation-failed", "CENC WASM did not return an instance");
        const running = go.run(instance);
        watchGoRuntimeExit(running, (error) => {
          if (generation !== wasmRuntimeGeneration || wasmRuntimePromise !== generationPromise) return;
          const message = String(error && error.message || error || "Go WebAssembly runtime exited unexpectedly");
          globalThis.__BXG_CENC_RUNTIME_ERROR = message;
          if (globalThis.__BXG_CENC_GO === go) delete globalThis.__BXG_CENC_GO;
          delete globalThis.__BXG_CENC;
          wasmRuntimePromise = null;
          if (!readyResolved) rejectReady(routeBError("cenc-wasm-runtime-exited", "CENC WASM exited before readiness: " + message));
        });
        await ready;
        const api = globalThis.__BXG_CENC;
        if (!api || typeof api.open !== "function" || typeof api.decrypt !== "function" || typeof api.release !== "function" || typeof api.ping !== "function" || typeof api.touch !== "function") {
          throw routeBError("cenc-wasm-api-missing", "CENC WASM API is incomplete");
        }
        globalThis.__BXG_CENC_GO = go;
        delete globalThis.__BXG_CENC_RUNTIME_ERROR;
        return api;
      } finally {
        if (readyTimer !== null) clearTimeout(readyTimer);
        if (globalThis.__BXG_CENC_READY_CALLBACK === readyCallback) delete globalThis.__BXG_CENC_READY_CALLBACK;
      }
    })();
    generationPromise = startupPromise.catch((error) => {
      if (generation === wasmRuntimeGeneration && wasmRuntimePromise === generationPromise) wasmRuntimePromise = null;
      throw error;
    });
    wasmRuntimePromise = generationPromise;
  }
  return wasmRuntimePromise;
}

async function readBoundedResponseBody(response, count) {
  if (!response.body || typeof response.body.getReader !== "function") {
    try { await response.body?.cancel(); } catch {}
    throw routeBError("range-stream-unavailable", "Range response streaming is unavailable");
  }
  const reader = response.body.getReader();
  const output = new Uint8Array(count);
  let received = 0;
  try {
    while (received < count) {
      const part = await reader.read();
      if (part.done || !part.value) break;
      const chunk = part.value instanceof Uint8Array ? part.value : new Uint8Array(part.value);
      if (chunk.byteLength > count - received) {
        throw routeBError("range-body-overflow", "Range response body exceeded the requested byte count");
      }
      output.set(chunk, received);
      received += chunk.byteLength;
    }
  } finally {
    try { await reader.cancel(); } catch {}
  }
  if (received !== count) {
    output.fill(0);
    throw routeBError("range-body-truncated", "Range response body did not match Content-Range");
  }
  return output;
}

async function findFirstMdatPayload(fetchRange, totalBytes) {
  let offset = 0;
  for (let index = 0; index < 32 && offset < totalBytes; index++) {
    const count = Math.min(16, totalBytes - offset);
    const bytes = await fetchRange(offset, count);
    const box = parseTopLevelBoxHeader(bytes, offset, totalBytes);
    bytes.fill(0);
    if (!box.valid) throw routeBError("mp4-top-level-box-invalid", "MP4 top-level box header is invalid");
    if (box.type === "mdat") return { payloadOffset: box.payloadOffset, end: box.end, boxOffset: box.offset };
    if (box.end <= offset) throw routeBError("mp4-box-no-progress", "MP4 top-level box traversal did not advance");
    offset = box.end;
  }
  return null;
}


let activeFirstGopURL = "";

function parseWasmJSON(raw, label) {
  try { return typeof raw === "string" ? JSON.parse(raw) : raw; }
  catch { throw routeBError("cenc-wasm-json-invalid", label + " returned invalid JSON"); }
}

function decodeWasmBytes(value, label, allowEmpty = false) {
  if (value instanceof Uint8Array) {
    if (value.byteLength === 0 && !allowEmpty) throw routeBError("fmp4-segment-empty", label + " is empty");
    return value;
  }
  if (value == null || value === "") {
    if (allowEmpty) return new Uint8Array(0);
    throw routeBError("fmp4-segment-empty", label + " is empty");
  }
  if (typeof value !== "string") throw routeBError("fmp4-segment-empty", label + " has unsupported type");
  let binary;
  try { binary = atob(value); } catch { throw routeBError("fmp4-segment-base64-invalid", label + " is not valid base64"); }
  const out = new Uint8Array(binary.length);
  for (let i = 0; i < binary.length; i++) out[i] = binary.charCodeAt(i);
  return out;
}

function waitRouteEvent(target, eventName, timeoutMs = 10000) {
  return new Promise((resolve, reject) => {
    let timer;
    const cleanup = () => {
      if (timer) clearTimeout(timer);
      target.removeEventListener(eventName, onSuccess);
      if (eventName !== "error") target.removeEventListener("error", onError);
    };
    const onSuccess = (event) => { cleanup(); resolve(event); };
    const onError = () => { cleanup(); reject(routeBError("mse-media-error", "MediaSource or video emitted an error while waiting for " + eventName)); };
    target.addEventListener(eventName, onSuccess, { once: true });
    if (eventName !== "error") target.addEventListener("error", onError, { once: true });
    timer = setTimeout(() => { cleanup(); reject(routeBError("mse-event-timeout", "Timed out waiting for " + eventName)); }, timeoutMs);
  });
}

async function appendFMP4Buffer(buffer, bytes) {
  if (buffer.updating) await waitRouteEvent(buffer, "updateend", 10000);
  await new Promise((resolve, reject) => {
    let timer;
    const cleanup = () => {
      if (timer) clearTimeout(timer);
      buffer.removeEventListener("updateend", onEnd);
      buffer.removeEventListener("error", onError);
    };
    const onEnd = () => { cleanup(); resolve(); };
    const onError = () => { cleanup(); reject(routeBError("mse-sourcebuffer-error", "SourceBuffer rejected an ISO BMFF append")); };
    buffer.addEventListener("updateend", onEnd, { once: true });
    buffer.addEventListener("error", onError, { once: true });
    timer = setTimeout(() => { cleanup(); reject(routeBError("mse-append-timeout", "SourceBuffer append timed out")); }, 15000);
    try {
      buffer.appendBuffer(bytes);
    } catch (error) {
      cleanup();
      const failureClass = error && error.name === "QuotaExceededError" ? "mse-quota-exceeded" : "mse-append-rejected";
      const failure = routeBError(failureClass, String(error && error.name || "AppendError"));
      if (error && error.name) failure.name = error.name;
      reject(failure);
    }
  });
}
async function appendAndPlayFirstGop(video, state, input, emit, options = {}) {
  if (!state.api || typeof state.api.fmp4Info !== "function" || typeof state.api.buildInitSegments !== "function" || typeof state.api.buildGopSegments !== "function") {
    throw routeBError("cenc-wasm-fmp4-api-missing", "CENC WASM does not expose the B1 fMP4 methods");
  }
  const signal = options && options.signal || null;
  const checkAbort = () => { if (signal && signal.aborted) throw routeBAbortError(); };
  checkAbort();
  const info = parseWasmJSON(await awaitRouteBOperation(
    state.api.fmp4Info(state.layoutId, state.leaseId), signal, state
  ), "fmp4Info");
  if (!info || !info.videoCodec || !info.audioCodec || !(Number(info.gopCount) > 0)) {
    throw routeBError("fmp4-track-metadata-incomplete", "fMP4 metadata did not identify both tracks and a video GOP");
  }
  emit("playback.cenc.route-b.b1.fmp4-metadata", "info", {
    videoCodec: String(info.videoCodec).slice(0, 80), audioCodec: String(info.audioCodec).slice(0, 40),
    durationSeconds: Number(info.durationSeconds) || null, gopCount: Number(info.gopCount),
    audioTimescale: Number(info.audioTimescale) || null, audioEditOffsetSeconds: Number(info.audioEditOffsetSeconds) || 0,
    audioRollDistance: Number(info.audioRollDistance) || 0
  });
  const init = parseWasmJSON(await awaitRouteBOperation(
    state.api.buildInitSegments(state.layoutId, state.leaseId), signal, state
  ), "buildInitSegments");
  const gop = parseWasmJSON(await awaitRouteBOperation(state.api.buildGopSegments(state.layoutId, 0, state.leaseId), signal, state), "buildGopSegments");
  const videoInit = decodeWasmBytes(init && init.videoInit, "videoInit");
  const audioInit = decodeWasmBytes(init && init.audioInit, "audioInit");
  const videoSegment = decodeWasmBytes(gop && gop.videoSegment, "videoSegment");
  const audioSegment = decodeWasmBytes(gop && gop.audioSegment, "audioSegment");
  state.touchedBuffers.push(videoInit, audioInit, videoSegment, audioSegment);
  emit("playback.cenc.route-b.b1.segments-built", "info", {
    videoSamples: Number(gop.videoSamples) || 0, audioSamples: Number(gop.audioSamples) || 0,
    startSec: Number(gop.startSec) || 0, endSec: Number(gop.endSec) || 0,
    rangeRequests: Number(gop.rangeRequests) || 0, rangeBytes: Number(gop.rangeBytes) || 0
  });

  const Ctor = availableMediaSourceConstructor();
  if (!Ctor || typeof Ctor.isTypeSupported !== "function" || typeof URL.createObjectURL !== "function") {
    throw routeBError("mse-unavailable", "MediaSource or ManagedMediaSource is unavailable");
  }
  const videoType = "video/mp4; codecs=\"" + info.videoCodec + "\"";
  const audioType = "audio/mp4; codecs=\"" + info.audioCodec + "\"";
  if (!Ctor.isTypeSupported(videoType) || !Ctor.isTypeSupported(audioType)) {
    throw routeBError("mse-codec-unsupported", "The browser does not support the exact normalized video/audio codec strings");
  }

  const mediaSource = new Ctor();
  const objectURL = URL.createObjectURL(mediaSource);
  const previousSrc = video.currentSrc || video.src || "";
  const previousTime = Number(video.currentTime) || 0;
  const sourceOpen = waitRouteEvent(mediaSource, "sourceopen", 12000);
  let installed = false;
  try {
    if (activeFirstGopURL) {
      try { URL.revokeObjectURL(activeFirstGopURL); } catch {}
      activeFirstGopURL = "";
    }
    video.pause();
    video.src = objectURL;
    video.load();
    await awaitRouteBOperation(sourceOpen, signal, state);
    const videoBuffer = mediaSource.addSourceBuffer(videoType);
    const audioBuffer = mediaSource.addSourceBuffer(audioType);
    const metadataWait = waitRouteEvent(video, "loadedmetadata", 15000).then(() => ({ ok: true }), error => ({ ok: false, error }));
    const frameWait = waitRouteEvent(video, "loadeddata", 15000).then(() => ({ ok: true }), error => ({ ok: false, error }));
    await awaitRouteBOperation(appendFMP4Buffer(videoBuffer, videoInit), signal, state);
    checkAbort();
    await awaitRouteBOperation(appendFMP4Buffer(audioBuffer, audioInit), signal, state);
    checkAbort();
    emit("playback.cenc.route-b.b1.init-appended", "info", {
      videoCodec: info.videoCodec, audioCodec: info.audioCodec,
      videoInitBytes: videoInit.byteLength, audioInitBytes: audioInit.byteLength,
      audioEditListRetained: true, timestampOffsetChanged: false, appendWindowChanged: false
    });
    await awaitRouteBOperation(appendFMP4Buffer(videoBuffer, videoSegment), signal, state);
    await awaitRouteBOperation(appendFMP4Buffer(audioBuffer, audioSegment), signal, state);
    const metadataResult = await awaitRouteBOperation(metadataWait, signal, state);
    if (!metadataResult.ok) throw metadataResult.error;
    const frameResult = await awaitRouteBOperation(frameWait, signal, state);
    if (!frameResult.ok) throw frameResult.error;
    let playingEvent = false;
    let playErrorName = "";
    const playingWait = waitRouteEvent(video, "playing", 6000).then(() => true, () => false);
    try { await video.play(); } catch (error) { playErrorName = String(error && error.name || "PlayError"); }
    playingEvent = await playingWait;
    installed = true;
    activeFirstGopURL = objectURL;
    video.addEventListener("loadstart", () => {
      if (activeFirstGopURL === objectURL && video.currentSrc && video.currentSrc !== objectURL) {
        try { URL.revokeObjectURL(objectURL); } catch {}
        activeFirstGopURL = "";
      }
    });
    emit("playback.cenc.route-b.b1.first-frame-ready", "info", {
      loadedmetadata: true, loadeddata: true, videoReadyState: Number(video.readyState),
      videoBufferedRanges: video.buffered ? video.buffered.length : 0,
      audioBufferedRanges: audioBuffer.buffered ? audioBuffer.buffered.length : 0,
      playingEvent, playErrorName, audioSamples: Number(gop.audioSamples) || 0, playbackProven: false
    });
    return {
      ok: true, verdictCode: "B1_FIRST_GOP_APPENDED_FIRST_FRAME_READY",
      firstFrameReady: true, playingEvent, playErrorName, playbackProven: false,
      videoCodec: info.videoCodec, audioCodec: info.audioCodec,
      videoSamples: Number(gop.videoSamples) || 0, audioSamples: Number(gop.audioSamples) || 0,
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes, totalBytes: state.totalBytes
    };
  } catch (error) {
    try { video.pause(); } catch {}
    if (previousSrc && previousSrc !== objectURL) {
      video.src = previousSrc;
      video.load();
      if (previousTime > 0) {
        const restoreTime = () => { try { video.currentTime = previousTime; } catch {} video.removeEventListener("loadedmetadata", restoreTime); };
        video.addEventListener("loadedmetadata", restoreTime);
      }
    } else {
      video.removeAttribute("src");
      video.load();
    }
    throw error;
  } finally {
    if (!installed) { try { URL.revokeObjectURL(objectURL); } catch {} }
  }
}

export function findRouteBGopIndex(gops, seconds) {
  if (!Array.isArray(gops) || gops.length === 0) return 0;
  const target = Number.isFinite(Number(seconds)) ? Math.max(0, Number(seconds)) : 0;
  let low = 0, high = gops.length - 1, answer = 0;
  while (low <= high) {
    const middle = (low + high) >> 1;
    const start = Number(gops[middle] && gops[middle].startSec) || 0;
    if (start <= target) { answer = middle; low = middle + 1; }
    else high = middle - 1;
  }
  return answer;
}

export function findNextRouteBGopIndex(gops, bufferedEnd, currentTime, isBuffered = () => false) {
  if (!Array.isArray(gops) || gops.length === 0) return 0;
  const end = bufferedEnd === null || bufferedEnd === undefined ? NaN : Number(bufferedEnd);
  const target = Number.isFinite(end) ? end + 0.05 : currentTime;
  let index = findRouteBGopIndex(gops, target);
  while (index < gops.length && isBuffered(gops[index])) index++;
  return index;
}

export function getRouteBGopAppendDisposition(gop, appended, isBuffered = () => false, currentGeneration) {
  if (!gop || !appended || typeof appended.has !== "function" || !appended.has(gop.index)) return "append";
  const record = typeof appended.get === "function" ? appended.get(gop.index) : null;
  if (isBuffered(gop)) return "already-buffered";
  // An append from an older seek/recovery generation may be retried once.
  if (record && record.generation !== currentGeneration) return "append";
  return "buffer-gap";
}

export function getRouteBLeaseExpiry(nowMs, mediaExpiresAtMs) {
  const now = Number(nowMs);
  const mediaExpiry = Number(mediaExpiresAtMs);
  if (!Number.isFinite(now) || now <= 0) throw new TypeError("nowMs must be a positive timestamp");
  if (!Number.isFinite(mediaExpiry) || mediaExpiry <= now) return now;
  return Math.min(now + 45 * 60 * 1000, mediaExpiry);
}

function routeBAbortError() {
  const error = routeBError("route-b-start-aborted", "Route B startup was cancelled by a playback change");
  error.name = "AbortError";
  return error;
}

async function awaitRouteBOperation(operation, signal, state) {
  if (!signal) return operation;
  if (signal.aborted) {
    for (const controller of state.abortControllers || []) {
      try { controller.abort(); } catch {}
    }
    throw routeBAbortError();
  }
  let onAbort;
  const aborted = new Promise((_, reject) => {
    onAbort = () => {
      for (const controller of state.abortControllers || []) {
        try { controller.abort(); } catch {}
      }
      reject(routeBAbortError());
    };
    signal.addEventListener("abort", onAbort, { once: true });
  });
  try {
    return await Promise.race([Promise.resolve(operation), aborted]);
  } finally {
    signal.removeEventListener("abort", onAbort);
  }
}

function bufferedRangeEndAt(buffer, seconds, tolerance = 0.2) {
  if (!buffer || !buffer.buffered) return null;
  try {
    const ranges = buffer.buffered;
    for (let i = 0; i < ranges.length; i++) {
      const start = ranges.start(i), end = ranges.end(i);
      if (start <= seconds + tolerance && end >= seconds - tolerance) return end;
    }
  } catch {}
  return null;
}

function firstBufferedStart(buffer) {
  if (!buffer || !buffer.buffered) return null;
  try { return buffer.buffered.length > 0 ? buffer.buffered.start(0) : null; }
  catch { return null; }
}

function bufferedRangeCovers(buffer, startSec, endSec, tolerance = 0.02) {
  if (!buffer || !buffer.buffered || !Number.isFinite(startSec) || !Number.isFinite(endSec) || endSec < startSec) return false;
  try {
    const ranges = buffer.buffered;
    for (let i = 0; i < ranges.length; i++) {
      if (ranges.start(i) <= startSec + tolerance && ranges.end(i) >= endSec - tolerance) return true;
    }
  } catch {}
  return false;
}

function summarizeBufferedRanges(buffer, limit = 8) {
  if (!buffer || !buffer.buffered) return [];
  try {
    const ranges = buffer.buffered;
    const summary = [];
    for (let i = 0; i < Math.min(ranges.length, limit); i++) {
      summary.push({
        startSec: Number(ranges.start(i).toFixed(3)),
        endSec: Number(ranges.end(i).toFixed(3))
      });
    }
    return summary;
  } catch {
    return [];
  }
}

function formatBufferedRanges(buffer, limit = 6) {
  return summarizeBufferedRanges(buffer, limit)
    .map((range) => range.startSec.toFixed(2) + "-" + range.endSec.toFixed(2))
    .join(",");
}

async function removeBeforeTime(buffer, seconds) {
  if (!buffer || buffer.updating || !(seconds > 0) || typeof buffer.remove !== "function") return;
  let shouldRemove = false;
  try {
    for (let i = 0; i < buffer.buffered.length; i++) {
      if (buffer.buffered.start(i) < seconds - 0.25) { shouldRemove = true; break; }
    }
  } catch {}
  if (!shouldRemove) return;
  if (buffer.updating) await waitRouteEvent(buffer, "updateend", 10000);
  await new Promise((resolve, reject) => {
    let timer;
    const cleanup = () => {
      if (timer) clearTimeout(timer);
      buffer.removeEventListener("updateend", onEnd);
      buffer.removeEventListener("error", onError);
    };
    const onEnd = () => { cleanup(); resolve(); };
    const onError = () => { cleanup(); reject(routeBError("mse-remove-failed", "SourceBuffer failed while removing old buffered media")); };
    buffer.addEventListener("updateend", onEnd, { once: true });
    buffer.addEventListener("error", onError, { once: true });
    timer = setTimeout(() => { cleanup(); reject(routeBError("mse-remove-timeout", "SourceBuffer removal timed out")); }, 10000);
    try { buffer.remove(0, seconds); } catch (error) { cleanup(); reject(routeBError("mse-remove-rejected", String(error && error.name || "RemoveError"))); }
  });
}

function cleanupRouteBState(state) {
  if (!state || state.disposed) return;
  state.disposed = true;
  state.keyHex = "";
  for (const controller of state.abortControllers || []) {
    try { controller.abort(); } catch {}
  }
  if (state.api && state.layoutId && state.leaseId) {
    try { state.api.release(state.layoutId, state.leaseId); } catch {}
  }
  if (state.layoutId) routeBFetchers.delete(state.layoutId);
  restoreRouteBFetchRouterIfIdle();
  for (const bytes of state.touchedBuffers || []) {
    try { bytes.fill(0); } catch {}
  }
  for (const bytes of state.rangeCache.values()) {
    try { bytes.fill(0); } catch {}
  }
  state.rangeCache.clear();
  state.keepAlive = false;
  if (state.preflightCounted) {
    activeRouteBPreflights = Math.max(0, activeRouteBPreflights - 1);
    state.preflightCounted = false;
  }
}

async function withRouteBLayoutLease(state, operation) {
  try {
    return await operation();
  } catch (error) {
    const message = String(error && error.message || error || "");
    const expired = /CENC layout is not open|CENC layout lease is not active/i.test(message);
    const nowMs = Date.now();
    const mediaExpiresAtMs = Number(state.mediaExpiresAtMs);
    if (!expired || state.disposed || !state.keyHex ||
        !Number.isFinite(mediaExpiresAtMs) || nowMs >= mediaExpiresAtMs - 5000) {
      throw error;
    }
    // The 45-minute lease is renewable while the signed media URL remains valid.
    state.expiresAtMs = getRouteBLeaseExpiry(nowMs, mediaExpiresAtMs);
    await state.api.open(state.layoutId, state.totalBytes, state.keyHex, state.expiresAtMs, state.leaseId);
    return await operation();
  }
}

async function startContinuousFMP4Playback(video, state, emit, options = {}) {
  if (!state.api || typeof state.api.fmp4Info !== "function" ||
      typeof state.api.buildInitSegments !== "function" ||
      typeof state.api.buildGopSegments !== "function" ||
      typeof state.api.touch !== "function") {
    throw routeBError("cenc-wasm-fmp4-api-missing", "CENC WASM lacks the continuous fMP4 playback API");
  }
  const signal = options && options.signal || null;
  const bufferAheadSeconds = Math.max(10, Math.min(120, Number(options && options.bufferAheadSeconds) || ROUTE_B_LIMITS.bufferAheadSeconds));
  const backBufferSeconds = Math.max(5, Math.min(90, Number(options && options.backBufferSeconds) || ROUTE_B_LIMITS.backBufferSeconds));
  const checkAbort = () => { if (signal && signal.aborted) throw routeBAbortError(); };
  checkAbort();
  const info = parseWasmJSON(await awaitRouteBOperation(state.api.fmp4Info(state.layoutId, state.leaseId), signal, state), "fmp4Info");
  const gops = Array.isArray(info && info.gops) ? info.gops : [];
  if (!info || !info.videoCodec || !info.audioCodec || !gops.length ||
      Number(info.gopCount) !== gops.length ||
      gops.some((gop, index) => !Number.isFinite(Number(gop.startSec)) ||
        !Number.isFinite(Number(gop.endSec)) || Number(gop.endSec) <= Number(gop.startSec) ||
        Number(gop.index) !== index)) {
    throw routeBError("fmp4-track-metadata-incomplete", "fMP4 GOP timeline is incomplete or inconsistent");
  }
  for (let i = 1; i < gops.length; i++) {
    if (Number(gops[i].startSec) < Number(gops[i - 1].startSec)) {
      throw routeBError("fmp4-gop-timeline-unsorted", "fMP4 GOP timeline is not monotonic");
    }
  }
  emit("playback.cenc.route-b.continuous.metadata", "info", {
    durationSeconds: Number(info.durationSeconds) || null,
    gopCount: gops.length,
    videoCodec: String(info.videoCodec).slice(0, 80),
    audioCodec: String(info.audioCodec).slice(0, 40),
    audioEditOffsetSeconds: Number(info.audioEditOffsetSeconds) || 0,
    audioRollDistance: Number(info.audioRollDistance) || 0
  });

  const init = parseWasmJSON(await awaitRouteBOperation(state.api.buildInitSegments(state.layoutId, state.leaseId), signal, state), "buildInitSegments");
  checkAbort();
  const videoInit = decodeWasmBytes(init && init.videoInit, "videoInit");
  const audioInit = decodeWasmBytes(init && init.audioInit, "audioInit");
  state.touchedBuffers.push(videoInit, audioInit);

  const Ctor = typeof MediaSource === "function" ? MediaSource :
    (typeof ManagedMediaSource === "function" ? ManagedMediaSource : null);
  if (!Ctor || typeof Ctor.isTypeSupported !== "function" || typeof URL.createObjectURL !== "function") {
    throw routeBError("mse-unavailable", "MediaSource or ManagedMediaSource is unavailable");
  }
  const videoType = "video/mp4; codecs=\"" + info.videoCodec + "\"";
  const audioType = "audio/mp4; codecs=\"" + info.audioCodec + "\"";
  if (!Ctor.isTypeSupported(videoType) || !Ctor.isTypeSupported(audioType)) {
    throw routeBError("mse-codec-unsupported", "The browser does not support the exact normalized video/audio codec strings");
  }

  const mediaSource = new Ctor();
  const objectURL = URL.createObjectURL(mediaSource);
  const previousSrc = video.currentSrc || video.src || "";
  const previousTime = Number(video.currentTime) || 0;
  const restoreOriginal = options.restoreOriginal !== false;
  const requestedStart = Number(options.startTime) || 0;
  const firstGop = findRouteBGopIndex(gops, requestedStart);
  const videoBufferOpen = waitRouteEvent(mediaSource, "sourceopen", 12000);
  let active = true, stopped = false, fatal = false, pumpPromise = null;
  let nextGopIndex = firstGop, generation = 0, leaseTimer = 0;
  let stopPromise = null;
  const appended = new Map();
  const listeners = [];
  let videoBuffer = null, audioBuffer = null;

  const listen = (target, name, handler) => {
    target.addEventListener(name, handler);
    listeners.push(() => target.removeEventListener(name, handler));
  };
  const currentTime = () => Math.max(0, Number(video.currentTime) || 0);
  const audioTrackInfo = Array.isArray(info.tracks) ? info.tracks.find((track) => track && track.kind === "soun") : null;
  let audioEndedAtSec = Number(audioTrackInfo && audioTrackInfo.durationSeconds) || 0;
  const currentBufferedEnd = () => {
    const time = currentTime();
    const videoEnd = bufferedRangeEndAt(videoBuffer, time, 0.2);
    if (videoEnd === null) return null;
    if (audioEndedAtSec > 0 && time >= audioEndedAtSec - 0.15) return videoEnd;
    const audioEnd = bufferedRangeEndAt(audioBuffer, time, 0.2);
    if (audioEnd === null) return null;
    if (audioEndedAtSec > 0 && audioEnd >= audioEndedAtSec - 0.15) return videoEnd;
    return Math.min(videoEnd, audioEnd);
  };
  const hasCurrentTime = () => currentBufferedEnd() !== null;
  const isGopBuffered = (gop) => {
    if (!gop) return false;
    const start = Number(gop.startSec), end = Number(gop.endSec);
    if (!Number.isFinite(start) || !Number.isFinite(end) || end <= start) return false;
    const span = end - start;
    const edgeMargin = Math.min(0.15, span * 0.25);
    const probeStart = start + edgeMargin;
    const probeEnd = Math.max(probeStart, end - edgeMargin);
    if (!bufferedRangeCovers(videoBuffer, probeStart, probeEnd, 0.05)) return false;
    const record = appended.get(gop.index);
    if ((record && record.audioEmpty) ||
        (audioEndedAtSec > 0 && probeStart >= audioEndedAtSec - 0.15)) return true;
    return bufferedRangeCovers(audioBuffer, probeStart, probeEnd, 0.05);
  };
  let recoveryTarget = -1;
  let stopSession = null;

  const emitFailure = (error) => {
    if (fatal || stopped) return;
    fatal = true;
    emit("playback.cenc.route-b.continuous.failed", "error", {
      failureClass: String(error && error.routeBFailureClass || "continuous-playback-failed"),
      errorName: String(error && error.name || "Error"),
      httpStatus: Number(error && error.routeBHttpStatus) || null,
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      playbackProven: false,
      gopIndex: Number.isInteger(error && error.routeBGopIndex) ? error.routeBGopIndex : null,
      gopStartSec: Number.isFinite(error && error.routeBGopStartSec) ? error.routeBGopStartSec : null,
      gopEndSec: Number.isFinite(error && error.routeBGopEndSec) ? error.routeBGopEndSec : null,
      currentTimeSeconds: Number.isFinite(error && error.routeBCurrentTimeSeconds)
        ? error.routeBCurrentTimeSeconds : Number(video.currentTime) || 0,
      mediaReadyState: Number(video.readyState),
      mediaBufferedRanges: summarizeBufferedRanges(video),
      videoSourceBufferRanges: summarizeBufferedRanges(videoBuffer),
      audioSourceBufferRanges: summarizeBufferedRanges(audioBuffer),
      sourceBufferUpdating: {
        video: !!(videoBuffer && videoBuffer.updating),
        audio: !!(audioBuffer && audioBuffer.updating)
      },
      mediaSourceReadyState: String(mediaSource.readyState || "")
    });
    if (stopSession) void stopSession({ restoreOriginal: false, fromPump: true });
  };

  let prefetchedGop = null;
  const clearPrefetchedGop = () => { prefetchedGop = null; };
  const buildGopRaw = async (index) => parseWasmJSON(await awaitRouteBOperation(
    withRouteBLayoutLease(state, () => state.api.buildGopSegments(state.layoutId, index, state.leaseId)),
    signal, state
  ), "buildGopSegments");
  // Go/WASM uses one shared layout/lease. Serialize every GOP transform so a
  // stale prefetch finishing during a seek cannot overlap a newly requested GOP.
  let gopBuildQueue = Promise.resolve();
  const queueGopBuild = (index, expectedGeneration) => {
    const pending = gopBuildQueue.catch(() => {}).then(() => {
      if (signal && signal.aborted) throw routeBAbortError();
      if (!active || stopped || expectedGeneration !== generation) {
        throw routeBError("continuous-gop-build-stale", "Route B GOP build was superseded by a seek or stop");
      }
      return buildGopRaw(index);
    });
    gopBuildQueue = pending.then(() => undefined, () => undefined);
    return pending;
  };
  const prefetchNextGop = (index, expectedGeneration) => {
    if (!active || stopped || fatal || (signal && signal.aborted) ||
        expectedGeneration !== generation || index >= gops.length) return;
    if (appended.has(index) && isGopBuffered(gops[index])) return;
    if (prefetchedGop && prefetchedGop.index === index && prefetchedGop.generation === expectedGeneration) return;
    // Only one speculative GOP is retained; its build is queued behind the
    // current WASM operation and overlaps only with native MSE appending.
    const promise = queueGopBuild(index, expectedGeneration);
    promise.catch(() => {}); // A later consumer observes the same rejection.
    prefetchedGop = {index, generation:expectedGeneration, promise};
    emit("playback.cenc.route-b.continuous.gop-prefetch-start", "debug", {gopIndex:index, generation:expectedGeneration});
  };
  const consumeGopRaw = async (index, expectedGeneration) => {
    if (prefetchedGop && prefetchedGop.index === index && prefetchedGop.generation === expectedGeneration) {
      const pending = prefetchedGop.promise;
      prefetchedGop = null;
      return await awaitRouteBOperation(pending, signal, state);
    }
    return await awaitRouteBOperation(queueGopBuild(index, expectedGeneration), signal, state);
  };

  const appendGop = async (index, expectedGeneration) => {
    if (signal && signal.aborted) throw routeBAbortError();
    const raw = await consumeGopRaw(index, expectedGeneration);
    const actualStart = Number(raw && raw.startSec), actualEnd = Number(raw && raw.endSec);
    const expected = gops[index];
    if (!expected || !Number.isFinite(actualStart) || !Number.isFinite(actualEnd) ||
        actualEnd <= actualStart ||
        Math.abs(actualStart - Number(expected.startSec)) > 0.5 ||
        Math.abs(actualEnd - Number(expected.endSec)) > 0.75) {
      throw routeBError("fmp4-gop-timeline-mismatch", "Decoded GOP segment timestamps do not match the parsed seek timeline");
    }
    const v = decodeWasmBytes(raw && raw.videoSegment, "videoSegment");
    const a = decodeWasmBytes(raw && raw.audioSegment, "audioSegment", true);
    const audioEmpty = a.byteLength === 0;
    if (audioEmpty && actualStart < audioEndedAtSec) audioEndedAtSec = actualStart;
    if (!active || stopped || expectedGeneration !== generation) {
      v.fill(0); a.fill(0);
      return false;
    }
    // Prepare the next GOP before the current native MSE append finishes.
    // The current GOP's WASM call has completed, so this does not run two WASM
    // transformations at once and retains at most one prefetched segment pair.
    prefetchNextGop(index + 1, expectedGeneration);
    try {
      await appendTrackWithQuotaRetry(videoBuffer, v);
      if (!active || stopped) { a.fill(0); return false; }
      if (!audioEmpty) await appendTrackWithQuotaRetry(audioBuffer, a);
    } finally {
      try { v.fill(0); } catch {}
      try { a.fill(0); } catch {}
    }
    if (!active || stopped) return false;
    appended.set(index, { startSec: actualStart, endSec: actualEnd, audioEmpty, generation: expectedGeneration });
    emit("playback.cenc.route-b.continuous.gop-appended", "info", {
      gopIndex: index, startSec: actualStart, endSec: actualEnd,
      videoSamples: Number(raw.videoSamples) || 0,
      audioSamples: Number(raw.audioSamples) || 0,
      rangeRequests: Number(raw.rangeRequests) || 0,
      rangeBytes: Number(raw.rangeBytes) || 0,
      videoBuffered: formatBufferedRanges(videoBuffer),
      audioBuffered: formatBufferedRanges(audioBuffer)
    });
    return true;
  };



  const pruneBackBuffer = async (keepSeconds = backBufferSeconds) => {
    const cut = currentTime() - keepSeconds;
    if (!(cut > 1)) return;
    await removeBeforeTime(videoBuffer, cut);
    await removeBeforeTime(audioBuffer, cut);
    for (const [index, range] of appended) {
      if (range.endSec < cut - 0.5) appended.delete(index);
    }
  };


  const appendTrackWithQuotaRetry = async (buffer, bytes) => {
    try {
      await awaitRouteBOperation(appendFMP4Buffer(buffer, bytes), signal, state);
    } catch (error) {
      if (error && (error.routeBFailureClass === "mse-quota-exceeded" || error.name === "QuotaExceededError")) {
        await pruneBackBuffer(5);
        await awaitRouteBOperation(appendFMP4Buffer(buffer, bytes), signal, state);
      } else {
        throw error;
      }
    }
  };

  const pump = async () => {
    while (active && !stopped && !fatal) {
      if (signal && signal.aborted) throw routeBAbortError();
      const time = currentTime();
      const end = currentBufferedEnd();
      const ahead = end === null ? 0 : Math.max(0, end - time);
      if (ahead >= bufferAheadSeconds) break;
      const index = findNextRouteBGopIndex(
        gops, end, time,
        (gop) => appended.has(gop.index) && isGopBuffered(gop)
      );
      if (index >= gops.length) {
        if (mediaSource.readyState === "open" && !videoBuffer.updating && !audioBuffer.updating) {
          try { mediaSource.endOfStream(); } catch {}
        }
        break;
      }
      const appendDisposition = getRouteBGopAppendDisposition(gops[index], appended, isGopBuffered, generation);
      if (appendDisposition === "already-buffered") {
        nextGopIndex = index + 1;
        continue;
      }
      if (appendDisposition === "buffer-gap") {
        const gop = gops[index];
        const appendedRecord = appended.get(index);
        let hasVideoBufferedRange = false;
        try { hasVideoBufferedRange = !!videoBuffer && videoBuffer.buffered.length > 0; } catch {}
        if (index === gops.length - 1 &&
            appendedRecord && appendedRecord.generation === generation &&
            hasVideoBufferedRange &&
            mediaSource.readyState === "open" &&
            !videoBuffer.updating && !audioBuffer.updating) {
          nextGopIndex = gops.length;
          emit("playback.cenc.route-b.continuous.tail-gop-buffer-tolerated", "warn", {
            gopIndex: Number(gop.index),
            expectedStartSec: Number(gop.startSec),
            expectedEndSec: Number(gop.endSec),
            appendedStartSec: Number(appendedRecord.startSec),
            appendedEndSec: Number(appendedRecord.endSec),
            videoBuffered: formatBufferedRanges(videoBuffer),
            audioBuffered: formatBufferedRanges(audioBuffer)
          });
          try { mediaSource.endOfStream(); } catch {}
          break;
        }
        const error = routeBError(
          "mse-gop-buffer-no-progress",
          "Route B already appended this GOP but the SourceBuffer ranges do not cover it; refusing a duplicate append loop"
        );
        error.routeBGopIndex = Number(gop.index);
        error.routeBGopStartSec = Number(gop.startSec);
        error.routeBGopEndSec = Number(gop.endSec);
        error.routeBCurrentTimeSeconds = time;
        throw error;
      }
      const appendGeneration = generation;
      const appendedOk = await appendGop(index, appendGeneration);
      if (!active || stopped || fatal) break;
      if (appendGeneration !== generation) continue;
      if (appendedOk) {
        nextGopIndex = index + 1;
        await pruneBackBuffer();
      }
    }
  };



  const schedulePump = () => {
    if (!active || stopped || fatal || pumpPromise) return pumpPromise || Promise.resolve();
    pumpPromise = Promise.resolve().then(pump).catch(emitFailure).finally(() => {
      pumpPromise = null;
      if (stopped) {
        cleanupRouteBState(state);
        if (activeRouteBSessionStop === stopSession) activeRouteBSessionStop = null;
      }
    });
    return pumpPromise;
  };

  const keepLeaseAlive = () => {
    if (!active || stopped) return;
    void withRouteBLayoutLease(state, () => state.api.touch(state.layoutId, state.leaseId)).catch((error) => {
      emit("playback.cenc.route-b.continuous.lease-touch-failed", "warn", {
        errorName: String(error && error.name || "Error")
      });
    });
  };

  const onSeeking = () => {
    clearPrefetchedGop();
    const targetIndex = findRouteBGopIndex(gops, currentTime());
    generation++;
    recoveryTarget = hasCurrentTime() ? -1 : targetIndex;
    if (!isGopBuffered(gops[targetIndex])) appended.delete(targetIndex);
    nextGopIndex = targetIndex;
    void keepLeaseAlive();
    void schedulePump();
  };
  const onTick = () => {
    if (!hasCurrentTime()) {
      const targetIndex = findRouteBGopIndex(gops, currentTime());
      if (gops[targetIndex] && !isGopBuffered(gops[targetIndex])) {
        if (recoveryTarget !== targetIndex) {
          generation++;
          recoveryTarget = targetIndex;
        }
        // Preserve prior append evidence so a persistent gap is diagnosed instead of re-appending the same GOP.
        if (!appended.has(targetIndex)) nextGopIndex = targetIndex;
      }
    } else {
      recoveryTarget = -1;
    }
    void schedulePump();
  };



  const onVideoError = () => {
    const mediaError = video.error;
    emitFailure(routeBError("mse-video-element-error",
      "HTMLVideoElement failed while Route B continuous playback was active" +
      (mediaError ? " (code " + mediaError.code + ")" : "")));
  };

  try {
    checkAbort();
    video.pause();
    video.src = objectURL;
    video.load();
    await awaitRouteBOperation(videoBufferOpen, signal, state);
    checkAbort();
    if (!active || stopped) throw routeBError("continuous-session-stopped", "Route B session was stopped during initialization");
    videoBuffer = mediaSource.addSourceBuffer(videoType);
    audioBuffer = mediaSource.addSourceBuffer(audioType);
    try { mediaSource.duration = Number(info.durationSeconds) || gops[gops.length - 1].endSec; } catch {}
    await awaitRouteBOperation(appendFMP4Buffer(videoBuffer, videoInit), signal, state);
    checkAbort();
    await awaitRouteBOperation(appendFMP4Buffer(audioBuffer, audioInit), signal, state);
    checkAbort();
    emit("playback.cenc.route-b.continuous.init-appended", "info", {
      videoCodec: info.videoCodec, audioCodec: info.audioCodec,
      videoInitBytes: videoInit.byteLength, audioInitBytes: audioInit.byteLength,
      durationSeconds: Number(info.durationSeconds) || null,
      sourceBuffers: 2, timestampMode: "segments"
    });

    const metadataWait = waitRouteEvent(video, "loadedmetadata", 15000).then(() => ({ ok: true }), error => ({ ok: false, error }));
    const frameWait = waitRouteEvent(video, "loadeddata", 20000).then(() => ({ ok: true }), error => ({ ok: false, error }));
    const startupCount = Math.min(
      gops.length - firstGop,
      Math.max(1, Number(options.startupGopCount) || ROUTE_B_LIMITS.startupGopCount)
    );
    for (let index = firstGop; index < firstGop + startupCount; index++) {
      if (!await appendGop(index, generation)) {
        throw routeBError("continuous-startup-stale", "Route B startup GOP was invalidated before append");
      }
      nextGopIndex = index + 1;
      checkAbort();
    }
    const metadataResult = await awaitRouteBOperation(metadataWait, signal, state);
    if (!metadataResult.ok) throw metadataResult.error;
    if (requestedStart > 0) {
      try { video.currentTime = Math.min(requestedStart, Math.max(0, video.duration - 0.25)); } catch {}
    } else {
      const vStart = firstBufferedStart(videoBuffer);
      const aStart = firstBufferedStart(audioBuffer);
      const commonStart = vStart !== null && aStart !== null ? Math.max(vStart, aStart) : (vStart ?? aStart);
      if (commonStart !== null && commonStart > 0.05 && commonStart < 1.5 && currentTime() < commonStart) {
        try { video.currentTime = commonStart; } catch {}
      }
    }
    const frameResult = await awaitRouteBOperation(frameWait, signal, state);
    if (!frameResult.ok) throw frameResult.error;
    checkAbort();
    const onVisibilityChange = () => {
      if (typeof document !== "undefined" && document.visibilityState === "visible") keepLeaseAlive();
    };
    listen(video, "timeupdate", onTick);
    listen(video, "playing", onTick);
    listen(video, "play", keepLeaseAlive);
    listen(video, "waiting", onTick);
    listen(video, "seeking", onSeeking);
    listen(video, "seeked", onTick);
    listen(video, "error", onVideoError);
    if (typeof document !== "undefined") listen(document, "visibilitychange", onVisibilityChange);
    const onSignalAbort = () => {
      for (const controller of state.abortControllers || []) {
        try { controller.abort(); } catch {}
      }
      if (!stopped) void stopSession({ restoreOriginal: false, fromSignal: true });
    };
    if (signal) {
      if (signal.aborted) onSignalAbort();
      else signal.addEventListener("abort", onSignalAbort, { once: true });
      listeners.push(() => signal.removeEventListener("abort", onSignalAbort));
      checkAbort();
      if (stopped) throw routeBAbortError();
    }
    leaseTimer = setInterval(keepLeaseAlive, 30000);
    emit("playback.cenc.route-b.continuous.ready", "info", {
      durationSeconds: Number(info.durationSeconds) || null,
      gopCount: gops.length, startupGops: startupCount,
      startGopIndex: firstGop,
      videoReadyState: Number(video.readyState),
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      playbackProven: false
    });
    state.keepAlive = true;
    void schedulePump();

    stopSession = async function stopSession(stopOptions = {}) {
      clearPrefetchedGop();
      if (!stopPromise) {
        stopPromise = (async () => {
          if (stopped) return;
          stopped = true;
          active = false;
          generation++;
          if (leaseTimer) clearInterval(leaseTimer);
          leaseTimer = 0;
          for (const remove of listeners.splice(0)) {
            try { remove(); } catch {}
          }
          for (const controller of state.abortControllers || []) {
            try { controller.abort(); } catch {}
          }
          try { video.pause(); } catch {}
          if (video.src === objectURL || video.currentSrc === objectURL) {
            if (stopOptions.restoreOriginal !== false && restoreOriginal && previousSrc) {
              video.src = previousSrc;
              video.load();
              if (previousTime > 0) {
                const restoreTime = () => {
                  try { video.currentTime = previousTime; } catch {}
                  video.removeEventListener("loadedmetadata", restoreTime);
                };
                video.addEventListener("loadedmetadata", restoreTime);
              }
            } else {
              video.removeAttribute("src");
              video.load();
            }
          }
          try { URL.revokeObjectURL(objectURL); } catch {}
          emit("playback.cenc.route-b.continuous.stopped", "info", {
            rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes
          });
        })();
      }
      // External callers wait for an in-flight GOP to observe abort/stop before
      // the WASM lease and global Range callback are released. The pump's own
      // failure handler must never await itself.
      if (pumpPromise && !stopOptions.fromPump) {
        try { await pumpPromise; } catch {}
      }
      if (!pumpPromise) {
        cleanupRouteBState(state);
        if (activeRouteBSessionStop === stopSession) activeRouteBSessionStop = null;
      }
      return stopPromise;
    };

    if (!options.allowConcurrent) activeRouteBSessionStop = stopSession;
    return {
      ok: true, mode: "continuous", durationSeconds: Number(info.durationSeconds) || null,
      promote: () => { if (!stopped) activeRouteBSessionStop = stopSession; },
      gopCount: gops.length, firstGopIndex: firstGop, startupGops: startupCount,
      videoCodec: info.videoCodec, audioCodec: info.audioCodec,
      getRangeStats: () => ({ rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes }),
      stop: stopSession
    };
  } catch (error) {
    active = false;
    if (leaseTimer) clearInterval(leaseTimer);
    for (const remove of listeners.splice(0)) {
      try { remove(); } catch {}
    }
    try { video.pause(); } catch {}
    if (previousSrc && previousSrc !== objectURL) {
      video.src = previousSrc;
      video.load();
      if (previousTime > 0) {
        const restoreTime = () => { try { video.currentTime = previousTime; } catch {} video.removeEventListener("loadedmetadata", restoreTime); };
        video.addEventListener("loadedmetadata", restoreTime);
      }
    } else {
      video.removeAttribute("src");
      video.load();
    }
    try { URL.revokeObjectURL(objectURL); } catch {}
    throw error;
  }
}

export async function runRouteBContinuous(video, input, onDiagnostic = () => {}, options = {}) {
  if (!video || typeof video.load !== "function" || typeof video.addEventListener !== "function") {
    throw routeBError("invalid-video-element", "An HTMLVideoElement is required for Route B continuous playback");
  }
  return runRouteBPreflight(input, onDiagnostic, { continuousVideo: video, continuousOptions: options });
}

export async function runRouteBFirstGop(video, input, onDiagnostic = () => {}, options = {}) {
  if (!video || typeof video.load !== "function" || typeof video.addEventListener !== "function") {
    throw routeBError("invalid-video-element", "An HTMLVideoElement is required for Route B first-GOP validation");
  }
  return runRouteBPreflight(input, onDiagnostic, { firstGopVideo: video, firstGopOptions: options });
}
export async function runRouteBPreflight(input, onDiagnostic = () => {}, options = {}) {
  const outerSignal = (options && ((options.continuousOptions && options.continuousOptions.signal) ||
    (options.firstGopOptions && options.firstGopOptions.signal) || options.signal)) || null;
  const allowConcurrent = !!(options && options.continuousOptions && options.continuousOptions.allowConcurrent);
  const abortState = { abortControllers: new Set() };
  if (outerSignal && outerSignal.aborted) throw routeBAbortError();
  if (activeRouteBSessionStop && !allowConcurrent) {
    const previousStop = activeRouteBSessionStop;
    try { await awaitRouteBOperation(previousStop({ restoreOriginal: false }), outerSignal, abortState); } catch (error) { if (outerSignal && outerSignal.aborted) throw routeBAbortError(); }
    if (activeRouteBSessionStop === previousStop) activeRouteBSessionStop = null;
  }
  if (activeRouteBPreflights >= MAX_ACTIVE_ROUTE_B_SESSIONS) {
    throw routeBError("preflight-busy", "Route B reached the two-session playback/prewarm limit");
  }
  if (outerSignal && outerSignal.aborted) throw routeBAbortError();
  activeRouteBPreflights++;
  const state = {
    preflightCounted: true,
    episodeCacheKey: String(input && input.cacheKey || ""),
    episodeId: String(input && input.episodeId || ""),
    totalBytes: 0,
    rangeRequests: 0,
    rangeBytes: 0,
    cacheBytes: 0,
    rangeCache: new Map(),
    lastFailureClass: "",
    api: null,
    layoutId: "",
    leaseId: "",
    previousFetchCallback: undefined,
    fetchCallback: null,
    touchedBuffers: [],
    abortControllers: new Set(),
    keepAlive: false,
    disposed: false
  };
  const emit = (event, level, detail) => emitSafely(onDiagnostic, event, level, detail);
  let mediaHost = "";
  try {
    const url = new URL(String(input && input.url || ""));
    if (url.protocol !== "https:" || url.username || url.password) {
      throw routeBError("unsafe-media-url", "Media URL must be HTTPS without user information");
    }
    mediaHost = url.hostname;
    const keyHex = String(input && input.keyHex || "");
    if (!/^[a-fA-F0-9]{32}$/.test(keyHex)) {
      throw routeBError("clear-key-unavailable", "The current playback does not hold a valid 16-byte ClearKey");
    }
    const nowMs = Date.now();
    const rawExpiry = Number(input && input.expiresAt) || 0;
    const rawExpiryMs = rawExpiry > 1e12 ? rawExpiry : rawExpiry * 1000;
    if (rawExpiryMs > 0 && rawExpiryMs <= nowMs + 5000) {
      throw routeBError("media-url-expired", "The upstream media URL has expired or is about to expire");
    }
    state.mediaExpiresAtMs = rawExpiryMs > nowMs + 5000 ? rawExpiryMs : nowMs + 30 * 60 * 1000;
    state.expiresAtMs = getRouteBLeaseExpiry(nowMs, state.mediaExpiresAtMs);
    state.keyHex = keyHex;

    const rangeTimeoutMs = options && options.continuousVideo ? 15000 : 8000;
    const fetchRange = async (offsetValue, countValue) => {
      const offset = Number(offsetValue), count = Number(countValue);
      if (!Number.isSafeInteger(offset) || !Number.isSafeInteger(count) || offset < 0 || count <= 0 ||
          count > ROUTE_B_LIMITS.maxSingleRange || offset > Number.MAX_SAFE_INTEGER - count) {
        throw routeBError("range-request-out-of-bounds", "Range request is outside the diagnostic bounds");
      }
      if (state.totalBytes && offset + count > state.totalBytes) {
        throw routeBError("range-request-out-of-bounds", "Range request exceeds the reported media length");
      }
      const cacheKey = String(offset) + ":" + String(count);
      const episodeCache = globalThis.__BXG_EPISODE_RAM_CACHE;
      if (state.episodeCacheKey && episodeCache && typeof episodeCache.readRange === "function") {
        const cached = episodeCache.readRange(state.episodeCacheKey, offset, count);
        if (cached) {
          if (state.totalBytes && state.totalBytes !== cached.totalBytes) {
            cached.bytes.fill(0);
            throw routeBError("episode-cache-size-mismatch", "Cached episode byte count does not match the current source");
          }
          state.totalBytes = cached.totalBytes;
          return cached.bytes;
        }
      }
      if (state.rangeCache.has(cacheKey)) return state.rangeCache.get(cacheKey).slice();
      const requestLimit = options && options.continuousVideo ? ROUTE_B_LIMITS.maxSessionRequests : ROUTE_B_LIMITS.maxRequests;
      const byteLimit = options && options.continuousVideo ? ROUTE_B_LIMITS.maxSessionRangeBytes : ROUTE_B_LIMITS.maxRangeBytes;
      if (state.rangeRequests >= requestLimit) {
        throw routeBError("range-request-budget-exceeded", "Route B exceeded the Range request limit");
      }
      if (state.rangeBytes + count > byteLimit) {
        throw routeBError("range-byte-budget-exceeded", "Route B exceeded the Range byte budget");
      }
      if (outerSignal && outerSignal.aborted) throw routeBAbortError();
      state.rangeRequests++;
      const controller = new AbortController();
      state.abortControllers.add(controller);
      const onOuterAbort = () => controller.abort();
      if (outerSignal) outerSignal.addEventListener("abort", onOuterAbort, { once: true });
      const timer = setTimeout(() => controller.abort(), rangeTimeoutMs);
      try {
        const response = await fetch(url.href, {
          method: "GET", mode: "cors", credentials: "omit", cache: "no-store",
          referrerPolicy: "no-referrer",
          headers: { Range: "bytes=" + offset + "-" + (offset + count - 1) },
          signal: controller.signal
        });
        if (response.status !== 206) {
          try { await response.body?.cancel(); } catch {}
          state.lastFailureClass = response.status === 403 ? "upstream-http-403" :
            response.status === 416 ? "range-not-satisfiable" :
            response.status === 200 ? "range-not-honored" : "upstream-http-error";
          throw routeBError(state.lastFailureClass, "Upstream did not return HTTP 206 Partial Content", response.status);
        }
        const contentRange = parseContentRange(response.headers.get("content-range"));
        if (!contentRange) {
          try { await response.body?.cancel(); } catch {}
          state.lastFailureClass = "content-range-not-exposed-or-invalid";
          throw routeBError(state.lastFailureClass, "Content-Range was not exposed as a valid header");
        }
        if (contentRange.start !== offset || contentRange.end !== offset + count - 1) {
          try { await response.body?.cancel(); } catch {}
          state.lastFailureClass = "content-range-mismatch";
          throw routeBError(state.lastFailureClass, "Content-Range does not match the requested byte range");
        }
        if (state.totalBytes && state.totalBytes !== contentRange.total) {
          try { await response.body?.cancel(); } catch {}
          state.lastFailureClass = "media-length-changed";
          throw routeBError(state.lastFailureClass, "Upstream media length changed between Range requests");
        }
        state.totalBytes = contentRange.total;
        const bytes = await readBoundedResponseBody(response, count);
        state.rangeBytes += bytes.byteLength;
        if (state.cacheBytes + bytes.byteLength <= ROUTE_B_LIMITS.maxRangeBytes) {
          state.rangeCache.set(cacheKey, bytes.slice());
          state.cacheBytes += bytes.byteLength;
        }
        return bytes;
      } catch (error) {
        if (outerSignal && outerSignal.aborted) throw routeBAbortError();
        if (error && error.routeBFailureClass) throw error;
        state.lastFailureClass = error && error.name === "AbortError" ? "range-timeout" :
          error && error.name === "TypeError" ? "cors-or-network-failure" : "range-fetch-failed";
        throw routeBError(state.lastFailureClass, "Browser could not read the upstream Range response");
      } finally {
        clearTimeout(timer);
        if (outerSignal) outerSignal.removeEventListener("abort", onOuterAbort);
        state.abortControllers.delete(controller);
        controller.abort();
      }
    };

    const oneByte = await awaitRouteBOperation(fetchRange(0, 1), outerSignal, state);
    oneByte.fill(0);
    emit("playback.cenc.route-b.range-probe", "info", {
      mediaHost, httpStatus: 206, rangeHonored: true, contentRangeReadable: true,
      totalBytes: state.totalBytes, rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      maxRangeRequests: ROUTE_B_LIMITS.maxRequests, maxRangeBytes: ROUTE_B_LIMITS.maxRangeBytes
    });

    let mseSupport = null;
    if (!(options && options.continuousVideo)) {
      let metadata = null;
      try {
        metadata = await awaitRouteBOperation(probeDirectMediaMetadata(url.href, {
          timeoutMs: 4500, maxMoovBytes: ROUTE_B_LIMITS.maxMetadataMoovBytes
        }), outerSignal, state);
      } catch (error) {
        metadata = { ok: false, failureClass: "metadata-probe-exception", errorName: String(error && error.name || "Error") };
      }
      const videoCodec = metadata && metadata.ok && metadata.videoCodecString ? String(metadata.videoCodecString) : "";
      const audioCodec = metadata && metadata.ok && metadata.audioCodecString ? String(metadata.audioCodecString) : "";
      emit(metadata && metadata.ok ? "playback.cenc.route-b.metadata" : "playback.cenc.route-b.metadata-incomplete",
        metadata && metadata.ok ? "info" : "warn", {
          mediaHost, ok: !!(metadata && metadata.ok),
          failureClass: String(metadata && metadata.failureClass || ""),
          totalBytesMatches: Number(metadata && metadata.totalBytes || 0) === state.totalBytes,
          moovSize: Number(metadata && metadata.moovSize || 0) || null,
          hvcCValid: !!(metadata && metadata.hvcCValid),
          videoCodec: videoCodec.slice(0, 80), audioCodec: audioCodec.slice(0, 40),
          audioProtectionState: String(metadata && metadata.audioProtectionState || "unknown")
        });
      mseSupport = summarizeMseSupport(availableMediaSourceConstructor(), videoCodec, audioCodec);
      emit("playback.cenc.route-b.mse-capability", "info", Object.assign({ mediaHost }, mseSupport));
    }

    state.api = await awaitRouteBOperation(ensureCencWasm(), outerSignal, state);
    state.layoutId = "route-b-" + (typeof crypto !== "undefined" && crypto.randomUUID
      ? crypto.randomUUID() : Date.now().toString(36) + Math.random().toString(36).slice(2, 8));
    state.leaseId = "lease-" + (typeof crypto !== "undefined" && crypto.randomUUID
      ? crypto.randomUUID() : Date.now().toString(36) + Math.random().toString(36).slice(2, 8));
    installRouteBFetchRouter();
    routeBFetchers.set(state.layoutId, (offset, count) => fetchRange(Number(offset), Number(count)));
    emit("playback.cenc.route-b.wasm-start", "info", {
      mediaHost, cencWasmReady: true, cencRangeApiReady: true,
      maxSingleRangeBytes: ROUTE_B_LIMITS.maxSingleRange
    });
    const openPromise = Promise.resolve(state.api.open(
      state.layoutId, state.totalBytes, keyHex, state.expiresAtMs, state.leaseId
    ));
    let openedRaw;
    try {
      openedRaw = await awaitRouteBOperation(openPromise, outerSignal, state);
    } catch (error) {
      if (outerSignal && outerSignal.aborted) {
        void openPromise.then(() => {
          if (state.api && typeof state.api.release === "function") {
            state.api.release(state.layoutId, state.leaseId);
          }
        }).catch(() => {});
      }
      throw error;
    }

    const opened = typeof openedRaw === "string" ? JSON.parse(openedRaw) : openedRaw;
    if (!opened || opened.protected !== true) {
      throw routeBError("cenc-layout-not-protected", "CENC parser did not find a protected layout");
    }
    emit("playback.cenc.route-b.layout-opened", "info", {
      mediaHost, protectedLayout: true, layoutCached: !!opened.cached,
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      totalBytes: state.totalBytes, playbackProven: false
    });

    if (options && options.continuousVideo) {
      return await startContinuousFMP4Playback(
        options.continuousVideo, state, emit, options.continuousOptions || {}
      );
    }
    if (options && options.firstGopVideo) {
      return await appendAndPlayFirstGop(options.firstGopVideo, state, {url:url.href,mediaHost}, emit, options.firstGopOptions || {});
    }

    const mdat = await findFirstMdatPayload(fetchRange, state.totalBytes);
    if (!mdat) throw routeBError("mp4-mdat-not-found", "No top-level mdat box was found");
    let mediaWindowsTried = 0, changedByteCount = 0, firstChangedWindow = -1;
    let mediaBytesRead = 0, decryptCallAccepted = false;
    for (let index = 0; index < ROUTE_B_LIMITS.maxMediaWindows; index++) {
      const start = mdat.payloadOffset + index * ROUTE_B_LIMITS.mediaWindowBytes;
      if (start >= mdat.end) break;
      const count = Math.min(ROUTE_B_LIMITS.mediaWindowBytes, mdat.end - start);
      const cipherBytes = await fetchRange(start, count);
      const originalBytes = cipherBytes.slice();
      state.touchedBuffers.push(cipherBytes, originalBytes);
      mediaWindowsTried++;
      mediaBytesRead += cipherBytes.length;
      const accepted = state.api.decrypt(state.layoutId, start, cipherBytes, state.leaseId);
      decryptCallAccepted = decryptCallAccepted || accepted === true;
      let changed = 0;
      for (let i = 0; i < cipherBytes.length; i++) if (cipherBytes[i] !== originalBytes[i]) changed++;
      changedByteCount += changed;
      if (changed > 0 && firstChangedWindow < 0) firstChangedWindow = index;
      originalBytes.fill(0);
      if (changed > 0) break;
    }
    emit(changedByteCount > 0 ? "playback.cenc.route-b.decrypt-window" : "playback.cenc.route-b.decrypt-window-no-change",
      changedByteCount > 0 ? "info" : "warn", {
        mediaHost, mdatLocated: true, mediaWindowsTried, mediaBytesRead,
        decryptCallAccepted, changedByteCount, firstChangedWindow,
        statement: changedByteCount > 0
          ? "WASM changed bytes inside an mdat window; this does not prove plaintext correctness or playback"
          : "No changed bytes were observed in the bounded mdat windows; no decryption conclusion",
        playbackProven: false
      });

    const verdictCode = changedByteCount > 0
      ? "RANGE_AND_CENC_LAYOUT_PASS_DECRYPT_WINDOW_TOUCHED"
      : "RANGE_AND_LAYOUT_PASS_SAMPLE_INTERSECTION_UNCONFIRMED";
    return {
      ok: changedByteCount > 0, verdictCode,
      rangeReadable: true, cencWasmReady: true, protectedLayoutOpened: true,
      mediaWindowsTried, mediaBytesRead, changedByteCount, mseSupport,
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      totalBytes: state.totalBytes, playbackProven: false
    };
  } catch (error) {
    const aborted = !!(outerSignal && outerSignal.aborted);
    const failureClass = aborted ? "aborted" : String(error && error.routeBFailureClass || state.lastFailureClass || "route-b-preflight-failed");
    const httpStatus = Number(error && error.routeBHttpStatus || 0) || null;
    emit("playback.cenc.route-b.failed", "error", {
      mediaHost, failureClass, errorName: String(error && error.name || "Error"),
      httpStatus, rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      totalBytes: state.totalBytes || null, playbackProven: false
    });
    return {
      ok: false,
      verdictCode: aborted ? "ROUTE_B_ABORTED" : failureClass === "cors-or-network-failure" || failureClass === "content-range-not-exposed-or-invalid"
        ? "BLOCKED_DIRECT_RANGE_READ" : failureClass.indexOf("range-") === 0 || failureClass.indexOf("upstream-") === 0
          ? "BLOCKED_DIRECT_RANGE_READ" : "ROUTE_B_PREFLIGHT_FAILED",
      failureClass, httpStatus,
      rangeRequests: state.rangeRequests, rangeBytes: state.rangeBytes,
      totalBytes: state.totalBytes || null, playbackProven: false
    };
  } finally {
    if (!state.keepAlive) cleanupRouteBState(state);
  }
}
