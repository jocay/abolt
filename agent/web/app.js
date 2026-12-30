import { startStats } from "./stats.js";

const $ = (id) => document.getElementById(id);
const screen = $("screen");
const typing = $("typing");
const controls = document.querySelectorAll("[data-key], [data-orient]");
const workspaceButtons = document.querySelectorAll("[data-ws]");
const presets = {
  default: { size: 720, fps: 30, bitrate: 2_000_000 },
  eco: { size: 540, fps: 30, bitrate: 1_500_000 },
  balanced: { size: 720, fps: 60, bitrate: 4_000_000 },
  hd: { size: 1080, fps: 60, bitrate: 8_000_000 },
};
const savedVideo = { human: loadVideo("human"), ai: loadVideo("ai") };
const state = {
  paired: false, suspended: document.hidden, workspace: "human", tab: "",
  generation: 0, peer: null, ref: null, abort: null, geometry: null,
  connected: false, connecting: false, frame: false, busy: false, status: null, statusFresh: false,
  retry: null, attempts: 0, blocked: false, lease: null, deadline: null,
  statusTimer: null, statusRequest: null, appsRequest: null, appsLoaded: false, gesture: null,
  input: null, rotating: false, composing: false, commitTimer: null,
  video: presets.default, startedAt: 0, firstFrameMs: null, stats: null,
};

function validVideo(video) {
  return [540, 720, 1080].includes(video?.size) && [30, 60].includes(video.fps) &&
    Number.isInteger(video.bitrate) && video.bitrate >= 500_000 && video.bitrate <= 12_000_000 &&
    video.bitrate % 500_000 === 0;
}

function sameVideo(a, b) {
  return a?.size === b.size && a.fps === b.fps && a.bitrate === b.bitrate;
}

function loadVideo(workspace) {
  try {
    const video = JSON.parse(localStorage.getItem(`abolt.video.${workspace}`));
    if (validVideo(video)) return { size: video.size, fps: video.fps, bitrate: video.bitrate };
  } catch { /* Storage is optional. */ }
  return presets.default;
}

function videoDraft() {
  return { size: Number($("size").value), fps: Number($("fps").value), bitrate: Math.round($("bitrate").valueAsNumber * 1e6) };
}

function updateQuality() {
  const draft = videoDraft();
  $("preset").value = Object.keys(presets).find((name) => sameVideo(draft, presets[name])) ?? "custom";
  $("apply-quality").disabled = !state.paired || state.suspended || state.busy || state.connecting ||
    !validVideo(draft) || sameVideo(draft, state.video);
}

function fillQuality(video) {
  $("size").value = video.size;
  $("fps").value = video.fps;
  $("bitrate").value = video.bitrate / 1e6;
  updateQuality();
}

function selectVideo(video, notice = "") {
  state.video = video;
  $("target").textContent = `目标 ${video.size}p · ${video.fps} FPS · ${video.bitrate / 1e6} Mbps`;
  $("quality-notice").textContent = notice;
  $("quality-notice").hidden = !notice;
  fillQuality(video);
}

function fallbackVideo(reason) {
  if (sameVideo(state.video, presets.default)) return false;
  const previous = savedVideo[state.workspace];
  const useDefault = sameVideo(previous, state.video) || sameVideo(previous, presets.default);
  selectVideo(useDefault ? presets.default : previous,
    `${reason}，已切回${useDefault ? "默认画质" : "上次可用的画质"}。可重新调整设置。`);
  void connect();
  return true;
}

function syncStats() {
  if (!$("stats").hidden && state.connected && state.geometry && !state.suspended) {
    state.stats ??= startStats(state.peer, screen);
    state.stats.firstFrame(state.firstFrameMs);
  } else if (state.stats) {
    state.stats.stop();
    state.stats = null;
  }
}

class APIError extends Error {
  constructor(message, status = 0) { super(message); this.status = status; }
}

function showMessage(message = "") {
  $("message").textContent = message;
  $("message").hidden = !message;
}

function friendly(error) {
  const message = error.message || "请求失败";
  const messages = {
    "Pair this browser first": "配对已失效，请在手机上重新执行 abolt pair。",
    "Generate a fresh pairing code on the phone": "配对码已过期或尝试次数过多，请在手机上重新生成。",
    "Incorrect pairing code": "配对码不正确。",
    "Android bridge unavailable": "Android 桥接暂时离线，恢复后会自动重连。",
    "Another tab is controlling the phone; close it first": "另一个标签页正在控制手机。关闭它后，点击重连。",
    "Stream ended; reconnect to continue": "推流已结束，正在重新连接。",
    "Invalid video settings": "画质参数超出可用范围，请重新选择。",
    "Video configuration failed": "手机无法启动当前画质，请降低分辨率或帧率。",
  };
  if (messages[message]) return messages[message];
  if (/Virtual display (resize timed out|changed during resize)/.test(message)) {
    return "虚拟屏未能切换到目标方向，请确认应用是否锁定了方向后重试。";
  }
  if (message.includes("Text exceeds")) return "输入后的内容不能超过 1000 个 UTF-16 单元。";
  if (message.includes("Unsupported key")) return "手机不支持这个按键，可尝试整段替换。";
  if (message.includes("No supported focused text field")) return "请先点选当前屏的可编辑输入框；密码框和未暴露无障碍编辑能力的输入框暂不支持。";
  if (/geometry|rotated during gesture/i.test(message)) return "画面方向已变化，正在重新连接。请在新画面出现后重新操作。";
  if (error instanceof TypeError) return "网络请求失败，请确认手机地址、HTTPS 证书和局域网连接。";
  if (error.name === "AbortError") return "请求超时，请重试。";
  return message;
}

