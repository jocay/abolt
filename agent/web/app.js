import { startStats } from "./stats.js";

const $ = (id) => document.getElementById(id);
const viewer = $("viewer");
const viewerBar = $("viewer-bar");
const screen = $("screen");
const typing = $("typing");
const controls = document.querySelectorAll("[data-key], [data-orient]");
const workspaceButtons = document.querySelectorAll("[data-ws]");
const toolTabs = document.querySelectorAll("[data-tool-tab]");
const screenLayout = document.querySelector("#console .layout");
const streamConnection = document.querySelector("#console .connection");
const bitrateTable = {
  540:  { 30: 1_500_000,  60: 2_500_000,  90: 3_500_000,  120: 4_500_000 },
  720:  { 30: 2_000_000,  60: 4_000_000,  90: 6_000_000,  120: 8_000_000 },
  1080: { 30: 5_000_000,  60: 8_000_000,  90: 12_000_000, 120: 15_000_000 },
  1440: { 30: 10_000_000, 60: 16_000_000, 90: 22_000_000, 120: 28_000_000 },
};
const presets = {
  default: { size: 720, fps: 30, bitrate: 2_000_000, autoBitrate: true },
  eco: { size: 540, fps: 30, bitrate: 1_500_000, autoBitrate: true },
  balanced: { size: 720, fps: 60, bitrate: 4_000_000, autoBitrate: true },
  hd: { size: 1080, fps: 60, bitrate: 8_000_000, autoBitrate: true },
  smooth: { size: 1080, fps: 120, bitrate: 15_000_000, autoBitrate: true },
  uhd: { size: 1440, fps: 60, bitrate: 16_000_000, autoBitrate: true },
};
const profilesKey = "abolt.quality.profiles.v1";
const maxProfiles = 12;
let profiles = loadProfiles();
const savedVideo = { human: loadVideo("human"), ai: loadVideo("ai") };
const canDecode = !!(window.RTCRtpScriptTransform && window.RTCRtpReceiver &&
  "transform" in RTCRtpReceiver.prototype && window.Worker && window.VideoDecoder &&
  window.EncodedVideoChunk && HTMLCanvasElement.prototype.transferControlToOffscreen);
const canWSVideo = !!(window.WebSocket && window.Worker && window.VideoDecoder &&
  window.EncodedVideoChunk && HTMLCanvasElement.prototype.transferControlToOffscreen);
const canWSAudio = !!(window.AudioDecoder && window.EncodedAudioChunk);
if (!canDecode) {
  $("renderer").querySelector('[value="webcodecs"]').disabled = true;
  $("render-hint").textContent = "WebRTC 仅支持原生播放。WebSocket 使用独立线程解码和固定码率。";
}
if (!canWSVideo) {
  $("transport").querySelector('[value="ws"]').disabled = true;
  $("render-hint").textContent = "当前浏览器缺少 WebSocket、WebCodecs 或离屏画布支持，仅可使用 WebRTC，无法自动切换到 TCP。";
}
const savedModes = { human: loadMode("human"), ai: loadMode("ai") };
const state = {
  paired: false, suspended: document.hidden, view: "screen", workspace: "human", tab: "",
  fullscreen: false, fsCollapsed: false,
  generation: 0, peer: null, socket: null, ref: null, abort: null, geometry: null,
  audioDesired: false, audioCtx: null, audioPlayer: null, audioError: "",
  streamReadOnly: false, watchFallback: false,
  connected: false, connecting: false, frame: false, busy: false, status: null, statusFresh: false, statusError: null,
  retry: null, attempts: 0, blocked: false, lease: null, deadline: null,
  firstDeadline: null, waitingForApp: false,
  statusTimer: null, statusRequest: null, appsRequest: null, appsLoaded: false, gesture: null,
  toolTab: "control", tasks: [], tasksLoaded: false, tasksRequest: null, taskBusy: false,
  clipboardBusy: false, filesRequest: null, fileBusy: false, upload: null,
  notificationsRequest: null, notificationsLoaded: false,
  scripts: [], nextRuns: {}, selectedScriptName: "", scriptsLoaded: false, scriptsRequest: null,
  recording: null, recordDraft: null,
  scriptRuns: [], selectedRunId: "", scriptRunsRequest: null, scriptRunsTimer: null,
  scriptEditorOpen: false, scriptSaving: false, scriptStopping: false, scriptSubmitting: false, scriptDeleting: false,
  input: null, rotating: false, composing: false, commitTimer: null,
  video: presets.default, startedAt: 0, firstFrameMs: null, stats: null,
  mode: savedModes.human, decoder: null, lowDelay: false,
  changingOwner: false, previewRequest: null, previewURL: null, previewStamp: null, previewScreen: null,
};

function recommendedBitrate(size, fps) {
  return bitrateTable[size]?.[fps] ?? 2_000_000;
}

function validVideo(video) {
  return [540, 720, 1080, 1440].includes(video?.size) && [30, 60, 90, 120].includes(video?.fps) &&
    Number.isInteger(video?.bitrate) && video.bitrate >= 500_000 && video.bitrate <= 30_000_000 &&
    video.bitrate % 500_000 === 0;
}

function sameVideo(a, b) {
  return a?.size === b.size && a.fps === b.fps && a.bitrate === b.bitrate;
}

function sameVideoPreference(a, b) {
  return sameVideo(a, b) && a.autoBitrate === b.autoBitrate;
}

function loadVideo(workspace) {
  try {
    const video = JSON.parse(localStorage.getItem(`abolt.video.${workspace}`));
    if (validVideo(video)) {
      const { size, fps, bitrate } = video;
      const recommended = recommendedBitrate(size, fps);
      const autoBitrate = typeof video.autoBitrate === "boolean" ? video.autoBitrate : bitrate === recommended;
      return { size, fps, bitrate: autoBitrate ? recommended : bitrate, autoBitrate };
    }
  } catch { /* Storage is optional. */ }
  return presets.default;
}

function readOnlySize() {
  const geometry = state.streamReadOnly ? state.geometry : state.status?.workspaces?.[state.workspace];
  const size = Math.min(geometry?.width, geometry?.height);
  return bitrateTable[size] ? size : state.video.size;
}

function videoForScreen(video) {
  if (!observing()) return video;
  const size = readOnlySize();
  return { ...video, size, bitrate: video.autoBitrate ? recommendedBitrate(size, video.fps) : video.bitrate };
}

function videoDraft() {
  return { size: observing() ? readOnlySize() : Number($("size").value),
    fps: Number($("fps").value), bitrate: $("bitrate").valueAsNumber * 1e6, autoBitrate: $("auto-bitrate").checked };
}

function availableTransport(value) {
  return value === "webrtc" || (value === "ws" && canWSVideo) ? value : "auto";
}

function loadMode(workspace) {
  let value;
  try { value = JSON.parse(localStorage.getItem(`abolt.mode.${workspace}`)); } catch { /* Optional. */ }
  return { adaptive: value?.adaptive !== false,
    transport: availableTransport(value?.transport),
    latency: ["low", "ultra"].includes(value?.latency) ? value.latency : "stable",
    renderer: canDecode && value?.renderer === "webcodecs" ? "webcodecs" : "native" };
}

function modeDraft() {
  return { adaptive: $("rate-mode").value === "adaptive", renderer: $("renderer").value,
    latency: $("latency").value, transport: $("transport").value };
}

function sameMode(a, b) {
  return a.adaptive === b.adaptive && a.renderer === b.renderer && a.latency === b.latency && a.transport === b.transport;
}

function validProfile(profile) {
  return validVideo(profile) && Object.keys(profile).length === (profile.transport === undefined ? 9 : 10) &&
    (profile.transport === undefined || ["auto", "webrtc", "ws"].includes(profile.transport)) &&
    typeof profile.id === "string" && profile.id.trim() !== "" &&
    typeof profile.name === "string" && profile.name.trim() === profile.name && profile.name.length > 0 && profile.name.length <= 32 &&
    typeof profile.autoBitrate === "boolean" && (!profile.autoBitrate || profile.bitrate === recommendedBitrate(profile.size, profile.fps)) &&
    typeof profile.adaptive === "boolean" && ["native", "webcodecs"].includes(profile.renderer) &&
    ["stable", "low", "ultra"].includes(profile.latency);
}

function loadProfiles() {
  const valid = [];
  try {
    const stored = JSON.parse(localStorage.getItem(profilesKey));
    if (!Array.isArray(stored)) return valid;
    for (const profile of stored) {
      if (!validProfile(profile) || valid.some(p => p.id === profile.id || p.name === profile.name)) continue;
      valid.push({ transport: "auto", ...profile });
      if (valid.length === maxProfiles) break;
    }
  } catch { /* Storage is optional. */ }
  return valid;
}

function selectOption(label, value) {
  const option = document.createElement("option");
  option.textContent = label;
  option.value = value;
  return option;
}

function renderProfiles() {
  $("saved-presets-group").replaceChildren(...profiles.map(p => selectOption(p.name, `saved:${p.id}`)));
}

function selectedProfile() {
  const value = $("preset").value;
  if (value.startsWith("saved:")) return profiles.find(p => p.id === value.slice(6));
}

function qualityNotice(message) {
  $("quality-notice").textContent = message;
  $("quality-notice").hidden = !message;
}

function storeProfiles(next) {
  try { localStorage.setItem(profilesKey, JSON.stringify(next)); }
  catch {
    qualityNotice("无法写入浏览器存储，配置未更改。");
    return false;
  }
  profiles = next;
  renderProfiles();
  return true;
}

function updateQuality() {
  const readOnly = observing();
  $("size").disabled = readOnly;
  if (readOnly) $("size").value = readOnlySize();
  $("bitrate").disabled = $("auto-bitrate").checked;
  if ($("auto-bitrate").checked) {
    $("bitrate").value = recommendedBitrate(Number($("size").value), Number($("fps").value)) / 1e6;
  }
  const draft = videoDraft();
  const mode = modeDraft();
  $("renderer").disabled = $("rate-mode").disabled = mode.transport === "ws";
  const selected = selectedProfile();
  const matches = p => sameVideoPreference(draft, p) && sameMode(mode, p);
  // A constrained profile can look identical to another one. Keep the user's selection for deletion.
  const effective = selected && { ...videoForScreen(selected), renderer: canDecode ? selected.renderer : "native",
    transport: availableTransport(selected.transport) };
  const match = effective && matches(effective) ? selected : profiles.find(matches);
  $("preset").value = match ? `saved:${match.id}` :
    Object.keys(presets).find(name => sameVideoPreference(draft, presets[name])) ?? "custom";
  $("delete-profile").disabled = !match;
  const name = $("profile-name");
  if (match && match !== selected && (!name.value || name.value === selected?.name)) name.value = match.name;
  $("apply-quality").disabled = !state.paired || state.suspended || state.busy || state.connecting || useStaticPreview() ||
    !validVideo(draft) || (sameVideoPreference(draft, state.video) && sameMode(mode, state.mode));
}

function fillQuality(video, mode) {
  $("size").value = video.size;
  $("fps").value = video.fps;
  $("auto-bitrate").checked = video.autoBitrate;
  $("bitrate").value = video.bitrate / 1e6;
  if (mode) {
    $("rate-mode").value = mode.adaptive ? "adaptive" : "fixed";
    $("renderer").value = canDecode ? mode.renderer : "native";
    $("latency").value = mode.latency;
    $("transport").value = availableTransport(mode.transport);
  }
  updateQuality();
}

function selectVideo(video, notice = "") {
  state.video = video;
  qualityNotice(notice);
  fillQuality(video, state.mode);
  playbackStatus();
}

function playbackStatus() {
  const ws = state.status?.workspaces?.[state.workspace];
  const active = state.statusFresh && state.geometry && ws?.geometry_id === state.geometry.geometry_id ? ws.video : null;
  const { fps, bitrate } = state.video;
  const size = state.streamReadOnly ? Math.min(state.geometry.width, state.geometry.height) : state.video.size;
  const tcp = !!state.socket || state.mode.transport === "ws";
  const adaptive = !tcp && state.mode.adaptive && !active?.bitrate_rejected;
  const rate = ((active?.target_bitrate ?? bitrate) / 1e6).toFixed(2).replace(/0$/, "");
  const renderName = tcp ? "WSS TCP · WebCodecs" : state.mode.renderer === "webcodecs" ? "WebRTC · WebCodecs" : "WebRTC";
  $("target").textContent = `${size}p · ${fps} FPS · ${state.video.autoBitrate ? "自动 · " : ""}${adaptive ? "动态" : "固定"} ${rate} Mbps · ${renderName}`;
  $("display-label").textContent = state.decoder ? "绘制 FPS" : "显示 FPS";
  const buffer = tcp ? "" : state.lowDelay ? "接收缓冲已调节" : "浏览器默认缓冲";
  const latency = { stable: "稳定", low: "低延迟", ultra: "极低延迟" }[state.mode.latency];
  const policy = !tcp && active?.bitrate_rejected ? "编码器拒绝动态调整，已保留上次目标" :
    adaptive ? `码率上限 ${bitrate / 1e6} Mbps · 调节 ${active?.bitrate_updates ?? 0} 次` : "固定码率";
  const input = state.status?.input_transport;
  const transport = active && input?.geometry_id === state.geometry.geometry_id
    ? `输入建连 ${input.connections} 次 · 长连接确认 ${input.confirmed} 次 · 短连接回退 ${input.fallbacks} 次` : "";
  $("playback").textContent = [renderName, latency, buffer, policy, transport].filter(Boolean).join(" · ");
}

function fallbackVideo(reason) {
  if (observing()) return false;
  if (state.mode.latency !== "stable") {
    state.mode = { ...state.mode, latency: "stable" };
    selectVideo(state.video, reason + "，正在以原画质重试稳定模式。");
    void reconnectStream();
    return true;
  }
  if (sameVideo(state.video, presets.default)) return false;
  const previous = savedVideo[state.workspace];
  const useDefault = sameVideo(previous, state.video) || sameVideo(previous, presets.default);
  selectVideo(useDefault ? presets.default : previous,
    `${reason}，已切回${useDefault ? "默认画质" : "上次可用的画质"}。可重新调整设置。`);
  void reconnectStream();
  return true;
}

