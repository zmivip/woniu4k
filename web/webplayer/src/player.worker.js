import { relayReader } from "./relay-reader.js?v=3bdf0ece0b41347b";
// Demux + remux engine, running in a Web Worker.
//
// Everything that reads the file, parses Matroska, and repackages tracks into
// fMP4 now lives off the main thread. libmedia's lesson: a 4K remux burst on the
// main thread competes with compositing and the audio clock; in a worker it
// cannot. The main thread (src/player.js) keeps only the parts that MUST be
// there -- MediaSource and its SourceBuffers -- and receives finished fragments.
//
// Protocol (main -> worker):
//   open   { input }                     open source, parse header, describe
//   play   { video, audio, transcode }   track numbers to remux / forward raw
//   time   { currentTime }               drives the read-ahead throttle + seek
//   seek   { seconds }
//   sub    { track, on }                 enable/disable a subtitle track
//   dispose
// (worker -> main):
//   info { info }                        describe() result (supported=null; main fills it)
//   init { track, mime, data }           init segment for a SourceBuffer
//   fragment { track, data }             one fMP4 fragment
//   audioBlock { track, time, data }     raw block for a track the main thread transcodes
//   subtitle { track, time, duration, data }
//   eof
//   log { msg, level }

import { FileSource, HttpSource, TRACK_VIDEO, TRACK_AUDIO, TRACK_SUBTITLE } from './demux/matroska.js';
import { openDemuxer } from './demux/open.js';
import { buildRemuxer, parseDolbyAudioFrame, SUBTITLE_CODECS, audioNote } from './remux/tracks.js';
import {
  colourFromTrack,
  dvCodecString,
  estimateDvLevel,
  isHdr,
  parseHvcC,
  scanAccessUnit,
  synthesizeDvConfig,
  TRANSFER_NAMES,
  PRIMARY_NAMES,
} from './demux/hevc.js';
import { parseVp9Keyframe } from './demux/vp9.js';

const BUFFER_AHEAD = 16;           // max seconds of media to keep read ahead of the playhead
const BUFFER_AHEAD_BYTES = 56 << 20; // byte cap (~56 MiB) so 35-80 Mbps Remuxes never hit Chromium's 150 MB SourceBuffer quota
const FIRST_PASS_READ_CHUNK = 1 << 20; // 1 MiB first pass so keyframe #1 flushes to <video> immediately
const READ_CHUNK = 4 << 20;        // steady-state cluster payload consumed per demux pass

const log = (msg, level = 'info') => postMessage({ type: 'log', msg, level });

let demuxer = null;
let info = null;
let streams = [];          // { track, remuxer } for MSE-remuxed tracks
let transcodeTrack = null; // track number whose blocks are forwarded raw
const subs = new Set();    // subtitle track numbers currently enabled
let readPos = 0;
let filling = false;
let eof = false;
let alive = false;
let generation = 0;
let playhead = 0;
let windowByteStart = 0;
let windowSecStart = 0;
let fillPasses = 0;

onmessage = async (e) => {
  const m = e.data;
  try {
    if (m.type === 'open') await open(m.input);
    else if (m.type === 'play') await play(m);
    else if (m.type === 'time') { playhead = m.currentTime; if (alive) fill(); }
    else if (m.type === 'seek') await seekTo(m.seconds);
    else if (m.type === 'sub') { if (m.on) { subs.add(m.track); backfill(m.track); } else subs.delete(m.track); }
    else if (m.type === 'loadFonts') await loadFonts();
    else if (m.type === 'dispose') dispose();
  } catch (err) {
    log(`worker ${m.type}: ${err.message}`, 'error');
    // `code` travels separately: structured clone drops an Error's own
    // properties, so the main thread would otherwise see the message and nothing
    // it can branch on. src/player.js needs it to choose the native fallback.
    if (m.type === 'open' || m.type === 'play') {
      postMessage({
        type: 'error',
        op: m.type,
        message: err.message,
        code: err.code,
        httpStatus: err.httpStatus,
        serverCode: err.serverCode,
        serverMessage: err.serverMessage,
      });
    }
  }
};