async function api(path, body, { signal, timeout = 20000 } = {}) {
  const abort = new AbortController();
  const cancel = () => abort.abort();
  signal?.addEventListener("abort", cancel, { once: true });
  if (signal?.aborted) cancel();
  const timer = setTimeout(cancel, timeout);
  try {
    const response = await fetch(path, {
      method: body === undefined ? "GET" : "POST", credentials: "same-origin",
      headers: body === undefined ? {} : { "Content-Type": "application/json" },
      body: body === undefined ? undefined : JSON.stringify(body), signal: abort.signal,
      cache: "no-store",
    });
    const data = response.status === 204 ? null : await response.json();
    // A pre-upgrade agent could report a stream teardown as a 401. The
    // next authenticated offer still checks whether pairing really expired.
    if (response.status === 401 && data?.error === "Browser session or stream ended") {
      throw new APIError("Stream ended; reconnect to continue", 409);
    }
    if (!response.ok) throw new APIError(data?.error || `请求失败 (${response.status})`, response.status);
    return data;
  } finally {
    clearTimeout(timer);
    signal?.removeEventListener("abort", cancel);
  }
}

function randomID() {
  return Array.from(crypto.getRandomValues(new Uint8Array(16)), (b) => b.toString(16).padStart(2, "0")).join("");
}

function deviceRestriction() {
  const status = state.status;
  if (!status) return "正在读取设备状态";
  if (!status.credential_storage_unlocked) return "手机重启后等待首次本地解锁（BFU）";
  if (status.user_id !== 0) return "请在手机上切回主用户";
  if (status.keyguard_locked || status.device_locked) return "系统已锁屏，请在手机上本地解锁";
  return "";
}

function canControl() {
  return state.paired && !state.suspended && state.connected && state.geometry &&
    state.statusFresh && !deviceRestriction() && !state.busy;
}

function canPoint() {
  return canControl() && state.frame && screen.videoWidth === state.geometry.width &&
    screen.videoHeight === state.geometry.height;
}

function render() {
  $("pair").hidden = state.paired;
  $("console").hidden = !state.paired;
  updateQuality();
  syncStats();
  for (const button of workspaceButtons) button.setAttribute("aria-pressed", String(button.dataset.ws === state.workspace));
  for (const button of controls) button.disabled = !canControl();
  typing.disabled = !canPoint();
  $("send").disabled = !canPoint();
  $("launch").disabled = !canControl() || !$("app").value;
  $("refresh").disabled = !state.paired || !!state.appsRequest;
  screen.setAttribute("aria-disabled", String(!canPoint()));
  const ws = state.status?.workspaces?.[state.workspace];
  const restriction = state.statusFresh ? deviceRestriction() : "设备离线或状态读取中";
  $("device").textContent = restriction || (state.status.touch_guard?.active
    ? "设备已解锁 · 物理触控防护开启" : "设备已解锁 · 物理触控防护未开启");
  $("activity").textContent = restriction || (ws?.visible_top_activity
    ? ws.visible_top_activity : "当前屏为空栈，请启动一个应用。");
  $("resolution").textContent = state.geometry
    ? `${state.geometry.width} × ${state.geometry.height} · ${state.workspace}` : "—";
  let note = restriction;
  if (!note && state.rotating) note = "正在切换画面方向";
  if (!note && !state.connected) note = state.suspended ? "画面已暂停" : "等待连接画面";
  if (!note && ws?.visible_top_activity === null) note = "当前屏没有运行中的应用，请从右侧选择并启动。";
  if (!note && !state.frame) note = "等待首帧";
  $("screen-note").textContent = note;
  $("screen-note").hidden = !note;
}

function forgetInput() {
  const pipe = state.input;
  if (state.gesture && pipe?.channel?.readyState === "open" && !pipe.http) {
    // Best effort before pagehide/stop. Android also cancels when the video
    // socket closes, even if this last packet cannot be delivered.
    try {
      pipe.channel.send(JSON.stringify({ action: "pointer", geometry_id: state.geometry.geometry_id,
        value: "cancel", points: state.gesture.sent }));
    } catch { /* The peer may already be closed. */ }
  }
  state.input = null;
  if (pipe) {
    clearTimeout(pipe.timer);
    pipe.idle?.();
    pipe.sent.length = pipe.queue.length = 0;
  }
  clearGesture();
  resetTyping();
}

