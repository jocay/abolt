// A dedicated receiver worker per stream. Consume the compressed frames here
// so the browser's native video decoder doesn't decode the same frames again.
self.onrtctransform = ({ transformer }) => {
  const { canvas } = transformer.options;
  const context = canvas.getContext("2d", { alpha: false, desynchronized: true });
  if (!context || !self.VideoDecoder || !self.EncodedVideoChunk) {
    self.postMessage({ error: "当前浏览器没有可用的 WebCodecs 解码环境" });
    return;
  }

  let failed = false, waiting = true, requestAt = -Infinity, watchdog;
  let lastRTP, ticks = 0, lastDrawNotice = -Infinity;
  const pending = new Map();
  const counters = { decoded: 0, drawn: 0, drops: 0, decodeMs: 0 };
  let decoder;
  const fail = () => {
    if (failed) return;
    failed = true;
    clearTimeout(watchdog);
    watchdog = null;
    try { decoder?.close(); } catch { /* Already closed or uninitialized. */ }
    self.postMessage({ error: "WebCodecs 解码或绘制失败" });
  };
  decoder = new VideoDecoder({
    error: fail,
    output(frame) {
      try {
        if (failed) return;
        if (frame.displayWidth !== canvas.width || frame.displayHeight !== canvas.height) {
          fail();
          return;
        }
        const sent = pending.get(frame.timestamp);
        if (sent === undefined) return;
        pending.delete(frame.timestamp);
        counters.decodeMs += performance.now() - sent;
        counters.decoded++;
        context.drawImage(frame, 0, 0);
        counters.drawn++;
        const now = performance.now();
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
  self.onmessage = () => self.postMessage({ counters, at: performance.now() });

  function requestKey() {
    const now = performance.now();
    if (now - requestAt < 600 || !transformer.sendKeyFrameRequest) return;
    requestAt = now;
    transformer.sendKeyFrameRequest().catch(() => {});
  }

  function decode(frame) {
    if (failed) return;
    const now = performance.now();
    if (decoder.decodeQueueSize >= 3 || pending.size >= 6) {
      // A delta frame cannot follow a skipped reference. Restart at an IDR.
      counters.drops += pending.size;
      pending.clear();
      clearTimeout(watchdog);
      watchdog = null;
      decoder.reset();
      waiting = true;
    }
    const key = frame.type === "key";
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
    const rtp = (frame.getMetadata?.()?.rtpTimestamp ?? frame.timestamp) >>> 0;
    if (lastRTP !== undefined) {
      const diff = (rtp - lastRTP) | 0;
      ticks += diff > 0 ? diff : 1;
    }
    lastRTP = rtp;
    const timestamp = Math.round(ticks * 1e6 / 90000);
    if (!watchdog) watchdog = setTimeout(fail, 3500);
    pending.set(timestamp, now);
    decoder.decode(new EncodedVideoChunk({ type: key ? "key" : "delta", timestamp, data }));
  }

  // Do not forward compressed data to the native decoder in this mode.
  transformer.readable.pipeTo(new WritableStream({ write: decode })).catch(fail);
};

// SPS bytes after the NAL header contain profile, constraints and level.
function avcCodec(data) {
  for (let i = 2; i + 4 < data.length; i++) {
    if (data[i - 2] || data[i - 1] || data[i] !== 1 || (data[i + 1] & 31) !== 7) continue;
    return "avc1." + Array.from(data.subarray(i + 2, i + 5), b => b.toString(16).padStart(2, "0")).join("");
  }
  return null;
}
