function waitForPlaybackTick(events = globalThis, after = 0) {
  return new Promise((resolve) => {
    const finish = () => {
      clearTimeout(timer);
      events.removeEventListener("message", receive);
      resolve();
    };
    const receive = (event) => {
      const { data } = event;
      if (data?.type === "time" && data.currentTime > after) finish();
      else if (["seek", "open", "play", "dispose"].includes(data?.type)) finish();
    };
    const timer = setTimeout(finish, 350);
    events.addEventListener("message", receive);
  });
}
function relayReader(source, isOpening = () => true) {
  const { _headSize: head, _startupEnd: startup, _chunkSize: chunk, size } = source;
  const ranges = [
    { key: "head:0", start: 0, limit: head },
    { key: "startup:1", start: head, limit: startup },
    { key: "c:0-tail", start: startup, limit: chunk },
    { key: "c:1", start: chunk, limit: 2 * chunk }
  ];
  let yielded = false;
  let pending;
  let recovery;
  let previousStart = 0;
  let previousEnd = 0;
  let keepUntil = 0;
  const cache = source._cache;
  const put = source._putCache.bind(source);
  const prefetch = source._prefetchChunk.bind(source);
  const budget = 40 << 20;
  source._maxCacheEntries = 12;
  source._putCache = (key, entry) => {
    put(key, entry);
    let bytes = 0;
    for (const item of cache.values()) bytes += item.data.byteLength;
    if (bytes <= budget) return;
    const protect = performance.now() < keepUntil;
    for (const [name, item] of cache) {
      if (protect && item.start >= previousStart && item.start < previousEnd) continue;
      cache.delete(name);
      bytes -= item.data.byteLength;
      if (bytes <= budget) return;
    }
    for (const [name, item] of cache) {
      cache.delete(name);
      bytes -= item.data.byteLength;
      if (bytes <= budget) break;
    }
  };
  function beginSeek(target) {
    const now = performance.now();
    if (now < keepUntil) {
      const snapshot = [...cache];
      for (const [key, item] of snapshot) {
        if (item.start >= previousStart && item.start < previousEnd) {
          cache.delete(key);
          cache.set(key, item);
        }
      }
    }
    previousEnd = Math.ceil(source._seqPos / chunk) * chunk;
    previousStart = Math.max(0, previousEnd - 2 * chunk);
    keepUntil = now + 1e4;
    pending = { target, until: now + 1e4 };
    recovery = pending;
  }
  function aheadLimit(playhead) {
    if (!recovery) return Infinity;
    const elapsed = Math.max(0, playhead - recovery.target);
    if (elapsed >= 4 || performance.now() >= recovery.until) {
      recovery = void 0;
      return Infinity;
    }
    return 4 + 3 * elapsed;
  }
  source._prefetchChunk = (index) => {
    if (!pending || performance.now() >= pending.until) prefetch(index);
  };
  function yieldIfBuffered(seconds) {
    if (pending && seconds >= 2) {
      const seek = pending;
      return waitForPlaybackTick(globalThis, seek.target).then(() => {
        if (pending === seek) pending = void 0;
      });
    }
    if (yielded || seconds < 4 || !isOpening()) return;
    yielded = true;
    return waitForPlaybackTick();
  }
  async function read(offset, length) {
    const limit = Math.min(offset + length, size);
    if (offset >= limit) return new Uint8Array();
    const opening = isOpening();
    const random = offset >= chunk && Math.abs(offset - source._seqPos) > chunk;
    if (random || offset >= 2 * chunk || limit - offset > chunk || !opening && offset >= chunk) {
      return source.read(offset, length);
    }
    source._seqPos = limit;
    const cached = source._findCached(offset, limit - 1);
    let data;
    if (cached) {
      data = cached.data.subarray(offset - cached.start, limit - cached.start);
    } else {
      const parts = ranges.filter(({ start, limit: stop }) => start < limit && stop > offset).map(async ({ key, start, limit: stop }) => {
        const last = Math.min(stop, size);
        const entry = await source._loadWindow(key, start, last - 1);
        const from = Math.max(start, offset);
        const to = Math.min(last, limit);
        if (entry.start > from || entry.data.length < to - entry.start) {
          throw new Error("Incomplete playback window");
        }
        return entry.data.subarray(from - entry.start, to - entry.start);
      });
      if (limit > 2 * chunk) parts.push(source.read(2 * chunk, limit - 2 * chunk));
      const slices = await Promise.all(parts);
      if (slices.length === 1) {
        data = slices[0];
      } else {
        data = new Uint8Array(limit - offset);
        let pos = 0;
        for (const slice of slices) {
          data.set(slice, pos);
          pos += slice.byteLength;
        }
        if (pos !== data.length) throw new Error("Incomplete playback window");
      }
    }
    if (limit > head && limit <= startup) source._prefetchChunk0Tail();
    if (!opening && limit > chunk * 0.75 && limit <= chunk) source._prefetchChunk(1);
    return data;
  }
  return { read, size, name: source.name, beginSeek, aheadLimit, yieldIfBuffered };
}
export {
  relayReader,
  waitForPlaybackTick
};