// Release only the exact stream we created, including a still-pending offer.
function release(ref, beacon = false) {
  if (!ref) return Promise.resolve();
  const body = JSON.stringify(ref);
  if (beacon && navigator.sendBeacon?.("/api/stop", new Blob([body], { type: "application/json" }))) return Promise.resolve();
  return fetch("/api/stop", {
    method: "POST", credentials: "same-origin", headers: { "Content-Type": "application/json" },
    body, keepalive: true, signal: AbortSignal.timeout(4000),
  }).catch(() => {});
}

function disconnect(beacon = false) {
  state.generation++;
  clearTimeout(state.retry);
  clearTimeout(state.lease);
  clearTimeout(state.deadline);
  state.retry = state.lease = state.deadline = null;
  forgetInput();
  state.abort?.abort();
  state.abort = null;
  const ref = state.ref;
  state.ref = null;
  const peer = state.peer;
  state.peer = null;
  peer?.close();
  screen.srcObject = null;
  state.connected = state.connecting = state.frame = state.busy = state.rotating = false;
  state.geometry = null;
  state.firstFrameMs = null;
  render();
  return release(ref, beacon);
}

function requirePairing() {
  state.paired = false;
  state.status = null;
  state.statusFresh = false;
  state.appsLoaded = false;
  state.statusRequest?.abort();
  state.appsRequest?.abort();
  clearTimeout(state.statusTimer);
  void disconnect();
  $("conn").textContent = "等待配对";
  render();
}

function retryConnection(error, generation) {
  if (generation !== state.generation) return;
  if (error.status === 401) { requirePairing(); showMessage(friendly(error)); return; }
  if (state.rotating) { void connect(); return; }
  if (error.status === 422 && fallbackVideo("当前画质无法启用")) return;
  void disconnect();
  showMessage(friendly(error));
  if (error.status === 409 && /Another tab/.test(error.message)) {
    state.blocked = true;
    $("conn").textContent = "其他标签页使用中";
    return;
  }
  if (error.status === 400 || error.status === 403 || error.status === 422 || error.fatal) {
    state.blocked = true;
    $("conn").textContent = "连接未建立";
    return;
  }
  if (!state.paired || state.suspended || (state.statusFresh && deviceRestriction())) return;
  const delay = Math.min(15000, 1000 * 2 ** Math.min(state.attempts++, 4));
  $("conn").textContent = `${delay / 1000} 秒后重连`;
  state.retry = setTimeout(() => { state.retry = null; void connect(); }, delay);
}

function gatherICE(peer, signal) {
  return new Promise((resolve, reject) => {
    const finish = (error) => {
      clearTimeout(timer);
      peer.removeEventListener("icegatheringstatechange", changed);
      signal.removeEventListener("abort", canceled);
      error ? reject(error) : resolve();
    };
    const changed = () => { if (peer.iceGatheringState === "complete") finish(); };
    const canceled = () => finish(new DOMException("连接已取消", "AbortError"));
    const timer = setTimeout(() => finish(new APIError("浏览器收集局域网连接地址超时")), 10000);
    peer.addEventListener("icegatheringstatechange", changed);
    signal.addEventListener("abort", canceled, { once: true });
    if (signal.aborted) canceled(); else changed();
  });
}

async function renewLease(generation) {
  if (generation !== state.generation || !state.ref) return;
  try {
    await api("/api/lease", state.ref, { signal: state.abort.signal, timeout: 9000 });
    if (generation === state.generation) state.lease = setTimeout(() => void renewLease(generation), 5000);
  } catch (error) { retryConnection(error, generation); }
}

