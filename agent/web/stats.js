const encoderTimeoutMs = 6000;

function show(name, value, digits = 0, suffix = "") {
  const element = document.getElementById(`stat-${name}`);
  const text = Number.isFinite(value) ? value.toFixed(digits) + suffix : "—";
  if (element.textContent !== text) element.textContent = text;
}

function delta(current, previous, field) {
  if (!Number.isFinite(current?.[field]) || !Number.isFinite(previous?.[field])) return NaN;
  const diff = current[field] - previous[field];
  return diff >= 0 ? diff : NaN;
}

function updateNetwork(report, previous, decoder) {
  let video, nominated;
  for (const entry of report?.values() ?? []) {
    if (entry.type === "inbound-rtp" && (entry.kind ?? entry.mediaType) === "video") video = entry;
    if (entry.type === "candidate-pair" && entry.nominated && entry.state === "succeeded") nominated = entry;
  }
  const transport = video && report.get(video.transportId);
  const pair = report?.get(transport?.selectedCandidatePairId) ?? nominated;
  show("rtt", pair?.currentRoundTripTime * 1000, 1, " ms");

  // Compare counters from the same RTP stream and use actual report intervals.
  if (video?.id !== previous?.id || video?.ssrc !== previous?.ssrc) previous = null;
  const diff = (name) => delta(video, previous, name);
  const seconds = diff("timestamp") / 1000 || NaN;
  show("receive", diff("framesReceived") / seconds, 1);
  show("bitrate", diff("bytesReceived") * 8 / seconds / 1e6, 2);
  if (!decoder) {
    const decoded = diff("framesDecoded");
    show("drops", video?.framesDropped);
    show("decode", decoded / seconds, 1);
    show("decode-time", diff("totalDecodeTime") * 1000 / decoded, 1, " ms");
  }
  show("buffer", diff("jitterBufferDelay") * 1000 / diff("jitterBufferEmittedCount"), 1, " ms");
  // A missing counter breaks the interval. Never count the whole cumulative
  // total as new losses when reporting resumes. Late arrivals can lower it.
  const lost = Number.isFinite(video?.packetsLost) && Number.isFinite(previous?.packetsLost)
    ? Math.max(0, video.packetsLost - previous.packetsLost) : NaN;
  show("loss", 100 * lost / (diff("packetsReceived") + lost), 1, "%");
  return video;
}

function showEncoderCounters(video) {
  show("queue-wait", video?.queue_wait_us / 1000, 1, " ms");
  show("socket", video?.socket_write_us / 1000, 1, " ms");
  show("idr-recovery", video?.idr_recovery_ms, 0, " ms");
  show("queue-drops", video?.queue_drops);
  show("queue-depth", video?.queue_depth);
  show("queue-capacity", video?.queue_capacity);
  show("queue-peak", video?.queue_peak);
  show("queue-overflows", video?.queue_overflows);
  show("sync-requests", video?.sync_frame_requests);
  show("keyframes", video?.keyframes_encoded);
}