async function open(input) {
  // Opening a new file resets the engine: bump the generation so any fill loop
  // still running against the old demuxer stops at its next check.
  generation++;
  alive = false;
  streams = [];
  transcodeTrack = null;
  subs.clear();
  eof = false;
  fillPasses = 0;

  // input: a URL string, a { url, resolveUrl, size } object, or a File/Blob for local playback.
  let source;
  let transport = 'local-file-mse';
  if (typeof input === 'string') {
    source = await new HttpSource(input, { log }).open();
    transport = /\/api\/media\/[^/]+\/bytes(?:\?|$)/.test(input) ? 'relay-mse' : 'direct-mse';
  } else if (input && typeof input.resolveUrl === 'string') {
    source = await new HttpSource(input.url || input.resolveUrl, {
      resolveUrl: input.resolveUrl,
      size: input.size || 0,
      log,
    }).open();
    transport = 'direct-302-mse';
  } else if (input && typeof input.url === 'string') {
    source = await new HttpSource(input.url, { size: input.size, log }).open();
    transport = /\/api\/media\/[^/]+\/bytes(?:\?|$)/.test(input.url) ? 'relay-mse' : 'direct-mse';
  } else {
    source = new FileSource(input);
  }
  // Which container it is comes from the bytes, not the extension or Emby's
  // Container field -- both lie routinely on a .strm-backed item.
  demuxer = await openDemuxer(transport === "relay-mse" ? relayReader(source, () => playhead === 0) : source);
  info = await describe();
  info.container = demuxer.container;
  info.transport = transport;
  log(`容器：${demuxer.container} (${transport}) · ${info.video.length} 视频 / ${info.audio.length} 音频 / ${info.subtitles.length} 字幕轨`);
  postMessage({ type: 'info', info });
}

async function play({ video, audio, transcode, useDv = false, videoMime = null }) {
  generation++;
  alive = false;
  streams = [];
  transcodeTrack = transcode ?? null;
  eof = false;

  const chosen = [];
  const byNumber = new Map(demuxer.tracks.map(t => [t.number, t]));
  if (video != null) chosen.push(byNumber.get(video));
  if (audio != null) chosen.push(byNumber.get(audio));

  for (const track of chosen) {
    if (!track) continue;
    const remuxer = buildRemuxer(track, demuxer.duration, {
      preferDolbyVision: track.type === TRACK_VIDEO && Boolean(useDv),
    });
    remuxer.warn = m => log(m, 'warn');
    streams.push({ track, remuxer });
    const effectiveMime = track.type === TRACK_VIDEO && !useDv && videoMime ? videoMime : remuxer.mime;
    send('init', { track: track.number, mime: effectiveMime, data: remuxer.initSegment() });
  }

  readPos = await demuxer.seekTo(0, chosen.find(Boolean).number);
  windowByteStart = readPos;
  windowSecStart = 0;
  alive = true;
  fill();
}

// --- the fill loop, read-ahead throttled -----------------------------------

/**
 * How far ahead of the playhead we have already READ, from the video remuxer's
 * last emitted timestamp. This is the LEADING edge; unlike video.buffered it
 * does not lag behind async appends, so the loop cannot run away and read the
 * whole file (which on the main-thread version quota-evicted the playhead region
 * and froze playback). See src/player.js history.
 */
function readAheadSeconds() {
  const s = streams.find(x => x.remuxer.kind === 'video') ?? streams[0];
  const r = s?.remuxer;
  if (!r || r.lastDts == null) return 0;
  return r.lastDts / r.timescale - playhead;
}

function effectiveAheadSeconds() {
  const fileBitrate =
    demuxer?.src?.size > 0 && demuxer?.duration > 10
      ? demuxer.src.size / demuxer.duration
      : 0;
  const s = streams.find(x => x.remuxer.kind === 'video') ?? streams[0];
  const r = s?.remuxer;
  const curSec = r && r.lastDts != null ? r.lastDts / r.timescale : windowSecStart;
  const elapsedSec = curSec - windowSecStart;
  const elapsedBytes = readPos - windowByteStart;
  const liveBitrate = elapsedSec >= 3 && elapsedBytes > 0 ? elapsedBytes / elapsedSec : 0;
  const bytesPerSec = Math.max(fileBitrate, liveBitrate, 512 << 10);
  return Math.max(4, Math.min(BUFFER_AHEAD, BUFFER_AHEAD_BYTES / bytesPerSec));
}