// HTTPS-only signaling is a single retry. Every independent connection can
// negotiate a new DataChannel, including after a workspace or quality change.
async function connect({ httpsOnly = false } = {}) {
  if (!state.paired || state.suspended || state.blocked) return;
  const stopped = disconnect();
  const generation = state.generation;
  const workspace = state.workspace;
  const video = state.video;
  const abort = new AbortController();
  state.abort = abort;
  state.connecting = true;
  state.startedAt = performance.now();
  updateQuality();
  $("conn").textContent = "正在连接";
  try {
    await stopped;
    if (generation !== state.generation) return;
    if (!state.statusFresh) await refreshStatus();
    if (generation !== state.generation) return;
    if (!state.statusFresh) throw new APIError("Android bridge unavailable", 503);
    if (deviceRestriction()) { $("conn").textContent = "等待本地解锁"; render(); return; }
    if (!window.RTCPeerConnection) {
      const error = new APIError("当前浏览器不支持 WebRTC，请使用支持 H.264 的浏览器。");
      error.fatal = true;
      throw error;
    }
    const peer = new RTCPeerConnection({ iceServers: [] });
    state.peer = peer;
    const transceiver = peer.addTransceiver("video", { direction: "recvonly" });
    setupInput(peer, generation, httpsOnly);
    const capabilities = RTCRtpReceiver.getCapabilities?.("video");
    if (capabilities && transceiver.setCodecPreferences) {
      const h264 = capabilities.codecs.filter((codec) => codec.mimeType.toLowerCase() === "video/h264");
      if (!h264.length) {
        const error = new APIError("当前浏览器未提供 H.264 解码器，无法播放实时画面。");
        error.fatal = true;
        throw error;
      }
      transceiver.setCodecPreferences(h264);
    }
    peer.ontrack = ({ track, streams }) => {
      if (generation !== state.generation) return;
      screen.srcObject = streams[0] || new MediaStream([track]);
      screen.play().catch(() => {
        if (generation === state.generation) showMessage("浏览器暂停了自动播放，请点击画面播放。");
      });
    };
    peer.onconnectionstatechange = () => {
      if (generation !== state.generation) return;
      state.connected = peer.connectionState === "connected";
      if (state.connected) {
        displayConnection();
        showMessage();
      } else if (["failed", "closed"].includes(peer.connectionState)) {
        retryConnection(new APIError("实时连接中断，正在重新连接。"), generation);
        return;
      } else if (peer.connectionState === "disconnected") {
        if (state.gesture || state.input?.sent.length || state.rotating) {
          retryConnection(new APIError("连接已中断，未确认的操作不会重发。"), generation);
          return;
        }
        clearGesture();
        $("conn").textContent = "连接暂时中断";
        clearTimeout(state.deadline);
        state.deadline = setTimeout(() => retryConnection(new APIError("实时连接中断，正在重新连接。"), generation), 6000);
      }
      updateFrame();
    };
    const offer = await peer.createOffer();
    if (generation !== state.generation) return;
    await peer.setLocalDescription(offer);
    await gatherICE(peer, abort.signal);
    if (generation !== state.generation) return;
    const ref = { tab: state.tab, stream_id: randomID() };
    state.ref = ref;
    const answer = await api("/api/offer", { ...ref, workspace, video, sdp: peer.localDescription.sdp }, { signal: abort.signal });
    if (generation !== state.generation) { void release(ref); return; }
    if (!answer.geometry_id || !(answer.width > 0 && answer.height > 0)) throw new APIError("服务端返回了无效的画面尺寸");
    if (!sameVideo(answer.video, video) || Math.min(answer.width, answer.height) !== video.size) {
      throw new APIError("服务端返回的画质与请求不一致，请更新手机模块。", 422);
    }
    state.geometry = answer;
    await peer.setRemoteDescription(answer.answer);
    if (generation !== state.generation) return;
    state.deadline = setTimeout(() => {
      if (generation !== state.generation) return;
      if (state.connected && fallbackVideo("等待当前画质的首帧超时")) return;
      retryConnection(new APIError("未收到实时画面，请确认局域网允许 UDP 41000–41015。"), generation);
    }, 15000);
    void renewLease(generation);
    updateFrame();
  } catch (error) {
    if (generation !== state.generation) return;
    const negotiationFailed = error.name === "OperationError" || error.name === "RTCError";
    if (state.geometry && negotiationFailed && fallbackVideo("浏览器无法协商当前画质")) return;
    if (state.input?.channel && (error.status === 400 || negotiationFailed)) {
      // Some implementations cannot negotiate SCTP alongside the video track.
      // Retry signaling once without it, before any controls have been sent.
      void connect({ httpsOnly: true });
      return;
    }
    retryConnection(error, generation);
  } finally {
    if (generation === state.generation) {
      state.connecting = false;
      updateQuality();
    }
  }
}

function updateFrame() {
  state.frame = !!(state.peer && screen.srcObject && screen.readyState >= 2 && state.geometry &&
    screen.videoWidth === state.geometry.width && screen.videoHeight === state.geometry.height);
  if (state.connected && state.frame) {
    clearTimeout(state.deadline);
    state.deadline = null;
    if (state.firstFrameMs === null) {
      state.attempts = 0;
      state.firstFrameMs = performance.now() - state.startedAt;
      // Save only a working stream, never the draft or an accepted SDP alone.
      if (!sameVideo(state.video, savedVideo[state.workspace])) {
        savedVideo[state.workspace] = state.video;
        try { localStorage.setItem(`abolt.video.${state.workspace}`, JSON.stringify(state.video)); }
        catch { /* Keep the in-memory preference if storage is disabled. */ }
      }
    }
  } else clearGesture();
  render();
}

