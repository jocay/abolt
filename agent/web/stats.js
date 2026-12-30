function show(name, value, digits = 0, suffix = "") {
  const element = document.getElementById(`stat-${name}`);
  const text = Number.isFinite(value) ? value.toFixed(digits) + suffix : "—";
  if (element.textContent !== text) element.textContent = text;
}

function delta(current, previous, field) {
  const diff = current?.[field] - previous?.[field];
  return diff >= 0 ? diff : NaN;
}

function updateNetwork(report, previous) {
  let video, nominated;
  for (const entry of report?.values() ?? []) {
    if (entry.type === "inbound-rtp" && (entry.kind ?? entry.mediaType) === "video") video = entry;
    if (entry.type === "candidate-pair" && entry.nominated && entry.state === "succeeded") nominated = entry;
  }
  const transport = video && report.get(video.transportId);
  const pair = report?.get(transport?.selectedCandidatePairId) ?? nominated;
  show("rtt", pair?.currentRoundTripTime * 1000, 1, " ms");
  show("drops", video?.framesDropped);

  // Compare counters from the same RTP stream and use actual report intervals.
  if (video?.id !== previous?.id || video?.ssrc !== previous?.ssrc) previous = null;
  const diff = (name) => delta(video, previous, name);
  const seconds = diff("timestamp") / 1000 || NaN;
  const decoded = diff("framesDecoded");
  show("receive", diff("framesReceived") / seconds, 1);
  show("decode", decoded / seconds, 1);
  show("bitrate", diff("bytesReceived") * 8 / seconds / 1e6, 2);
  show("decode-time", diff("totalDecodeTime") * 1000 / decoded, 1, " ms");
  show("buffer", diff("jitterBufferDelay") * 1000 / diff("jitterBufferEmittedCount"), 1, " ms");
  // Late packets may decrease the cumulative loss counter.
  const lost = Math.max(0, video?.packetsLost - previous?.packetsLost);
  show("loss", 100 * lost / (diff("packetsReceived") + lost), 1, "%");
  return video;
}

// One sampler per visible panel and live peer. Only Android's existing status
// request supplies encoder counters. All other measurements stay in this tab.
export function startStats(peer, screen) {
  let stopped = false, timer, callback, presented, lastCount, lastTime, previous, encoder;
  let inputCount = 0, inputTime = 0, lastInput = -Infinity, lastEncoder = -Infinity;
  const sent = new WeakMap();

  function frame(now, metadata) {
    if (stopped) return;
    presented = metadata.presentedFrames;
    if (lastCount === undefined) {
      lastCount = presented;
      lastTime = now;
    }
    callback = screen.requestVideoFrameCallback(frame);
  }
  if (screen.requestVideoFrameCallback) callback = screen.requestVideoFrameCallback(frame);

  async function sample() {
    let report;
    try { report = await peer.getStats(); } catch { /* Stats may be unavailable on this browser. */ }
    if (stopped) return;
    previous = updateNetwork(report, previous);
    const now = performance.now();
    if (!screen.requestVideoFrameCallback) {
      const quality = screen.getVideoPlaybackQuality?.();
      presented = quality?.totalVideoFrames - quality?.droppedVideoFrames;
    }
    show("display", presented >= lastCount ? (presented - lastCount) * 1000 / (now - lastTime) : NaN, 1);
    lastCount = presented;
    lastTime = now;
    if (inputCount || now - lastInput > 4000) show("input", inputTime / inputCount, 1, " ms");
    inputCount = inputTime = 0;
    if (now - lastEncoder > 6000) {
      encoder = null;
      show("encode", NaN);
    }
    timer = setTimeout(sample, 1000);
  }
  void sample();

  return {
    firstFrame(ms) { show("first", ms, 0, " ms"); },
    encoder(video) {
      const elapsed = delta(video, encoder, "elapsed_ms");
      show("encode", delta(video, encoder, "frames_encoded") * 1000 / elapsed, 1);
      encoder = video;
      lastEncoder = performance.now();
    },
    sent(event) { sent.set(event, performance.now()); },
    confirmed(event) {
      if (!sent.has(event)) return;
      lastInput = performance.now();
      inputTime += lastInput - sent.get(event);
      inputCount++;
    },
    stop() {
      stopped = true;
      clearTimeout(timer);
      if (callback !== undefined) screen.cancelVideoFrameCallback?.(callback);
      for (const field of document.querySelectorAll("#stats dd")) field.textContent = "—";
    },
  };
}