function syncStats() {
  if (!$("stats").hidden && state.connected && state.geometry && !state.suspended) {
    state.stats ??= startStats(state.peer ?? state.decoder.network, screen, state.decoder);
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

function classifyTransportError(error) {
  if (navigator.onLine === false && !(error instanceof APIError && error.status > 0)) return "offline";
  if (error instanceof APIError) {
    if (error.status === 401) return "auth";
    if (error.status === 503 && error.message === "Android bridge unavailable") return "bridge_offline";
    if (error.status === 0) return navigator.onLine === false ? "offline" : "https_unreachable";
    return "http";
  }
  if (error instanceof TypeError || error?.name === "TypeError" || error?.name === "AbortError") {
    return navigator.onLine === false ? "offline" : "https_unreachable";
  }
  return navigator.onLine === false ? "offline" : "unknown";
}

function statusUnavailableInfo() {
  const kind = navigator.onLine === false ? "offline" : state.statusError?.kind;
  switch (kind) {
    case "offline":
      return {
        kind: "offline",
        conn: "浏览器离线",
        device: "浏览器已离线",
        note: "当前浏览器已离线，请检查本机网络连接，恢复联网后会自动重连。",
      };
    case "bridge_offline":
      return {
        kind: "bridge_offline",
        conn: "桥接离线",
        device: "Android 桥接离线",
        note: "Android 桥接暂时离线（HTTPS 正常），恢复后会自动重连。",
      };
    case "https_unreachable":
      return {
        kind: "https_unreachable",
        conn: "HTTPS 不可达",
        device: "无法连接手机 HTTPS 服务",
        note: "无法连接到手机 HTTPS 服务，请检查局域网、手机地址、证书或服务状态。",
      };
    case "http":
      return {
        kind: "http",
        conn: "状态读取失败",
        device: "状态读取失败",
        note: friendly(state.statusError.error),
      };
    default:
      return {
        kind: "loading",
        conn: "正在读取状态",
        device: "正在读取设备状态",
        note: "正在读取设备状态",
      };
  }
}

function friendly(error) {
  const kind = classifyTransportError(error);
  if (kind === "offline") return "当前浏览器已离线，请检查本机网络连接。恢复联网后会自动重连。";
  const message = error?.message || "请求失败";
  const messages = {
    "Sign in with your web password first": "会话已失效，请使用网页密码重新登录。",
    "Pair this browser first": "会话已失效，请使用网页密码重新登录。",
    "Invalid password or token login disabled": "密码不正确，或手机尚未设置网页密码。",
    "Web token login temporarily limited": "密码验证中或尝试次数过多，请稍后重试。",
    "Login state changed": "登录状态已更改，请重新登录。",
    "Android bridge unavailable": "Android 桥接暂时离线（HTTPS 正常），恢复后会自动重连。",
    "Another tab is controlling the phone; close it first": "另一个标签页正在控制手机。关闭它后，点击重连。",
    "Stream ended; reconnect to continue": "推流已结束，正在重新连接。",
    "Invalid video settings": "画质参数超出可用范围，请重新选择。",
    "Video configuration failed": "手机无法启动当前画质，请降低分辨率或帧率。",
    "Workspace ownership changed": "这块屏的控制权已变化，请查看当前状态。",
    "Take over this screen to write the clipboard": "请先接管当前屏再写入手机剪贴板。",
    "Take over this screen to install an APK": "请先接管当前屏再安装 APK。",
    "Invalid clipboard text": "剪贴板文字无效，请检查内容和长度。",
    "Invalid filename": "文件名不符合手机要求，请用中文、英文、数字或常用符号重新命名。",
    "Upload exceeds 256 MiB": "单个文件不能超过 256 MiB。",
    "Task not found": "该后台任务已结束或不存在，请刷新列表。",
    "Task is running on the other workspace": "该应用正在另一块虚拟屏运行，不能跨屏抢占。",
    "Protected system package cannot be force-stopped": "系统核心进程受保护，禁止强停。",
    "Take over this screen to switch tasks": "请先接管当前屏后再操作后台任务。",
    "Take over this screen to close tasks": "请先接管当前屏后再操作后台任务。",
    "Take over this screen to clear tasks": "请先接管当前屏后再操作后台任务。",
    "Take over this screen to run a script": "请先接管当前屏后再运行脚本。",
    "Take over this screen to stop an AI script": "该脚本由 AI 发起，点击上方「接管」即可立即中止。",
    "No running web script found": "当前没有正在运行的手动脚本。",
    "No running web or scheduled script found": "该人工或定时任务已结束，请刷新执行记录。",
    "Workspace is busy": "当前屏正在执行其他操作，请稍后再试。",
    "script not found": "脚本不存在或已被删除，请刷新列表。",
    "AI control paused; check ownership before retrying": "切换未完成，AI 操作已暂停。请确认手机状态后重试。",
  };
  if (messages[message]) return messages[message];
  if (message.includes("device_asleep")) return "手机已进入普通休眠，虚拟屏已暂停。请在手机上唤醒，或开启无人值守模式。";
  if (message.includes("display_inactive")) return "目标虚拟屏处于非活动状态，请唤醒手机后重试。";
  if (message.includes("display_unavailable")) return "目标虚拟屏暂不可用，等待桥接恢复。";
  if (message.includes("bfu_locked")) return "手机重启后等待首次本地解锁（BFU）。";
  if (message.includes("wrong_user")) return "请在手机上切回主用户。";
  if (message.includes("device_locked") || message.includes("keyguard_locked")) return "系统已锁屏，请在手机上本地解锁。";
  if (/Virtual display (resize timed out|changed during resize)/.test(message)) {
    return "虚拟屏未能切换到目标方向，请确认应用是否锁定了方向后重试。";
  }
  if (message.includes("Text exceeds")) return "输入后的内容不能超过 1000 个 UTF-16 单元。";
  if (message.includes("Unsupported key")) return "手机不支持这个按键，可尝试整段替换。";
  if (message.includes("No supported focused text field")) return "请先点选当前屏的可编辑输入框；密码框和未暴露无障碍编辑能力的输入框暂不支持。";
  if (/geometry|rotated during gesture/i.test(message)) return "画面方向已变化，正在重新连接。请在新画面出现后重新操作。";
  if (error?.name === "AbortError") return "连接手机 HTTPS 服务超时，请检查网络或服务状态后重试。";
  if (kind === "https_unreachable" || error instanceof TypeError || error?.name === "TypeError") return "无法连接到手机 HTTPS 服务，请确认手机地址、HTTPS 证书、服务状态和局域网连接。";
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

function deviceRestrictionInfo(workspace = state.workspace) {
  const status = state.status;
  if (!status) return { kind: "loading", message: "正在读取设备状态", conn: "正在读取状态" };
  if (!status.credential_storage_unlocked) {
    return { kind: "bfu_locked", message: "手机重启后等待首次本地解锁（BFU）", conn: "等待本地解锁" };
  }
  if (status.user_id !== 0) {
    return { kind: "wrong_user", message: "请在手机上切回主用户", conn: "等待本地解锁" };
  }
  if (status.device_locked || status.workspace_access === false ||
      (status.keyguard_locked && status.workspace_access !== true)) {
    return { kind: "locked", message: "系统已锁屏，请在手机上本地解锁", conn: "等待本地解锁" };
  }
  if (status.interactive === false) {
    return {
      kind: "asleep",
      message: "手机已进入普通休眠，虚拟屏已暂停。可点击右上角「唤醒手机」，或在设备管理中开启无人值守模式。",
      conn: "手机已休眠",
    };
  }
  const ws = status.workspaces?.[workspace];
  if (ws && ws.display_valid === false) {
    return { kind: "display_unavailable", message: "当前虚拟屏暂不可用，等待 Android 桥接恢复。", conn: "虚拟屏不可用" };
  }
  if (ws && Number.isInteger(ws.virtual_display_state) && ws.virtual_display_state !== 2) {
    return { kind: "display_inactive", message: "当前虚拟屏处于非活动状态，请唤醒手机后重试。", conn: "虚拟屏暂停" };
  }
  return null;
}

function deviceRestriction(workspace = state.workspace) {
  return deviceRestrictionInfo(workspace)?.message || "";
}

const screenName = ws => ws === "ai" ? "AI 屏" : "人工屏";
const otherScreen = () => state.workspace === "human" ? "ai" : "human";
const ownerOf = (ws = state.workspace, status = state.status) => status?.[ws + "_control"];

function observing() {
  return ownerOf()?.mode !== "manual";
}

function useStaticPreview() {
  return observing() && (state.watchFallback || ownerOf()?.mode === "switching");
}

function previewTarget() {
  if (useStaticPreview()) return ownerOf(state.workspace)?.mode === "managed" ? state.workspace : null;
  if (!observing()) return ownerOf(otherScreen())?.mode === "managed" ? otherScreen() : null;
  return null;
}

function renderOwnership() {
  const owner = ownerOf();
  const manual = owner?.mode === "manual";
  const pending = state.changingOwner || owner?.mode === "switching";
  const staticView = useStaticPreview();
  const current = screenName(state.workspace);
  $("ownership").hidden = false;
  $("ownership").dataset.mode = owner?.mode || "";
  const requests = [];
  for (const ws of ["human", "ai"]) {
    const info = ownerOf(ws);
    $(ws + "-badge").textContent = info?.help && info.mode === "managed" ? "需协助" :
      ({ manual: "你操作", managed: info?.mcp_enabled ? "AI 托管" : "待启用", switching: "交接中" })[info?.mode] || "—";
    if (info?.help && state.statusFresh && !deviceRestriction()) requests.push(screenName(ws) + (info.mode === "manual" ? " 正在协助 · " : " 请求协助 · ") + info.help);
  }
  $("help-note").hidden = !requests.length;
  $("help-note").textContent = requests.join(" / ");
  $("owner-title").textContent = pending ? "正在切换控制权" : !owner ? "正在读取控制权" :
    current + (manual ? (owner.mcp_enabled ? " · 你操作，AI 可旁观" : " · 你操作") :
      owner.help ? " · AI 正在等你协助" : owner.mcp_enabled ? " · AI 托管，你可旁观" : " · 已交给 AI，MCP 未启用");
  $("owner-note").textContent = pending ? "正在结束这块屏的上一方输入。" : manual ?
    "交给 AI 后，它可以操作这块屏。切屏和断线会保留当前分工。" :
    state.watchFallback ? "实时画面受阻，当前为低频截图预览。点击重连可重试实时旁观。" :
    "正在实时旁观这块屏（只读，不打断 AI 操作）。点击接管可手动处理。";
  $("owner-button").textContent = manual ? "交给 AI 操作" : "接管" + current;
  const companion = manual && previewTarget() && state.statusFresh && !deviceRestriction();
  $("companion").hidden = !companion;
  $("companion-title").textContent = screenName(otherScreen()) + " · 只读";
  $("companion-open").disabled = pending;
  $("owner-button").disabled = !state.statusFresh || !owner || pending || state.suspended || !!deviceRestriction();
  $("reconnect").disabled = state.changingOwner;
  for (const button of workspaceButtons) button.disabled = state.changingOwner;
  $("preview").hidden = !staticView;
  screen.hidden = staticView || !!state.socket;
  $("observer").hidden = !observing();
  $("input-tools").classList.toggle("read-only", observing());
  $("stream-tools").hidden = staticView;
  $("mcp-status").textContent = owner?.mcp_enabled ? "已启用 · AI 只能操作已交给它的屏幕" :
    "尚未启用。可在手机 Root 终端执行 abolt mcp-token 生成凭据。";
}

function clearPreview() {
  state.previewRequest?.abort();
  state.previewRequest = null;
  $("preview").removeAttribute("src");
  $("companion-frame").removeAttribute("src");
  $("companion-note").textContent = "";
  state.previewScreen = null;
  if (state.previewURL) URL.revokeObjectURL(state.previewURL);
  state.previewURL = null;
  state.previewStamp = null;
  $("preview-time").textContent = "";
}

async function refreshPreview() {
  const target = previewTarget();
  if (target !== state.previewScreen) clearPreview();
  if (!target || !state.paired || state.suspended || state.changingOwner ||
      !state.statusFresh || deviceRestriction()) return;
  const main = target === state.workspace;
  const ws = state.status.workspaces[target];
  if (ws.visible_top_activity === null) {
    clearPreview();
    if (!main) $("companion-note").textContent = "当前没有运行中的应用";
    return;
  }
  state.previewScreen = target;
  if (state.previewRequest) return;
  const stamp = ws.geometry_id ? `${target}/${ws.geometry_id}/${ws.frame_sequence}/${ws.visible_top_activity}` : null;
  if (stamp && stamp === state.previewStamp) return;
  const request = new AbortController();
  state.previewRequest = request;
  const timer = setTimeout(() => request.abort(), 8000);
  try {
    const response = await fetch(`/api/${target}/preview`, { cache: "no-store", signal: request.signal });
    if (state.previewRequest !== request) return;
    if (response.status === 401) { requirePairing(); return; }
    if (response.status === 204) return;
    if (!response.ok || response.headers.get("Content-Type") !== "image/png") throw new Error();
    const image = await response.blob();
    if (state.previewRequest !== request || previewTarget() !== target) return;
    const old = state.previewURL;
    state.previewURL = URL.createObjectURL(image);
    state.previewStamp = stamp;
    $(main ? "preview" : "companion-frame").src = state.previewURL;
    if (old) URL.revokeObjectURL(old);
    $(main ? "preview-time" : "companion-note").textContent = `最近取帧 · ${new Date().toLocaleTimeString()}`;
    render();
  } catch {
    if (state.previewRequest !== request) return;
    clearPreview();
    $(main ? "conn" : "companion-note").textContent = "等待预览恢复";
    render();
  } finally {
    clearTimeout(timer);
    if (state.previewRequest === request) state.previewRequest = null;
  }
}

async function changeOwner() {
  if (state.view !== "screen" || $("owner-button").disabled) return;
  const ws = state.workspace;
  const owner = ownerOf(ws);
  const mode = owner.mode === "manual" ? "managed" : "manual";
  if (mode === "managed") finishRecording("交给 AI 操作，已结束录制");
  state.changingOwner = true;
  state.watchFallback = false;
  state.blocked = false;
  state.attempts = 0;
  state.statusRequest?.abort();
  state.statusRequest = null;
  clearTimeout(state.statusTimer);
  void disconnect();
  showMessage();
  $("conn").textContent = "正在切换";
  try {
    await api(`/api/${ws}/owner`, { tab: state.tab, mode, revision: owner.revision });
  } catch (error) {
    if (error.status === 401) requirePairing();
    showMessage(friendly(error));
  } finally {
    // A lost response may still represent an accepted handover. Read the
    // authoritative state; never replay the transition or a previous input.
    state.changingOwner = false;
    state.statusFresh = false;
    render();
    if (state.paired && !state.suspended) void connect();
  }
}

function canControl() {
  return state.paired && !state.suspended && !state.changingOwner && !observing() && !state.streamReadOnly &&
    state.connected && state.geometry && state.statusFresh && !deviceRestriction() && !state.busy && !state.decoder?.recovering;
}

function canPoint() {
  return canControl() && state.frame && frameReady();
}

function isNativeFullscreen() {
  return document.fullscreenElement === viewer || document.webkitFullscreenElement === viewer;
}

function syncFullscreenUI() {
  if (!state.fullscreen) state.fsCollapsed = false;
  viewer.classList.toggle("is-fullscreen", state.fullscreen);
  document.body.classList.toggle("viewer-fullscreen-lock", state.fullscreen);
  $("fullscreen-toggle").textContent = state.fullscreen ? "退出全屏" : "全屏";
  $("fullscreen-toggle").setAttribute("aria-pressed", String(state.fullscreen));
  $("fs-dock-toggle").hidden = !state.fullscreen;
  viewerBar.hidden = state.fsCollapsed;
  $("fs-fab").hidden = !state.fsCollapsed;
  $("quick-keyboard").hidden = observing() || state.fullscreen;
}

async function enterFullscreen() {
  clearGesture();
  try {
    const request = viewer.requestFullscreen ?? viewer.webkitRequestFullscreen;
    await request?.call(viewer);
  } catch { /* The CSS fullscreen layout also works without native permission. */ }
  if (!state.paired || state.view !== "screen") { exitFullscreen(); return; }
  state.fullscreen = true;
  syncFullscreenUI();
}

function exitFullscreen() {
  clearGesture();
  if (isNativeFullscreen()) {
    try {
      const exit = document.exitFullscreen ?? document.webkitExitFullscreen;
      exit?.call(document)?.catch(() => {});
    } catch { /* The browser may already be leaving fullscreen. */ }
  }
  state.fullscreen = false;
  state.fsCollapsed = false;
  syncFullscreenUI();
}

for (const name of ["fullscreenchange", "webkitfullscreenchange"]) {
  document.addEventListener(name, () => {
    clearGesture();
    state.fullscreen = isNativeFullscreen();
    syncFullscreenUI();
  });
}
document.addEventListener("keydown", (event) => {
  if (event.key !== "Escape" || !state.fullscreen) return;
  event.stopPropagation();
  if (!isNativeFullscreen()) {
    event.preventDefault();
    exitFullscreen();
  }
}, true);
$("fullscreen-toggle").addEventListener("click", () => {
  if (state.fullscreen) exitFullscreen();
  else if (state.paired && state.view === "screen") void enterFullscreen();
});
$("fs-dock-toggle").addEventListener("click", () => {
  clearGesture();
  state.fsCollapsed = true;
  syncFullscreenUI();
});
$("fs-fab").addEventListener("click", () => {
  clearGesture();
  state.fsCollapsed = false;
  syncFullscreenUI();
});

function render() {
  $("pair").hidden = state.paired;
  $("console").hidden = !state.paired;
  const admin = state.view === "admin";
  $("admin-panel").hidden = !admin;
  screenLayout.hidden = streamConnection.hidden = admin;
  $("admin-tab").disabled = state.changingOwner;
  $("admin-tab").setAttribute("aria-pressed", String(admin));
  for (const button of workspaceButtons) button.setAttribute("aria-pressed", String(!admin && button.dataset.ws === state.workspace));
  if (admin) {
    $("ownership").hidden = $("stream-tools").hidden = true;
    syncStats();
    return;
  }
  renderOwnership();
  updateQuality();
  playbackStatus();
  syncStats();
  for (const button of controls) button.disabled = !canControl();
  viewerBar.querySelector('[data-key="back"]').hidden = observing();
  $("quick-orient").hidden = observing();
  $("quick-orient").disabled = !canControl();
  $("quick-orient").textContent = !state.geometry ? "旋转屏幕" :
    state.geometry.width > state.geometry.height ? "切竖屏" : "切横屏";
  $("quick-keyboard").disabled = !canPoint();
  syncFullscreenUI();
  typing.disabled = !canPoint();
  $("send").disabled = !canPoint();
  $("launch").disabled = !canControl() || !$("app").value;
  $("refresh").disabled = !state.paired || !!state.appsRequest;
  renderToolTabs();
  renderToolControls();
  (state.socket && state.decoder ? state.decoder.canvas : screen).setAttribute("aria-disabled", String(!canPoint()));
  renderAudio();
  const ws = state.status?.workspaces?.[state.workspace];
  const unavailable = !state.statusFresh ? statusUnavailableInfo() : null;
  const restrictionInfo = state.statusFresh ? deviceRestrictionInfo() : null;
  const sleeping = restrictionInfo?.kind === "asleep" || restrictionInfo?.kind === "display_inactive";
  $("wake-device").hidden = !sleeping;
  $("wake-device").disabled = !state.paired || state.waking || navigator.onLine === false;
  const restriction = unavailable ? unavailable.device : (restrictionInfo?.message || "");
  const device = state.status?.keyguard_locked ? "主屏滑动锁屏" : "设备已解锁";
  const unattended = state.status?.unattended;
  const unattendedLabel = unattended?.enabled
    ? (unattended.active ? ` · 无人值守保活中（约 ${unattended.remaining_sec}s）` : " · 无人值守待命")
    : "";
  const temp = state.status?.health?.battery_temp_c;
  const level = state.status?.health?.battery_level;
  const healthLabel = Number.isFinite(temp)
    ? ` · ${temp.toFixed(1)}°C` + (Number.isFinite(level) ? ` · ${level}%` : "")
    : "";
  $("device").textContent = restriction || device + (state.status.startup_black === "active" ? " · 实体屏已关闭" : "") + (state.status.touch_guard?.active
    ? " · 物理触控防护开启" : " · 物理触控防护未开启") + unattendedLabel + healthLabel;
  $("activity").textContent = restriction || (ws?.visible_top_activity
    ? ws.visible_top_activity : "当前屏为空栈，请启动一个应用。");
  $("preview-activity").textContent = restriction || ws?.visible_top_activity || "当前屏没有运行中的应用";
  $("resolution").textContent = state.geometry
    ? `${state.geometry.width} × ${state.geometry.height} · ${state.workspace} · ${state.socket ? "WSS TCP" : "WebRTC"}${state.streamReadOnly ? " · 只读" : ""}` :
      observing() && ws ? `${ws.width} × ${ws.height} · ${state.workspace}` : "—";
  let note = unavailable ? unavailable.note : (restrictionInfo?.message || "");
  if (!note && useStaticPreview()) {
    const owner = ownerOf();
    note = owner?.mode === "switching" ? "正在交接控制权，请稍候。" :
      owner?.help ? "AI 正在等待你接管协助。" :
      ws?.visible_top_activity === null ? "当前屏暂无应用，接管后可手动启动。" :
      state.previewURL ? "" : `等待读取${screenName(state.workspace)}`;
    $("screen-note").textContent = note;
    $("screen-note").hidden = !note;
    return;
  }
  if (!note && state.rotating) note = "正在切换画面方向";
  if (!note && !state.connected) note = state.suspended ? "画面已暂停" : "等待连接画面";
  if (!note && ws?.visible_top_activity === null) note = observing()
    ? "当前屏暂无应用，等待 AI 启动或点击接管手动启动。" : "当前屏没有运行中的应用，请从右侧选择并启动。";
  if (!note && state.decoder?.recovering) note = observing() ? "正在恢复画面" : "正在恢复画面，已暂停输入";
  if (!note && !state.frame) note = observing() ? "等待实时旁观首帧" : "等待首帧";
  $("screen-note").textContent = note;
  $("screen-note").hidden = !note;
}

function forgetInput() {
  const pipe = state.input;
  if (state.gesture && pipe && channelOpen(pipe) && !pipe.http) {
    // Best effort before pagehide/stop. Android also cancels when the video
    // socket closes, even if this last packet cannot be delivered.
    try {
      pipe.channel.send(channelFrame(pipe, { action: "pointer", geometry_id: state.geometry.geometry_id,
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
  clearPreview();
  clearTimeout(state.retry);
  if (state.socket) clearInterval(state.lease);
  else clearTimeout(state.lease);
  clearTimeout(state.deadline);
  clearTimeout(state.firstDeadline);
  state.retry = state.lease = state.deadline = state.firstDeadline = null;
  state.waitingForApp = false;
  forgetInput();
  state.abort?.abort();
  state.abort = null;
  const ref = state.ref;
  state.ref = null;
  const peer = state.peer;
  state.peer = null;
  if (state.socket) {
    state.socket.close();
    state.socket = null;
    if (state.decoder) {
      const { worker } = state.decoder;
      // Let the worker close its decoder, but bound teardown if it is stuck.
      const timeout = setTimeout(() => worker.terminate(), 1000);
      worker.onmessage = ({ data }) => {
        if (data.closed) { clearTimeout(timeout); worker.terminate(); }
      };
      worker.postMessage({ type: "close" });
    }
  } else state.decoder?.worker.terminate();
  state.decoder?.canvas.remove();
  state.decoder = null;
  state.lowDelay = false;
  state.rtt = undefined;
  peer?.close();
  stopAudio();
  state.audioError = "";
  panelNotice("stream-notice");
  screen.srcObject = null;
  state.connected = state.connecting = state.frame = state.busy = state.rotating = false;
  state.streamReadOnly = false;
  state.geometry = null;
  state.firstFrameMs = null;
  render();
  return release(ref, beacon);
}

function requirePairing() {
  exitFullscreen();
  leaveAdmin();
  state.paired = false;
  finishRecording("登录已过期，已结束录制");
  if (state.recordDraft && state.scriptEditorOpen) state.recordDraft.json = $("script-json").value;
  $("record-pair-note").hidden = !state.recordDraft;
  state.status = null;
  state.statusFresh = false;
  state.statusError = null;
  state.appsLoaded = false;
  state.audioDesired = false;
  state.audioCtx?.close().catch(() => {});
  state.audioCtx = null;
  state.statusRequest?.abort();
  state.appsRequest?.abort();
  stopToolRequests();
  state.upload?.abort();
  $("clipboard-text").value = "";
  $("files-card").open = false;
  $("files-list").replaceChildren();
  $("files-badge").textContent = "0";
  resetNotifications();
  panelNotice("clipboard-note");
  panelNotice("files-notice");
  state.tasks = [];
  state.tasksLoaded = false;
  state.scripts = [];
  state.nextRuns = {};
  state.selectedScriptName = "";
  state.scriptsLoaded = false;
  state.scriptRuns = [];
  state.selectedRunId = "";
  closeScriptEditor(true);
  panelNotice("tasks-notice");
  panelNotice("script-result");
  renderTasksList();
  renderScriptsList();
  renderScriptRuns();
  clearTimeout(state.statusTimer);
  void disconnect();
  $("conn").textContent = "等待登录";
  render();
}

// A rotation, audio change or automatic retry keeps the working TCP route.
// An explicit reconnect or a new workspace tries the saved preference afresh.
function reconnectStream() {
  return connect({ wsFallback: !!state.socket && state.mode.transport === "auto" });
}

function switchToWS(generation) {
  if (generation !== state.generation || state.mode.transport !== "auto" || !canWSVideo ||
      state.socket || state.rotating || state.suspended || navigator.onLine === false) return false;
  void connect({ wsFallback: true });
  return true;
}

function retryConnection(error, generation) {
  if (generation !== state.generation) return;
  if (error.status === 401) { requirePairing(); showMessage(friendly(error)); return; }
  if (state.rotating) { void reconnectStream(); return; }
  // A failed ICE session can end the lease before the browser reports "failed".
  if (state.peer && state.firstFrameMs === null && error.message === "Stream ended; reconnect to continue" &&
      switchToWS(generation)) return;
  if (error.status === 422 && fallbackVideo("当前画质无法启用")) return;
  if (error.message === "Workspace ownership changed") state.statusFresh = false;
  const otherTab = error.status === 409 && /Another tab/.test(error.message);
  const canFallBack = state.paired && !state.suspended && state.statusFresh && observing() && !useStaticPreview() &&
    !otherTab && navigator.onLine !== false && !deviceRestrictionInfo() &&
    !/locally unlocked|device_asleep|display_inactive|display_unavailable|device_locked|keyguard_locked|bfu_locked|wrong_user/.test(error.message);
  if (canFallBack && (state.attempts >= 1 || error.fatal)) {
    state.watchFallback = true;
    void disconnect();
    displayConnection();
    showMessage("实时旁观连接失败，已自动降级为低频截图预览。可点击重连重试实时画面。");
    void refreshPreview();
    return;
  }
  const kind = classifyTransportError(error);
  if (kind === "offline" || kind === "https_unreachable" || kind === "bridge_offline") {
    state.statusFresh = false;
    state.statusError = { kind, error };
  }
  const wsFallback = !!state.socket && state.mode.transport === "auto";
  void disconnect();
  showMessage(friendly(error));
  if (otherTab) {
    state.blocked = true;
    $("conn").textContent = "其他标签页使用中";
    return;
  }
  if (!canFallBack && (error.status === 400 || error.status === 403 || error.status === 422 || error.fatal)) {
    state.blocked = true;
    $("conn").textContent = "连接未建立";
    return;
  }
  if (!state.paired || state.suspended) return;
  if (kind === "offline") {
    $("conn").textContent = "浏览器离线";
    return;
  }
  if (state.statusFresh && deviceRestrictionInfo()) {
    $("conn").textContent = deviceRestrictionInfo().conn;
    return;
  }
  const delay = Math.min(15000, 1000 * 2 ** Math.min(state.attempts++, 4));
  const prefix = kind === "bridge_offline" ? "桥接离线 · " : kind === "https_unreachable" ? "HTTPS 不可达 · " : "";
  $("conn").textContent = `${prefix}${delay / 1000} 秒后重连`;
  state.retry = setTimeout(() => { state.retry = null; void connect({ wsFallback }); }, delay);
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

// One bounded network sample per lease, independent of the stats panel.
async function sampleNetwork(peer, generation) {
  let report;
  try { report = await peer.getStats(); } catch { return; }
  if (generation !== state.generation || peer !== state.peer) return;
  let pair;
  for (const row of report.values()) {
    if (row.type === "transport" && row.selectedCandidatePairId) {
      pair = report.get(row.selectedCandidatePairId);
      break;
    }
    if (row.type === "candidate-pair" && row.nominated && row.state === "succeeded") pair = row;
  }
  const rtt = pair?.currentRoundTripTime;
  state.rtt = Number.isFinite(rtt) && rtt >= 0 ? Math.round(rtt * 1000) : undefined;
  if (state.mode.latency === "low" && !state.decoder && state.peer) {
    const receiver = state.peer.getReceivers().find(r => r.track?.kind === "video");
    if (receiver) state.lowDelay = requestLowDelay(receiver, state.rtt > 60 ? 20 : 0);
  }
}

async function renewLease(generation) {
  if (generation !== state.generation || !state.ref) return;
  try {
    const rtt_ms = state.rtt;
    state.rtt = undefined;
    void sampleNetwork(state.peer, generation);
    await api("/api/lease", { ...state.ref, rtt_ms }, { signal: state.abort.signal, timeout: 9000 });
    if (generation === state.generation) state.lease = setTimeout(() => void renewLease(generation), 5000);
  } catch (error) { retryConnection(error, generation); }
}

// A connected empty display may legitimately produce no H.264 access units.
// Only trust the matching generation: the previous stream may have been empty.
function emptyStream() {
  const ws = state.status?.workspaces?.[state.workspace];
  return state.connected && state.statusFresh && !!state.geometry &&
    ws?.geometry_id === state.geometry.geometry_id && ws.visible_top_activity === null;
}

function syncFirstDeadline() {
  if ((!state.socket && !state.peer?.remoteDescription) || !state.geometry || state.firstFrameMs !== null) return;
  if (emptyStream()) {
    clearTimeout(state.firstDeadline);
    state.firstDeadline = null;
    state.waitingForApp = true;
    return;
  }
  if (state.waitingForApp) {
    if (!state.statusFresh || !state.connected) return;
    state.waitingForApp = false;
    state.startedAt = performance.now();
  }
  if (state.firstDeadline !== null) return;
  const generation = state.generation;
  state.firstDeadline = setTimeout(() => {
    if (generation !== state.generation) return;
    state.firstDeadline = null;
    if (emptyStream()) { syncFirstDeadline(); return; }
    if (switchToWS(generation)) return;
    if (state.connected && state.decoder) { fallbackRenderer(generation, "WebCodecs 等待首帧超时"); return; }
    if (state.connected && fallbackVideo("等待当前画质的首帧超时")) return;
    retryConnection(new APIError(state.connected ? "应用未输出可用首帧，正在重新连接。" :
      "未建立实时连接，请确认局域网允许 UDP 41000–41015。"), generation);
  }, 15000);
}

function requestLowDelay(receiver, milliseconds = 0) {
  // The standard target takes milliseconds. Older implementations use seconds.
  for (const name of ["jitterBufferTarget", "playoutDelayHint"]) {
    try {
      if (name in receiver) {
        const target = name === "jitterBufferTarget" ? milliseconds : milliseconds / 1000;
        receiver[name] = target;
        if (receiver[name] === target) return true;
      }
    } catch { /* Some implementations only expose a getter. */ }
  }
  return false;
}

function fallbackRenderer(generation, reason) {
  if (generation !== state.generation) return;
  if (state.socket) {
    retryConnection(new Error(reason + "，正在重连 WebSocket。"), generation);
    return;
  }
  if (state.mode.renderer !== "webcodecs") return;
  state.mode = { ...state.mode, renderer: "native" };
  selectVideo(state.video, `${reason}，正在用相同画质切回 WebRTC 原生播放。`);
  void connect();
}

function attachDecoder(receiver, geometry, generation) {
  const canvas = document.createElement("canvas");
  canvas.className = "decoded";
  if (receiver) canvas.setAttribute("aria-hidden", "true");
  else {
    canvas.tabIndex = 0;
    canvas.setAttribute("aria-label", screen.getAttribute("aria-label"));
    bindSurface(canvas);
  }
  canvas.width = geometry.width;
  canvas.height = geometry.height;
  const surface = canvas.transferControlToOffscreen();
  const worker = new Worker("/decoder.js");
  const decoder = { worker, canvas, ready: false };
  state.decoder = decoder;
  // RTC keeps the video as its hit target. TCP uses the canvas directly.
  screen.after(canvas);
  worker.onerror = () => fallbackRenderer(generation, "无法启动 WebCodecs 线程");
  worker.onmessage = ({ data }) => {
    if (state.decoder !== decoder || generation !== state.generation) return;
    if (data.error) { fallbackRenderer(generation, data.error); return; }
    if (data.needKey && state.socket?.readyState === WebSocket.OPEN) {
      state.socket.send(JSON.stringify({ type: "keyframe" }));
    }
    if (data.resized && state.socket) {
      clearGesture();
      state.geometry = { ...state.geometry, ...data.resized };
      render();
    }
    if (data.recovering) {
      decoder.ready = false;
      decoder.recovering = true;
      resetTyping();
      updateFrame();
      return;
    }
    if (data.drawn) {
      decoder.recovering = false;
      decoder.lastDraw = performance.now();
      decoder.stalled = 0;
    }
    if (data.drawn && !decoder.ready) {
      decoder.ready = true;
      updateFrame();
    }
    if (data.counters) state.stats?.decoded(data.counters, data.at);
  };
  const options = { canvas: surface, fps: state.video.fps, latency: state.mode.latency };
  if (receiver) receiver.transform = new RTCRtpScriptTransform(worker, options, [surface]);
  else worker.postMessage({ type: "init", ...options }, [surface]);
}

function renderAudio() {
  const button = $("audio-toggle");
  const unsupported = !window.AudioContext || (state.socket && !canWSAudio);
  button.disabled = !state.connected || state.busy || state.changingOwner || !!state.audioError || !!unsupported;
  const playing = state.connected && state.audioDesired && (!!state.audioPlayer || !screen.muted);
  button.textContent = playing ? "有声" : "静音";
  button.setAttribute("aria-pressed", String(playing));
  button.title = state.audioError || (unsupported ? "浏览器不支持当前通道的音频播放" :
    state.audioDesired ? "关闭手机声音并重连" : "播放手机声音并重连");
  const fallback = state.socket && state.connected && state.mode.transport === "auto"
    ? "WebRTC 受阻，已切换 WebSocket TCP 通道。" : "";
  const notice = [fallback, state.audioError].filter(Boolean).join(" ");
  if ($("stream-notice").textContent !== notice) panelNotice("stream-notice", notice);
}

function stopAudio() {
  screen.muted = true;
  state.audioPlayer?.close();
  state.audioPlayer = null;
}

function audioUnavailable(reason) {
  stopAudio();
  state.audioDesired = false;
  state.audioError = `${reason}，已静音。视频可继续播放。`;
  renderAudio();
}

function acceptAudio(answer) {
  if (!state.audioDesired) return;
  if (state.socket && !canWSAudio) { audioUnavailable("浏览器不支持 WebSocket 音频解码"); return; }
  if (answer.audio_error || !answer.audio_enabled) { audioUnavailable("手机音频暂不可用"); return; }
  if (!state.socket) {
    screen.muted = false;
    return;
  }
  try { state.audioPlayer = createOpusPlayer(state.audioCtx); }
  catch { audioUnavailable("无法初始化 Opus 音频解码器"); }
}

function createOpusPlayer(audioCtx) {
  let nextAudioTime = 0;
  const sources = new Set();
  const stopSources = () => {
    for (const source of sources) {
      source.stop();
      source.disconnect();
    }
    sources.clear();
    nextAudioTime = 0;
  };
  const fail = () => {
    if (state.audioPlayer === player) audioUnavailable("Opus 音频播放失败");
  };
  const decoder = new AudioDecoder({
    error: fail,
    output(data) {
      try {
        if (state.audioPlayer !== player) return;
        const buffer = audioCtx.createBuffer(2, data.numberOfFrames, 48000);
        for (let i = 0; i < 2; i++) {
          data.copyTo(buffer.getChannelData(i), { planeIndex: i, format: "f32-planar" });
        }
        const now = audioCtx.currentTime;
        // Drop an accumulated burst after network stalls instead of playing old audio.
        if (nextAudioTime > now + 0.15) stopSources();
        if (!nextAudioTime || nextAudioTime < now - 0.15) nextAudioTime = now + 0.03;
        nextAudioTime = Math.max(now, nextAudioTime);
        const source = audioCtx.createBufferSource();
        source.buffer = buffer;
        source.connect(audioCtx.destination);
        source.onended = () => { sources.delete(source); source.disconnect(); };
        source.start(nextAudioTime);
        sources.add(source);
        nextAudioTime += buffer.duration;
      } catch { fail(); }
      finally { data.close(); }
    },
  });
  const player = {
    decode(data, timestamp) {
      try { decoder.decode(new EncodedAudioChunk({ type: "key", timestamp, duration: 20000, data })); }
      catch { fail(); }
    },
    close() {
      if (decoder.state !== "closed") decoder.close();
      stopSources();
    },
  };
  try { decoder.configure({ codec: "opus", sampleRate: 48000, numberOfChannels: 2 }); }
  catch (error) { player.close(); throw error; }
  return player;
}

$("audio-toggle").addEventListener("click", () => {
  if ($("audio-toggle").disabled) return;
  state.audioDesired = !state.audioDesired;
  if (state.audioDesired) {
    try {
      // The context must be unlocked by the click, before signaling starts.
      state.audioCtx ??= new AudioContext({ sampleRate: 48000 });
      const context = state.audioCtx;
      if (context.state !== "running") context.resume().catch(() => {
        if (state.audioCtx === context && state.audioDesired) audioUnavailable("浏览器未允许音频播放");
      });
    } catch {
      audioUnavailable("浏览器未允许音频播放");
      return;
    }
  } else stopAudio();
  void reconnectStream();
});

function hasIDR(bytes) {
  // Both Annex-B start codes end in 00 00 01.
  for (let i = 2; i + 1 < bytes.length; i++) {
    if (bytes[i] === 1 && bytes[i - 1] === 0 && bytes[i - 2] === 0 && (bytes[i + 1] & 31) === 5) return true;
  }
  return false;
}

async function wsHandshakeFailed(generation) {
  // A rejected upgrade hides the HTTP status. Check for an existing stream
  // only if this socket never opened, so it cannot be our own stream.
  try {
    const status = await api("/api/status", undefined, { signal: state.abort.signal, timeout: 4000 });
    if (status.transport?.geometry_id) {
      retryConnection(new APIError("Another tab is controlling the phone; close it first", 409), generation);
      return;
    }
  } catch (error) {
    retryConnection(error, generation);
    return;
  }
  retryConnection(new Error("WebSocket 握手失败，请检查反代是否支持 WebSocket，或关闭其他远控标签页。"), generation);
}

function connectWS(generation, workspace, revision, video, readOnly) {
  const ref = { tab: state.tab, stream_id: randomID() };
  state.ref = ref;
  const url = new URL("/api/ws-stream", location.href);
  url.protocol = location.protocol === "https:" ? "wss:" : "ws:";
  url.search = new URLSearchParams({ workspace, tab: ref.tab, id: ref.stream_id, revision,
    size: video.size, fps: video.fps, bitrate: video.bitrate, latency: state.mode.latency,
    audio: state.audioDesired && canWSAudio ? "1" : "0" });
  const socket = new WebSocket(url);
  state.socket = socket;
  socket.binaryType = "arraybuffer";
  let opened = false;
  socket.onopen = () => { opened = true; };
  state.deadline = setTimeout(() => retryConnection(new Error("WebSocket 连接超时，正在重连。"), generation), 20000);
  socket.onclose = ({ code, reason }) => {
    if (generation !== state.generation) return;
    clearTimeout(state.deadline);
    if (!opened) { void wsHandshakeFailed(generation); return; }
    if (code === 1011 && reason === "Video unavailable") {
      retryConnection(new APIError("Video configuration failed", 422), generation);
      return;
    }
    retryConnection(new Error("WebSocket 已断开，正在重连。未确认的操作不会重发。"), generation);
  };

  // Expose only actual reception counters to the existing stats sampler.
  const counters = { id: ref.stream_id, type: "inbound-rtp", kind: "video", framesReceived: 0, bytesReceived: 0 };
  socket.onmessage = ({ data }) => {
    if (generation !== state.generation) return;
    try {
      if (typeof data === "string") {
        const message = JSON.parse(data);
        if (message.type === "ack") {
          const pipe = state.input;
          if (!pipe || !pipe.sent.length || pipe.sent[0].sequence !== message.seq) {
            throw new Error("输入确认顺序异常，正在重连。");
          }
          acknowledge(pipe, message.reply === "ok" ? null : new APIError(String(message.reply), 409));
          return;
        }
        if (message.type !== "hello" || message.transport !== "ws" || state.connected) {
          throw new Error("WebSocket 握手信息异常。");
        }
        const { geometry, video: actual } = message;
        if (message.read_only !== readOnly || ownerOf()?.revision !== revision) {
          throw new APIError("Workspace ownership changed", 409);
        }
        if (!geometry?.geometry_id || !(geometry.width > 0 && geometry.height > 0) ||
            !validVideo(actual) || actual.latency !== state.mode.latency ||
            (!readOnly && (!sameVideo(actual, video) || Math.min(geometry.width, geometry.height) !== video.size))) {
          throw new APIError("服务端返回的画面尺寸或画质异常。", 422);
        }
        clearTimeout(state.deadline);
        state.deadline = null;
        state.geometry = geometry;
        state.streamReadOnly = message.read_only;
        state.video = { size: actual.size, fps: actual.fps, bitrate: actual.bitrate, autoBitrate: video.autoBitrate };
        attachDecoder(null, geometry, generation);
        state.decoder.network = {
          getStats: () => new Map([[counters.id, { ...counters, timestamp: performance.now() }]]),
        };
        if (!readOnly) setupInput(null, generation, false, socket);
        state.connected = true;
        state.connecting = false;
        state.lease = setInterval(() => {
          if (generation === state.generation && socket.readyState === WebSocket.OPEN) {
            socket.send(JSON.stringify({ type: "lease" }));
          }
        }, 8000);
        showMessage();
        acceptAudio(message);
        displayConnection();
        updateFrame();
        return;
      }
      if (!state.connected || !(data instanceof ArrayBuffer) || data.byteLength <= 9) return;
      const view = new DataView(data);
      const kind = view.getUint8(0);
      const ptsUs = Number(view.getBigInt64(1, false));
      if (kind === 1) {
        const payload = data.slice(9);
        const isKey = hasIDR(new Uint8Array(payload));
        counters.framesReceived++;
        counters.bytesReceived += payload.byteLength;
        state.decoder.worker.postMessage({ type: "frame", data: payload, ptsUs, isKey }, [payload]);
      } else if (kind === 2) {
        state.audioPlayer?.decode(new Uint8Array(data, 9), ptsUs);
      }
    } catch (error) {
      retryConnection(error, generation);
    }
  };
}

// HTTPS-only input is a single retry. Only manual streams negotiate a DataChannel.
async function connect({ httpsOnly = false, wsFallback = false } = {}) {
  if (state.view !== "screen" || !state.paired || state.suspended || state.blocked || state.changingOwner) return;
  const stopped = disconnect();
  const generation = state.generation;
  const workspace = state.workspace;
  const abort = new AbortController();
  let rtcAttempt = false;
  state.abort = abort;
  state.connecting = true;
  state.startedAt = performance.now();
  updateQuality();
  $("conn").textContent = wsFallback ? "WebRTC 受阻，正在切换 TCP" : "正在连接";
  try {
    await stopped;
    if (generation !== state.generation) return;
    if (navigator.onLine === false) throw new TypeError("Browser offline");
    if (!state.statusFresh) await refreshStatus();
    if (generation !== state.generation) return;
    if (!state.statusFresh) {
      throw state.statusError?.error || new APIError("无法连接到手机 HTTPS 服务", 0);
    }
    let restricted = deviceRestrictionInfo();
    if (restricted && (restricted.kind === "asleep" || restricted.kind === "display_inactive") &&
        state.status?.unattended?.enabled) {
      $("conn").textContent = "正在唤醒手机";
      try {
        await api("/api/admin/wake", { workspace }, { signal: abort.signal, timeout: 10000 });
        if (generation !== state.generation) return;
        await refreshStatus();
        if (generation !== state.generation) return;
        restricted = deviceRestrictionInfo();
      } catch (wakeError) {
        if (wakeError?.status === 401) throw wakeError;
      }
    }
    if (restricted) { $("conn").textContent = restricted.conn; render(); return; }
    const owner = ownerOf(workspace);
    if (!owner || owner.mode === "switching") {
      $("conn").textContent = owner ? "正在交接" : "等待控制权";
      render();
      return;
    }
    if (useStaticPreview()) {
      displayConnection();
      render();
      void refreshPreview();
      return;
    }
    const readOnly = observing();
    const video = videoForScreen(state.video);
    state.video = video;
    const revision = owner.revision;
    if (state.mode.transport === "ws" || wsFallback) {
      connectWS(generation, workspace, revision, video, readOnly);
      return;
    }
    rtcAttempt = true;
    if (!window.RTCPeerConnection) {
      const error = new APIError("当前浏览器不支持 WebRTC，请使用支持 H.264 的浏览器。");
      error.fatal = true;
      throw error;
    }
    const peer = new RTCPeerConnection({ iceServers: [] });
    state.peer = peer;
    const lost = () => {
      if (!switchToWS(generation)) retryConnection(new APIError("实时连接中断，正在重新连接。"), generation);
    };
    state.deadline = setTimeout(lost, 20000);
    peer.oniceconnectionstatechange = () => {
      if (peer.iceConnectionState === "failed") lost();
    };
    const transceiver = peer.addTransceiver("video", { direction: "recvonly" });
    if (state.audioDesired) peer.addTransceiver("audio", { direction: "recvonly" });
    state.lowDelay = requestLowDelay(transceiver.receiver);
    if (!readOnly) setupInput(peer, generation, httpsOnly);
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
    peer.ontrack = ({ track, receiver }) => {
      if (generation !== state.generation) return;
      if (track.kind === "video") {
        state.lowDelay = requestLowDelay(receiver) || state.lowDelay;
        if (state.decoder) return;
      } else if (track.kind !== "audio" || screen.muted) return;
      if (screen.srcObject) screen.srcObject.addTrack(track);
      else screen.srcObject = new MediaStream([track]);
      screen.play().catch(() => {
        if (generation !== state.generation) return;
        if (!screen.muted) {
          audioUnavailable("浏览器阻止了有声播放");
          void screen.play().catch(() => {});
        } else showMessage("浏览器暂停了自动播放，请点击画面播放。");
      });
    };
    peer.onconnectionstatechange = () => {
      if (generation !== state.generation) return;
      state.connected = peer.connectionState === "connected";
      if (state.connected) {
        clearTimeout(state.deadline);
        state.deadline = null;
        displayConnection();
        showMessage();
      } else if (["failed", "closed"].includes(peer.connectionState)) {
        lost();
        return;
      } else if (peer.connectionState === "disconnected") {
        if (state.gesture || state.input?.sent.length || state.rotating) {
          retryConnection(new APIError("连接已中断，未确认的操作不会重发。"), generation);
          return;
        }
        clearGesture();
        $("conn").textContent = "连接暂时中断";
        clearTimeout(state.deadline);
        state.deadline = setTimeout(lost, 6000);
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
    const answer = await api("/api/offer", { ...ref, workspace, revision, audio: state.audioDesired,
      video: { size: video.size, fps: video.fps, bitrate: video.bitrate, latency: state.mode.latency }, adaptive: state.mode.adaptive,
      sdp: peer.localDescription.sdp }, { signal: abort.signal });
    if (generation !== state.generation) { void release(ref); return; }
    if (Boolean(answer.read_only) !== readOnly) throw new APIError("Workspace ownership changed", 409);
    if (!answer.geometry_id || !(answer.width > 0 && answer.height > 0)) throw new APIError("服务端返回了无效的画面尺寸");
    if (!answer.read_only && (answer.video?.latency !== state.mode.latency || !sameVideo(answer.video, video) ||
        Math.min(answer.width, answer.height) !== video.size)) {
      throw new APIError("服务端返回的画质与请求不一致，请更新手机模块。", 422);
    }
    state.geometry = answer;
    state.streamReadOnly = readOnly;
    acceptAudio(answer);
    if (state.mode.renderer === "webcodecs") {
      try { attachDecoder(transceiver.receiver, answer, generation); }
      catch { fallbackRenderer(generation, "浏览器无法建立 WebCodecs 解码通道"); return; }
    }
    await peer.setRemoteDescription(answer.answer);
    if (generation !== state.generation) return;
    void renewLease(generation);
    updateFrame();
  } catch (error) {
    if (generation !== state.generation) return;
    // The agent also uses 409 for H.264 negotiation failures. Ownership
    // and tab conflicts, in contrast, must go through the usual retry path.
    const signalingError = ![401, 403, 409, 422].includes(error.status) ||
      (error.status === 409 && /H\.264|WebRTC/.test(error.message));
    if (rtcAttempt && signalingError &&
        error.message !== "Android bridge unavailable" && switchToWS(generation)) return;
    const negotiationFailed = error.name === "OperationError" || error.name === "RTCError";
    if (state.decoder && negotiationFailed) { fallbackRenderer(generation, "WebCodecs 协商失败"); return; }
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
      state.connecting = !!state.socket && !state.connected;
      updateQuality();
    }
  }
}

function frameReady() {
  if ((!state.peer && !state.socket) || !state.geometry) return false;
  if (state.decoder) return state.decoder.ready;
  return !!screen.srcObject && screen.readyState >= 2 &&
    screen.videoWidth === state.geometry.width && screen.videoHeight === state.geometry.height;
}

function updateFrame() {
  state.frame = frameReady();
  if (state.connected && state.frame) {
    clearTimeout(state.firstDeadline);
    state.firstDeadline = null;
    if (state.firstFrameMs === null) {
      state.attempts = 0;
      state.firstFrameMs = performance.now() - state.startedAt;
      // Save only a working stream, never the draft or an accepted SDP alone.
      if (!sameVideoPreference(state.video, savedVideo[state.workspace])) {
        savedVideo[state.workspace] = state.video;
        try { localStorage.setItem(`abolt.video.${state.workspace}`, JSON.stringify(state.video)); }
        catch { /* Keep the in-memory preference if storage is disabled. */ }
      }
      if (!sameMode(state.mode, savedModes[state.workspace])) {
        savedModes[state.workspace] = state.mode;
        try { localStorage.setItem(`abolt.mode.${state.workspace}`, JSON.stringify(state.mode)); }
        catch { /* In-memory preference only. */ }
      }
    }
    state.waitingForApp = false;
  } else {
    clearGesture();
    syncFirstDeadline();
  }
  render();
}

// A single in-flight status read avoids an old response overwriting newer geometry.
async function refreshStatus() {
  if (state.view !== "screen" || !state.paired || state.suspended || state.changingOwner) return;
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
      const oldOwner = ownerOf();
      const wasFresh = state.statusFresh;
      const hadError = !!state.statusError;
      state.status = status;
      state.statusFresh = true;
      state.statusError = null;
      const ownerChanged = oldOwner && (oldOwner.revision !== ownerOf()?.revision || oldOwner.mode !== ownerOf()?.mode);
      if (ownerChanged) {
        if (observing()) finishRecording("控制权已变更，已结束录制");
        if (state.watchFallback) showMessage();
        state.watchFallback = false;
        state.attempts = 0;
        state.blocked = false;
      }
      if (hadError && !state.blocked) showMessage();
      if (!state.tasksLoaded) void refreshTasks();
      if (!state.scriptsLoaded) void refreshScripts();
      const restricted = deviceRestrictionInfo();
      if (restricted) {
        clearPreview();
        if (state.ref || state.peer) void disconnect();
        $("conn").textContent = restricted.conn;
      } else {
        if (!state.appsLoaded) void refreshApps();
        if (ownerChanged && (!state.connecting || state.peer || state.socket)) void connect();
        if (!state.connecting) {
          if (useStaticPreview() || (state.connected && state.streamReadOnly)) displayConnection();
          void refreshPreview();
        }
        const ws = status.workspaces?.[state.workspace];
        if (generation === state.generation && geometryID && ws?.geometry_id === geometryID) {
          state.stats?.encoder(ws.video, status.transport?.geometry_id === geometryID ? status.transport : null);
          syncFirstDeadline();
          const decoder = state.decoder;
          if (decoder?.ready && state.connected) {
            // Idle screens can legitimately stop encoding. Fall back only when
            // new source frames repeatedly fail to produce a canvas update.
            const frames = ws.video?.frames_encoded;
            const stuck = frames > decoder.encoded && performance.now() - decoder.lastDraw > 4000;
            decoder.encoded = frames;
            decoder.stalled = stuck ? decoder.stalled + 1 : 0;
            if (decoder.stalled >= 2) { fallbackRenderer(generation, "WebCodecs 画面停止更新"); return; }
          }
        }
        if (generation === state.generation && geometryID && geometryID === state.geometry?.geometry_id &&
            state.connected && (!ws?.geometry_id || ws.geometry_id !== geometryID)) {
          void reconnectStream();
        } else if ((previousRestriction || !wasFresh) && !useStaticPreview() && !state.connecting &&
                   !state.peer && !state.ref && !state.retry && !state.blocked) {
          // Defer until this status request has been retired.
          state.retry = setTimeout(() => { state.retry = null; void connect(); }, 0);
        }
      }
      render();
    } catch (error) {
      if (request.signal.aborted || (generation !== state.generation && error.status !== 401)) return;
      const kind = classifyTransportError(error);
      state.statusFresh = false;
      state.statusError = { kind, error };
      clearPreview();
      clearGesture();
      if (error.status === 401) { requirePairing(); showMessage(friendly(error)); }
      else if (state.input?.sent.length) retryConnection(error, state.generation);
      else {
        const info = statusUnavailableInfo();
        if (!state.connected) $("conn").textContent = info.conn;
        showMessage(friendly(error));
        render();
      }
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
  if (state.view !== "screen" || !state.paired || state.appsRequest) return;
  const request = new AbortController();
  state.appsRequest = request;
  render();
  try {
    const result = await api("/api/apps", undefined, { signal: request.signal });
    if (request.signal.aborted || !state.paired) return;
    const selected = $("app").value;
    const options = result.apps.map((app) => selectOption(`${app.label} · ${app.component.split("/")[0]}`, app.component));
    $("app").replaceChildren(...(options.length ? options : [selectOption("没有可启动的应用", "")]));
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

// A screen visit owns its reads and actions. Never replay a cancelled write.
let toolActions = new AbortController();

function toolsActive() {
  return state.paired && !state.suspended && state.view === "screen";
}

function cancelToolRead(key) {
  state[key]?.abort();
  state[key] = null;
}

function stopToolRequests() {
  clearTimeout(state.scriptRunsTimer);
  state.scriptRunsTimer = null;
  for (const key of ["tasksRequest", "scriptsRequest", "scriptRunsRequest", "filesRequest", "notificationsRequest"]) cancelToolRead(key);
  toolActions.abort();
  toolActions = new AbortController();
  if (state.fileBusy) panelNotice("files-notice", "请求已中断，请先确认手机上的操作结果。");
  state.fileBusy = state.clipboardBusy = false;
  state.taskBusy = state.scriptSaving = state.scriptStopping = state.scriptSubmitting = state.scriptDeleting = false;
}

function refreshToolData() {
  if ($("files-card").open) void refreshFiles();
  if ($("notifications-card").open && !state.notificationsLoaded) void refreshNotifications();
  void refreshTasks();
  void refreshScripts();
  void refreshScriptRuns();
}

function panelNotice(id, message = "", tone = "") {
  const notice = $(id);
  notice.textContent = message;
  notice.dataset.tone = tone;
  notice.hidden = !message;
}

function toolError(error, id) {
  if (error.status === 401) {
    requirePairing();
    showMessage(friendly(error));
    return;
  }
  const validation = id === "script-editor-error" && error.status === 400;
  panelNotice(id, validation ? error.message : friendly(error), "error");
}

async function readToolList(key, path, apply, notice = "script-result") {
  if (!toolsActive() || state[key]) return;
  const request = new AbortController();
  state[key] = request;
  renderToolControls();
  try {
    const result = await api(path, undefined, { signal: request.signal });
    if (!request.signal.aborted) apply(result);
  } catch (error) {
    if (!request.signal.aborted) toolError(error, notice);
  } finally {
    if (state[key] === request) {
      state[key] = null;
      renderToolTabs();
      renderToolControls();
    }
  }
}

async function postTool(path, body, busy, notice = "script-result") {
  if (!toolsActive() || state[busy]) return;
  const { signal } = toolActions;
  state[busy] = true;
  panelNotice(notice);
  renderToolControls();
  try {
    const result = await api(path, body, { signal });
    if (!signal.aborted) return result;
  } catch (error) {
    if (!signal.aborted) toolError(error, notice);
  } finally {
    if (!signal.aborted) {
      state[busy] = false;
      renderToolControls();
    }
  }
}

function toolElement(tag, className, text) {
  const node = document.createElement(tag);
  if (className) node.className = className;
  if (text != null) node.textContent = text;
  return node;
}

function toolBadge(text, tone) {
  const badge = toolElement("small", "tool-badge", text);
  if (tone) badge.dataset.tone = tone;
  return badge;
}

function renderToolTabs() {
  $("tab-control").textContent = observing() ? "旁观" : "操控";
  for (const tab of toolTabs) {
    const selected = state.toolTab === tab.dataset.toolTab;
    tab.setAttribute("aria-selected", String(selected));
    tab.tabIndex = selected ? 0 : -1;
    $(tab.getAttribute("aria-controls")).hidden = !selected;
  }
  $("tasks-badge").textContent = String(state.tasks.length);
  const running = anyRunning();
  $("scripts-badge").textContent = state.recording ? `录制 ${state.recording.steps.length}` :
    running ? "运行中" : String(state.scripts.length);
  $("tab-scripts").classList.toggle("recording", !!state.recording);
  if (running) $("tab-scripts").dataset.running = "true";
  else delete $("tab-scripts").dataset.running;
}

function selectToolTab(name) {
  if (!["control", "tasks", "scripts"].includes(name)) return;
  state.toolTab = name;
  try { localStorage.setItem("abolt.toolTab", name); } catch { /* Optional preference. */ }
  renderToolTabs();
  renderToolControls();
  if (name === "tasks") void refreshTasks();
  if (name === "scripts") {
    void refreshScripts();
    void refreshScriptRuns();
  } else {
    scheduleScriptRunsPoll();
  }
}

function renderToolControls() {
  renderTransferControls();
  $("notifications-refresh").disabled = !toolsActive() || !!state.notificationsRequest;
  const writable = canControl() && !state.taskBusy;
  $("tasks-scope-note").textContent = observing()
    ? `当前为 ${screenName(state.workspace)}只读旁观，可查看运行中应用；接管或切回${screenName(otherScreen())}后可执行切换与结束操作。`
    : "点击「切换」可将应用拉到当前屏前台；另一块虚拟屏正在使用的应用不可抢占。";
  $("tasks-refresh").disabled = !toolsActive() || !!state.tasksRequest || state.taskBusy;
  $("tasks-clear").disabled = !writable || !state.tasks.some(t => t.workspace === state.workspace);
  for (const button of $("tasks-list").querySelectorAll("button:not([data-locked])")) {
    button.disabled = !writable;
  }

  const script = selectedScript();
  const active = activeWorkspaceRun();
  const editing = state.scriptSaving || state.scriptDeleting;
  renderRecording();
  $("scripts-refresh").disabled = !toolsActive() || !!state.scriptsRequest || editing;
  $("script-runs-refresh").disabled = !toolsActive() || !!state.scriptRunsRequest;
  $("script-editor").hidden = !state.scriptEditorOpen;
  $("script-new").disabled = editing || !!state.recording;
  for (const field of $("script-editor").querySelectorAll("button, textarea, input, select")) field.disabled = editing;
  $("script-detail").hidden = !script;
  $("script-run").disabled = !script || !canControl() || !!active || state.scriptSubmitting || editing;
  $("script-stop").hidden = !stoppableRun();
  $("script-stop").disabled = state.scriptStopping;
  $("script-edit").disabled = !script || editing || !!state.recording;
  $("script-delete").disabled = !script || editing || state.scriptSubmitting || active?.script === script.name;
}

function manualToolsAvailable() {
  return toolsActive() && state.statusFresh && !state.changingOwner && !observing() && !state.streamReadOnly;
}

function renderTransferControls() {
  const manual = manualToolsAvailable();
  $("clipboard-pull").disabled = !toolsActive() || state.clipboardBusy;
  $("clipboard-text").readOnly = state.clipboardBusy;
  $("clipboard-push").disabled = $("clipboard-paste-push").disabled = !manual || state.clipboardBusy;
  const busy = !toolsActive() || !!state.filesRequest || state.fileBusy || !!state.upload;
  $("files-refresh").disabled = $("files-pick").disabled = busy;
  $("files-dropzone").setAttribute("aria-disabled", String(busy));
  for (const button of $("files-list").querySelectorAll("button")) {
    button.disabled = busy || (button.dataset.action === "install" && !manual);
  }
}

async function syncClipboard(action) {
  if (!toolsActive() || state.clipboardBusy || (action !== "pull" && !manualToolsAvailable())) return;
  const { signal } = toolActions;
  const workspace = state.workspace;
  const revision = ownerOf()?.revision;
  const field = $("clipboard-text");
  const note = message => panelNotice("clipboard-note", message);
  state.clipboardBusy = true;
  renderTransferControls();
  note("");
  try {
    if (action === "pull") {
      const { text } = await api("/api/clipboard", undefined, { signal });
      if (signal.aborted) return;
      field.value = text;
      note("已读取手机剪贴板。");
      try {
        await navigator.clipboard.writeText(text);
        if (!signal.aborted) note("已读取并复制到本机剪贴板。");
      } catch { /* The text is still available for manual copying. */ }
      return;
    }
    let text = field.value;
    if (action === "paste") {
      try { text = await navigator.clipboard.readText(); }
      catch {
        if (!signal.aborted) note("无法读取本机剪贴板，请手动粘贴到文本框，再点击「发到手机」。");
        return;
      }
    }
    if (signal.aborted) return;
    if (!manualToolsAvailable() || workspace !== state.workspace || revision !== ownerOf()?.revision) {
      note("屏幕或控制权已变化，请确认后重新发送。");
      return;
    }
    if (text.length > field.maxLength) { note("剪贴板内容超过 4000 个字符，请缩短后再发送。"); return; }
    field.value = text;
    await api("/api/clipboard", { workspace, text }, { signal });
    if (!signal.aborted) panelNotice("clipboard-note", "已写入手机剪贴板。", "ok");
  } catch (error) {
    if (!signal.aborted) toolError(error, "clipboard-note");
  } finally {
    if (!signal.aborted) {
      state.clipboardBusy = false;
      renderTransferControls();
    }
  }
}

$("clipboard-pull").addEventListener("click", () => void syncClipboard("pull"));
$("clipboard-push").addEventListener("click", () => void syncClipboard("push"));
$("clipboard-paste-push").addEventListener("click", () => void syncClipboard("paste"));

function fileSize(bytes) {
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (bytes >= 1024 && i < units.length - 1) { bytes /= 1024; i++; }
  return `${bytes.toFixed(i ? 1 : 0)} ${units[i]}`;
}

function renderFile(file) {
  const row = toolElement("li", "file-row");
  const name = toolElement("strong", "file-name", file.name);
  const time = new Date(file.modified_ms).toLocaleString("zh-CN", {
    month: "2-digit", day: "2-digit", hour: "2-digit", minute: "2-digit", hour12: false,
  });
  const meta = toolElement("small", "panel-meta", `${fileSize(file.size)} · ${time}`);
  const actions = toolElement("div", "row wrap transfer-actions");
  const button = (action, title, handler) => {
    const node = toolElement("button", "", title);
    node.type = "button";
    node.dataset.action = action;
    node.addEventListener("click", handler);
    actions.append(node);
  };
  button("download", "下载", () => {
    const link = document.createElement("a");
    link.href = "/api/files/download?name=" + encodeURIComponent(file.name);
    link.download = file.name;
    link.click();
  });
  if (file.is_apk === true) button("install", "安装", () => void fileAction("install", file.name));
  button("delete", "删除", () => void fileAction("delete", file.name));
  row.append(name, meta, actions);
  return row;
}

function refreshFiles(message = "") {
  if (state.fileBusy || state.upload || state.filesRequest || !toolsActive()) return;
  panelNotice("files-notice", message || "正在读取下载目录…", message ? "ok" : "");
  $("files-empty").hidden = true;
  return readToolList("filesRequest", "/api/files", ({ files }) => {
    $("files-badge").textContent = String(files.length);
    $("files-list").replaceChildren(...files.map(renderFile));
    $("files-empty").hidden = files.length !== 0;
    panelNotice("files-notice", message, "ok");
  }, "files-notice");
}

async function fileAction(action, name) {
  const install = action === "install";
  if ($("files-refresh").disabled || (install && !manualToolsAvailable())) return;
  if (!install && !window.confirm(`确认从手机下载目录删除「${name}」？`)) return;
  const { signal } = toolActions;
  const body = install ? { workspace: state.workspace, name } : { name };
  state.fileBusy = true;
  renderTransferControls();
  panelNotice("files-notice", install ? `正在安装「${name}」，请稍候…` : `正在删除「${name}」…`);
  try {
    await api(install ? "/api/files/install" : "/api/files/delete", body, { signal, timeout: install ? 70000 : 20000 });
    if (signal.aborted) return;
    state.fileBusy = false;
    if (install) {
      panelNotice("files-notice", `已安装「${name}」。`, "ok");
      void refreshApps();
    } else void refreshFiles(`已删除「${name}」。`);
  } catch (error) {
    if (!signal.aborted) toolError(error, "files-notice");
  } finally {
    if (!signal.aborted) {
      state.fileBusy = false;
      renderTransferControls();
    }
  }
}

function uploadFile(file) {
  if (!file || state.fileBusy || state.upload || !toolsActive()) return;
  if (file.size > 256 * 1024 * 1024) {
    panelNotice("files-notice", "单个文件不能超过 256 MiB。", "error");
    return;
  }
  const exists = Array.from($("files-list").querySelectorAll(".file-name")).some(node => node.textContent === file.name);
  if (exists && !window.confirm(`手机已有「${file.name}」，确认覆盖？`)) return;
  // A mobile picker can resume the page and trigger a list refresh before change.
  cancelToolRead("filesRequest");
  const request = new XMLHttpRequest();
  state.upload = request;
  renderTransferControls();
  const progress = $("files-progress");
  const update = percent => {
    progress.querySelector("progress").value = percent;
    progress.querySelector("span").textContent = percent + "%";
  };
  update(0);
  progress.hidden = false;
  panelNotice("files-notice", `正在上传「${file.name}」…`);
  const finish = error => {
    if (state.upload !== request) return;
    state.upload = null;
    progress.hidden = true;
    renderTransferControls();
    if (!state.paired) return;
    if (error) toolError(error, "files-notice");
    else {
      const message = `已上传「${file.name}」。`;
      panelNotice("files-notice", message, "ok");
      void refreshFiles(message);
    }
  };
  try {
    request.open("POST", "/api/files/upload");
    request.timeout = 185000;
    request.responseType = "json";
    request.setRequestHeader("Content-Type", "application/octet-stream");
    request.setRequestHeader("X-File-Name", encodeURIComponent(file.name));
    request.upload.onprogress = event => {
      if (event.lengthComputable && event.total) update(Math.floor(event.loaded * 100 / event.total));
    };
    request.onload = () => {
      if (request.status === 200 && request.response?.uploaded) finish();
      else finish(new APIError(request.response?.error || `上传失败 (${request.status})`, request.status));
    };
    request.onerror = () => finish(new Error("上传失败，请检查网络连接。"));
    request.ontimeout = () => finish(new Error("上传超时，请刷新目录确认结果。"));
    request.onabort = () => finish(new Error("上传已取消。"));
    request.send(file);
  } catch (error) { finish(error); }
}

$("files-card").addEventListener("toggle", () => { if ($("files-card").open) void refreshFiles(); });
$("files-refresh").addEventListener("click", () => void refreshFiles());
$("files-pick").addEventListener("click", () => $("files-input").click());
$("files-input").addEventListener("change", event => {
  const file = event.target.files[0];
  event.target.value = "";
  uploadFile(file);
});
const dropzone = $("files-dropzone");
dropzone.addEventListener("dragover", event => {
  event.preventDefault();
  if (!$("files-pick").disabled) dropzone.classList.add("dragging");
});
dropzone.addEventListener("dragleave", () => dropzone.classList.remove("dragging"));
dropzone.addEventListener("drop", event => {
  event.preventDefault();
  dropzone.classList.remove("dragging");
  if ($("files-pick").disabled) return;
  if (event.dataTransfer.files.length !== 1) {
    panelNotice("files-notice", "每次请拖放一个文件。", "error");
    return;
  }
  uploadFile(event.dataTransfer.files[0]);
});

function clearNotificationResults() {
  cancelToolRead("notificationsRequest");
  state.notificationsLoaded = false;
  $("notifications-list").replaceChildren();
  $("notifications-badge").textContent = "0";
  $("notifications-empty").hidden = true;
  panelNotice("notifications-notice");
}

function resetNotifications() {
  clearNotificationResults();
  $("notifications-card").open = false;
  $("notifications-query").value = "";
  $("notifications-window").value = "3600";
}

function renderNotification(item) {
  const row = toolElement("li", "notif-card");
  const head = toolElement("div", "row notif-head");
  const time = item.when_ms ? new Date(item.when_ms).toLocaleTimeString("zh-CN", {
    hour: "2-digit", minute: "2-digit", hour12: false,
  }) : "—";
  head.append(toolElement("bdi", "notif-package", item.package), toolElement("small", "", time));
  if (item.ongoing) head.append(toolBadge("常驻"));
  row.append(head);
  if (item.title) row.append(toolElement("strong", "notif-title", item.title));

  const body = item.big_text || item.text || "";
  const lines = (item.lines || []).filter(line => line && !body.includes(line));
  if (body) row.append(toolElement("p", "notif-body", body));
  if (lines.length) row.append(toolElement("p", "notif-lines", lines.slice(0, 3).join("\n")));

  const actions = toolElement("div", "row wrap transfer-actions");
  if (item.code) {
    const copyCode = toolElement("button", "primary", `复制验证码 ${item.code}`);
    copyCode.type = "button";
    copyCode.dataset.copyCode = item.code;
    actions.append(toolBadge(item.code, "ok"), copyCode);
  }
  const copyText = toolElement("button", "", "复制正文");
  copyText.type = "button";
  copyText.dataset.copyText = body || lines.join("\n");
  copyText.disabled = !copyText.dataset.copyText;
  actions.append(copyText);
  row.append(actions);
  return row;
}

function refreshNotifications() {
  if (!toolsActive() || !$("notifications-card").open) return;
  const query = new URLSearchParams({
    since_sec: $("notifications-window").value, query: $("notifications-query").value.trim(), limit: "20",
  });
  clearNotificationResults();
  panelNotice("notifications-notice", "正在读取系统通知…");
  return readToolList("notificationsRequest", "/api/notifications?" + query, result => {
    const disabled = result.enabled === false;
    const items = disabled ? [] : result.notifications || [];
    $("notifications-list").replaceChildren(...items.map(renderNotification));
    $("notifications-badge").textContent = String(items.length);
    $("notifications-empty").hidden = disabled || items.length > 0;
    panelNotice("notifications-notice", disabled ? "系统通知读取已关闭，可在「设备管理」中重新开启。" : "");
    state.notificationsLoaded = true;
  }, "notifications-notice");
}

$("notifications-card").addEventListener("toggle", () => {
  if ($("notifications-card").open && !state.notificationsLoaded && !state.notificationsRequest) void refreshNotifications();
});
$("notifications-query").addEventListener("keydown", event => {
  if (event.key !== "Enter" || event.isComposing) return;
  event.preventDefault();
  void refreshNotifications();
});
$("notifications-window").addEventListener("change", () => void refreshNotifications());
$("notifications-refresh").addEventListener("click", () => void refreshNotifications());
$("notifications-list").addEventListener("click", async event => {
  const button = event.target.closest("button[data-copy-code], button[data-copy-text]");
  if (!button || button.disabled || !toolsActive()) return;
  const { copyCode, copyText } = button.dataset;
  try {
    await navigator.clipboard.writeText(copyCode ?? copyText);
    if (button.isConnected) panelNotice("notifications-notice", copyCode ? "已复制验证码。" : "已复制正文。", "ok");
  } catch {
    if (button.isConnected) panelNotice("notifications-notice", "无法写入剪贴板，请选中文字手动复制。", "error");
  }
});

function refreshTasks() {
  return readToolList("tasksRequest", "/api/tasks", result => {
    state.tasks = result.tasks || [];
    state.tasksLoaded = true;
    renderTasksList();
  }, "tasks-notice");
}

function onOtherVirtualScreen(task) {
  return (task.workspace === "human" || task.workspace === "ai") && task.workspace !== state.workspace;
}

function renderTasksList() {
  const list = $("tasks-list");
  $("tasks-empty").hidden = !!state.tasks.length;
  list.hidden = !state.tasks.length;
  list.replaceChildren(...state.tasks.map(task => {
    const otherVirtual = onOtherVirtualScreen(task);
    const current = task.workspace === state.workspace;
    const where = current ? "当前屏" : otherVirtual ? screenName(task.workspace) :
      task.workspace === "primary" ? "主屏" : "其他屏";
    const card = toolElement("div", "task-card");
    const head = toolElement("div", "row wrap task-head");
    head.append(toolElement("strong", "", task.label || task.package_name),
      toolBadge(where, current ? "ok" : otherVirtual ? "warn" : ""));
    if (task.visible) head.append(toolBadge("前台"));
    const pkg = toolElement("div", "panel-meta", task.package_name);
    pkg.title = task.top_activity || task.package_name;
    const actions = toolElement("div", "row wrap task-actions");
    function action(mode, text, locked) {
      const button = toolElement("button", mode === "force" ? "danger-btn" : "", text);
      button.type = "button";
      if (locked) button.dataset.locked = "true";
      button.disabled = locked || !canControl() || state.taskBusy;
      button.addEventListener("click", () => void taskAction(mode, task));
      actions.append(button);
    }
    action("focus", otherVirtual ? "另一屏使用中" : "切换", otherVirtual);
    action("close", "关闭", otherVirtual);
    action("force", task.protected ? "受保护" : "强停", otherVirtual || task.protected);
    card.append(head, pkg, actions);
    return card;
  }));
}

async function taskAction(action, task) {
  if (!canControl() || state.taskBusy || (task && onOtherVirtualScreen(task))) return;
  const workspace = state.workspace;
  const body = { workspace };
  const label = task?.label || task?.package_name;
  if (action === "clear") {
    if (!state.tasks.some(t => t.workspace === workspace) ||
        !window.confirm(`确定清空${screenName(workspace)}上的所有任务吗？`)) return;
  } else {
    if (action === "force" && (task.protected || !window.confirm(`确定强停「${label}」吗？未保存的内容可能丢失。`))) return;
    body.task_id = task.task_id;
    if (action !== "focus") body.mode = action;
  }
  const path = action === "force" ? "close" : action;
  const result = await postTool(`/api/tasks/${path}`, body, "taskBusy", "tasks-notice");
  if (!toolsActive()) return;
  if (result) {
    const messages = {
      focus: `已将「${label}」切换到${screenName(workspace)}。`,
      close: `已关闭「${label}」。`,
      force: `已强停「${label}」。`,
      clear: `已清理${screenName(workspace)}上的 ${result.removed} 个任务。`,
    };
    panelNotice("tasks-notice", messages[action], "ok");
  }
  cancelToolRead("tasksRequest");
  void refreshTasks();
  void refreshStatus();
}

const recordingLimit = 30;
const recordedKeys = new Set(["back", "enter", "delete", "tab", "home"]);

function renderRecording() {
  const recording = state.recording;
  const count = recording?.steps.length || 0;
  const button = $("script-record");
  button.disabled = !recording && (!canControl() || state.scriptSaving || state.scriptDeleting);
  button.classList.toggle("danger-btn", !!recording);
  button.textContent = recording ? `停止录制 (${count}步)` : "开始录制";
  $("record-banner").hidden = !recording;
  $("record-count").textContent = String(count);
  $("record-undo").disabled = !recording?.actions.length;
}

function startRecording() {
  if (!canControl() || state.recording || $("script-record").disabled) return;
  if (state.scriptEditorOpen && $("script-json").value.trim() &&
      !window.confirm("开始录制将关闭当前编辑器，未保存的修改会丢失。继续吗？")) return;
  closeScriptEditor();
  state.recording = { actions: [], steps: [], workspace: state.workspace };
  panelNotice("script-result");
  renderToolTabs();
  renderToolControls();
}

function recordAction(step, start = performance.now(), end = start) {
  const recording = state.recording;
  if (!recording || observing() || recording.workspace !== state.workspace) return;
  const action = { step, start, end };
  recording.actions.push(action);
  updateRecording(recording);
  return action;
}

// Keep waits attached to the following action. Undo and delayed input acknowledgements
// can then rebuild the timeline without leaving a stray sleep or reordering actions.
function updateRecording(recording) {
  if (recording !== state.recording && recording !== state.recordDraft) return;
  const steps = [];
  let lastEnd, field;
  for (const action of recording.actions) {
    if (!action.step || steps.length >= recordingLimit) continue;
    const gap = action.start - lastEnd;
    if (gap > 700 && steps.length + 1 < recordingLimit) {
      steps.push({ op: "sleep", ms: Math.min(3000, Math.round(gap / 100) * 100) });
    }
    action.index = steps.length;
    const step = action.step;
    if (step.op === "set_text") {
      steps.push(field ? { ...step, ...field } : step);
    } else {
      field = action.field;
      steps.push(step);
    }
    lastEnd = action.end;
  }
  recording.steps = steps;
  if (recording === state.recordDraft) {
    // A late match may refine an untouched draft, never an edit or a save in progress.
    const editor = $("script-json");
    if (!state.paired || state.scriptSaving || editor.value !== recording.json) return;
    recording.json = recordedJSON(recording);
    editor.value = recording.json;
    showTextHint(readEditorScript());
    return;
  }
  if (steps.length >= recordingLimit) {
    finishRecording("已达到 30 步上限，自动停止录制");
    return;
  }
  renderRecording();
  renderToolTabs();
}

function recordedJSON(recording) {
  return JSON.stringify({ name: recording.name, title: "录制脚本", steps: recording.steps }, null, 2);
}

function showTextHint(script) {
  const missing = [];
  if (Array.isArray(script?.steps)) script.steps.forEach((step, i) => {
    if (step?.op === "set_text" && !String(step.query || "").trim()) missing.push(i + 1);
  });
  panelNotice("record-text-hint", missing.length ?
    `第 ${missing.join("、")} 步需要定位输入框。请在 set_text 中补充 query，例如 "query": "搜索"（输入框提示文字或资源 ID）。` : "");
}

function openRecordDraft() {
  const draft = state.recordDraft;
  if (!draft || !state.paired) return;
  selectToolTab("scripts");
  state.scriptEditorOpen = true;
  $("script-editor-title").textContent = "录制脚本 · 未保存";
  $("script-json").value = draft.json;
  $("script-schedule").open = false;
  try {
    const script = readEditorScript();
    syncScheduleControls(script);
    showTextHint(script);
  } catch {
    panelNotice("schedule-notice", "草稿尚未编辑完成，请先补全 JSON。");
  }
  renderToolControls();
  panelNotice("script-result", draft.message + "。草稿已保留，请确认后保存。", "ok");
  $("script-json").focus();
}

function finishRecording(message = "录制已停止") {
  const recording = state.recording;
  if (!recording) return;
  state.recording = null;
  const now = new Date();
  const stamp = [now.getHours(), now.getMinutes()].map(n => String(n).padStart(2, "0")).join("");
  const base = `recorded_${stamp}`;
  recording.name = base;
  while (state.scripts.some(script => script.name === recording.name)) {
    recording.name = `${base}_${randomID().slice(0, 6)}`;
  }
  recording.json = recordedJSON(recording);
  recording.message = message;
  state.recordDraft = recording;
  openRecordDraft();
}

async function inspectTap(recording, action) {
  const tap = action.step;
  try {
    const hit = await api("/api/record/inspect", { workspace: recording.workspace, x: tap.x, y: tap.y },
      { signal: toolActions.signal, timeout: 3500 });
    if (!hit?.matched || !hit.query || recording.steps[action.index] !== tap ||
        (recording !== state.recording && recording !== state.recordDraft)) return;
    const target = { query: hit.query };
    if (hit.index > 0) target.index = hit.index;
    if (hit.editable) action.field = target;
    else action.step = { op: "click_text", ...target };
    updateRecording(recording);
  } catch {
    // Inspection is optional. The coordinate tap remains usable offline or on a miss.
  }
}

function recordGesture(gesture, end) {
  const recording = state.recording;
  if (!recording || recording !== gesture.recording || observing()) return;
  const [x1, y1] = gesture.start;
  const [x2, y2] = end;
  const now = performance.now();
  const duration = now - gesture.startTime;
  if (Math.hypot(x2 - x1, y2 - y1) > 18) {
    recordAction({ op: "swipe", x1, y1, x2, y2, duration_ms: Math.max(100, Math.min(700, Math.round(duration))) },
      gesture.startTime, now);
  } else if (duration < 600) {
    const action = recordAction({ op: "tap", x: x2, y: y2 }, gesture.startTime, now);
    if (action && $("record-semantic").checked) void inspectTap(recording, action);
  }
}

// Only the bridge's insert/text operations reject password fields. Reserve the
// position now, but add characters to the draft only after a successful reply.
function trackRecordedInput(event) {
  const recording = state.recording;
  if (!recording || observing()) return;
  if (event.action === "key" && !event.modifiers && recordedKeys.has(event.value)) {
    recordAction({ op: "key", key: event.value });
    return;
  }
  if (event.action !== "insert" || !event.value) return;
  const now = performance.now();
  const previous = recording.actions.at(-1);
  const action = previous?.typing && now - previous.end <= 700 ? previous : recordAction(null, now);
  if (!action) return;
  action.typing = true;
  action.end = now;
  action.pending = (action.pending || 0) + 1;
  // Non-enumerable so no recording metadata goes onto the wire.
  Object.defineProperty(event, "onRecordedInput", { value: ok => {
    action.pending--;
    if (!recording.actions.includes(action)) return;
    if (ok) {
      action.step = { op: "set_text", text: (action.step?.text || "") + event.value };
    } else if (!action.step && !action.pending) {
      recording.actions.splice(recording.actions.indexOf(action), 1);
    }
    updateRecording(recording);
  } });
}

function refreshScripts() {
  return readToolList("scriptsRequest", "/api/scripts", result => {
    const previous = selectedScript();
    state.scripts = result.scripts || [];
    state.nextRuns = result.next_runs || {};
    state.scriptsLoaded = true;
    renderScriptsList(previous);
    if (!anyRunning()) scheduleScriptRunsPoll();
  });
}

function selectedScript() {
  return state.scripts.find(script => script.name === state.selectedScriptName);
}

function renderScriptsList(previous) {
  const list = $("scripts-list");
  if (!selectedScript()) state.selectedScriptName = state.scripts[0]?.name || "";
  list.hidden = !state.scripts.length;
  $("scripts-note").hidden = !!state.scripts.length;
  list.replaceChildren(...state.scripts.map(script => {
    const button = toolElement("button", "script-item");
    button.type = "button";
    button.dataset.name = script.name;
    button.append(toolElement("strong", "", script.title || script.name),
      toolBadge(`${script.steps?.length || 0} 步`),
      toolElement("span", "panel-meta", script.description || script.name));
    if (script.schedule?.enabled) button.append(toolBadge(`定时 · ${script.schedule.cron}`, "schedule"));
    button.addEventListener("click", () => {
      if (state.selectedScriptName === script.name) return;
      state.selectedScriptName = script.name;
      panelNotice("script-result");
      renderSelectedScript();
      renderToolControls();
    });
    return button;
  }));
  renderSelectedScript(previous);
}

function scriptTime(value) {
  return value ? new Date(value).toLocaleString("zh-CN", { hour12: false }) : "";
}

function localRunTime(value) {
  const time = new Date(value);
  if (!value || !Number.isFinite(time.getTime())) return "—";
  const pad = n => String(n).padStart(2, "0");
  return `${time.getFullYear()}-${pad(time.getMonth() + 1)}-${pad(time.getDate())} ${pad(time.getHours())}:${pad(time.getMinutes())}`;
}

function renderScheduleInfo(script) {
  const info = $("script-schedule-info");
  const schedule = script?.schedule;
  info.hidden = !script;
  info.replaceChildren();
  if (!script) return;
  info.append(toolBadge(schedule?.enabled ? "定时已启用" : "定时已关闭", schedule?.enabled ? "schedule" : ""));
  if (!schedule) return;
  const ws = schedule.workspace || "ai";
  info.append(toolElement("span", "", `Cron · ${schedule.cron || "—"}`),
    toolElement("span", "", `${screenName(ws)} (${ws}) · ${schedule.wake_if_asleep ? "休眠时自动唤醒" : "不自动唤醒"}`));
  if (schedule.enabled) {
    info.append(toolElement("strong", "", `下次预计执行：${localRunTime(state.nextRuns[script.name])}`));
  }
}

function renderSelectedScript(previous) {
  const script = selectedScript();
  for (const button of $("scripts-list").children) {
    const selected = button.dataset.name === state.selectedScriptName;
    button.classList.toggle("active", selected);
    button.setAttribute("aria-pressed", String(selected));
  }
  $("script-detail-title").textContent = script?.title || script?.name || "";
  $("script-detail-meta").textContent = [script?.name, scriptTime(script?.updated_at)].filter(Boolean).join(" · ");
  $("script-desc").textContent = script?.description || "";
  $("script-desc").hidden = !script?.description;
  renderScheduleInfo(script);
  // Refreshing the list on tab changes should preserve an unchanged form.
  if (previous && previous.name === script?.name && JSON.stringify(previous.params) === JSON.stringify(script.params)) return;
  const params = $("script-params");
  params.replaceChildren();
  params.hidden = !script?.params?.length;
  for (const p of script?.params || []) {
    const label = document.createElement("label");
    label.textContent = `${p.name}${p.required ? " *" : ""}`;
    const input = document.createElement("input");
    input.type = "text";
    input.dataset.paramName = p.name;
    input.required = !!p.required;
    input.value = p.default || "";
    input.placeholder = p.description || "";
    input.maxLength = 1000;
    label.append(input);
    params.append(label);
  }
}

const scriptTemplate = {
  name: "open_site_demo",
  title: "打开网页并提取文字",
  description: "等待页面加载，命中关键字时提取文字到 result，未命中时返回上一页。",
  params: [
    { name: "url", description: "目标网址", default: "https://115.com", required: true },
    { name: "keyword", description: "等待出现的关键字", default: "115", required: false },
  ],
  steps: [
    { op: "open_url", url: "{{url}}" },
    { op: "if_text", query: "{{keyword}}", timeout_sec: 8,
      then_steps: [{ op: "extract_text", query: "{{keyword}}", save_as: "result", retry: 2, retry_delay_ms: 500 }],
      else_steps: [{ op: "key", key: "back" }] },
  ],
};

function syncSchedulePreset() {
  const cron = $("schedule-cron").value.trim();
  const preset = $("schedule-preset");
  preset.value = Array.from(preset.options).some(option => option.value === cron) ? cron : "";
}

function syncScheduleControls(script) {
  const schedule = script?.schedule;
  $("schedule-enabled").checked = !!schedule?.enabled;
  $("schedule-cron").value = schedule?.cron || "";
  $("schedule-ws").value = schedule?.workspace || "ai";
  // The server omits false on saved schedules. Only brand-new schedules default to wake.
  $("schedule-wake").checked = !schedule || !!schedule.wake_if_asleep;
  syncSchedulePreset();
  panelNotice("schedule-notice");
}

function readEditorScript() {
  const script = JSON.parse($("script-json").value);
  if (!script || typeof script !== "object" || Array.isArray(script)) throw new Error("脚本 JSON 必须是一个对象。");
  return script;
}

function updateSchedule(event) {
  let script;
  try {
    script = readEditorScript();
  } catch {
    panelNotice("schedule-notice", "请先补全脚本 JSON，再调整定时设置。原文已保留。");
    return;
  }
  if (event.target.id === "schedule-preset") {
    if (!event.target.value) {
      $("schedule-cron").focus();
      return;
    }
    $("schedule-cron").value = event.target.value;
  }
  syncSchedulePreset();
  const enabled = $("schedule-enabled").checked;
  const cron = $("schedule-cron").value.trim();
  if (!enabled && !cron) {
    delete script.schedule;
  } else {
    script.schedule = { ...script.schedule, enabled, cron, workspace: $("schedule-ws").value,
      wake_if_asleep: $("schedule-wake").checked };
  }
  // Leave the Cron input untouched, including spaces between unfinished fields.
  $("script-json").value = JSON.stringify(script, null, 2);
  panelNotice("script-editor-error");
  panelNotice("schedule-notice", enabled && !cron ? "请选择预设或输入五段 Cron 表达式。" : "");
}

function fillScriptJSON(value) {
  $("script-json").value = JSON.stringify(value, null, 2);
  syncScheduleControls(value);
  showTextHint(value);
  panelNotice("script-editor-error");
}

function openScriptEditor(script) {
  if (state.recordDraft && !window.confirm("要放弃当前未保存的录制草稿吗？")) return;
  if (state.recordDraft) closeScriptEditor();
  state.scriptEditorOpen = true;
  $("script-editor-title").textContent = script ? `编辑脚本 · ${script.name}` : "新建脚本";
  panelNotice("script-result");
  panelNotice("script-editor-error");
  $("script-schedule").open = !!script?.schedule;
  if (script) {
    const clean = { ...script };
    delete clean.updated_at;
    fillScriptJSON(clean);
  } else if (!$("script-json").value.trim()) {
    fillScriptJSON(scriptTemplate);
  }
  renderToolControls();
  $("script-json").focus();
}

function closeScriptEditor(keepDraft = false) {
  if (!keepDraft) state.recordDraft = null;
  state.scriptEditorOpen = false;
  $("script-editor").hidden = true;
  $("script-json").value = "";
  panelNotice("schedule-notice");
  panelNotice("record-text-hint");
  panelNotice("script-editor-error");
}

function formatScriptJSON() {
  try {
    fillScriptJSON(JSON.parse($("script-json").value));
  } catch (error) {
    panelNotice("script-editor-error", error.message, "error");
  }
}

async function saveScript() {
  let parsed;
  try {
    parsed = readEditorScript();
  } catch (error) {
    panelNotice("script-editor-error", error.message, "error");
    return;
  }
  const res = await postTool("/api/scripts/save", { script: parsed }, "scriptSaving", "script-editor-error");
  if (!res) return;
  closeScriptEditor();
  cancelToolRead("scriptsRequest");
  state.selectedScriptName = res.script.name;
  delete state.nextRuns[res.script.name];
  state.scripts = [res.script, ...state.scripts.filter(script => script.name !== res.script.name)];
  renderScriptsList();
  renderToolTabs();
  panelNotice("script-result", `已保存脚本「${res.script.title || res.script.name}」`, "ok");
  void refreshScripts();
}

async function deleteSelectedScript() {
  const script = selectedScript();
  if (!script || $("script-delete").disabled || !window.confirm(`确定删除脚本「${script.title || script.name}」吗？`)) return;
  const res = await postTool("/api/scripts/delete", { name: script.name }, "scriptDeleting");
  if (!res) return;
  cancelToolRead("scriptsRequest");
  state.scripts = state.scripts.filter(item => item.name !== script.name);
  renderScriptsList();
  renderToolTabs();
  panelNotice("script-result", `已删除脚本「${script.title || script.name}」。`, "ok");
  void refreshScripts();
}

function activeWorkspaceRun() {
  return state.scriptRuns.find(r => r.status === "running" && r.workspace_id === state.workspace);
}

function selectedRun() {
  return state.scriptRuns.find(run => run.run_id === state.selectedRunId);
}

function stoppableRun() {
  const run = selectedRun();
  return run?.status === "running" && (run.actor === "web" || run.actor === "schedule") ? run : null;
}

function anyRunning() {
  return state.scriptRuns.some(r => r.status === "running");
}

async function runSelectedScript() {
  const script = selectedScript();
  if (!script || !canControl() || activeWorkspaceRun() || $("script-run").disabled) return;
  const params = {};
  for (const input of $("script-params").querySelectorAll("input[data-param-name]")) {
    const name = input.dataset.paramName;
    if (input.required && input.value === "") {
      panelNotice("script-result", `请填写必填参数：${name}`, "error");
      input.focus();
      return;
    }
    params[name] = input.value;
  }
  clearGesture();
  resetTyping();
  const res = await postTool("/api/scripts/run", {
    workspace: state.workspace, name: script.name, params, async: true,
  }, "scriptSubmitting");
  if (!res) return;
  // A GET started before the 202 must not discard the newly accepted run.
  cancelToolRead("scriptRunsRequest");
  state.selectedRunId = res.run_id;
  state.scriptRuns = [res.run, ...state.scriptRuns.filter(r => r.run_id !== res.run_id)];
  renderScriptRuns();
  renderToolTabs();
  renderToolControls();
  scheduleScriptRunsPoll();
}

async function stopScript() {
  const active = stoppableRun();
  if (!active || state.scriptStopping) return;
  const res = await postTool("/api/scripts/stop", {
    run_id: active.run_id, workspace: active.workspace_id,
  }, "scriptStopping");
  if (!toolsActive()) return;
  if (res) panelNotice("script-result", `已请求停止脚本「${active.title || active.script}」。`, "ok");
  cancelToolRead("scriptRunsRequest");
  void refreshScriptRuns();
}

function scheduleScriptRunsPoll() {
  clearTimeout(state.scriptRunsTimer);
  state.scriptRunsTimer = null;
  if (!toolsActive() || state.scriptRunsRequest) return;
  const inPanel = state.toolTab === "scripts";
  if (anyRunning()) {
    state.scriptRunsTimer = setTimeout(() => void refreshScriptRuns(), inPanel ? 600 : 2500);
    return;
  }
  // A scheduled run may start and finish between visits to this tab.
  if (!inPanel) return;
  const times = Object.values(state.nextRuns).map(Date.parse).filter(Number.isFinite);
  if (!times.length) return;
  const due = Math.min(...times) - Date.now();
  state.scriptRunsTimer = setTimeout(() => {
    void refreshScripts();
    void refreshScriptRuns();
  }, Math.max(1500, Math.min(due + 1000, 60000)));
}

async function refreshScriptRuns() {
  if (!toolsActive() || state.scriptRunsRequest) return;
  clearTimeout(state.scriptRunsTimer);
  state.scriptRunsTimer = null;
  const wasRunning = anyRunning();
  await readToolList("scriptRunsRequest", "/api/scripts/runs", result => {
    const followingLatest = !state.selectedRunId || state.selectedRunId === state.scriptRuns[0]?.run_id;
    state.scriptRuns = result.runs || [];
    if (followingLatest || !selectedRun()) {
      state.selectedRunId = state.scriptRuns[0]?.run_id || "";
    }
    renderScriptRuns();
    if (wasRunning && !anyRunning()) {
      void refreshStatus();
      if (state.toolTab === "tasks") void refreshTasks();
    }
  });
  scheduleScriptRunsPoll();
}

const runStatuses = { running: "运行中", succeeded: "成功", failed: "失败", stopped: "已停止", skipped: "已跳过" };
const runActors = { web: "人工", mcp: "AI", schedule: "定时" };
const runReasons = {
  manual_control: "目标屏正由人工控制",
  workspace_busy: "目标屏正在执行其他操作",
  handover_in_progress: "目标屏正在交接控制权",
  awaiting_human: "正在等待人工协助",
  access_changed_or_cancelled: "控制权已变更或任务已取消",
  device_asleep: "手机正在休眠",
  device_locked: "手机尚未解锁",
  keyguard_locked: "手机尚未解锁",
  bfu_locked: "手机重启后尚未首次解锁",
  wrong_user: "手机未切回主用户",
  display_inactive: "目标虚拟屏处于休眠状态",
  display_unavailable: "目标虚拟屏暂不可用",
  "workspace status unavailable": "无法读取目标屏状态",
  "invalid script or schedule parameters": "脚本或定时参数无效",
};

function runReason(reason) {
  const key = reason.replace(/^can_act_reason=/, "");
  return Object.hasOwn(runReasons, key) ? runReasons[key] : reason;
}

function stepLog(item) {
  const mark = item.skipped ? "↷ 跳过" : item.ok ? "✓" : "✕ 失败";
  const parts = [`#${item.step} [${mark}] ${item.op} (${item.elapsed_ms}ms)`];
  const detail = item.detail || {};
  if (detail.attempts > 1) parts.push(`重试第 ${detail.attempts - 1} 次（共尝试 ${detail.attempts} 次）`);
  if (item.op === "if_text" && typeof detail.matched === "boolean") {
    const branch = detail.branch === "none" ? "无分支" : detail.branch || (detail.matched ? "then" : "else");
    parts.push(`${detail.matched ? "命中" : "未命中"}→${branch}`);
  }
  if (item.op === "extract_text" && detail.save_as) {
    parts.push(`提取 ${detail.save_as} = ${detail.value ?? ""}`);
  }
  if (item.reason) parts.push(runReason(item.reason));
  return parts.join(" · ");
}

function renderScriptOutputs(rec) {
  const entries = Object.entries(rec?.outputs || {});
  const list = $("script-output-list");
  const signature = JSON.stringify([rec?.run_id, entries]);
  // Keep keyboard focus and copy feedback during progress updates.
  if (list.dataset.signature === signature) return;
  list.dataset.signature = signature;
  $("script-outputs").hidden = !entries.length;
  panelNotice("script-copy-notice");
  list.replaceChildren(...entries.map(([key, value]) => {
    const row = toolElement("div", "script-output");
    const copy = toolElement("button", "", "复制");
    copy.type = "button";
    copy.setAttribute("aria-label", `复制 ${key} 的值`);
    copy.addEventListener("click", async () => {
      try {
        await navigator.clipboard.writeText(String(value));
        if (row.isConnected) panelNotice("script-copy-notice", `已复制 ${key} 的值。`);
      } catch {
        if (row.isConnected) panelNotice("script-copy-notice", "无法访问剪贴板，请选中变量值手动复制。");
      }
    });
    const pair = toolElement("span", "script-output-pair");
    pair.append(toolElement("strong", "", `${key} = `), toolElement("span", "", value));
    row.append(pair, copy);
    return row;
  }));
}

function renderScriptRuns() {
  const select = $("script-run-select");
  const rec = selectedRun();
  $("script-runs-empty").hidden = !!rec;
  $("script-runs-body").hidden = !rec;
  $("script-stop").hidden = !stoppableRun();
  renderScriptOutputs(rec);
  // Leave an open native picker intact during progress updates.
  for (const [index, run] of state.scriptRuns.entries()) {
    const text = `${scriptTime(run.started_at)} · ${runActors[run.actor] || run.actor} · ${run.title || run.script} · ${runStatuses[run.status] || run.status}`;
    let option = select.options[index];
    if (!option) {
      option = document.createElement("option");
      select.append(option);
    }
    if (option.value !== run.run_id) option.value = run.run_id;
    if (option.textContent !== text) option.textContent = text;
  }
  select.options.length = state.scriptRuns.length;
  if (select.value !== state.selectedRunId) select.value = state.selectedRunId;
  const summary = $("script-run-summary");
  const log = $("script-run-log");
  if (!rec) {
    summary.replaceChildren();
    log.textContent = "";
    return;
  }
  const tone = { running: "warn", succeeded: "ok", failed: "error", skipped: "warn" }[rec.status];
  summary.replaceChildren(toolBadge(runStatuses[rec.status] || rec.status, tone),
    toolBadge(runActors[rec.actor] || rec.actor, rec.actor),
    toolElement("span", "", screenName(rec.workspace_id)),
    toolElement("span", "", `${rec.steps_completed}/${rec.steps_total} 步 · ${rec.elapsed_ms}ms`));
  if (rec.top_activity) summary.append(toolElement("span", "panel-meta", rec.top_activity));
  const lines = (rec.logs || []).map(stepLog);
  if (rec.status === "running" && rec.current_step > 0) {
    lines.push(`#${rec.current_step} [▶ 执行中] ${rec.current_op}…`);
  }
  if (rec.error) lines.push(`${rec.status === "skipped" ? "跳过原因" : "错误"}：${runReason(rec.error)}`);
  const text = lines.join("\n");
  if (log.textContent !== text) {
    const follow = log.dataset.runId !== rec.run_id || log.scrollHeight - log.scrollTop - log.clientHeight < 8;
    log.dataset.runId = rec.run_id;
    log.textContent = text;
    if (follow) log.scrollTop = log.scrollHeight;
  }
}

function displayConnection() {
  if (useStaticPreview()) {
    $("conn").textContent = ownerOf()?.mode === "switching" ? "正在交接" :
      ownerOf()?.help ? "等待人工协助" : "只读旁观（低频截图）";
    return;
  }
  if (state.streamReadOnly) {
    $("conn").textContent = `实时旁观 · ${state.socket ? "WSS TCP" : "WebRTC"}${ownerOf()?.help ? " · 等待人工协助" : ""}`;
    return;
  }
  if (state.socket) { $("conn").textContent = "已连接 · WSS TCP"; return; }
  $("conn").textContent = state.input?.channel?.readyState === "open"
    ? "已连接 · WebRTC" : "已连接 · WebRTC 视频 / HTTPS 操作";
}

// Keep only a few events in flight, so a slow phone cannot build up seconds of
// delayed motion. Replies arrive in order. Never resend an unconfirmed input.
function setupInput(peer, generation, httpsOnly, socket = null) {
  const pipe = { generation, sequence: 0, window: state.mode.latency === "stable" ? 6 : 3,
    queue: [], sent: [], channel: socket, ws: !!socket, opened: false, http: false, timer: null, idle: null };
  state.input = pipe;
  if (socket || httpsOnly) return;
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
    const first = pipe.sent[0];
    if (first.sequence) {
      const prefix = first.sequence + ":";
      if (typeof data !== "string" || !data.startsWith(prefix)) {
        retryConnection(new APIError("输入确认顺序异常，正在重连。"), generation);
        return;
      }
      data = data.slice(prefix.length);
    }
    acknowledge(pipe, data === "ok" ? null : new APIError(String(data), 409));
  };
  channel.onclose = () => {
    if (pipe !== state.input) return;
    if (state.firstFrameMs === null && (peer.iceConnectionState === "failed" || peer.connectionState === "failed") &&
        switchToWS(generation)) return;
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
  event.onRecordedInput?.(!error);
  if (!error) {
    state.stats?.confirmed(event);
    if (state.mode.latency !== "stable") {
      const ms = performance.now() - event.sentAt;
      const ceiling = state.mode.latency === "ultra" ? 4 : 6;
      pipe.window = Math.max(2, Math.min(ceiling, pipe.window + (ms > 60 ? -1 : ms < 24 ? 1 : 0)));
    }
  }
  pipe.http = false;
  inputTimeout(pipe);
  if (error) {
    if (event.action === "pointer" || error.status !== 409 ||
        /geometry|Connect to this workspace|Stream ended|bridge unavailable|locally unlocked|device_asleep|display_inactive|display_unavailable|device_locked|keyguard_locked|bfu_locked/i.test(error.message)) {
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

function channelOpen(pipe) {
  return pipe.channel?.readyState === (pipe.ws ? WebSocket.OPEN : "open");
}

function channelFrame(pipe, event) {
  const motion = ["pointer", "scroll"].includes(event.action);
  if (!pipe.ws && (state.mode.latency === "stable" || !motion)) return JSON.stringify(event);
  pipe.sequence = ((pipe.sequence + 1) >>> 0) || 1;
  Object.defineProperty(event, "sequence", { value: pipe.sequence });
  if (!motion) return JSON.stringify({ type: "input", seq: pipe.sequence, event });
  const op = event.action === "scroll" ? 9 : ({ down: 5, move: 6, up: 7, cancel: 8 })[event.value];
  const data = new DataView(new ArrayBuffer(5 + event.points.length * 2));
  data.setUint32(0, event.sequence);
  data.setUint8(4, op);
  event.points.forEach((value, index) => data.setInt16(5 + index * 2, value));
  return data.buffer;
}

function pumpInput(pipe) {
  if (pipe !== state.input || pipe.http) return;
  while (pipe.queue.length && pipe.sent.length < pipe.window) {
    const useChannel = channelOpen(pipe);
    if (pipe.ws && !useChannel) {
      retryConnection(new Error("WebSocket 输入通道已关闭，正在重连。"), pipe.generation);
      return;
    }
    if (!useChannel && pipe.sent.length) return;
    const event = pipe.queue.shift();
    pipe.sent.push(event);
    Object.defineProperty(event, "sentAt", { value: performance.now() });
    state.stats?.sent(event);
    if (pipe.sent.length === 1) inputTimeout(pipe);
    if (useChannel) {
      try { pipe.channel.send(channelFrame(pipe, event)); }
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
  // During recording even single printable characters must use the password-aware
  // insertion path. Modified shortcuts and navigation remain physical keys.
  if (state.recording && !observing() && action === "key" && !fields.modifiers && /^[ -~]$/.test(fields.value)) {
    action = "insert";
    fields = { value: fields.value };
  }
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
  trackRecordedInput(event);
  pipe.queue.push(event);
  pumpInput(pipe);
}

async function control(action, extra = {}) {
  if (!canControl()) return;
  if (action === "orient" &&
      (state.geometry.width > state.geometry.height) === (extra.value === "landscape")) return;
  const generation = state.generation;
  const pipe = state.input;
  const recording = state.recording;
  const slot = recording && extra.value && (action === "launch" || action === "text") ? recordAction(null) : null;
  state.busy = true;
  clearGesture();
  resetTyping();
  render();
  try {
    if (pipe && (pipe.sent.length || pipe.queue.length)) {
      await new Promise((resolve) => { pipe.idle = resolve; });
    }
    if (generation !== state.generation || !state.connected || !state.statusFresh ||
        state.decoder?.recovering || deviceRestriction()) return;
    if (action === "orient") {
      state.rotating = true;
      $("conn").textContent = "正在切换方向";
      render();
    }
    if (action === "launch" && state.waitingForApp) state.startedAt = performance.now();
    await api("/api/control", {
      ...state.ref, workspace: state.workspace, action, ...extra,
    }, { signal: state.abort.signal });
    if (generation !== state.generation) return;
    if (slot && !observing()) {
      slot.step = action === "launch" ? { op: "launch_app", component: extra.value } :
        { op: "set_text", text: extra.value };
      updateRecording(recording);
    }
    showMessage();
    if (action === "orient") { void reconnectStream(); return; }
    void refreshStatus();
  } catch (error) {
    if (generation !== state.generation) return;
    if (error.status === 401) requirePairing();
    else if (/geometry|rotated during gesture|Connect to this workspace|Stream ended/i.test(error.message)) {
      retryConnection(error, generation);
      return;
    } else if (state.rotating && (!error.status || error.status >= 500)) {
      // The orientation may have applied even when the response was lost.
      void reconnectStream();
      return;
    }
    // Inputs are never replayed after a lost response: they may already have applied.
    showMessage(friendly(error));
  } finally {
    if (slot && !slot.step && recording.actions.includes(slot)) {
      recording.actions.splice(recording.actions.indexOf(slot), 1);
      updateRecording(recording);
    }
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
  const rect = event.currentTarget.getBoundingClientRect();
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
  if (gesture.target.hasPointerCapture(gesture.pointer)) gesture.target.releasePointerCapture(gesture.pointer);
  if (gesture.pipe !== state.input) return;
  if (end && (gesture.sent[0] !== end[0] || gesture.sent[1] !== end[1])) {
    // Even a flick that finishes within one animation frame needs a MOVE.
    sendInput("pointer", { value: "move", points: end });
  }
  if (end && gesture.pipe === state.input) recordGesture(gesture, end);
  sendInput("pointer", { value: end ? "up" : "cancel", points: end || gesture.sent });
}

function clearGesture() { finishGesture(null); }

function clampScroll(delta) { return Math.max(-8000, Math.min(8000, Math.round(delta))); }

function bindSurface(target) {
  bindKeyboard(target);
  target.addEventListener("pointerdown", (event) => {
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
    (event.pointerType === "mouse" && !state.fullscreen ? typing : target).focus({ preventScroll: true });
    target.setPointerCapture(event.pointerId);
    const gesture = { target, pointer: event.pointerId, pipe: state.input, latest: start, sent: start, raf: null,
      start, startTime: performance.now(), recording: state.recording };
    state.gesture = gesture;
    gesture.hold = setInterval(() => movePointer(gesture, gesture.latest), 1200);
    sendInput("pointer", { value: "down", points: start });
  });
  target.addEventListener("pointermove", (event) => {
    const gesture = state.gesture;
    if (!gesture || gesture.pointer !== event.pointerId) return;
    const xy = point(event, true);
    if (!xy || (event.pointerType === "mouse" && !(event.buttons & 1))) { clearGesture(); return; }
    event.preventDefault();
    gesture.latest = xy;
    if (state.mode.latency !== "stable" && !gesture.startedMoving) {
      gesture.startedMoving = true;
      movePointer(gesture, xy);
      return;
    }
    if (gesture.raf === null) gesture.raf = requestAnimationFrame(() => {
      gesture.raf = null;
      movePointer(gesture, gesture.latest);
    });
  });
  target.addEventListener("pointerup", (event) => {
    if (state.gesture?.pointer !== event.pointerId) return;
    event.preventDefault();
    finishGesture(point(event, true));
  });
  for (const name of ["pointercancel", "lostpointercapture"]) target.addEventListener(name, (event) => {
    if (state.gesture?.pointer === event.pointerId) clearGesture();
  });
  target.addEventListener("contextmenu", (event) => event.preventDefault());
  target.addEventListener("click", () => { if (screen.paused && screen.srcObject) void screen.play().catch(() => {}); });

  target.addEventListener("wheel", (event) => {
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
}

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

function bindKeyboard(target) {
  target.addEventListener("keydown", keyboardInput);
  target.addEventListener("paste", (event) => {
    if (!canPoint() || state.composing) return;
    event.preventDefault();
    insertText(event.clipboardData?.getData("text/plain"));
  });
}
bindSurface(screen);
bindKeyboard(typing);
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
renderProfiles();
$("preset").addEventListener("change", () => {
  const profile = selectedProfile();
  $("profile-name").value = profile?.name ?? "";
  if (profile) {
    fillQuality(profile, profile);
    return;
  }
  const preset = presets[$("preset").value];
  if (preset) fillQuality(preset);
});
$("save-profile").addEventListener("click", () => {
  const video = videoDraft();
  const mode = modeDraft();
  const name = $("profile-name").value.trim() ||
    `${video.size}p ${video.fps}FPS ${mode.transport === "ws" ? "WSS" : mode.renderer === "webcodecs" ? "WC" : "RTC"}`;
  const existing = profiles.find(p => p.name === name);
  const profile = { id: existing?.id ?? randomID(), name, ...video, ...mode };
  if (!validProfile(profile)) {
    qualityNotice("请检查画质参数，手动码率须为 0.5–30 Mbps，步长为 0.5。");
    return;
  }
  if (!existing && profiles.length >= maxProfiles) {
    qualityNotice(`最多保存 ${maxProfiles} 条配置，请先删除旧配置。`);
    return;
  }
  const next = existing ? profiles.map(p => p === existing ? profile : p) : [...profiles, profile];
  if (!storeProfiles(next)) return;
  $("profile-name").value = name;
  $("preset").value = `saved:${profile.id}`;
  updateQuality();
  qualityNotice(`已保存配置「${name}」，下次可直接选择复用。`);
});
$("delete-profile").addEventListener("click", () => {
  const profile = selectedProfile();
  if (!profile || !storeProfiles(profiles.filter(p => p !== profile))) return;
  $("profile-name").value = "";
  updateQuality();
  qualityNotice(`已删除配置「${profile.name}」。`);
});
$("export-stats").addEventListener("click", () => state.stats?.download());
for (const name of ["size", "fps", "auto-bitrate", "bitrate", "rate-mode", "renderer", "latency", "transport"]) $(name).addEventListener("input", updateQuality);
$("quality").addEventListener("submit", async (event) => {
  event.preventDefault();
  const video = videoDraft();
  const mode = modeDraft();
  if ($("apply-quality").disabled || !validVideo(video) || (sameVideoPreference(video, state.video) && sameMode(mode, state.mode))) return;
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
  state.mode = mode;
  selectVideo(video);
  showMessage();
  void connect();
});

// Each visit owns its requests. A late response must never redisplay a token.
let adminSession = null;
let overviewRevision = 0;

function clearAdminSecret() {
  $("admin-secret-value").textContent = "";
  $("admin-secret-box").hidden = true;
}

function clearAdminSession() {
  adminSession?.abort();
  adminSession = null;
  clearAdminSecret();
  $("admin-log-output").textContent = "";
  $("admin-log-summary").textContent = "";
  $("admin-notice").textContent = "";
}

function leaveAdmin() {
  if (state.view !== "admin") return;
  clearAdminSession();
  state.view = "screen";
}

function adminError(error) {
  if (error.status === 401) {
    requirePairing();
    showMessage(friendly(error));
    return;
  }
  $("admin-notice").dataset.tone = "error";
  $("admin-notice").textContent = classifyTransportError(error) === "bridge_offline"
    ? "Android 桥接暂时离线，请稍后刷新状态。" : friendly(error);
}

function formatUptime(ms) {
  if (!Number.isFinite(ms)) return "—";
  const seconds = Math.floor(ms / 1000);
  if (seconds < 60) return seconds + " 秒";
  const minutes = Math.floor(seconds / 60);
  if (minutes < 60) return minutes + " 分钟";
  const hours = Math.floor(minutes / 60);
  return (hours >= 24 ? Math.floor(hours / 24) + " 天 " : "") + (hours % 24) + " 小时 " + (minutes % 60) + " 分钟";
}

function renderAdminNotifications(enabled) {
  $("admin-notifications-state").textContent = enabled
    ? "已开启：WebUI 与外部 MCP 可读取近期系统通知与验证码"
    : "已关闭：WebUI 与 MCP 均无法读取系统通知";
}

function renderAdminOverview(info) {
  const { health, supervisor, logs, unattended, mcp } = info;
  $("admin-bridge-badge").textContent = "桥接在线";
  $("admin-bridge-badge").dataset.tone = "ok";
  $("admin-version").textContent = `模块 ${info.module_version} · 桥接 ${info.bridge_version}`;
  $("admin-listen").textContent = info.listen + ":8443";
  const current = info.configured_public_origin;
  const configured = info.public_origin.toLowerCase();
  $("admin-public-origin").textContent = (current || "未配置") +
    (configured !== current ? `（重启网页服务后${configured ? "切换至 " + configured : "关闭"}）` : "");
  $("admin-temp").textContent = Number.isFinite(health.battery_temp_c) ? health.battery_temp_c.toFixed(1) + " °C" : "—";
  $("admin-battery").textContent = Number.isFinite(health.battery_level) ? health.battery_level + "%" : "—";
  $("admin-uptime").textContent = formatUptime(health.uptime_ms);
  $("admin-rss").textContent = Number.isFinite(health.rss_kb) ? (health.rss_kb / 1024).toFixed(1) + " MiB" : "—";
  $("admin-restarts").textContent = `桥接 ${supervisor.bridge_restarts} 次 · 网页 ${supervisor.web_restarts} 次`;
  $("admin-recoveries").textContent = `桥接 ${health.panel_recoveries} 次 · 监护进程 ${supervisor.panel_recoveries} 次`;
  const bytes = logs.agent_bytes + logs.bridge_bytes + logs.panel_bytes;
  $("admin-log-size").textContent = bytes < 1024 ? bytes + " B" : (bytes / 1024).toFixed(1) + " KiB";

  $("admin-unattended-state").textContent = unattended.enabled
    ? `${unattended.active ? "保活中" : "待命中"} · 空闲 ${unattended.idle_timeout_sec} 秒后停止保活` : "已关闭";
  if ([60, 180, 300, 600].includes(unattended.idle_timeout_sec)) {
    $("admin-idle-sec").value = String(unattended.idle_timeout_sec);
  }
  const panelStates = { off: "未启动", waiting: "等待启动", active: "黑屏中", restoring: "恢复中", restored: "已恢复", failed: "启动或恢复失败" };
  $("admin-black-state").textContent = (info.startup_black_configured === "on" ? "已开启" : "已关闭") +
    " · " + (panelStates[info.startup_black_state] || "状态未知");
  $("admin-lock-state").textContent = info.lock_policy === "swipe" ? "允许无密码的滑动锁屏" : "严格模式，锁屏时暂停操作";
  renderAdminNotifications(info.notifications_enabled);
  $("admin-mcp-state").textContent = mcp.enabled ? "已启用" : "未启用";
  $("admin-mcp-state").dataset.tone = mcp.enabled ? "ok" : "";
  $("admin-mcp-url").textContent = mcp.url;
  $("admin-mcp-public-url").textContent = mcp.public_url || "未配置";
  $("admin-mcp-fp").textContent = mcp.tls_sha256;
  const owners = { manual: "人工操作", managed: "AI 托管", switching: "交接中" };
  $("admin-mcp-owners").textContent = `人工屏 · ${owners[mcp.human_owner]} / AI 屏 · ${owners[mcp.ai_owner]}`;
  if (!mcp.enabled) clearAdminSecret();
}

async function refreshAdmin() {
  const signal = adminSession.signal;
  const revision = ++overviewRevision;
  $("admin-refresh").disabled = true;
  $("admin-bridge-badge").textContent = "读取中";
  $("admin-bridge-badge").dataset.tone = "warn";
  try {
    const info = await api("/api/admin/overview", undefined, { signal });
    if (!signal.aborted && revision === overviewRevision) renderAdminOverview(info);
  } catch (error) {
    if (signal.aborted || revision !== overviewRevision) return;
    $("admin-bridge-badge").textContent = classifyTransportError(error) === "bridge_offline" ? "桥接离线" : "状态读取失败";
    $("admin-bridge-badge").dataset.tone = "error";
    adminError(error);
  } finally {
    if (!signal.aborted && revision === overviewRevision) $("admin-refresh").disabled = false;
  }
}

async function adminTask(buttons, action) {
  const signal = adminSession?.signal;
  if (!signal || buttons.some(button => button.disabled)) return;
  for (const button of buttons) button.disabled = true;
  try {
    await action(signal);
  } catch (error) {
    if (!signal.aborted) adminError(error);
  } finally {
    if (!signal.aborted) {
      for (const button of buttons) button.disabled = false;
    }
  }
}

function loadAdminLogs(target, lines) {
  return adminTask([$("admin-logs-load")], async signal => {
    const query = new URLSearchParams({ target, lines });
    const result = await api("/api/admin/logs?" + query, undefined, { signal });
    if (signal.aborted) return;
    const labels = { all: "全部日志", bridge: "桥接", agent: "网页服务", panel: "实体屏" };
    $("admin-log-summary").textContent = `${labels[target]} · 每份最近 ${lines} 行`;
    $("admin-log-output").textContent = result.content || "暂无日志";
  });
}

function loadAdmin() {
  adminSession = new AbortController();
  for (const button of $("admin-panel").querySelectorAll("button")) button.disabled = false;
  for (const field of $("admin-panel").querySelectorAll("dd, [id$='-state']")) field.textContent = "—";
  void refreshAdmin();
  void loadAdminLogs("all", 80);
}

$("admin-tab").addEventListener("click", () => {
  if (!state.paired || state.changingOwner || state.view === "admin") return;
  finishRecording("已离开远控画面，录制结束");
  exitFullscreen();
  state.view = "admin";
  stopToolRequests();
  resetNotifications();
  state.statusRequest?.abort();
  state.statusRequest = null;
  state.appsRequest?.abort();
  state.appsRequest = null;
  clearTimeout(state.statusTimer);
  state.statusFresh = false;
  state.statusError = null;
  showMessage();
  void disconnect();
  loadAdmin();
});
$("admin-refresh").addEventListener("click", () => {
  $("admin-notice").textContent = "";
  void refreshAdmin();
});
$("admin-logs-load").addEventListener("click", () => {
  void loadAdminLogs($("admin-log-target").value, $("admin-log-lines").value);
});

function bindAdminAction(id, path, body, success, confirmation = "") {
  const button = $("admin-" + id);
  // Serialize opposite policy changes but keep emergency restore independent.
  const buttons = ["unattended", "startup-black", "lock-policy", "notifications"].includes(path)
    ? [...button.parentElement.querySelectorAll("button")] : [button];
  button.addEventListener("click", () => {
    if (confirmation && !window.confirm(confirmation)) return;
    void adminTask(buttons, async signal => {
      $("admin-notice").dataset.tone = "";
      $("admin-notice").textContent = "正在执行…";
      const result = await api("/api/admin/" + path, body(), { signal });
      if (signal.aborted) return;
      if (path === "notifications") renderAdminNotifications(result.notifications_enabled);
      $("admin-notice").dataset.tone = "";
      $("admin-notice").textContent = success;
      if (path === "web-restart") {
        clearAdminSecret();
        return;
      }
      void refreshAdmin();
      if (path === "logs/rotate") void loadAdminLogs($("admin-log-target").value, $("admin-log-lines").value);
    });
  });
}

bindAdminAction("unattended-on", "unattended", () => ({ enabled: true, idle_timeout_sec: Number($("admin-idle-sec").value) }), "已更新无人值守模式。");
bindAdminAction("unattended-off", "unattended", () => ({ enabled: false }), "已关闭无人值守模式。");
bindAdminAction("black-on", "startup-black", () => ({ enabled: true }), "已开启启动黑屏，下次启动桥接时生效。");
bindAdminAction("black-off", "startup-black", () => ({ enabled: false }), "已关闭启动黑屏并请求恢复实体屏。");
bindAdminAction("lock-strict", "lock-policy", () => ({ policy: "strict" }), "已启用严格锁屏策略。");
bindAdminAction("lock-swipe", "lock-policy", () => ({ policy: "swipe" }), "已允许无密码的滑动锁屏。");
bindAdminAction("notifications-on", "notifications", () => ({ enabled: true }), "已开启系统通知与验证码读取。");
bindAdminAction("notifications-off", "notifications", () => ({ enabled: false }), "已关闭系统通知与验证码读取。");
bindAdminAction("wake", "wake", () => ({}), "已唤醒手机。");
bindAdminAction("panel-off", "panel-off", () => ({ seconds: Number($("admin-panel-sec").value) }), "已请求黑屏测试。需要提前结束时，请点击紧急恢复实体屏。");
bindAdminAction("panel-restore", "panel-restore", () => ({}), "已请求紧急恢复实体屏。");
bindAdminAction("logs-rotate", "logs/rotate", () => ({}), "已轮转日志。");
bindAdminAction("web-restart", "web-restart", () => ({}), "已请求重启网页服务，请稍后刷新页面并重新登录。", "重启将断开当前会话，确定继续吗？");

const mcpButtons = [$("admin-mcp-generate"), $("admin-mcp-revoke")];
for (const button of mcpButtons) button.addEventListener("click", () => {
  const generate = button === $("admin-mcp-generate");
  if (!window.confirm(generate ? "新令牌会立即替换原有令牌，确定生成吗？" : "撤销后外部 AI 将无法继续接入，确定撤销吗？")) return;
  void adminTask(mcpButtons, async signal => {
    clearAdminSecret();
    const result = await api(generate ? "/api/admin/mcp/token" : "/api/admin/mcp/revoke", {}, { signal });
    if (signal.aborted) return;
    if (generate) {
      $("admin-secret-value").textContent = result.token;
      $("admin-secret-box").hidden = false;
      $("admin-mcp-url").textContent = result.url;
      $("admin-mcp-public-url").textContent = result.public_url || "未配置";
      $("admin-mcp-fp").textContent = result.tls_sha256;
    }
    $("admin-mcp-state").textContent = result.mcp_enabled ? "已启用" : "未启用";
    $("admin-mcp-state").dataset.tone = result.mcp_enabled ? "ok" : "";
    $("admin-notice").dataset.tone = "";
    $("admin-notice").textContent = generate ? "已生成 MCP 令牌，请立即保存。" : "已撤销 MCP 令牌。";
    void refreshAdmin();
  });
});
$("admin-mcp-cert").addEventListener("click", () => {
  const link = document.createElement("a");
  link.href = "/api/admin/mcp/cert";
  link.download = "abolt-cert.pem";
  link.click();
});
$("admin-secret-copy").addEventListener("click", () => {
  void adminTask([$("admin-secret-copy")], async signal => {
    const value = $("admin-secret-value").textContent;
    if (!value) return;
    try {
      await navigator.clipboard.writeText(value);
      if (!signal.aborted) $("admin-notice").textContent = "令牌已复制到剪贴板。";
    } catch {
      if (!signal.aborted) $("admin-notice").textContent = "无法写入剪贴板，请手动复制令牌。";
    }
  });
});
$("admin-secret-clear").addEventListener("click", () => {
  clearAdminSecret();
  $("admin-notice").textContent = "已清空页面中的令牌。";
});

$("companion-open").addEventListener("click", () => {
  document.querySelector('[data-ws="' + otherScreen() + '"]').click();
});
for (const button of workspaceButtons) button.addEventListener("click", () => {
  if (state.view === "screen" && state.workspace === button.dataset.ws) return;
  finishRecording("已切换屏幕，录制结束");
  const fromAdmin = state.view === "admin";
  leaveAdmin();
  resetNotifications();
  state.workspace = button.dataset.ws;
  panelNotice("tasks-notice");
  renderTasksList();
  if (fromAdmin) refreshToolData();
  else if (state.toolTab === "tasks") void refreshTasks();
  else if (state.toolTab === "scripts") void refreshScriptRuns();
  state.watchFallback = false;
  state.mode = savedModes[state.workspace];
  $("profile-name").value = "";
  $("preset").value = "custom";
  selectVideo(savedVideo[state.workspace]);
  try { localStorage.setItem("abolt.workspace", state.workspace); } catch { /* Storage may be disabled. */ }
  state.attempts = 0;
  state.blocked = false;
  showMessage();
  if (state.suspended) render();
  void connect();
});
document.querySelectorAll("[data-key]").forEach((button) => button.addEventListener("click", () => {
  if (canControl()) sendInput("key", { value: button.dataset.key });
}));
document.querySelectorAll("[data-orient]").forEach((button) => button.addEventListener("click", () => void control("orient", { value: button.dataset.orient })));
$("quick-orient").addEventListener("click", () => {
  if (!canControl()) return;
  void control("orient", { value: state.geometry.width > state.geometry.height ? "portrait" : "landscape" });
});
$("quick-keyboard").addEventListener("click", () => {
  if (!canPoint() || state.fullscreen) return;
  if (state.toolTab !== "control") selectToolTab("control");
  typing.scrollIntoView({ behavior: "smooth", block: "center" });
  typing.focus({ preventScroll: true });
});
$("launch").addEventListener("click", () => void control("launch", { value: $("app").value }));
$("send").addEventListener("click", () => void control("text", { value: $("text").value }));
$("app").addEventListener("change", render);
$("refresh").addEventListener("click", () => void refreshApps());
for (const [index, tab] of toolTabs.entries()) {
  tab.addEventListener("click", () => selectToolTab(tab.dataset.toolTab));
  tab.addEventListener("keydown", event => {
    const count = toolTabs.length;
    const next = { ArrowLeft: (index + count - 1) % count, ArrowRight: (index + 1) % count,
      Home: 0, End: count - 1 }[event.key];
    if (next == null) return;
    event.preventDefault();
    toolTabs[next].focus();
    selectToolTab(toolTabs[next].dataset.toolTab);
  });
}
$("tasks-refresh").addEventListener("click", () => {
  panelNotice("tasks-notice");
  void refreshTasks();
});
$("tasks-clear").addEventListener("click", () => void taskAction("clear"));
$("scripts-refresh").addEventListener("click", () => void refreshScripts());
$("script-record").addEventListener("click", () => state.recording ? finishRecording() : startRecording());
$("record-stop").addEventListener("click", () => finishRecording());
$("record-undo").addEventListener("click", () => {
  if (!state.recording) return;
  state.recording.actions.pop();
  updateRecording(state.recording);
});
$("record-cancel").addEventListener("click", () => {
  state.recording = null;
  renderToolTabs();
  renderToolControls();
  panelNotice("script-result", "录制已取消，已清空本次步骤。");
});
$("script-new").addEventListener("click", () => openScriptEditor());
$("script-json").addEventListener("input", () => {
  try {
    const script = readEditorScript();
    syncScheduleControls(script);
    showTextHint(script);
  } catch {
    // Keep the last valid form while the user is typing JSON.
  }
});
for (const id of ["schedule-enabled", "schedule-preset", "schedule-ws", "schedule-wake"]) {
  $(id).addEventListener("change", updateSchedule);
}
$("schedule-cron").addEventListener("input", updateSchedule);
$("script-template").addEventListener("click", () => {
  if (state.recordDraft && !window.confirm("用示例替换当前录制草稿吗？")) return;
  state.recordDraft = null;
  $("script-editor-title").textContent = "新建脚本";
  fillScriptJSON(scriptTemplate);
});
$("script-format").addEventListener("click", formatScriptJSON);
$("script-save").addEventListener("click", saveScript);
$("script-editor-cancel").addEventListener("click", () => closeScriptEditor());
$("script-edit").addEventListener("click", () => openScriptEditor(selectedScript()));
$("script-run").addEventListener("click", runSelectedScript);
$("script-stop").addEventListener("click", stopScript);
$("script-delete").addEventListener("click", deleteSelectedScript);
$("script-runs-refresh").addEventListener("click", () => void refreshScriptRuns());
$("script-run-select").addEventListener("change", () => {
  state.selectedRunId = $("script-run-select").value;
  renderScriptRuns();
});
$("owner-button").addEventListener("click", changeOwner);
$("wake-device").addEventListener("click", async () => {
  if (!state.paired || state.waking) return;
  state.waking = true;
  render();
  $("conn").textContent = "正在唤醒手机";
  showMessage();
  try {
    await api("/api/admin/wake", { workspace: state.workspace }, { timeout: 10000 });
    await refreshStatus();
    void connect();
  } catch (error) {
    if (error.status === 401) requirePairing();
    showMessage(friendly(error));
  } finally {
    state.waking = false;
    render();
  }
});
$("reconnect").addEventListener("click", () => {
  state.blocked = false;
  state.watchFallback = false;
  state.attempts = 0;
  showMessage();
  void connect();
  void refreshApps();
});

async function startPaired() {
  state.paired = true;
  state.blocked = false;
  state.watchFallback = false;
  state.attempts = 0;
  render();
  if (state.recordDraft) openRecordDraft();
  refreshToolData();
  await refreshStatus();
  if (!state.paired || state.suspended) return;
  if (state.statusFresh && !deviceRestriction() && !state.appsLoaded) void refreshApps();
  void connect();
}

$("token-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  const submit = event.currentTarget.querySelector("button");
  if (submit.disabled || state.paired) return;
  submit.disabled = true;
  showMessage();
  const field = $("web-password");
  const password = field.value;
  field.value = "";
  try {
    await api("/api/web-token", { password });
    await startPaired();
  } catch (error) {
    showMessage(friendly(error));
  } finally {
    submit.disabled = false;
  }
});

function suspend() {
  state.suspended = true;
  stopToolRequests();
  state.statusFresh = false;
  state.statusError = null;
  state.statusRequest?.abort();
  clearTimeout(state.statusTimer);
  void disconnect(true);
  $("conn").textContent = "画面已暂停";
}

function resume() {
  if (document.hidden || !state.suspended) return;
  state.suspended = false;
  if (state.view === "admin") {
    if (!adminSession) loadAdmin();
    return;
  }
  if (state.paired) {
    refreshToolData();
    void refreshStatus().then(() => { if (!useStaticPreview() && !state.peer && !state.ref && !state.retry) void connect(); });
  }
}
document.addEventListener("visibilitychange", () => { document.hidden ? suspend() : resume(); });
window.addEventListener("pagehide", () => {
  clearAdminSession();
  suspend();
});
window.addEventListener("pageshow", resume);
window.addEventListener("offline", () => {
  if (!state.paired || state.suspended) return;
  if (state.view === "admin") {
    $("admin-notice").textContent = "浏览器已离线，请检查本机网络连接。";
    return;
  }
  clearTimeout(state.retry);
  state.retry = null;
  state.statusFresh = false;
  state.statusError = { kind: "offline", error: new TypeError("Browser offline") };
  clearPreview();
  clearGesture();
  if (!state.connected) $("conn").textContent = "浏览器离线";
  showMessage("当前浏览器已离线，请检查本机网络连接。恢复联网后会自动重连。");
  render();
});
window.addEventListener("online", () => {
  if (state.view === "admin" && adminSession) {
    $("admin-notice").textContent = "";
    void refreshAdmin();
    return;
  }
  if (!state.paired || state.suspended || state.blocked) return;
  state.attempts = 0;
  state.statusError = null;
  showMessage();
  void refreshStatus().then(() => {
    if (state.paired && !state.suspended && !state.blocked && !useStaticPreview() &&
        !state.connecting && !state.peer && !state.ref && !state.retry) {
      void connect();
    }
  });
});

async function boot() {
  try {
    if (!window.isSecureContext || !window.crypto?.getRandomValues) throw new APIError("请使用手机输出的 HTTPS 地址访问，并核对、信任其证书。");
    state.tab = randomID();
    try {
      if (localStorage.getItem("abolt.workspace") === "ai") state.workspace = "ai";
      const tab = localStorage.getItem("abolt.toolTab");
      if (["control", "tasks", "scripts"].includes(tab)) state.toolTab = tab;
    } catch { /* Optional preference. */ }
    state.mode = savedModes[state.workspace];
    selectVideo(savedVideo[state.workspace]);
    const session = await api("/api/session");
    if (session.paired) await startPaired(); else render();
  } catch (error) {
    render();
    showMessage(`${friendly(error)} 连接恢复后可刷新此页。`);
  }
}
void boot();