// A single in-flight status read avoids an old response overwriting newer geometry.
async function refreshStatus() {
  if (!state.paired || state.suspended) return;
  if (state.statusRequest) return state.statusRequest.promise;
  clearTimeout(state.statusTimer);
  const request = new AbortController();
  const generation = state.generation;
  const geometryID = state.geometry?.geometry_id;
  state.statusRequest = request;
  request.promise = (async () => {
    try {
      const previousRestriction = deviceRestriction();
      const status = await api("/api/status", undefined, { signal: request.signal });
      if (request.signal.aborted || !state.paired) return;
      state.status = status;
      state.statusFresh = true;
      if (deviceRestriction()) {
        if (state.ref || state.peer) void disconnect();
        $("conn").textContent = "等待本地解锁";
      } else {
        if (!state.appsLoaded) void refreshApps();
        const ws = status.workspaces?.[state.workspace];
        if (generation === state.generation && geometryID && ws?.geometry_id === geometryID) {
          state.stats?.encoder(ws.video);
        }
        if (generation === state.generation && geometryID && geometryID === state.geometry?.geometry_id &&
            state.connected && (!ws?.geometry_id || ws.geometry_id !== geometryID)) {
          void connect();
        } else if (previousRestriction && !state.connecting && !state.peer && !state.ref && !state.retry && !state.blocked) {
          // Defer until this status request has been retired.
          state.retry = setTimeout(() => { state.retry = null; void connect(); }, 0);
        }
      }
      render();
    } catch (error) {
      if (request.signal.aborted || (generation !== state.generation && error.status !== 401)) return;
      state.statusFresh = false;
      clearGesture();
      if (error.status === 401) { requirePairing(); showMessage(friendly(error)); }
      else if (state.input?.sent.length) retryConnection(error, state.generation);
      else { $("device").textContent = "设备离线或桥接不可用"; render(); }
    } finally {
      if (state.statusRequest === request) {
        state.statusRequest = null;
        if (state.paired && !state.suspended) state.statusTimer = setTimeout(() => void refreshStatus(), 2500);
      }
    }
  })();
  return request.promise;
}

async function refreshApps() {
  if (!state.paired || state.appsRequest) return;
  const request = new AbortController();
  state.appsRequest = request;
  render();
  try {
    const result = await api("/api/apps", undefined, { signal: request.signal });
    if (request.signal.aborted || !state.paired) return;
    const selected = $("app").value;
    const options = result.apps.map((app) => new Option(`${app.label} · ${app.component.split("/")[0]}`, app.component));
    $("app").replaceChildren(...(options.length ? options : [new Option("没有可启动的应用", "")]));
    if (options.some((option) => option.value === selected)) $("app").value = selected;
    $("app").disabled = !options.length;
    state.appsLoaded = true;
  } catch (error) {
    if (request.signal.aborted) return;
    if (error.status === 401) requirePairing();
    showMessage(friendly(error));
  } finally {
    if (state.appsRequest === request) state.appsRequest = null;
    render();
  }
}

function displayConnection() {
  $("conn").textContent = state.input?.channel?.readyState === "open"
    ? "已连接 · WebRTC" : "已连接 · WebRTC 视频 / HTTPS 操作";
}

// Keep only a few events in flight, so a slow phone cannot build up seconds of
// delayed motion. Replies arrive in order. Never resend an unconfirmed input.
function setupInput(peer, generation, httpsOnly) {
  const pipe = { generation, queue: [], sent: [], channel: null, opened: false, http: false, timer: null, idle: null };
  state.input = pipe;
  if (httpsOnly) return;
  let channel;
  try { channel = peer.createDataChannel("abolt.input", { ordered: true }); }
  catch { return; } // pumpInput can use HTTPS for this peer.
  pipe.channel = channel;
  channel.onopen = () => {
    if (pipe !== state.input) return;
    pipe.opened = true;
    if (state.connected && !state.rotating) displayConnection();
    pumpInput(pipe);
  };
  channel.onmessage = ({ data }) => {
    if (pipe !== state.input || pipe.http || !pipe.sent.length) return;
    acknowledge(pipe, data === "ok" ? null : new APIError(String(data), 409));
  };
  channel.onclose = () => {
    if (pipe !== state.input) return;
    if (!pipe.opened && (pipe.http || !pipe.sent.length)) {
      // No unacknowledged input on SCTP. Preserve working video and let
      // signaling handle any simultaneous SDP failure before choosing a retry.
      if (state.connected && !state.rotating) displayConnection();
      pumpInput(pipe);
      return;
    }
    retryConnection(new APIError("输入通道已关闭，正在重新连接。"), generation);
  };
}

function inputTimeout(pipe) {
  clearTimeout(pipe.timer);
  if (pipe.sent.length) {
    pipe.timer = setTimeout(() => {
      retryConnection(new APIError("手机未确认输入，正在重连。未确认的操作不会重发。"), pipe.generation);
    }, 5000);
  }
}

function acknowledge(pipe, error) {
  if (state.input !== pipe) return;
  const event = pipe.sent.shift();
  if (!error) state.stats?.confirmed(event);
  pipe.http = false;
  inputTimeout(pipe);
  if (error) {
    if (event.action === "pointer" || error.status !== 409 ||
        /geometry|Connect to this workspace|Stream ended|bridge unavailable|locally unlocked/i.test(error.message)) {
      retryConnection(error, pipe.generation);
      return;
    }
    showMessage(friendly(error));
  } else if ((event.action === "pointer" && event.value === "up") ||
             (event.action === "key" && (event.value === "back" || event.value === "enter"))) {
    // Refresh the activity after navigation, not on every move or keystroke.
    if (!state.statusRequest) {
      clearTimeout(state.statusTimer);
      state.statusTimer = setTimeout(() => void refreshStatus(), 250);
    }
  }
  pumpInput(pipe);
}

