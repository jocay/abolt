# P2.3 Android 桥接

`app_process` 以本机 Root 运行 Java 桥接。桥接同时持有两个独立持久化虚拟屏工作区（`human` 与 `ai`），生命周期独立于 CLI 和浏览器连接。当前仅支持 SDK 36、主用户 0，默认竖屏 720 × 1280、280 dpi，可切换横屏。桥接退出时通过关闭钩子自动恢复物理触控、释放视频编码器与虚拟屏。桥接重启会创建新的显示 ID。

- **按屏双模式采集（`still` ↔ `video`）**：每个工作区默认为 `still` 模式（`ImageReader` RGBA 读回编码无损 PNG，零视频编码器占用）。执行 `mode <ws> video` 后，通过 `VirtualDisplay.setSurface` 将同一虚拟屏无缝切到硬件 H.264 `MediaCodec`（`video/avc`）输入 Surface，并仅对该虚拟屏 ID 做一次电源翻转以规避 Android 16 SurfaceFlinger 重建虚拟屏后 `powerMode=Off` 及静态页面首帧黑屏问题；切回 `still` 时立即释放 `MediaCodec`。单屏严格互斥：`video` 模式下拒绝 PNG `frame`、提供带 `SPS/PPS + IDR` 缓存的 `video-sample`（Annex-B H.264 码流）；`controls`/`tap`/`back` 在两种模式下均可正常使用。
- **按屏无障碍控件**：进程内共享单实例 `UiAutomation`（保留现有无障碍服务），按目标工作区 `displayId` 过滤窗口。过滤不可见节点并裁剪至屏幕边界，忽略密码节点的文本与描述，限制树深度与节点预算。自绘界面可能没有可用节点。
- **跨工作区应用隔离与输入**：仅操作桥接创建的非零显示 ID。`launch` 启动前检查主屏和另一个工作区是否存在同包任务，避免 Android 同包任务抢栈；启动后按目标显示可见任务栈校验（支持跨包权限弹窗叠加在目标任务上，并在响应中返回 `top_activity`）。点击与返回直接带 `displayId` 注入，旋转或逻辑尺寸变化后拒绝按帧坐标点击。
- **物理误触防护与紧急恢复**：`TouchGuard` 通过 `InputManager.disableInputDevice/enableInputDevice` 仅禁用非虚拟物理触控屏（不影响虚拟屏与实体按键），并在启动、退出及恢复路径上自动恢复；`EmergencyKeyWatcher` 以只读方式监听包含音量键的 `/dev/input/event*` 节点（支持高通机型 `KEY_VOLUMEUP` 与 `KEY_VOLUMEDOWN` 分属不同事件节点的情况），**同时按住 音量上 + 音量下 ≥ 0.5 秒**立即触发物理触控恢复、释放唤醒租约并执行 `cmd display power-reset 0`。
- **权限与安全**：桥接不监听网络。Root CLI 保留本地管理权限；Go 网络服务以 UID 9999 + AID_INET 运行，须携带 64 字节能力密钥，并且只能访问受限命令。Go 也校验桥接对端为 Root。观察与写操作前均校验主用户及解锁状态（`touch-guard off`/`wake-release` 例外，保证锁定/BFU 状态下也能安全恢复）。所有调用 `/system/bin/cmd` 的路径均隔离日志文件 FD，避免 SELinux `Enforcing` 下 Binder 拒绝。

内部 socket 使用抽象命名空间 `abolt.bridge`。一个连接处理一条请求（含命令名共 1 至 6 个参数）。桥接通过有界线程池接收请求，按工作区串行派发，访问共享控件树时额外加锁。请求为大端 32 位参数个数加 Java `DataOutputStream.writeUTF` 参数。响应为成功标志字节、大端 32 位长度与原始字节负载（上限 10 MiB）。失败返回 UTF-8 错误。成功时 `frame` 和 `ai-preview WS` 返回 PNG，`video-sample` 返回 Annex-B H.264 码流，`ai-observe` 使用下述组合格式，其余命令返回 UTF-8 JSON。

agent 在参数个数之前先发送能力密钥。Root CLI 不发送这一前缀。模块以 `Main serve /data/adb/abolt/bridge.key` 启动桥接，网络服务降权前读取同一文件。

## P2.3 双屏与低延迟

普通 RPC 使用有界线程池。控制权交接按工作区串行处理。两块屏各自拥有快照、视频代际与输入锁。共享的 UiAutomation 访问保留互斥，同时启动同一个包时只允许一方继续。

低延迟档使用 `video/3`。在 `video/2` 的三个整数后追加 Java UTF 字符串 `low` 或 `ultra`，每个非空视频帧在 PTS 后附加 32 位大端排队微秒数。长度仍只包含 H.264 数据。稳定档保留原有协议。