async function fill() {
  if (filling || eof || !demuxer) return;
  const gen = generation;
  filling = true;
  try {
    while (gen === generation) {
      if (readAheadSeconds() >= Math.min(effectiveAheadSeconds(), demuxer.src?.aheadLimit?.(playhead) ?? Infinity)) break;

      const wanted = new Map(streams.map(s => [s.track.number, s]));
      const state = {};
      let got = 0;
      const passChunk = fillPasses === 0 ? FIRST_PASS_READ_CHUNK : READ_CHUNK;
      for await (const block of demuxer.readBlocks(readPos, passChunk, state)) {
        if (gen !== generation) return;
        const s = wanted.get(block.track);
        if (s) s.remuxer.push(block);
        // block.data is a subarray of the shared read chunk, so it must be
        // COPIED before transfer -- transferring its buffer would neuter every
        // other block in the same chunk. Fragments (own buffers) transfer fine.
        else if (block.track === transcodeTrack) send('audioBlock', { track: block.track, time: block.time, data: block.data.slice() });
        else if (subs.has(block.track)) emitSubtitle(block);
        got++;
      }
      if (gen !== generation) return;
      readPos = state.nextPos;

      for (const s of streams) {
        const frag = s.remuxer.flush(state.atEnd);   // force-drain the tail GOP at EOF
        if (frag) send('fragment', { track: s.track.number, data: frag });
      }
      if (fillPasses++ < 3) {
        const vr = streams.find(s => s.remuxer.kind === 'video')?.remuxer;
        log(`fill p${fillPasses}: ${got} blk, pos->${readPos}, vidDts=${vr ? (vr.lastDts / vr.timescale).toFixed(1) : '?'}s, ahead=${readAheadSeconds().toFixed(1)}s`);
      }

      // Blocks whose content encoding could not be undone are dropped inside
      // the demuxer. Say so once per track: a compressed subtitle track that
      // fails to inflate otherwise just renders nothing, with no way to tell
      // that apart from a track that genuinely has no cues here.
      if (state.decodeError) log(`轨道内容解压失败，相关数据包已丢弃：${state.decodeError}`, 'warn');
      if (state.parseError) { log(`demux stopped: ${state.parseError}`, 'warn'); break; }
      if (state.atEnd) { eof = true; postMessage({ type: 'eof' }); break; }
      if (!got) { log(`no blocks at byte ${readPos}; stopping fill`, 'warn'); break; }
      await (demuxer.src?.yieldIfBuffered?.(readAheadSeconds()) ?? new Promise(r => setTimeout(r, 0)));
    }
  } catch (err) {
    if (gen !== generation) return;
    log(`fill error: ${err.message}`, 'error');
    // Until now this was logged and nothing else, so a read that died MID-
    // PLAYBACK just stopped the loop and the picture froze with no explanation.
    // A direct object-storage link makes that a routine event rather than a
    // freak one: a presigned URL expires on a timer (commonly an hour), so a
    // long film outlives its own source. Report it, and the page can re-open on
    // another candidate at the same position.
    postMessage({ type: 'stalled', message: err.message, position: playhead });
  } finally {
    filling = false;
  }
}

async function seekTo(seconds) {
  if (!alive || !streams.length) return;
  generation++;
  const primary = streams[0].track;
  const seeking = generation;
  demuxer.src?.beginSeek?.(seconds);
  const next = await demuxer.seekTo(seconds, primary.number);
  if (seeking !== generation) return;
  readPos = next;
  eof = false;
  // Move the playhead the throttle reads AND reset each remuxer's lastDts. The
  // read-ahead throttle is `lastDts - playhead`; on a BACKWARD seek the stale
  // (higher) lastDts minus the new (lower) playhead is a big positive number,
  // so fill() thinks it is already 20s ahead and reads nothing -- while the main
  // thread has just cleared the buffer, so playback freezes. Forward seeks make
  // it negative and read fine, which is why only rewind hung.
  playhead = seconds;
  windowByteStart = readPos;
  windowSecStart = seconds;
  for (const s of streams) { s.remuxer.pending.length = 0; s.remuxer.lastDts = null; }
  postMessage({ type: 'flush', seconds });   // main drops its queues + buffered island
  while (filling) await new Promise(r => setTimeout(r, 10));
  fill();
}

// --- subtitles -------------------------------------------------------------

function emitSubtitle(block) {
  // Copy: block.data is a view into the shared read chunk (see fill()).
  send('subtitle', { track: block.track, time: block.time, duration: block.duration || 0, data: block.data.slice() });
}

/** Re-read the buffered region for a newly enabled subtitle track. */
async function backfill(track) {
  if (!alive) return;
  const from = Math.max(0, playhead - 2);
  const ahead = Math.max(0, readAheadSeconds());
  const gen = generation;
  let pos = await demuxer.seekTo(from, track);
  const until = from + ahead + 2;
  let budget = 24;
  while (budget-- > 0 && gen === generation) {
    const state = {};
    let past = false;
    for await (const block of demuxer.readBlocks(pos, 2 << 20, state)) {
      if (gen !== generation) return;
      if (block.track !== track) continue;
      if (block.time > until) { past = true; break; }
      if (block.time + (block.duration || 0) < from) continue;
      emitSubtitle(block);
    }
    if (past || state.atEnd || state.parseError || state.nextPos <= pos) break;
    pos = state.nextPos;
  }
}