function pumpInput(pipe) {
  if (pipe !== state.input || pipe.http) return;
  while (pipe.queue.length && pipe.sent.length < 6) {
    const useChannel = pipe.channel?.readyState === "open";
    if (!useChannel && pipe.sent.length) return;
    const event = pipe.queue.shift();
    pipe.sent.push(event);
    state.stats?.sent(event);
    if (pipe.sent.length === 1) inputTimeout(pipe);
    if (useChannel) {
      try { pipe.channel.send(JSON.stringify(event)); }
      catch { retryConnection(new APIError("发送输入失败，正在重新连接。"), pipe.generation); return; }
    } else {
      // Keep HTTPS strictly serial, including when the channel opens mid-request.
      pipe.http = true;
      api("/api/control", { ...state.ref, workspace: state.workspace, ...event },
        { signal: state.abort.signal, timeout: 4500 }).then(
        () => acknowledge(pipe, null), (error) => acknowledge(pipe, error));
      return;
    }
  }
  if (!pipe.sent.length && !pipe.queue.length) {
    pipe.idle?.();
    pipe.idle = null;
  }
}

function sendInput(action, fields) {
  const pipe = state.input;
  if (!pipe || !state.geometry || !state.connected) return;
  const event = { action, geometry_id: state.geometry.geometry_id, ...fields };
  const tail = pipe.queue.at(-1);
  if (tail?.action === action && action === "pointer" && tail.value === "move" && event.value === "move") {
    tail.points = event.points;
    return;
  }
  if (tail?.action === action && action === "scroll") {
    for (const axis of [2, 3]) event.points[axis] = clampScroll(tail.points[axis] + event.points[axis]);
    tail.points = event.points;
    return;
  }
  if (pipe.queue.length >= 64) {
    retryConnection(new APIError("输入积压，已停止本次操作并重新连接。"), pipe.generation);
    return;
  }
  pipe.queue.push(event);
  pumpInput(pipe);
}

async function control(action, extra = {}) {
  if (!canControl()) return;
  if (action === "orient" &&
      (state.geometry.width > state.geometry.height) === (extra.value === "landscape")) return;
  const generation = state.generation;
  const pipe = state.input;
  state.busy = true;
  clearGesture();
  resetTyping();
  render();
  try {
    if (pipe && (pipe.sent.length || pipe.queue.length)) {
      await new Promise((resolve) => { pipe.idle = resolve; });
    }
    if (generation !== state.generation || !state.connected || !state.statusFresh || deviceRestriction()) return;
    if (action === "orient") {
      state.rotating = true;
      $("conn").textContent = "正在切换方向";
      render();
    }
    await api("/api/control", {
      ...state.ref, workspace: state.workspace, action, ...extra,
    }, { signal: state.abort.signal });
    if (generation !== state.generation) return;
    showMessage();
    if (action === "orient") { void connect(); return; }
    void refreshStatus();
  } catch (error) {
    if (generation !== state.generation) return;
    if (error.status === 401) requirePairing();
    else if (/geometry|rotated during gesture|Connect to this workspace|Stream ended/i.test(error.message)) {
      retryConnection(error, generation);
      return;
    } else if (state.rotating && (!error.status || error.status >= 500)) {
      // The orientation may have applied even when the response was lost.
      void connect();
      return;
    }
    // Inputs are never replayed after a lost response: they may already have applied.
    showMessage(friendly(error));
  } finally {
    if (generation === state.generation) {
      if (state.rotating) displayConnection();
      state.rotating = state.busy = false;
      render();
    }
  }
}

// object-fit: contain leaves letterboxes. Map only the visible picture to the
// logical pixels from the current stream; Android already rotates this picture.
function point(event, clamp = false) {
  if (!canPoint()) return null;
  const rect = screen.getBoundingClientRect();
  const { width, height } = state.geometry;
  const scale = Math.min(rect.width / width, rect.height / height);
  if (!(scale > 0)) return null;
  const x = (event.clientX - rect.left - (rect.width - width * scale) / 2) / scale;
  const y = (event.clientY - rect.top - (rect.height - height * scale) / 2) / scale;
  if (!clamp && (x < 0 || y < 0 || x >= width || y >= height)) return null;
  return [Math.max(0, Math.min(width - 1, Math.floor(x))), Math.max(0, Math.min(height - 1, Math.floor(y)))];
}

function movePointer(gesture, xy) {
  if (state.gesture !== gesture) return;
  gesture.sent = xy;
  sendInput("pointer", { value: "move", points: xy });
}

function finishGesture(end) {
  const gesture = state.gesture;
  if (!gesture) return;
  state.gesture = null;
  cancelAnimationFrame(gesture.raf);
  clearInterval(gesture.hold);
  if (screen.hasPointerCapture(gesture.pointer)) screen.releasePointerCapture(gesture.pointer);
  if (gesture.pipe !== state.input) return;
  if (end && (gesture.sent[0] !== end[0] || gesture.sent[1] !== end[1])) {
    // Even a flick that finishes within one animation frame needs a MOVE.
    sendInput("pointer", { value: "move", points: end });
  }
  sendInput("pointer", { value: end ? "up" : "cancel", points: end || gesture.sent });
}

function clearGesture() { finishGesture(null); }