输入握手成功时附一个值为 2 的字节。操作码 5 至 8 分别是 down、move、up、cancel，后跟两个大端有符号 16 位坐标。9 是滚轮，在坐标后附带同格式的两个增量。操作码 1 至 4 继续可用。

## P2.2 启动黑屏与实时通道

本机服务可在首次启动桥接时附加 `--black-screen <panel-lease.sh 路径>`。启用持久设置时，服务脚本改传内部参数 `--configured-black-screen`，桥接会复查开关。启动黑屏使用独立看门狗和限期唤醒锁，复用面板恢复命令、物理触控防护和音量组合键。配置、状态和恢复方法见[使用说明](../../docs/p2.2-performance.md)。

`app_process` 没有应用主线程初始化流程，也没有可设置 `FLAG_KEEP_SCREEN_ON` 的 Activity 窗口。SDK 36 桥接保留三处局部弃用警告抑制，升级 SDK 时需分别复核。

- `Main.prepareBridgeLooper` 调用 [Looper.prepareMainLooper](https://developer.android.com/reference/android/os/Looper#prepareMainLooper%28%29) 注册进程主 Looper。
- `Main.newPanelWakeLock` 使用 [SCREEN_BRIGHT_WAKE_LOCK](https://developer.android.com/reference/android/os/PowerManager#SCREEN_BRIGHT_WAKE_LOCK) 在面板租约期间保持系统可交互。
- `Workspace.geometry` 沿用 [Display.getRealSize](https://developer.android.com/reference/android/view/Display#getRealSize%28android.graphics.Point%29) 获取虚拟屏旋转后的完整坐标范围。应用窗口大小不能直接用作整屏输入坐标。

抽象 Socket `abolt.input` 仅供通过 UID 和能力密钥认证的 agent 使用。握手依次发送 64 字节密钥、工作区及当前视频几何编号两个 Java UTF 字段。收到成功响应后，每帧以单字节操作码开始，后接 Java UTF 字段。1 为触点阶段与坐标，2 为滚动坐标和增量，3 为按键名与修饰键，4 为插入文本。逐条确认，响应与普通 RPC 相同。每条输入仍检查解锁状态和画面编号，不能通过此通道发送任意命令。

输入连接断开时，桥接会取消该连接仍按住的触点。agent 通过普通 RPC 发送 `launch-app`、`text`、`orient` 时也须在末尾附上当前视频的 `geometry_id`。本地 Root CLI 参数不变。升级时请同时更新桥接和 agent。

内部 RPC `video-bitrate WS GEOMETRY BPS` 仅调整当前工作区匹配代际的活动编码器。目标介于 500000 bps 和建流请求上限之间。`video.bitrate` 保留上限，`target_bitrate`、`bitrate_updates`、`bitrate_rejected` 分别表示当前请求目标、调节次数和硬件是否拒绝调节。

## P2.1 锁屏策略

桥接启动时读取 `/data/adb/abolt/lock-policy`。缺失、无效或读取失败均采用严格策略。本机 Root CLI 执行 `abolt lock-policy [strict|swipe]` 时更新或查询配置并通知桥接重新读取。网络服务没有修改该策略的权限。

状态中的 `keyguard_locked` 表示 Android 锁屏界面是否显示，`device_locked` 表示用户是否需要身份验证。`workspace_access` 是桥接结合当前用户、首次解锁、锁屏状态和本地策略给出的访问判定。仅在非安全滑动锁屏时，`swipe` 可允许虚拟屏请求。凭据锁屏仍阻止访问，物理触控防护启用和唤醒租约仍需完全解锁。详见[主屏锁屏策略](../../docs/p2-mcp.md#主屏锁屏策略)。

## P2 内部命令

Go 服务负责鉴权和控制权切换，以下命令的 `WS` 为 `human` 或 `ai`，网络客户端不能指定桥接指令或 Android 显示 ID。

| 命令 | 行为 |
| --- | --- |
| `ai-observe WS controls\|image\|both READ_ONLY` | `READ_ONLY=true` 只旁观，不发放快照编号。实时模式按虚拟屏 ID 截图。可操作模式在静帧模式采集快照，返回大端 32 位 JSON 字节数、UTF-8 JSON 和可选原始 PNG。JSON 带尺寸、方向、几何代际、栈顶、快照编号及可选窗口树。 |
| `ai-preview WS` | 网页低频旁观，只取 PNG，不创建操作快照。 |
| `ai-launch WS COMPONENT` | 静帧模式启动 Launcher 列表中的应用，保留同包跨屏检查。 |
| `ai-action WS SNAPSHOT ACTION ARG TEXT` | 消费快照，按动作传入控件编号、坐标序列或按键。最后一项仅在填写控件时使用。 |
| `ai-reset WS` | 两次控制权切换都要执行。使旧快照和输入失效，取消手势，结束旧视频并恢复静帧。允许在锁屏期间清理。 |

快照只在当前桥接进程内有效，每屏独立保留最近一次可操作快照，使用一次或经过 60 秒即失效。动作前复查几何代际、前台 Activity、用户解锁状态；控件操作还会刷新节点并核对目标屏窗口、控件属性及位置。Go 撤销操作时关闭 RPC 连接，桥接在注入手势期间检查连接并对未结束触控发送取消。已交给 Android 的动作无法撤回。具体对外用法见 [P2 接入指南](../../docs/p2-mcp.md)。

## P1 命令与实时视频

| 命令 | 行为 |
| --- | --- |
| `apps` | 主用户可启动应用列表，返回 `component` 和 `label` |
| `launch-app WS COMPONENT` | 限定启动列表中的导出 Launcher Activity，保留同包跨屏冲突检查 |
| `gesture WS GEOMETRY X,Y,X,Y,MS` | 按当前视频几何注入点击/直线滑动，点击时长为 0，最大 700 ms |
| `key WS back\|enter\|delete\|tab` | 向目标虚拟屏注入按键 |
| `text WS TEXT` | 通过无障碍替换当前焦点编辑框全文；最多 1000 UTF-16 单元，拒绝密码框和不可编辑节点 |
| `orient WS portrait\|landscape` | 调整虚拟屏尺寸；旧视频和旧坐标随之失效 |
| `video-sync WS` | agent 请求同步关键帧 |

实时视频使用独立抽象 socket `abolt.video`，仅允许携带能力密钥的 agent 连接。请求以 64 字节密钥开头。默认画质沿用 Java `writeUTF(工作区名)`，对应 720p、30 FPS、2 Mbps。P1.2 自定义画质依次写入 `writeUTF("video/2")`、`writeUTF(工作区名)` 及三个大端 32 位整数，分别为短边像素、帧率上限和每秒比特数。agent 与桥接均限制短边为 540、720 或 1080，帧率为 30 或 60，码率为 500000 至 12000000 且为 500000 的整数倍。

首个响应沿用 RPC 响应格式，成功时 JSON 包含 `geometry_id`、`width`、`height`、`rotation`。自定义画质启动失败时，桥接尝试恢复之前的虚拟屏尺寸并返回 `video_config_failed`。后续每帧为大端 32 位长度 + 大端 64 位微秒 PTS + Annex-B H.264 访问单元。长度为 0 表示心跳，无后续 PTS 或数据。

虚拟屏以 9∶16 或 16∶9 显示，三档 DPI 分别为 210、280 和 420。切回 `still` 后保留该屏的尺寸和方向。状态中 `video.fps` 和 `video.bitrate` 为配置值，在同一 `geometry_id` 内用 `frames_encoded` 增量除以 `elapsed_ms` 增量并乘 1000 可得到实际编码 FPS。

推流期间 `video` 包含当前队列帧数 `queue_depth`、容量 `queue_capacity`、峰值 `queue_peak` 和溢出次数 `queue_overflows`。这些值随实时读取器重建而重置。`sync_frame_requests` 统计桥接向编码器请求同步帧的次数，包含调用失败的尝试，重发缓存 IDR 不计入。`keyframes_encoded` 是该编码器已输出的关键帧数。

agent 发送 H.264 前，先将相邻访问单元的 PTS 差值换算为 90 kHz RTP 时钟增量，保留换算余数。同帧分片共用一个时间戳。PTS 重复、回退或间隔超过 150 ms 时按目标帧率推进一帧，随后从新 PTS 继续计时。

一次只提供一条实时视频连接。每个 IDR 随附缓存的 SPS/PPS，静态页可请求关键帧。关闭视频连接时切回 `still` 并释放编码器，虚拟屏和应用任务继续保留。旋转或尺寸变化结束旧流，网页必须重新协商并使用新的 `geometry_id`；坐标直接对应视频首包的逻辑宽高，不能再按 `rotation` 重复旋转。状态中的 `visible_top_activity == null` 仅在已解锁且任务查询成功时用于判断空栈。

当前接入方式见 [P2.3 双屏指南](../../docs/p2.3-dual-screen.md)，构建与浏览器历史验收见 [P1 浏览器远控说明](../../docs/p1-browser-control.md)。

实现参考 [LineageOS 23.2 Frameworks](https://github.com/LineageOS/android_frameworks_base/tree/lineage-23.2) 的显示、任务、输入和无障碍接口，以及 [scrcpy server](https://github.com/Genymobile/scrcpy/tree/master/server/src/main/java/com/genymobile/scrcpy) 的 `app_process` 桥接方式。
