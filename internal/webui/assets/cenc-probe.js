const PREFIX_LIMIT = 65536;
const MOOV_LIMIT = 2 * 1024 * 1024;

function u32(b, p) {
  return (((b[p] << 24) >>> 0) + (b[p + 1] << 16) + (b[p + 2] << 8) + b[p + 3]) >>> 0;
}
function u64(b, p) {
  if (p + 8 > b.length) return null;
  const n = (BigInt(u32(b, p)) << 32n) | BigInt(u32(b, p + 4));
  return n <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(n) : null;
}
function fourcc(b, p) {
  if (p < 0 || p + 4 > b.length) return "";
  return String.fromCharCode(b[p], b[p + 1], b[p + 2], b[p + 3]);
}
function readBox(b, local, absolute, total) {
  if (local < 0 || local + 8 > b.length) return null;
  const size32 = u32(b, local), type = fourcc(b, local + 4);
  if (!/^[\x20-\x7e]{4}$/.test(type)) return { invalid: true, reason: "invalid-box-type" };
  let size = size32, header = 8;
  if (size32 === 1) {
    if (local + 16 > b.length) return null;
    size = u64(b, local + 8);
    if (size === null) return { invalid: true, reason: "box-size-overflow" };
    header = 16;
  } else if (size32 === 0) size = total - absolute;
  if (!Number.isSafeInteger(size) || size < header || absolute + size > total) return { invalid: true, reason: "invalid-box-size" };
  return { type, size, header, start: absolute, end: absolute + size, toEnd: size32 === 0 };
}
function boxList(b, start, end) {
  const list = [];
  let p = start;
  while (p < end && list.length < 10000) {
    const item = readBox(b, p, p, b.length);
    if (!item || item.invalid || item.end > end) return null;
    list.push(item);
    p = item.end;
  }
  return p === end ? list : null;
}
function pick(list, type) {
  return list ? list.find((b) => b.type === type) || null : null;
}
function reverse32(n) {
  let value = n >>> 0, out = 0;
  for (let i = 0; i < 32; i++) { out = ((out << 1) | (value & 1)) >>> 0; value >>>= 1; }
  return out >>> 0;
}
function codecFromHvcC(b, box, original) {
  const p = box.start + box.header;
  if (box.size < box.header + 23 || p + 23 > box.end) return { hvcCValid: false, videoCodecString: "" };
  const flags = b[p + 1], space = flags >> 6, profile = flags & 31;
  const compat = reverse32(u32(b, p + 2)).toString(16);
  const tier = flags & 32 ? "H" : "L", level = b[p + 12];
  const constraints = Array.from(b.subarray(p + 6, p + 12));
  while (constraints.length && constraints[constraints.length - 1] === 0) constraints.pop();
  const tail = constraints.map((v) => v.toString(16).padStart(2, "0").toUpperCase()).join(".");
  return {
    hvcCValid: true,
    videoCodecString: (original || "hvc1") + "." + ["", "A", "B", "C"][space] + profile + "." + compat + "." + tier + level + (tail ? "." + tail : ""),
    videoProfile: profile, videoProfileSpace: space, videoProfileCompatibility: compat,
    videoTier: tier, videoLevel: level, videoBitDepthLuma: (b[p + 17] & 7) + 8,
    videoBitDepthChroma: (b[p + 18] & 7) + 8
  };
}
function tencSummary(b, box) {
  const p = box.start + box.header + 4;
  if (p + 20 > box.end) return { tencPresent: true, tencValid: false, defaultIsProtected: null, defaultPerSampleIvSize: null, constantIvSize: null, defaultKid: "" };
  const protectedFlag = b[p + 2], iv = b[p + 3];
  const defaultKid = Array.from(b.subarray(p + 4, p + 20), (value) => value.toString(16).padStart(2, "0")).join("");
  return { tencPresent: true, tencValid: protectedFlag <= 1 && [0, 8, 16].includes(iv), defaultIsProtected: protectedFlag, defaultPerSampleIvSize: iv, constantIvSize: protectedFlag === 1 && iv === 0 && p + 21 <= box.end ? b[p + 20] : null, defaultKid };
}
function descriptorLen(b, p, end) {
  let size = 0;
  for (let i = 0; i < 4 && p < end; i++) {
    const x = b[p++]; size = (size << 7) | (x & 127);
    if (!(x & 128)) return { size, next: p };
  }
  return null;
}
function parseAacObjectType(b, esds) {
  for (let p = esds.start + esds.header + 4; p + 2 < esds.end; p++) {
    if (b[p] !== 5) continue;
    const d = descriptorLen(b, p + 1, esds.end);
    if (!d || d.size < 1 || d.next + d.size > esds.end) continue;
    const first = b[d.next];
    let type = first >> 3;
    if (type === 31 && d.size > 1) type = 32 + ((first & 7) << 3) + (b[d.next + 1] >> 5);
    if (type > 0 && type < 64) return type;
  }
  return null;
}
function signed32(value) {
  const n = value >>> 0;
  return n >= 0x80000000 ? n - 0x100000000 : n;
}
function signed64(b, p) {
  if (p < 0 || p + 8 > b.length) return null;
  const value = (BigInt(u32(b, p)) << 32n) | BigInt(u32(b, p + 4));
  const signed = BigInt.asIntN(64, value);
  return signed >= BigInt(Number.MIN_SAFE_INTEGER) && signed <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(signed) : null;
}
function sampleGroupType(b, box) {
  const p = box.start + box.header;
  return p + 8 <= box.end ? fourcc(b, p + 4) : "";
}
function parseSeigEntry(b, p, end) {
  if (p < 0 || p + 20 > end) return null;
  const isProtected = b[p + 2];
  const multiKey = (b[p] & 0x80) !== 0;
  let ivSize = null, kid = "", length = 0;
  if (multiKey) {
    if (p + 5 > end) return null;
    const keyCount = (b[p + 3] << 8) | b[p + 4];
    if (keyCount < 1 || keyCount > 32) return null;
    let cursor = p + 5;
    for (let i = 0; i < keyCount; i++) {
      if (cursor + 17 > end) return null;
      const thisIvSize = b[cursor];
      const thisKid = Array.from(b.subarray(cursor + 1, cursor + 17), (v) => v.toString(16).padStart(2, "0")).join("");
      if (i === 0) { ivSize = thisIvSize; kid = thisKid; }
      cursor += 17;
      if (isProtected === 1 && thisIvSize === 0) {
        if (cursor + 1 > end) return null;
        const constantIvSize = b[cursor++];
        if (cursor + constantIvSize > end) return null;
        cursor += constantIvSize;
      }
    }
    length = cursor - p;
  } else {
    ivSize = b[p + 3];
    kid = Array.from(b.subarray(p + 4, p + 20), (v) => v.toString(16).padStart(2, "0")).join("");
    length = 20;
    if (isProtected === 1 && ivSize === 0) {
      if (p + 21 > end) return null;
      const constantIvSize = b[p + 20];
      if (p + 21 + constantIvSize > end) return null;
      length = 21 + constantIvSize;
    }
  }
  return { isProtected, ivSize, kid, length };
}
function parseSeigDescriptions(b, sgpd) {
  if (!sgpd) return null;
  const p = sgpd.start + sgpd.header;
  if (p + 12 > sgpd.end || sampleGroupType(b, sgpd) !== "seig") return null;
  const version = b[p];
  let cursor = p + 8, defaultLength = null;
  if (version >= 1) {
    if (cursor + 4 > sgpd.end) return null;
    defaultLength = u32(b, cursor);
    cursor += 4;
  }
  if (version >= 2) {
    if (cursor + 4 > sgpd.end) return null;
    cursor += 4;
  }
  if (cursor + 4 > sgpd.end) return null;
  const declaredCount = u32(b, cursor);
  cursor += 4;
  const count = Math.min(declaredCount, 512), entries = [];
  for (let i = 0; i < count; i++) {
    let entryLength = defaultLength;
    if (version >= 1 && defaultLength === 0) {
      if (cursor + 4 > sgpd.end) break;
      entryLength = u32(b, cursor);
      cursor += 4;
    }
    const parsed = parseSeigEntry(b, cursor, sgpd.end);
    if (!parsed || (entryLength !== null && cursor + entryLength > sgpd.end)) break;
    entries.push({ isProtected: parsed.isProtected, ivSize: parsed.ivSize, kid: parsed.kid });
    cursor += entryLength !== null ? entryLength : parsed.length;
  }
  return { declaredCount, entries };
}
function parseFirstSeigGroupIndex(b, sbgp) {
  if (!sbgp) return null;
  const p = sbgp.start + sbgp.header;
  if (p + 12 > sbgp.end || sampleGroupType(b, sbgp) !== "seig") return null;
  const version = b[p];
  let cursor = p + 8;
  if (version >= 1) cursor += 4;
  if (cursor + 4 > sbgp.end) return null;
  const count = u32(b, cursor);
  cursor += 4;
  if (count > 10000 || cursor + count * 8 > sbgp.end) return null;
  for (let i = 0; i < count; i++) {
    const sampleCount = u32(b, cursor), groupIndex = u32(b, cursor + 4);
    if (sampleCount > 0) return groupIndex;
    cursor += 8;
  }
  return null;
}
function parseSampleGroupSummary(b, stblKids, defaultKid, defaultProtected, defaultIvSize) {
  const sgpdBoxes = (stblKids || []).filter((x) => x.type === "sgpd");
  const sbgpBoxes = (stblKids || []).filter((x) => x.type === "sbgp");
  const sgpdTypes = [...new Set(sgpdBoxes.map((x) => sampleGroupType(b, x)).filter(Boolean))];
  const sbgpTypes = [...new Set(sbgpBoxes.map((x) => sampleGroupType(b, x)).filter(Boolean))];
  const sgpd = sgpdBoxes.find((x) => sampleGroupType(b, x) === "seig") || null;
  const sbgp = sbgpBoxes.find((x) => sampleGroupType(b, x) === "seig") || null;
  const descriptions = parseSeigDescriptions(b, sgpd);
  const firstSampleGroupIndex = parseFirstSeigGroupIndex(b, sbgp);
  const validDefaultKid = /^[0-9a-f]{32}$/i.test(String(defaultKid || ""));
  let selected = null, source = "tenc-default";
  if (sbgp && firstSampleGroupIndex === null) {
    source = "unknown";
  } else if (firstSampleGroupIndex === 0 || firstSampleGroupIndex === null) {
    selected = null;
  } else if (firstSampleGroupIndex >= 1 && firstSampleGroupIndex < 0x10000 && descriptions?.entries[firstSampleGroupIndex - 1]) {
    selected = descriptions.entries[firstSampleGroupIndex - 1];
    source = "seig";
  } else {
    source = "unknown";
  }
  const isProtected = selected ? selected.isProtected : (source === "tenc-default" ? defaultProtected : null);
  const state = isProtected === 1 ? "protected" : isProtected === 0 ? "clear" : "unknown";
  const selectedKid = selected ? selected.kid : "";
  const kidMatch = selected && validDefaultKid && /^[0-9a-f]{32}$/i.test(selectedKid)
    ? selectedKid.toLowerCase() === String(defaultKid).toLowerCase()
    : null;
  return {
    sgpdTypes: sgpdTypes.join(","),
    sbgpTypes: sbgpTypes.join(","),
    seigDescriptionCount: descriptions ? descriptions.declaredCount : null,
    firstSampleGroupIndex,
    firstSampleProtectionSource: source,
    firstSampleProtectionState: state,
    firstSampleIvSize: selected ? selected.ivSize : (source === "tenc-default" ? defaultIvSize : null),
    firstSampleKidMatchesDefault: kidMatch
  };
}
function parseRollDescriptions(b, sgpd) {
  if (!sgpd) return null;
  const p = sgpd.start + sgpd.header;
  if (p + 12 > sgpd.end || sampleGroupType(b, sgpd) !== "roll") return null;
  const version = b[p];
  let cursor = p + 8, defaultLength = null;
  if (version >= 1) {
    if (cursor + 4 > sgpd.end) return null;
    defaultLength = u32(b, cursor);
    cursor += 4;
  }
  if (version >= 2) {
    if (cursor + 4 > sgpd.end) return null;
    cursor += 4;
  }
  if (cursor + 4 > sgpd.end) return null;
  const declaredCount = u32(b, cursor);
  cursor += 4;
  const entries = [];
  for (let i = 0; i < Math.min(declaredCount, 512); i++) {
    let entryLength = version >= 1 ? defaultLength : 2;
    if (version >= 1 && defaultLength === 0) {
      if (cursor + 4 > sgpd.end) break;
      entryLength = u32(b, cursor);
      cursor += 4;
    }
    if (!Number.isInteger(entryLength) || entryLength < 2 || cursor + entryLength > sgpd.end) break;
    const raw = (b[cursor] << 8) | b[cursor + 1];
    entries.push(raw & 0x8000 ? raw - 0x10000 : raw);
    cursor += entryLength;
  }
  return { declaredCount, entries };
}
function parseSbgpRuns(b, sbgp, groupingType) {
  if (!sbgp) return null;
  const p = sbgp.start + sbgp.header;
  if (p + 12 > sbgp.end || sampleGroupType(b, sbgp) !== groupingType) return null;
  const version = b[p];
  let cursor = p + 8;
  if (version >= 1) cursor += 4;
  if (cursor + 4 > sbgp.end) return null;
  const declaredCount = u32(b, cursor);
  cursor += 4;
  if (declaredCount > 10000 || cursor + declaredCount * 8 > sbgp.end) return null;
  const runs = [];
  for (let i = 0; i < declaredCount; i++) {
    runs.push({ sampleCount: u32(b, cursor), groupIndex: u32(b, cursor + 4) });
    cursor += 8;
  }
  const first = runs.find((run) => run.sampleCount > 0) || null;
  return { declaredCount, runs, first };
}
function parseRollGroupSummary(b, stblKids, sampleCount) {
  const sgpd = (stblKids || []).find((x) => x.type === "sgpd" && sampleGroupType(b, x) === "roll") || null;
  const sbgp = (stblKids || []).find((x) => x.type === "sbgp" && sampleGroupType(b, x) === "roll") || null;
  const descriptions = parseRollDescriptions(b, sgpd);
  const mapping = parseSbgpRuns(b, sbgp, "roll");
  const groupIndex = mapping?.first?.groupIndex ?? null;
  const selected = groupIndex !== null && groupIndex > 0 && groupIndex < 0x10000
    ? descriptions?.entries[groupIndex - 1]
    : null;
  const coversAll = !!mapping && mapping.runs.length === 1 &&
    mapping.runs[0].sampleCount === sampleCount && mapping.runs[0].groupIndex > 0;
  return {
    rollDescriptionCount: descriptions ? descriptions.declaredCount : null,
    rollDistance: Number.isInteger(selected) ? selected : null,
    rollSbgpEntryCount: mapping ? mapping.declaredCount : null,
    rollFirstRunSampleCount: mapping?.first?.sampleCount ?? null,
    rollFirstGroupIndex: groupIndex,
    rollCoversAllSamples: coversAll
  };
}
function readSaizFirstSampleSize(b, saiz) {
  if (!saiz) return null;
  const p = saiz.start + saiz.header;
  if (p + 9 > saiz.end) return null;
  const flags = u32(b, p) & 0xffffff;
  let cursor = p + 4;
  if (flags & 1) cursor += 8;
  if (cursor + 5 > saiz.end) return null;
  const defaultSize = b[cursor];
  const count = u32(b, cursor + 1);
  if (!count) return null;
  if (defaultSize) return defaultSize;
  return cursor + 5 < saiz.end ? b[cursor + 5] : null;
}
function parseFirstSampleAuxSummary(b, stblKids, defaultIvSize, constantIvSize, sampleSize) {
  const senc = pick(stblKids, "senc");
  const saiz = pick(stblKids, "saiz");
  const result = {
    sencPresent: !!senc,
    sencSampleCount: null,
    sencHasSubsampleEncryption: null,
    sencHasOverrideTrackEncryption: null,
    firstSampleIvBytes: null,
    firstSampleSubsampleCount: null,
    firstSampleClearBytes: null,
    firstSampleEncryptedBytes: null,
    firstSampleAuxRecordBytes: null,
    saizFirstSampleBytes: readSaizFirstSampleSize(b, saiz),
    firstSampleAuxMatchesSaiz: null,
    firstSampleSubsampleRangesFit: null
  };
  if (!senc) return result;
  const p = senc.start + senc.header;
  if (p + 8 > senc.end) return result;
  const flags = u32(b, p) & 0xffffff;
  result.sencHasSubsampleEncryption = (flags & 2) !== 0;
  result.sencHasOverrideTrackEncryption = (flags & 1) !== 0;
  let cursor = p + 4, ivSize = defaultIvSize;
  if (flags & 1) {
    if (cursor + 20 > senc.end) return result;
    ivSize = b[cursor + 3];
    cursor += 20;
  }
  if (cursor + 4 > senc.end) return result;
  result.sencSampleCount = u32(b, cursor);
  cursor += 4;
  if (!result.sencSampleCount) return result;
  const recordStart = cursor;
  if (!Number.isInteger(ivSize) || ivSize < 0 || ivSize > 16 || cursor + ivSize > senc.end) return result;
  result.firstSampleIvBytes = ivSize;
  cursor += ivSize;
  if (flags & 2) {
    if (cursor + 2 > senc.end) return result;
    const count = (b[cursor] << 8) | b[cursor + 1];
    cursor += 2;
    if (count > 10000 || cursor + count * 6 > senc.end) return result;
    let clearBytes = 0, encryptedBytes = 0;
    for (let i = 0; i < count; i++) {
      clearBytes += (b[cursor] << 8) | b[cursor + 1];
      encryptedBytes += u32(b, cursor + 2);
      cursor += 6;
    }
    result.firstSampleSubsampleCount = count;
    result.firstSampleClearBytes = clearBytes;
    result.firstSampleEncryptedBytes = encryptedBytes;
    result.firstSampleSubsampleRangesFit = Number.isSafeInteger(clearBytes + encryptedBytes) &&
      (sampleSize === null || sampleSize === undefined || clearBytes + encryptedBytes === sampleSize);
  } else {
    result.firstSampleClearBytes = 0;
    result.firstSampleEncryptedBytes = Number.isFinite(sampleSize) ? sampleSize : null;
    result.firstSampleSubsampleRangesFit = Number.isFinite(sampleSize) ? true : null;
  }
  result.firstSampleAuxRecordBytes = cursor - recordStart;
  result.firstSampleAuxMatchesSaiz = result.saizFirstSampleBytes === null
    ? null
    : result.firstSampleAuxRecordBytes === result.saizFirstSampleBytes;
  return result;
}
function parseTrackTimingSummary(b, trakKids, mdiaKids, stblKids) {
  const mdhd = pick(mdiaKids, "mdhd");
  const mdhdAt = mdhd ? mdhd.start + mdhd.header : -1;
  const mediaVersion = mdhd && mdhdAt < mdhd.end ? b[mdhdAt] : -1;
  const timescaleOffset = mediaVersion === 1 ? 20 : 12;
  const mediaTimescale = mdhd && mdhdAt + timescaleOffset + 4 <= mdhd.end ? u32(b, mdhdAt + timescaleOffset) : null;
  const stsz = pick(stblKids, "stsz");
  let sampleCount = null, firstSampleSize = null;
  if (stsz) {
    const p = stsz.start + stsz.header;
    if (p + 12 <= stsz.end) {
      const fixedSize = u32(b, p + 4);
      sampleCount = u32(b, p + 8);
      if (sampleCount > 0) {
        if (fixedSize) firstSampleSize = fixedSize;
        else if (p + 16 <= stsz.end) firstSampleSize = u32(b, p + 12);
      }
    }
  }
  const stts = pick(stblKids, "stts");
  let sttsFirstSampleDelta = null;
  if (stts) {
    const p = stts.start + stts.header;
    if (p + 16 <= stts.end && u32(b, p + 4) > 0 && u32(b, p + 8) > 0) sttsFirstSampleDelta = u32(b, p + 12);
  }
  const ctts = pick(stblKids, "ctts");
  let cttsFirstSampleOffset = null;
  if (ctts) {
    const p = ctts.start + ctts.header;
    if (p + 16 <= ctts.end && u32(b, p + 4) > 0 && u32(b, p + 8) > 0) {
      const value = u32(b, p + 12);
      cttsFirstSampleOffset = b[p] === 1 ? signed32(value) : value;
    }
  }
  const edts = (trakKids || []).find((x) => x.type === "edts");
  const elst = edts ? pick(boxList(b, edts.start + edts.header, edts.end), "elst") : null;
  let editListVersion = null, editListEntryCount = null, editListFirstMediaTime = null;
  if (elst) {
    const p = elst.start + elst.header;
    if (p + 8 <= elst.end) {
      editListVersion = b[p];
      editListEntryCount = u32(b, p + 4);
      if (editListEntryCount > 0) {
        if (editListVersion === 1 && p + 24 <= elst.end) editListFirstMediaTime = signed64(b, p + 16);
        else if (editListVersion === 0 && p + 16 <= elst.end) editListFirstMediaTime = signed32(u32(b, p + 12));
      }
    }
  }
  const editListDelayFrames = Number.isFinite(editListFirstMediaTime) &&
    Number.isFinite(sttsFirstSampleDelta) && sttsFirstSampleDelta > 0 &&
    editListFirstMediaTime % sttsFirstSampleDelta === 0
      ? editListFirstMediaTime / sttsFirstSampleDelta : null;
  const editListMediaTimeUs = Number.isFinite(editListFirstMediaTime) &&
    Number.isFinite(mediaTimescale) && mediaTimescale > 0
      ? Math.round(editListFirstMediaTime * 1_000_000 / mediaTimescale) : null;
  return {
    sampleCount, firstSampleSize, mediaTimescale,
    sttsFirstSampleDelta, cttsFirstSampleOffset,
    editListVersion, editListEntryCount, editListFirstMediaTime,
    editListDelayFrames, editListMediaTimeUs
  };
}
function parseSampleEntry(b, entry, handler) {
  let fixed = handler === "vide" ? 78 : 28;
  if (handler === "soun") {
    const p = entry.start + entry.header + 8;
    const version = p + 2 <= entry.end ? (b[p] << 8) | b[p + 1] : 0;
    fixed = version === 1 ? 44 : version === 2 ? 64 : 28;
  }
  const p = entry.start + entry.header + fixed;
  const nested = p <= entry.end ? boxList(b, p, entry.end) : null;
  const sinf = pick(nested, "sinf");
  const sinfChildren = sinf ? boxList(b, sinf.start + sinf.header, sinf.end) : null;
  const frma = pick(sinfChildren, "frma");
  const original = frma && frma.size >= frma.header + 4 ? fourcc(b, frma.start + frma.header) : entry.type;
  const schm = pick(sinfChildren, "schm");
  const scheme = schm && schm.size >= schm.header + 8 ? fourcc(b, schm.start + schm.header + 4) : "";
  const schi = pick(sinfChildren, "schi");
  const tenc = pick(schi ? boxList(b, schi.start + schi.header, schi.end) : null, "tenc");
  const esds = pick(nested, "esds");
  const audioType = handler === "soun" && original === "mp4a" && esds ? parseAacObjectType(b, esds) : null;
  const result = {
    handler, sampleEntryType: entry.type,
    videoFrma: handler === "vide" ? original : "",
    videoScheme: handler === "vide" ? scheme : "",
    audioSampleEntry: handler === "soun" ? original : "",
    audioScheme: handler === "soun" ? scheme : "",
    audioCodecString: audioType ? "mp4a.40." + audioType : "",
    ...(tenc ? tencSummary(b, tenc) : { tencPresent: false, tencValid: null, defaultIsProtected: null, defaultPerSampleIvSize: null, constantIvSize: null, defaultKid: "" })
  };
  if (handler === "vide") Object.assign(result, codecFromHvcC(b, pick(nested, "hvcC") || { start: 0, header: 8, size: 0, end: 0 }, original));
  return result;
}
export function parseIsoBmffInitializationMetadata(input) {
  const b = input instanceof Uint8Array ? input : new Uint8Array(input || 0);
  const moov = readBox(b, 0, 0, b.length);
  if (!moov || moov.invalid || moov.type !== "moov" || moov.size !== b.length) return { ok: false, failureClass: "invalid-moov", moovSize: b.length };
  const top = boxList(b, moov.header, moov.end);
  if (!top) return { ok: false, failureClass: "malformed-moov-children", moovSize: b.length };
  const tracks = top.filter((x) => x.type === "trak"), pssh = top.filter((x) => x.type === "pssh");
  const psshSystemIds = pssh.filter((x) => x.size >= x.header + 20).map((x) => {
    const p = x.start + x.header + 4;
    return Array.from(b.subarray(p, p + 16), (v) => v.toString(16).padStart(2, "0")).join("");
  });
  let video = null, audio = null, encryptedSampleInfoPresent = false;
  for (const trak of tracks) {
    const trakKids = boxList(b, trak.start + trak.header, trak.end);
    const mdia = pick(trakKids, "mdia");
    const mdiaKids = mdia ? boxList(b, mdia.start + mdia.header, mdia.end) : null;
    const hdlr = pick(mdiaKids, "hdlr");
    const handler = hdlr && hdlr.size >= hdlr.header + 12 ? fourcc(b, hdlr.start + hdlr.header + 8) : "";
    const minf = pick(mdiaKids, "minf"), minfKids = minf ? boxList(b, minf.start + minf.header, minf.end) : null;
    const stbl = pick(minfKids, "stbl"), stblKids = stbl ? boxList(b, stbl.start + stbl.header, stbl.end) : null;
    const trackEncryptionInfoBoxes = stblKids
      ? stblKids.filter((x) => ["senc", "saiz", "saio", "sbgp", "sgpd"].includes(x.type)).map((x) => x.type)
      : [];
    if (trackEncryptionInfoBoxes.length) encryptedSampleInfoPresent = true;
    const stsd = pick(stblKids, "stsd");
    if (!stsd || stsd.size < stsd.header + 8 || u32(b, stsd.start + stsd.header + 4) < 1) continue;
    const p = stsd.start + stsd.header + 8, entry = readBox(b, p, p, b.length);
    if (!entry || entry.invalid || entry.end > stsd.end) continue;
    const info = parseSampleEntry(b, entry, handler);
    info.encryptionInfoBoxes = trackEncryptionInfoBoxes;
    if (handler === "vide" && !video) video = info;
    if (handler === "soun" && !audio) {
      Object.assign(info, parseTrackTimingSummary(b, trakKids, mdiaKids, stblKids));
      Object.assign(info, parseSampleGroupSummary(b, stblKids, info.defaultKid || "", info.defaultIsProtected, info.defaultPerSampleIvSize));
      Object.assign(info, parseRollGroupSummary(b, stblKids, info.sampleCount));
      Object.assign(info, parseFirstSampleAuxSummary(b, stblKids, info.defaultPerSampleIvSize, info.constantIvSize, info.firstSampleSize));
      audio = info;
    }
  }
  let audioProtectionState = "unknown";
  if (audio && (audio.sampleEntryType === "enca" || (audio.tencPresent === true && audio.defaultIsProtected === 1))) {
    audioProtectionState = "protected";
  } else if (audio && audio.sampleEntryType === "mp4a" && !audio.audioScheme && audio.tencPresent === false) {
    audioProtectionState = "clear";
  }
  const videoDefaultKid = video ? String(video.defaultKid || "").toLowerCase() : "";
  const audioDefaultKid = audio ? String(audio.defaultKid || "").toLowerCase() : "";
  const validKid = (kid) => /^[0-9a-f]{32}$/.test(kid);
  const videoAudioDefaultKidMatch = validKid(videoDefaultKid) && validKid(audioDefaultKid)
    ? videoDefaultKid === audioDefaultKid
    : null;
  return {
    ok: true, failureClass: "", moovSize: b.length, trackCount: tracks.length,
    hasPssh: pssh.length > 0, psshCount: pssh.length, psshSystemIds,
    videoFrma: video ? video.videoFrma || video.sampleEntryType || "" : "",
    videoScheme: video ? video.videoScheme || "" : "",
    videoCodecString: video ? video.videoCodecString || "" : "",
    videoProfile: video ? video.videoProfile ?? null : null, videoTier: video ? video.videoTier || "" : "",
    videoLevel: video ? video.videoLevel ?? null : null, videoBitDepthLuma: video ? video.videoBitDepthLuma ?? null : null,
    videoBitDepthChroma: video ? video.videoBitDepthChroma ?? null : null, hvcCValid: video ? video.hvcCValid === true : false,
    tencPresent: video ? video.tencPresent === true : false, tencValid: video ? video.tencValid ?? null : null,
    defaultIsProtected: video ? video.defaultIsProtected ?? null : null, defaultPerSampleIvSize: video ? video.defaultPerSampleIvSize ?? null : null,
    constantIvSize: video ? video.constantIvSize ?? null : null,
    videoDefaultKid: video ? video.defaultKid || "" : "", audioDefaultKid: audio ? audio.defaultKid || "" : "",
    videoDefaultKidPresent: validKid(videoDefaultKid),
    videoAudioDefaultKidMatch,
    videoEncryptionInfoBoxes: video ? (video.encryptionInfoBoxes || []).join(",") : "",
    audioEncryptionInfoBoxes: audio ? (audio.encryptionInfoBoxes || []).join(",") : "",
    audioCodecString: audio ? audio.audioCodecString || "" : "", audioSampleEntry: audio ? audio.audioSampleEntry || "" : "",
    audioSampleEntryType: audio ? audio.sampleEntryType || "" : "",
    audioScheme: audio ? audio.audioScheme || "" : "",
    audioTencPresent: audio ? audio.tencPresent === true : false,
    audioTencValid: audio ? audio.tencValid ?? null : null,
    audioDefaultIsProtected: audio ? audio.defaultIsProtected ?? null : null,
    audioDefaultPerSampleIvSize: audio ? audio.defaultPerSampleIvSize ?? null : null,
    audioDefaultKidPresent: validKid(audioDefaultKid),
    audioProtectionState,
    audioSampleCount: audio ? audio.sampleCount ?? null : null,
    audioFirstSampleSize: audio ? audio.firstSampleSize ?? null : null,
    audioMediaTimescale: audio ? audio.mediaTimescale ?? null : null,
    audioSttsFirstSampleDelta: audio ? audio.sttsFirstSampleDelta ?? null : null,
    audioCttsFirstSampleOffset: audio ? audio.cttsFirstSampleOffset ?? null : null,
    audioEditListVersion: audio ? audio.editListVersion ?? null : null,
    audioEditListEntryCount: audio ? audio.editListEntryCount ?? null : null,
    audioEditListFirstMediaTime: audio ? audio.editListFirstMediaTime ?? null : null,
    audioEditListDelayFrames: audio ? audio.editListDelayFrames ?? null : null,
    audioEditListMediaTimeUs: audio ? audio.editListMediaTimeUs ?? null : null,
    audioSgpdGroupingTypes: audio ? audio.sgpdTypes || "" : "",
    audioSbgpGroupingTypes: audio ? audio.sbgpTypes || "" : "",
    audioSeigDescriptionCount: audio ? audio.seigDescriptionCount ?? null : null,
    audioFirstSampleGroupIndex: audio ? audio.firstSampleGroupIndex ?? null : null,
    audioFirstSampleProtectionSource: audio ? audio.firstSampleProtectionSource || "unknown" : "unknown",
    audioFirstSampleProtectionState: audio ? audio.firstSampleProtectionState || "unknown" : "unknown",
    audioFirstSampleIvSize: audio ? audio.firstSampleIvSize ?? null : null,
    audioFirstSampleKidMatchesDefault: audio ? audio.firstSampleKidMatchesDefault ?? null : null,
    audioRollDescriptionCount: audio ? audio.rollDescriptionCount ?? null : null,
    audioRollDistance: audio ? audio.rollDistance ?? null : null,
    audioRollSbgpEntryCount: audio ? audio.rollSbgpEntryCount ?? null : null,
    audioRollFirstRunSampleCount: audio ? audio.rollFirstRunSampleCount ?? null : null,
    audioRollFirstGroupIndex: audio ? audio.rollFirstGroupIndex ?? null : null,
    audioRollCoversAllSamples: audio ? audio.rollCoversAllSamples ?? null : null,
    audioSencPresent: audio ? audio.sencPresent ?? false : false,
    audioSencSampleCount: audio ? audio.sencSampleCount ?? null : null,
    audioSencHasSubsampleEncryption: audio ? audio.sencHasSubsampleEncryption ?? null : null,
    audioSencHasOverrideTrackEncryption: audio ? audio.sencHasOverrideTrackEncryption ?? null : null,
    audioFirstSampleIvBytes: audio ? audio.firstSampleIvBytes ?? null : null,
    audioFirstSampleSubsampleCount: audio ? audio.firstSampleSubsampleCount ?? null : null,
    audioFirstSampleClearBytes: audio ? audio.firstSampleClearBytes ?? null : null,
    audioFirstSampleEncryptedBytes: audio ? audio.firstSampleEncryptedBytes ?? null : null,
    audioFirstSampleAuxRecordBytes: audio ? audio.firstSampleAuxRecordBytes ?? null : null,
    audioSaizFirstSampleBytes: audio ? audio.saizFirstSampleBytes ?? null : null,
    audioFirstSampleAuxMatchesSaiz: audio ? audio.firstSampleAuxMatchesSaiz ?? null : null,
    audioFirstSampleSubsampleRangesFit: audio ? audio.firstSampleSubsampleRangesFit ?? null : null,
    encryptedSampleInfoPresent
  };
}
function parseContentRange(value) {
  const m = String(value || "").trim().match(/^bytes\s+(\d+)-(\d+)\/(\d+)$/i);
  if (!m) return null;
  const start = Number(m[1]), end = Number(m[2]), total = Number(m[3]);
  return [start, end, total].every(Number.isSafeInteger) && start >= 0 && end >= start && total > end ? { start, end, total } : null;
}
async function readResponseBounded(response, max) {
  if (!response.body || typeof response.body.getReader !== "function") return new Uint8Array(0);
  const reader = response.body.getReader(), chunks = [];
  let size = 0;
  try {
    while (size < max) {
      const part = await reader.read();
      if (part.done || !part.value) break;
      const bytes = part.value instanceof Uint8Array ? part.value : new Uint8Array(part.value);
      const count = Math.min(bytes.length, max - size);
      if (count) { chunks.push(bytes.subarray(0, count)); size += count; }
      if (count < bytes.length) break;
    }
  } finally { try { await reader.cancel(); } catch {} }
  const out = new Uint8Array(size);
  let p = 0; for (const chunk of chunks) { out.set(chunk, p); p += chunk.length; }
  return out;
}
export async function probeDirectMediaMetadata(mediaURL, options = {}) {
  let target;
  try { target = new URL(mediaURL); } catch { return { ok: false, failureClass: "invalid-url", rangeRequests: 0 }; }
  if (target.protocol !== "https:" || target.username || target.password) return { ok: false, failureClass: "unsafe-url", rangeRequests: 0 };
  const fetchImpl = typeof options.fetchImpl === "function" ? options.fetchImpl : fetch;
  const t = Number(options.timeoutMs), timeout = Number.isFinite(t) ? Math.max(500, Math.min(8000, t)) : 5500;
  const mx = Number(options.maxMoovBytes), maxMoov = Number.isFinite(mx) ? Math.max(4096, Math.min(MOOV_LIMIT, Math.trunc(mx))) : MOOV_LIMIT;
  const controller = new AbortController();
  let timer = null, rangeRequests = 0, responseHost = target.hostname;
  const fail = (failureClass, data = {}) => ({ ok: false, failureClass, rangeRequests, responseHost, ...data });
  const request = async (start, end, maxBytes) => {
    rangeRequests++;
    let res;
    try {
      res = await fetchImpl(target.href, {
        method: "GET", mode: "cors", credentials: "omit", cache: "no-store", referrerPolicy: "no-referrer",
        headers: { Range: "bytes=" + start + "-" + end }, signal: controller.signal
      });
    } catch (error) {
      return { ok: false, failureClass: error && error.name === "AbortError" ? "timeout-or-aborted" : error && error.name === "TypeError" ? "cors-or-network-failure" : "fetch-failed", errorName: String(error && error.name || "Error") };
    }
    try { responseHost = new URL(res.url || target.href).hostname; } catch {}
    if (res.status !== 206) {
      try { if (res.body && res.body.cancel) await res.body.cancel(); } catch {}
      return { ok: false, failureClass: res.status === 403 ? "upstream-forbidden" : res.status === 200 ? "range-not-honored" : "unexpected-http-status", httpStatus: res.status };
    }
    const cr = parseContentRange(res.headers && res.headers.get ? res.headers.get("content-range") : "");
    if (!cr || cr.start !== start || cr.end !== Math.min(end, cr.total - 1) || cr.end - cr.start + 1 > maxBytes) {
      try { if (res.body && res.body.cancel) await res.body.cancel(); } catch {}
      return { ok: false, failureClass: "invalid-content-range", httpStatus: res.status };
    }
    const data = await readResponseBounded(res, maxBytes);
    if (data.length !== cr.end - cr.start + 1) return { ok: false, failureClass: "response-body-length-mismatch", totalBytes: cr.total };
    return { ok: true, bytes: data, totalBytes: cr.total };
  };
  try {
    timer = setTimeout(() => controller.abort(), timeout);
    const prefix = await request(0, PREFIX_LIMIT - 1, PREFIX_LIMIT);
    if (!prefix.ok) return fail(prefix.failureClass, { httpStatus: prefix.httpStatus ?? null, errorName: prefix.errorName || "", totalBytes: prefix.totalBytes ?? null });
    let offset = 0, moov = null;
    for (let i = 0; i < 64 && offset < prefix.totalBytes; i++) {
      let bytes = prefix.bytes, local = offset;
      if (offset + 16 > bytes.length) {
        const header = await request(offset, Math.min(prefix.totalBytes - 1, offset + 15), Math.min(16, prefix.totalBytes - offset));
        if (!header.ok) return fail(header.failureClass, { totalBytes: prefix.totalBytes, moovOffset: offset });
        bytes = header.bytes; local = 0;
      }
      const box = readBox(bytes, local, offset, prefix.totalBytes);
      if (!box || box.invalid) return fail(box && box.reason || "incomplete-box-header", { totalBytes: prefix.totalBytes, moovOffset: offset });
      if (box.type === "moov") { moov = box; break; }
      if (box.toEnd || box.end <= offset) break;
      offset = box.end;
    }
    if (!moov) return fail("moov-not-found", { totalBytes: prefix.totalBytes });
    if (moov.size > maxMoov) return fail("moov-over-limit", { totalBytes: prefix.totalBytes, moovOffset: moov.start, moovSize: moov.size, maxMoovBytes: maxMoov });
    let data;
    if (moov.end <= prefix.bytes.length) data = prefix.bytes.subarray(moov.start, moov.end);
    else {
      const full = await request(moov.start, moov.end - 1, moov.size);
      if (!full.ok) return fail(full.failureClass, { totalBytes: prefix.totalBytes, moovOffset: moov.start, moovSize: moov.size, httpStatus: full.httpStatus ?? null, errorName: full.errorName || "" });
      data = full.bytes;
    }
    const parsed = parseIsoBmffInitializationMetadata(data);
    if (!parsed.ok) return fail(parsed.failureClass, { totalBytes: prefix.totalBytes, moovOffset: moov.start, moovSize: moov.size });
    return { ...parsed, totalBytes: prefix.totalBytes, moovOffset: moov.start, moovSize: moov.size, responseHost, rangeRequests };
  } catch (error) {
    return fail(error && error.name === "AbortError" ? "timeout-or-aborted" : "probe-failed", { errorName: String(error && error.name || "Error") });
  } finally { if (timer !== null) clearTimeout(timer); controller.abort(); }
}
export async function runClearKeyEmeMatrix(options = {}) {
  const nav = options.navigatorImpl || (typeof navigator !== "undefined" ? navigator : null);
  const actualVideo = String(options.videoCodec || "").trim();
  const actualAudio = String(options.audioCodec || "").trim();
  const audioProtectionState = String(options.audioProtectionState || "unknown");
  const type = (codec) => ({ contentType: 'video/mp4; codecs="' + codec + '"' });
  const audio = (codec) => ({ contentType: 'audio/mp4; codecs="' + codec + '"' });
  const fallbackVideos = Array.isArray(options.fallbackVideoCapabilities) && options.fallbackVideoCapabilities.length
    ? options.fallbackVideoCapabilities : [type("hvc1.1.6.L93.B0")];
  const fallbackAudios = Array.isArray(options.fallbackAudioCapabilities) && options.fallbackAudioCapabilities.length
    ? options.fallbackAudioCapabilities : [audio("mp4a.40.2")];
  const config = (initDataTypes, videos = [], audios = []) => ({
    initDataTypes, sessionTypes: ["temporary"], ...(videos.length ? { videoCapabilities: videos } : {}),
    ...(audios.length ? { audioCapabilities: audios } : {})
  });
  const run = async (caseId, cfg, note) => {
    if (!nav || typeof nav.requestMediaKeySystemAccess !== "function") return { caseId, ok: false, errorName: "APIUnavailable", resolvedConfigSummary: "", note };
    try {
      const access = await nav.requestMediaKeySystemAccess("org.w3.clearkey", [cfg]);
      let summary = ""; try { summary = JSON.stringify(access.getConfiguration()); } catch {}
      return { caseId, ok: true, errorName: "", resolvedConfigSummary: summary, note };
    } catch (error) { return { caseId, ok: false, errorName: String(error && error.name || "Error"), resolvedConfigSummary: "", note }; }
  };
  const cases = [
    ["A1", config(["cenc"], [], [audio("mp4a.40.2")]), "AAC-only"],
    ["A2", config(["cenc"], [type("avc1.42E01E")], []), "H264-only"],
    ["A3", config(["cenc"], [type("hvc1.1.6.L93.B0")], []), "mapped-HEVC"]
  ];
  if (actualVideo) {
    cases.push(["A4", config(["cenc"], [type(actualVideo)], []), "hvcC-HEVC"]);
    cases.push(["A5", config(["cenc"], [{ ...type(actualVideo), encryptionScheme: "cenc" }], []), "hvcC-HEVC-explicit-cenc"]);
    cases.push(["A6", config(["keyids"], [type(actualVideo)], []), "hvcC-HEVC-keyids"]);
  } else for (const id of ["A4", "A5", "A6"]) cases.push([id, null, "hvcC-unavailable"]);
  const actualAudioCapabilities = actualAudio
    ? (audioProtectionState === "clear" ? [] : [audio(actualAudio)])
    : fallbackAudios;
  cases.push(["A7", config(["cenc"], actualVideo ? [type(actualVideo)] : fallbackVideos, actualAudioCapabilities),
    actualVideo ? (audioProtectionState === "clear" ? "hvcC-video-only-audio-clear" : "hvcC-audio-video") : "current-alias-audio-video"]);
  const out = [];
  for (const [caseId, cfg, note] of cases) {
    if (!cfg) out.push({ caseId, ok: null, skipped: true, errorName: "", resolvedConfigSummary: "", note });
    else out.push(await run(caseId, cfg, note));
  }
  return out;
}