screen.addEventListener("pointerdown", (event) => {
  if (!event.isPrimary) { clearGesture(); return; }
  if (state.gesture || (event.button !== 0 && event.button !== 2)) return;
  const start = point(event);
  if (!start) return;
  event.preventDefault();
  if (event.button === 2) {
    sendInput("key", { value: "back" });
    return;
  }
  // A real input lets desktop IMEs compose locally. Touching the video on a
  // phone must not summon a second on-screen keyboard.
  (event.pointerType === "mouse" ? typing : screen).focus({ preventScroll: true });
  screen.setPointerCapture(event.pointerId);
  const gesture = { pointer: event.pointerId, pipe: state.input, latest: start, sent: start, raf: null };
  state.gesture = gesture;
  gesture.hold = setInterval(() => movePointer(gesture, gesture.latest), 1200);
  sendInput("pointer", { value: "down", points: start });
});
screen.addEventListener("pointermove", (event) => {
  const gesture = state.gesture;
  if (!gesture || gesture.pointer !== event.pointerId) return;
  const xy = point(event, true);
  if (!xy || (event.pointerType === "mouse" && !(event.buttons & 1))) { clearGesture(); return; }
  event.preventDefault();
  gesture.latest = xy;
  if (gesture.raf === null) gesture.raf = requestAnimationFrame(() => {
    gesture.raf = null;
    movePointer(gesture, gesture.latest);
  });
});
screen.addEventListener("pointerup", (event) => {
  if (state.gesture?.pointer !== event.pointerId) return;
  event.preventDefault();
  finishGesture(point(event, true));
});
for (const name of ["pointercancel", "lostpointercapture"]) screen.addEventListener(name, (event) => {
  if (state.gesture?.pointer === event.pointerId) clearGesture();
});
screen.addEventListener("contextmenu", (event) => event.preventDefault());
screen.addEventListener("click", () => { if (screen.paused && screen.srcObject) void screen.play().catch(() => {}); });

function clampScroll(delta) { return Math.max(-8000, Math.min(8000, Math.round(delta))); }
screen.addEventListener("wheel", (event) => {
  if (event.ctrlKey || event.metaKey || state.gesture) return;
  const xy = point(event);
  if (!xy) return;
  event.preventDefault();
  // Thousandths of a mouse notch. Android's positive Y scrolls upwards.
  const scale = event.deltaMode === 1 ? 1000 / 3 : event.deltaMode === 2 ? 6000 : 10;
  let dx = event.deltaX, dy = event.deltaY;
  if (event.shiftKey && !dx) { dx = dy; dy = 0; }
  const horizontal = clampScroll(dx * scale), vertical = clampScroll(-dy * scale);
  if (horizontal || vertical) sendInput("scroll", { points: [...xy, horizontal, vertical] });
}, { passive: false });

const keys = new Map(Object.entries({
  Escape: "back", Backspace: "delete", Delete: "forward-delete", Enter: "enter", Tab: "tab",
  ArrowUp: "up", ArrowDown: "down", ArrowLeft: "left", ArrowRight: "right",
  Home: "home", End: "end", PageUp: "page-up", PageDown: "page-down",
}));

function insertText(value) {
  if (!value || !canPoint()) return;
  if (value.length > 1000) { showMessage("一次最多输入 1000 个 UTF-16 单元。"); return; }
  sendInput("insert", { value });
}

function keyboardInput(event) {
  if (!canPoint() || event.isComposing || state.composing || event.keyCode === 229 || event.altKey) return;
  const ctrl = event.ctrlKey || event.metaKey;
  let value = keys.get(event.key);
  let modifiers = (event.shiftKey ? 1 : 0) | (ctrl ? 2 : 0);
  if (ctrl) {
    if (!value && /^[acxyz]$/i.test(event.key)) value = event.key.toLowerCase();
    // Keep browser shortcuts including Ctrl+V (handled by the paste event).
    else if (!["left", "right", "up", "down", "home", "end", "delete", "forward-delete"].includes(value)) return;
  } else if (!value) {
    // The editing element delivers printable characters through input, so
    // composition candidates and dead keys are never sent as extra keystrokes.
    if (event.currentTarget === typing || [...event.key].length !== 1) return;
    if (!/^[ -~]$/.test(event.key)) { event.preventDefault(); insertText(event.key); return; }
    value = event.key;
    modifiers = 0;
  }
  event.preventDefault();
  if (value === "back" && event.repeat) return;
  sendInput("key", { value, modifiers: value === "back" ? 0 : modifiers });
}

function resetTyping() {
  clearTimeout(state.commitTimer);
  state.composing = false;
  typing.value = "";
}

function commitTyping() {
  if (state.composing) return;
  const value = typing.value;
  typing.value = "";
  if (!canPoint() || document.activeElement !== typing) return;
  if (/^[ -~]$/.test(value)) sendInput("key", { value });
  else insertText(value);
}

