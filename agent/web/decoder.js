// A dedicated receiver worker per stream. Consume the compressed frames here
// so the browser's native video decoder doesn't decode the same frames again.
self.onrtctransform = ({ transformer }) => {
  const receiver = createReceiver(transformer.options, transformer);
  if (!receiver) return;
  self.onmessage = receiver.stats;
  // Do not forward compressed data to the native decoder in this mode.
  transformer.readable.pipeTo(new WritableStream({ write: receiver.decode })).catch(receiver.fail);
};

let direct;
self.onmessage = ({ data }) => {
  try {
    switch (data?.type) {
      case "init":
        direct?.close();
        direct = createReceiver(data);
        break;
      case "frame":
        direct?.decode(data);
        break;
      case "close":
        direct?.close();
        direct = null;
        self.postMessage({ closed: true });
        break;
      case "stats":
      case undefined: // stats.js also sends the string "counters".
        direct?.stats();
        break;
    }
  } catch {
    if (data?.type === "init") self.postMessage({ error: "无法初始化 WebCodecs 解码器" });
    else direct?.fail();
  }
};

function createReceiver({ canvas, fps, latency }, transformer) {
  const queueLimit = latency === "ultra"
    ? (fps >= 90 ? 6 : fps === 60 ? 5 : 4)
    : latency === "low"
    ? (fps >= 90 ? 8 : fps === 60 ? 6 : 5)
    : (fps >= 90 ? 12 : fps === 60 ? 9 : 7);
  const pendingLimit = queueLimit + (fps >= 90 ? 6 : fps === 60 ? 4 : 3);
  const maxQueueWaitMs = latency === "ultra" ? 180 : latency === "low" ? 260 : 400;
  const context = canvas.getContext("2d", { alpha: false });
  if (!context || !self.VideoDecoder || !self.EncodedVideoChunk) {
    self.postMessage({ error: "当前浏览器没有可用的 WebCodecs 解码环境" });
    return;
  }

  let failed = false, waiting = true, requestAt = -Infinity, watchdog, recovery;
  let lastRTP, ticks = 0, lastDrawNotice = -Infinity;
  let lastSentTs = -1, lastDrawnTs = -1;
  const pending = new Map();
  const counters = { decoded: 0, drawn: 0, drops: 0, decodeMs: 0, renderMs: 0 };
  let decoder;
  const close = () => {
    failed = true;
    clearTimeout(watchdog);
    clearTimeout(recovery);
    watchdog = null;
    pending.clear();
    try { decoder?.close(); } catch { /* Already closed or uninitialized. */ }
  };
  const fail = () => {
    if (failed) return;
    close();
    self.postMessage({ error: "WebCodecs 解码或绘制失败" });
  };
  decoder = new VideoDecoder({
    error: fail,
    output(frame) {
      try {
        if (failed) return;
        if (frame.timestamp <= lastDrawnTs) {
          if (pending.delete(frame.timestamp)) counters.drops++;
          if (!pending.size) {
            clearTimeout(watchdog);
            watchdog = null;
          }
          return;
        }
        if (frame.displayWidth !== canvas.width || frame.displayHeight !== canvas.height) {
          if (transformer) { fail(); return; }
          canvas.width = frame.displayWidth;
          canvas.height = frame.displayHeight;
          self.postMessage({ resized: { width: canvas.width, height: canvas.height } });
        }
        const sent = pending.get(frame.timestamp);
        if (sent === undefined) return;
        pending.delete(frame.timestamp);
        const decodedAt = performance.now();
        counters.decodeMs += decodedAt - sent;
        counters.decoded++;
        context.drawImage(frame, 0, 0);
        lastDrawnTs = frame.timestamp;
        const now = performance.now();
        counters.renderMs += now - sent;
        counters.drawn++;
        if (recovery) {
          clearTimeout(recovery);
          recovery = null;
          lastDrawNotice = -Infinity; // Notify the page even during the normal one-second throttle.
        }
        if (now - lastDrawNotice >= 1000) {
          lastDrawNotice = now;
          self.postMessage({ drawn: true });
        }
        clearTimeout(watchdog);
        watchdog = pending.size ? setTimeout(fail, 3500) : null;
      } catch { fail(); }
      finally { frame.close(); }
    },
  });
  const stats = () => self.postMessage({ counters, at: performance.now() });

  function requestKey() {
    const now = performance.now();
    if (now - requestAt < 600 || (transformer && !transformer.sendKeyFrameRequest)) return;
    requestAt = now;
    if (transformer) transformer.sendKeyFrameRequest().catch(() => {});
    else self.postMessage({ needKey: true });
  }

  function decode(frame) {
    if (failed) return;
    const now = performance.now();
    const oldestWait = pending.size ? now - pending.values().next().value : 0;
    if (decoder.decodeQueueSize >= queueLimit + 2 || pending.size >= pendingLimit ||
        (decoder.decodeQueueSize >= queueLimit && oldestWait >= maxQueueWaitMs)) {
      // A delta frame cannot follow a skipped reference. Restart at an IDR.
      counters.drops += pending.size;
      pending.clear();
      clearTimeout(watchdog);
      watchdog = null;
      decoder.reset();
      waiting = true;
      // A reset discards the old decode timeout. A static page may then
      // provide no more frames. Bound the entire recovery, including retries.
      if (!recovery) {
        self.postMessage({ recovering: true });
        recovery = setTimeout(fail, 4500);
      }
      requestKey();
    }
    const key = transformer ? frame.type === "key" : frame.isKey;
    if (waiting && !key) {
      counters.drops++;
      requestKey();
      return;
    }
    const data = new Uint8Array(frame.data);
    if (waiting) {
      const codec = avcCodec(data);
      if (!codec) {
        counters.drops++;
        requestKey();
        return;
      }
      // No description: the H.264 access units use Annex B with in-band SPS/PPS.
      decoder.configure({ codec, optimizeForLatency: true });
      waiting = false;
    }
    let ptsUs = frame.ptsUs;
    if (transformer) {
      const rtp = (frame.getMetadata?.()?.rtpTimestamp ?? frame.timestamp) >>> 0;
      if (lastRTP !== undefined) {
        const diff = (rtp - lastRTP) | 0;
        ticks += diff > 0 ? diff : 1;
      }
      lastRTP = rtp;
      ptsUs = Math.round(ticks * 1e6 / 90000);
    }
    const timestamp = Math.max(lastSentTs + 1, Number.isSafeInteger(ptsUs) ? ptsUs : 0);
    lastSentTs = timestamp;
    if (!watchdog) watchdog = setTimeout(fail, 3500);
    pending.set(timestamp, now);
    decoder.decode(new EncodedVideoChunk({ type: key ? "key" : "delta", timestamp, data }));
  }

  return { decode, stats, fail, close };
}

// SPS bytes after the NAL header contain profile, constraints and level.
function avcCodec(data) {
  for (let i = 2; i + 4 < data.length; i++) {
    if (data[i - 2] || data[i - 1] || data[i] !== 1 || (data[i + 1] & 31) !== 7) continue;
    return "avc1." + Array.from(data.subarray(i + 2, i + 5), b => b.toString(16).padStart(2, "0")).join("");
  }
  return null;
}
