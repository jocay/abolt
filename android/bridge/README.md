# P1 Android 桥接

`app_process` 以本机 Root 运行 Java 桥接。桥接同时持有两个独立持久化虚拟屏工作区（`human` 与 `ai`），生命周期独立于 CLI 和浏览器连接。当前仅支持 SDK 36、主用户 0，默认竖屏 720 × 1280、280 dpi，可切换横屏。桥接退出时通过关闭钩子自动恢复物理触控、释放视频编码器与虚拟屏。桥接重启会创建新的显示 ID。P1.2 画质调节尚待构建和真机验证。

- **按屏双模式采集（`still` ↔ `video`）**：每个工作区默认为 `still` 模式（`ImageReader` RGBA 读回编码无损 PNG，零视频编码器占用）。执行 `mode <ws> video` 后，通过 `VirtualDisplay.setSurface` 将同一虚拟屏无缝切到硬件 H.264 `MediaCodec`（`video/avc`）输入 Surface，并仅对该虚拟屏 ID 做一次电源翻转以规避 Android 16 SurfaceFlinger 重建虚拟屏后 `powerMode=Off` 及静态页面首帧黑屏问题；切回 `still` 时立即释放 `MediaCodec`。单屏严格互斥：`video` 模式下拒绝 PNG `frame`、提供带 `SPS/PPS + IDR` 缓存的 `video-sample`（Annex-B H.264 码流）；`controls`/`tap`/`back` 在两种模式下均可正常使用。
- **按屏无障碍控件**：进程内共享单实例 `UiAutomation`（保留现有无障碍服务），按目标工作区 `displayId` 过滤窗口。过滤不可见节点并裁剪至屏幕边界，忽略密码节点的文本与描述，限制树深度与节点预算。自绘界面可能没有可用节点。
- **跨工作区应用隔离与输入**：仅操作桥接创建的非零显示 ID。`launch` 启动前检查主屏和另一个工作区是否存在同包任务，避免 Android 同包任务抢栈；启动后按目标显示可见任务栈校验（支持跨包权限弹窗叠加在目标任务上，并在响应中返回 `top_activity`）。点击与返回直接带 `displayId` 注入，旋转或逻辑尺寸变化后拒绝按帧坐标点击。
- **物理误触防护与紧急恢复**：`TouchGuard` 通过 `InputManager.disableInputDevice/enableInputDevice` 仅禁用非虚拟物理触控屏（不影响虚拟屏与实体按键），并在启动、退出及恢复路径上自动恢复；`EmergencyKeyWatcher` 以只读方式监听包含音量键的 `/dev/input/event*` 节点（支持高通机型 `KEY_VOLUMEUP` 与 `KEY_VOLUMEDOWN` 分属不同事件节点的情况），**同时按住 音量上 + 音量下 ≥ 0.5 秒**立即触发物理触控恢复、释放唤醒租约并执行 `cmd display power-reset 0`。
- **权限与安全**：桥接不监听网络。Root CLI 保留本地管理权限；Go 网络服务以 UID 9999 + AID_INET 运行，须携带 64 字节能力密钥，并且只能访问受限命令。Go 也校验桥接对端为 Root。观察与写操作前均校验主用户及解锁状态（`touch-guard off`/`wake-release` 例外，保证锁定/BFU 状态下也能安全恢复）。所有调用 `/system/bin/cmd` 的路径均隔离日志文件 FD，避免 SELinux `Enforcing` 下 Binder 拒绝。

内部 socket 使用抽象命名空间 `abolt.bridge`。一个连接处理一条请求（1..5 个参数），由桥接串行执行。请求为大端 32 位参数个数加 Java `DataOutputStream.writeUTF` 参数；响应为成功标志字节、大端 32 位长度与原始字节负载。失败返回 UTF-8 错误；成功时 `frame` 返回 PNG、`video-sample` 返回 Annex-B H.264 码流，其余命令返回 UTF-8 JSON。

P1 的 agent 请求在参数个数之前先发送能力密钥；Root CLI 不发送这一前缀。模块以 `Main serve /data/adb/abolt/bridge.key` 启动桥接，网络服务降权前读取同一文件。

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

网络服务、配对和真机步骤见 [P1 浏览器远控说明](../../docs/p1-browser-control.md)。

实现参考 [LineageOS 23.2 Frameworks](https://github.com/LineageOS/android_frameworks_base/tree/lineage-23.2) 的显示、任务、输入和无障碍接口，以及 [scrcpy server](https://github.com/Genymobile/scrcpy/tree/master/server/src/main/java/com/genymobile/scrcpy) 的 `app_process` 桥接方式。
