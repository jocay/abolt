# P0b Android 桥接

`app_process` 以本机 Root 运行 Java 桥接。桥接同时持有两个独立持久化虚拟屏工作区（`human` 与 `ai`），生命周期独立于 CLI 连接。当前仅支持 SDK 36、主用户 0、720 × 1280、280 dpi。桥接退出时通过关闭钩子自动恢复物理触控、释放视频编码器与虚拟屏；模块重启会创建新的显示 ID。

- **按屏双模式采集（`still` ↔ `video`）**：每个工作区默认为 `still` 模式（`ImageReader` RGBA 读回编码无损 PNG，零视频编码器占用）。执行 `mode <ws> video` 后，通过 `VirtualDisplay.setSurface` 将同一虚拟屏无缝切到硬件 H.264 `MediaCodec`（`video/avc`）输入 Surface，并仅对该虚拟屏 ID 做一次电源翻转以规避 Android 16 SurfaceFlinger 重建虚拟屏后 `powerMode=Off` 及静态页面首帧黑屏问题；切回 `still` 时立即释放 `MediaCodec`。单屏严格互斥：`video` 模式下拒绝 PNG `frame`、提供带 `SPS/PPS + IDR` 缓存的 `video-sample`（Annex-B H.264 码流）；`controls`/`tap`/`back` 在两种模式下均可正常使用。
- **按屏无障碍控件**：进程内共享单实例 `UiAutomation`（保留现有无障碍服务），按目标工作区 `displayId` 过滤窗口。过滤不可见节点并裁剪至屏幕边界，忽略密码节点的文本与描述，限制树深度与节点预算。自绘界面可能没有可用节点。
- **跨工作区应用隔离与输入**：仅操作桥接创建的非零显示 ID。`launch` 启动前检查主屏和另一个工作区是否存在同包任务，避免 Android 同包任务抢栈；启动后按目标显示可见任务栈校验（支持跨包权限弹窗叠加在目标任务上，并在响应中返回 `top_activity`）。点击与返回直接带 `displayId` 注入，旋转或逻辑尺寸变化后拒绝按帧坐标点击。
- **物理误触防护与紧急恢复**：`TouchGuard` 通过 `InputManager.disableInputDevice/enableInputDevice` 仅禁用非虚拟物理触控屏（不影响虚拟屏与实体按键），并在启动、退出及恢复路径上自动恢复；`EmergencyKeyWatcher` 以只读方式监听包含音量键的 `/dev/input/event*` 节点（支持高通机型 `KEY_VOLUMEUP` 与 `KEY_VOLUMEDOWN` 分属不同事件节点的情况），**同时按住 音量上 + 音量下 ≥ 0.5 秒**立即触发物理触控恢复、释放唤醒租约并执行 `cmd display power-reset 0`。
- **权限与安全**：Unix socket 两端校验对端 UID 为 0，不监听任何网络接口。观察与写操作前均校验主用户及解锁状态（`touch-guard off`/`wake-release` 例外，保证锁定/BFU 状态下也能安全恢复）。所有调用 `/system/bin/cmd` 的路径均隔离日志文件 FD，避免 SELinux `Enforcing` 下 Binder 拒绝。

内部 socket 使用抽象命名空间 `abolt.bridge`。一个连接处理一条请求（1..5 个参数），由桥接串行执行。请求为大端 32 位参数个数加 Java `DataOutputStream.writeUTF` 参数；响应为成功标志字节、大端 32 位长度与原始字节负载。失败返回 UTF-8 错误；成功时 `frame` 返回 PNG、`video-sample` 返回 Annex-B H.264 码流，其余命令返回 UTF-8 JSON。

实现参考 [LineageOS 23.2 Frameworks](https://github.com/LineageOS/android_frameworks_base/tree/lineage-23.2) 的显示、任务、输入和无障碍接口，以及 [scrcpy server](https://github.com/Genymobile/scrcpy/tree/master/server/src/main/java/com/genymobile/scrcpy) 的 `app_process` 桥接方式。