// One sampler per visible panel and live peer. Only Android's existing status
// request supplies encoder counters. All other measurements stay in this tab.
export function startStats(peer, screen, decoder) {
  let stopped = false, timer, callback, presented, lastCount, lastTime, previous, encoder;
  let lastDecoded;
  const acks = [], history = [];
  const chart = document.getElementById("latency-chart");
  const ctx = chart.getContext("2d");
  const row = () => {
    // Only numeric performance counters leave the tab on explicit export.
    const stats = { at: Date.now() };
    for (const item of document.querySelectorAll("#stats dd")) {
      const value = Number.parseFloat(item.textContent);
      if (Number.isFinite(value)) stats[item.id.slice(5)] = value;
    }
    history.push(stats);
    while (history.length && stats.at - history[0].at >= 60000) history.shift();
    if (!ctx) return;
    const range = Math.max(20, ...history.map(entry => entry.input || 0));
    ctx.clearRect(0, 0, chart.width, chart.height);
    ctx.fillStyle = "#b4eb96";
    for (const entry of history) {
      if (entry.input == null) continue;
      const x = (entry.at - stats.at + 60000) * (chart.width - 9) / 60000;
      const h = Math.max(1, entry.input / range * (chart.height - 3));
      ctx.fillRect(x, chart.height - h, 8, h);
    }
  };
  let inputCount = 0, inputTime = 0, lastInput = -Infinity, lastEncoder = -Infinity;
  let renderDelaySum = 0, renderDelayCount = 0, lastRender = -Infinity;
  const sent = new WeakMap();

  function frame(now, metadata) {
    if (stopped) return;
    presented = metadata.presentedFrames;
    if (Number.isFinite(metadata.receiveTime) && Number.isFinite(metadata.presentationTime)) {
      const delay = metadata.presentationTime - metadata.receiveTime;
      if (delay >= 0 && delay <= 5000) {
        renderDelaySum += delay;
        renderDelayCount++;
        lastRender = now;
      }
    }
    if (lastCount === undefined) {
      lastCount = presented;
      lastTime = now;
    }
    callback = screen.requestVideoFrameCallback(frame);
  }
  if (!decoder && screen.requestVideoFrameCallback) callback = screen.requestVideoFrameCallback(frame);

  async function sample() {
    let report;
    try { report = await peer.getStats(); } catch { /* Stats may be unavailable on this browser. */ }
    if (stopped) return;
    previous = updateNetwork(report, previous, decoder);
    const now = performance.now();
    if (decoder) {
      decoder.worker.postMessage("counters");
    } else {
      if (!screen.requestVideoFrameCallback) {
        const quality = screen.getVideoPlaybackQuality?.();
        presented = quality?.totalVideoFrames - quality?.droppedVideoFrames;
      }
      show("display", presented >= lastCount ? (presented - lastCount) * 1000 / (now - lastTime) : NaN, 1);
      if (renderDelayCount) {
        show("render-delay", renderDelaySum / renderDelayCount, 1, " ms");
        renderDelaySum = renderDelayCount = 0;
      } else if (now - lastRender > 4000) {
        show("render-delay", NaN);
      }
      lastCount = presented;
      lastTime = now;
    }
    if (inputCount || now - lastInput > 4000) show("input", inputTime / inputCount, 1, " ms");
    const sorted = acks.filter(a => now - a.at < 60000).map(a => a.ms).sort((a, b) => a - b);
    for (const q of [50, 95, 99]) {
      show("ack" + q, sorted[Math.ceil(q * sorted.length / 100) - 1], 1, " ms");
    }
    inputCount = inputTime = 0;
    if (Number.isFinite(lastEncoder) && now - lastEncoder > encoderTimeoutMs) {
      // Keep the timestamp to reject further duplicates of this stale sample.
      lastEncoder = -Infinity;
      show("encode", NaN);
      showEncoderCounters(null);
    }
    row();
    timer = setTimeout(sample, 1000);
  }
  void sample();

  return {
    firstFrame(ms) { show("first", ms, 0, " ms"); },
    decoded(counters, at) {
      if (stopped || !decoder) return;
      const seconds = (at - lastTime) / 1000;
      const count = delta(counters, lastDecoded, "decoded");
      const drawn = delta(counters, lastDecoded, "drawn");
      show("display", drawn / seconds, 1);
      show("decode", count / seconds, 1);
      show("decode-time", delta(counters, lastDecoded, "decodeMs") / count, 1, " ms");
      show("render-delay", delta(counters, lastDecoded, "renderMs") / drawn, 1, " ms");
      show("drops", counters.drops);
      lastDecoded = counters;
      lastTime = at;
    },
    download() {
      const link = document.createElement("a");
      const blob = new Blob([JSON.stringify({ unit: "ms, fps, Mbps, %, counts", samples: history }, null, 2)], {type: "application/json"});
      link.href = URL.createObjectURL(blob);
      link.download = "abolt-stats-" + Date.now() + ".json";
      link.click();
      setTimeout(() => URL.revokeObjectURL(link.href), 1000);
    },
    encoder(video, transport) {
      show("bridge-queue-p95", transport?.bridge_queue?.p95_us / 1000, 2, " ms");
      show("packetize", transport?.packetize?.p95_us / 1000, 2, " ms");
      show("send", transport?.send?.p95_us / 1000, 2, " ms");
      show("input-queue", transport?.input_queue?.p95_us / 1000, 2, " ms");
      show("server-first", transport?.connect_first_frame_ms, 0, " ms");
      show("rtp-gap", transport?.rtp_max_gap_ms, 0, " ms");
      if (!Number.isFinite(video?.elapsed_ms) || !Number.isFinite(video?.frames_encoded) ||
          video.elapsed_ms < 0 || video.frames_encoded < 0 || video.elapsed_ms === encoder?.elapsed_ms) return;
      const now = performance.now();
      const elapsed = delta(video, encoder, "elapsed_ms");
      const frames = delta(video, encoder, "frames_encoded");
      // Rebase after a restart or long status gap. A repeated timestamp must
      // neither overwrite the baseline nor extend the freshness deadline.
      show("encode", elapsed > 0 && now - lastEncoder <= encoderTimeoutMs ? frames * 1000 / elapsed : NaN, 1);
      showEncoderCounters(video);
      encoder = video;
      lastEncoder = now;
    },
    sent(event) { sent.set(event, performance.now()); },
    confirmed(event) {
      if (!sent.has(event)) return;
      lastInput = performance.now();
      const ms = lastInput - sent.get(event);
      inputTime += ms;
      acks.push({ at: lastInput, ms });
      if (acks.length > 2048) acks.splice(0, 256);
      inputCount++;
    },
    stop() {
      stopped = true;
      ctx?.clearRect(0, 0, chart.width, chart.height);
      clearTimeout(timer);
      if (callback !== undefined) screen.cancelVideoFrameCallback?.(callback);
      for (const field of document.querySelectorAll("#stats dd")) field.textContent = "—";
    },
  };
}