for (const target of [screen, typing]) {
  target.addEventListener("keydown", keyboardInput);
  target.addEventListener("paste", (event) => {
    if (!canPoint() || state.composing) return;
    event.preventDefault();
    insertText(event.clipboardData?.getData("text/plain"));
  });
}
typing.addEventListener("compositionstart", () => { state.composing = true; });
typing.addEventListener("compositionend", () => {
  state.composing = false;
  // Some IMEs finish with another input event and some do not. Consume the
  // field once after the commit, regardless of the browser's event ordering.
  state.commitTimer = setTimeout(commitTyping, 0);
});
typing.addEventListener("input", (event) => { if (!event.isComposing) commitTyping(); });
typing.addEventListener("blur", resetTyping);
for (const name of ["loadeddata", "playing", "resize"]) screen.addEventListener(name, updateFrame);
window.addEventListener("resize", clearGesture);
window.addEventListener("blur", () => { clearGesture(); resetTyping(); });

for (const name of ["quality", "stats"]) {
  const button = $(`${name}-toggle`);
  button.addEventListener("click", () => {
    $(name).hidden = !$(name).hidden;
    button.setAttribute("aria-expanded", String(!$(name).hidden));
    syncStats();
  });
}
$("preset").addEventListener("change", () => {
  const preset = presets[$("preset").value];
  if (preset) fillQuality(preset);
});
for (const name of ["size", "fps", "bitrate"]) $(name).addEventListener("input", updateQuality);
$("quality").addEventListener("submit", async (event) => {
  event.preventDefault();
  const video = videoDraft();
  if ($("apply-quality").disabled || !validVideo(video) || sameVideo(video, state.video)) return;
  const generation = state.generation;
  const pipe = state.input;
  state.busy = true;
  clearGesture();
  resetTyping();
  render();
  if (pipe && (pipe.sent.length || pipe.queue.length)) {
    await new Promise((resolve) => { pipe.idle = resolve; });
  }
  if (generation !== state.generation) return;
  state.busy = false;
  state.blocked = false;
  state.attempts = 0;
  selectVideo(video);
  showMessage();
  void connect();
});

for (const button of workspaceButtons) button.addEventListener("click", () => {
  if (state.workspace === button.dataset.ws) return;
  state.workspace = button.dataset.ws;
  selectVideo(savedVideo[state.workspace]);
  try { localStorage.setItem("abolt.workspace", state.workspace); } catch { /* Storage may be disabled. */ }
  state.attempts = 0;
  state.blocked = false;
  showMessage();
  void connect();
});
document.querySelectorAll("[data-key]").forEach((button) => button.addEventListener("click", () => {
  if (canControl()) sendInput("key", { value: button.dataset.key });
}));
document.querySelectorAll("[data-orient]").forEach((button) => button.addEventListener("click", () => void control("orient", { value: button.dataset.orient })));
$("launch").addEventListener("click", () => void control("launch", { value: $("app").value }));
$("send").addEventListener("click", () => void control("text", { value: $("text").value }));
$("app").addEventListener("change", render);
$("refresh").addEventListener("click", () => void refreshApps());
$("reconnect").addEventListener("click", () => {
  state.blocked = false;
  state.attempts = 0;
  showMessage();
  void connect();
  void refreshApps();
});

async function startPaired() {
  state.paired = true;
  state.blocked = false;
  state.attempts = 0;
  render();
  await refreshStatus();
  if (!state.paired || state.suspended) return;
  if (state.statusFresh && !deviceRestriction() && !state.appsLoaded) void refreshApps();
  void connect();
}

$("pair-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const button = event.submitter || $("pair-form").querySelector("button");
  button.disabled = true;
  showMessage();
  try {
    await api("/api/pair", { code: $("code").value.trim() });
    $("code").value = "";
    await startPaired();
  } catch (error) { showMessage(friendly(error)); }
  finally { button.disabled = false; }
});

function suspend() {
  state.suspended = true;
  state.statusFresh = false;
  state.statusRequest?.abort();
  clearTimeout(state.statusTimer);
  void disconnect(true);
  $("conn").textContent = "画面已暂停";
}

function resume() {
  if (document.hidden || !state.suspended) return;
  state.suspended = false;
  if (state.paired) {
    void refreshStatus().then(() => { if (!state.peer && !state.ref && !state.retry) void connect(); });
  }
}
document.addEventListener("visibilitychange", () => { document.hidden ? suspend() : resume(); });
window.addEventListener("pagehide", suspend);
window.addEventListener("pageshow", resume);
window.addEventListener("online", () => { if (state.paired && !state.suspended && !state.blocked) void connect(); });

async function boot() {
  try {
    if (!window.isSecureContext || !window.crypto?.getRandomValues) throw new APIError("请使用手机输出的 HTTPS 地址访问，并核对、信任其证书。");
    state.tab = randomID();
    try { if (localStorage.getItem("abolt.workspace") === "ai") state.workspace = "ai"; } catch { /* Optional preference. */ }
    selectVideo(savedVideo[state.workspace]);
    const session = await api("/api/session");
    if (session.paired) await startPaired(); else render();
  } catch (error) {
    render();
    showMessage(`${friendly(error)} 连接恢复后可刷新此页。`);
  }
}
void boot();