async function loadFonts() {
  if (!demuxer) { postMessage({ type: 'fonts', fonts: [] }); return; }
  if (typeof demuxer.loadAttachments === 'function') {
    await demuxer.loadAttachments();
  }
  const fontFiles = (demuxer.attachments ?? []).filter(
    f => /font|sfnt/i.test(f.mime) || /\.(ttf|otf|ttc)$/i.test(f.name),
  );
  postMessage({
    type: 'fonts',
    fonts: fontFiles.map(f => ({ name: f.name, mime: f.mime, data: f.data })),
  });
}

function dispose() {
  alive = false;
  generation++;
  streams = [];
  subs.clear();
}

// --- helpers ---------------------------------------------------------------

/** postMessage with the payload's ArrayBuffer transferred (zero-copy). */
function send(type, payload) {
  const buf = payload.data?.buffer;
  postMessage({ type, ...payload }, buf ? [buf] : []);
}

/**
 * Human-readable summary of the file. Identical to the old Player._describe,
 * moved here because it needs the demuxer. `supported` is left null: only the
 * main thread has MediaSource.isTypeSupported, so it fills that in per mime.
 */
async function describe() {
  const dx = demuxer;
  const out = { name: dx.src.name, duration: dx.duration, size: dx.src.size,
                video: [], audio: [], subtitles: [], attachments: dx.attachments.length,
                fonts: 0, hdr: null, dolbyVision: null, dynamicHdr: null,
                hdr10plus: false, hdrVivid: false, mastering: null, cll: null };

  for (const t of dx.tracks) {
    if (t.codecId === 'V_VP9' && !t.vp9) t.vp9 = await probeVp9(t);
  }

  for (const t of dx.tracks) {
    if (t.type === TRACK_VIDEO) {
      const colour = colourFromTrack(t);
      const rx = buildRemuxer(t, dx.duration);
      out.video.push({ track: t, colour, mime: rx?.mime, supported: null,
                       label: `${t.video.width}x${t.video.height} ${t.codecId.split('/').pop()}` });
      if (isHdr(colour)) {
        out.hdr = { transfer: TRANSFER_NAMES[colour.transfer] ?? colour.transfer,
                    primaries: PRIMARY_NAMES[colour.primaries] ?? colour.primaries,
                    bitDepth: colour.bitDepth };
      }
    } else if (t.type === TRACK_AUDIO) {
      const rx = buildRemuxer(t, dx.duration);
      out.audio.push({ track: t, mime: rx?.mime, supported: null,
                       note: audioNote(t, t.audio.channels),
                       label: `${t.codecId.replace('A_', '')} ${t.audio.channels}ch ${Math.round(t.audio.sampleRate / 1000)}kHz`
                              + (t.name ? ` · ${t.name}` : '') + ` [${t.language}]` });
    } else if (t.type === TRACK_SUBTITLE) {
      out.subtitles.push({ track: t, format: SUBTITLE_CODECS[t.codecId] ?? t.codecId,
                           label: `${SUBTITLE_CODECS[t.codecId] ?? t.codecId}${t.name ? ` · ${t.name}` : ''} [${t.language}]` });
    }
  }

  // Fonts are needed by the ASS renderer on the main thread; carry the bytes
  // across with the info so fontAttachments() has them without a round trip.
  const fontFiles = dx.attachments.filter(f => /font|sfnt/i.test(f.mime) || /\.(ttf|otf|ttc)$/i.test(f.name));
  out.fonts = fontFiles.length;
  out._fontData = fontFiles.map(f => ({ name: f.name, mime: f.mime, data: f.data }));

  const v = out.video[0]?.track;
  const dolbyAudioNeedingBox = dx.tracks.filter(
    t => t.type === TRACK_AUDIO && (t.codecId === 'A_AC3' || t.codecId === 'A_EAC3') && !t.dolbyAudioBox,
  );
  const dolbyAudioMap = new Map(dolbyAudioNeedingBox.map(t => [t.number, t]));
  if (v?.codecId === 'V_MPEGH/ISO/HEVC' || dolbyAudioMap.size > 0) {
    const lenSize = v?.codecId === 'V_MPEGH/ISO/HEVC'
      ? (parseHvcC(v.codecPrivate)?.lengthSizeMinusOne ?? 3) + 1
      : 4;
    let rpu = false, el = false, n = 0;
    const seekTrack = v?.number ?? dolbyAudioNeedingBox[0]?.number;
    for await (const b of dx.readBlocks(await dx.seekTo(0, seekTrack), 512 << 10)) {
      if (v && b.track === v.number && v.codecId === 'V_MPEGH/ISO/HEVC' && n <= 12) {
        const r = scanAccessUnit(b.data, lenSize);
        rpu ||= r.rpu; el ||= r.el;
        out.hdr10plus ||= r.hdr10plus;
        out.hdrVivid ||= r.hdrVivid;
        v.mastering ??= r.mastering;
        v.cll ??= r.cll;
        n++;
      } else if (dolbyAudioMap.has(b.track)) {
        const at = dolbyAudioMap.get(b.track);
        const boxInfo = parseDolbyAudioFrame(at.codecId, b.data);
        if (boxInfo) {
          at.dolbyAudioBox = boxInfo;
          dolbyAudioMap.delete(b.track);
        }
      }
      if ((!v || v.codecId !== 'V_MPEGH/ISO/HEVC' || n > 12) && dolbyAudioMap.size === 0) break;
    }
    if (v?.codecId === 'V_MPEGH/ISO/HEVC') {
      // Merge MKV container HDR10 metadata fallback when HEVC SEI 137/144 is absent.
      v.mastering ??= v.video?.colour?.mastering ?? null;
      if (!v.cll && v.video?.colour?.maxCLL) {
        v.cll = { maxCLL: v.video.colour.maxCLL, maxFALL: v.video.colour.maxFALL ?? 0 };
      }
      out.mastering = v.mastering ?? null;
      out.cll = v.cll ?? null;
      if (out.hdr10plus) out.dynamicHdr = { format: 'HDR10+ (SMPTE ST 2094-40)', note: 'Detected and preserved in the stream, but Chromium tone-maps from the static HDR10 metadata only.' };
      else if (out.hdrVivid) out.dynamicHdr = { format: 'HDR Vivid / CUVA (T/UWA 005)', note: 'Detected. No browser implements CUVA tone-mapping; the base layer plays as HDR10.' };

      if (!v.dvConfig && (rpu || el)) {
        const colour = out.video[0]?.colour;
        const fps = v.defaultDuration ? 1e9 / v.defaultDuration : 24;
        const level = estimateDvLevel(v.video?.width || 3840, v.video?.height || 2160, fps);
        const isPq = colour?.transfer === 16;
        const isHlg = colour?.transfer === 18;
        const profile = el ? 7 : (isPq || isHlg ? 8 : 5);
        const blCompatId = el ? 6 : (isPq ? 1 : (isHlg ? 4 : 0));
        v.dvConfig = synthesizeDvConfig({ profile, level, el, blCompatId });
      }
      if (v.dvConfig) {
        const dv = v.dvConfig;
        const dvMime = dvCodecString(dv, 'dvh1');
        if (out.video[0] && dvMime) {
          out.video[0].dvMime = `video/mp4; codecs="${dvMime}"`;
        }
        const profileLabel = dv.profile === 5
          ? '5 (IPTPQc2)'
          : dv.profile === 7
            ? '7 (dual layer)'
            : dv.profile === 8
              ? (dv.blCompatId === 4 ? '8.4 (HLG)' : dv.blCompatId === 2 ? '8.2 (SDR)' : '8.1 (HDR10)')
              : String(dv.profile);
        out.dolbyVision = {
          el: Boolean(dv.elPresent || el),
          profile: dv.profile,
          profileLabel,
          level: dv.level,
          blCompatId: dv.blCompatId,
          mode: 'pending',
          playable: dv.profile !== 7,
          note: dv.profile === 5
            ? 'Dolby Vision Profile 5 (IPTPQc2).'
            : dv.elPresent || el
              ? 'Dual-layer Dolby Vision: base layer plays as HDR10 when dvh1 hardware decode is unavailable.'
              : 'Single-layer Dolby Vision with HDR10/HLG-compatible base layer.',
        };
      }
    }
  }
  return out;
}

async function probeVp9(track) {
  let n = 0;
  for await (const b of demuxer.readBlocks(await demuxer.seekTo(0, track.number), 2 << 20)) {
    if (b.track !== track.number) continue;
    const cfg = parseVp9Keyframe(b.data);
    if (cfg) return cfg;
    if (++n > 60) break;
  }
  return null;
}
