const $ = (id) => document.getElementById(id);
const screen = $("screen");
const controls = document.querySelectorAll("[data-key], [data-orient], #launch, #send");
const workspaceButtons = document.querySelectorAll("[data-ws]");
const state = {
  paired: false, suspended: document.hidden, workspace: "human", tab: "",
  generation: 0, peer: null, ref: null, abort: null, geometry: null,
  connected: false, connecting: false, frame: false, busy: false, status: null, statusFresh: false,
  retry: null, attempts: 0, blocked: false, lease: null, deadline: null,
  statusTimer: null, statusRequest: null, appsRequest: null, appsLoaded: false, gesture: null,
};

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
  };
  if (messages[message]) return messages[message];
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
  for (const button of workspaceButtons) button.setAttribute("aria-pressed", String(button.dataset.ws === state.workspace));
  for (const button of controls) button.disabled = !canControl();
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
  if (!note && !state.connected) note = state.suspended ? "画面已暂停" : "等待连接画面";
  if (!note && ws?.visible_top_activity === null) note = "当前屏没有运行中的应用，请从右侧选择并启动。";
  if (!note && !state.frame) note = "等待首帧";
  $("screen-note").textContent = note;
  $("screen-note").hidden = !note;
}

function clearGesture() {
  const gesture = state.gesture;
  state.gesture = null;
  if (gesture && screen.hasPointerCapture(gesture.pointer)) screen.releasePointerCapture(gesture.pointer);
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
  clearGesture();
  state.abort?.abort();
  state.abort = null;
  const ref = state.ref;
  state.ref = null;
  const peer = state.peer;
  state.peer = null;
  peer?.close();
  screen.srcObject = null;
  state.connected = state.connecting = state.frame = state.busy = false;
  state.geometry = null;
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

async function connect() {
  if (!state.paired || state.suspended || state.blocked) return;
  const stopped = disconnect();
  const generation = state.generation;
  const workspace = state.workspace;
  const abort = new AbortController();
  state.abort = abort;
  state.connecting = true;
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
        $("conn").textContent = "已连接 · WebRTC";
        state.attempts = 0;
        showMessage();
      } else if (["failed", "closed"].includes(peer.connectionState)) {
        retryConnection(new APIError("实时连接中断，正在重新连接。"), generation);
        return;
      } else if (peer.connectionState === "disconnected") {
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
    const answer = await api("/api/offer", { ...ref, workspace, sdp: peer.localDescription.sdp }, { signal: abort.signal });
    if (generation !== state.generation) { void release(ref); return; }
    if (!answer.geometry_id || !(answer.width > 0 && answer.height > 0)) throw new APIError("服务端返回了无效的画面尺寸");
    state.geometry = answer;
    await peer.setRemoteDescription(answer.answer);
    if (generation !== state.generation) return;
    state.deadline = setTimeout(() => retryConnection(new APIError("未收到实时画面，请确认局域网允许 UDP 41000–41015。"), generation), 15000);
    void renewLease(generation);
    updateFrame();
  } catch (error) { retryConnection(error, generation); }
  finally { if (generation === state.generation) state.connecting = false; }
}

function updateFrame() {
  state.frame = !!(state.peer && screen.srcObject && screen.readyState >= 2 && state.geometry &&
    screen.videoWidth === state.geometry.width && screen.videoHeight === state.geometry.height);
  if (state.connected && state.frame) {
    clearTimeout(state.deadline);
    state.deadline = null;
  }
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
        if (generation === state.generation && geometryID && geometryID === state.geometry?.geometry_id &&
            state.connected && (!ws?.geometry_id || ws.geometry_id !== geometryID)) {
          retryConnection(new APIError("画面尺寸已变化，正在重新连接。"), state.generation);
        } else if (previousRestriction && !state.connecting && !state.peer && !state.ref && !state.retry && !state.blocked) {
          // Defer until this status request has been retired.
          state.retry = setTimeout(() => { state.retry = null; void connect(); }, 0);
        }
      }
      render();
    } catch (error) {
      if (request.signal.aborted) return;
      state.statusFresh = false;
      clearGesture();
      if (error.status === 401) { requirePairing(); showMessage(friendly(error)); }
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

async function control(action, extra = {}) {
  if (!canControl()) return;
  const generation = state.generation;
  state.busy = true;
  clearGesture();
  render();
  try {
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
    else if (/geometry|rotated during gesture|Connect to this workspace|Stream ended/i.test(error.message)) retryConnection(error, generation);
    // Inputs are never replayed after a lost response: they may already have applied.
    showMessage(friendly(error));
  } finally {
    if (generation === state.generation) { state.busy = false; render(); }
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

screen.addEventListener("pointerdown", (event) => {
  if (!event.isPrimary) { clearGesture(); return; }
  if (event.button !== 0 || state.gesture) return;
  const start = point(event);
  if (!start) return;
  event.preventDefault();
  screen.focus({ preventScroll: true });
  state.gesture = { pointer: event.pointerId, start, x: event.clientX, y: event.clientY,
    time: performance.now(), generation: state.generation, geometry: state.geometry.geometry_id };
  screen.setPointerCapture(event.pointerId);
});
screen.addEventListener("pointerup", (event) => {
  const gesture = state.gesture;
  if (!gesture || gesture.pointer !== event.pointerId) return;
  let end = point(event, true);
  clearGesture();
  if (!end || gesture.generation !== state.generation || gesture.geometry !== state.geometry?.geometry_id) return;
  event.preventDefault();
  const elapsed = performance.now() - gesture.time;
  const moved = Math.hypot(event.clientX - gesture.x, event.clientY - gesture.y) > 5;
  if (!moved) end = gesture.start;
  const duration = !moved && elapsed < 350 ? 0 : Math.max(32, Math.min(700, Math.round(elapsed)));
  void control("gesture", { geometry_id: gesture.geometry, points: [...gesture.start, ...end, duration] });
});
screen.addEventListener("pointercancel", clearGesture);
screen.addEventListener("lostpointercapture", clearGesture);
screen.addEventListener("contextmenu", (event) => event.preventDefault());
screen.addEventListener("click", () => { if (screen.paused && screen.srcObject) void screen.play().catch(() => {}); });
screen.addEventListener("keydown", (event) => {
  if (event.isComposing || event.ctrlKey || event.metaKey || event.altKey || event.repeat) return;
  const key = { Escape: "back", Backspace: "delete", Enter: "enter" }[event.key];
  if (key && canControl()) { event.preventDefault(); void control("key", { value: key }); }
});
for (const name of ["loadeddata", "playing", "resize"]) screen.addEventListener(name, updateFrame);
window.addEventListener("resize", clearGesture);

for (const button of workspaceButtons) button.addEventListener("click", () => {
  if (state.workspace === button.dataset.ws) return;
  state.workspace = button.dataset.ws;
  try { localStorage.setItem("abolt.workspace", state.workspace); } catch { /* Storage may be disabled. */ }
  state.attempts = 0;
  state.blocked = false;
  showMessage();
  void connect();
});
document.querySelectorAll("[data-key]").forEach((button) => button.addEventListener("click", () => void control("key", { value: button.dataset.key })));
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
    const session = await api("/api/session");
    if (session.paired) await startPaired(); else render();
  } catch (error) {
    render();
    showMessage(`${friendly(error)} 连接恢复后可刷新此页。`);
  }
}
void boot();
