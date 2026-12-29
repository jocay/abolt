# P0a Android 桥接

`app_process` 以本机 Root 运行 Java 桥接。桥接持有 `human` 虚拟屏及其 `ImageReader`，不依赖 CLI 连接的生命周期。当前仅支持 SDK 36、主用户 0、720 × 1280、280 dpi。桥接退出后原显示及其任务可能被释放，模块重启会创建新的显示。

- **画面**由 SurfaceFlinger 显示管线合成到虚拟屏的 Surface，再从 `ImageReader` 获取 RGBA 缓冲区。CLI 请用 `adb exec-out` 获取原始 PNG。这里有 CPU 读回和 PNG 编码，没有硬件合成、零拷贝或实时流指标的保证。
- **控件**由按需建立的 `UiAutomation` 会话提供，每次只读取目标显示的窗口。保留现有无障碍服务，过滤不可见节点并裁剪至屏幕边界，忽略密码节点的文本与描述。没有像素级遮挡判断，树的深度和访问节点数也有限制。自绘界面可能没有可用节点。
- **应用与输入**只使用桥接创建的非零显示 ID。启动前检查目标显示与其他显示上的同包任务，启动后核对可见任务。App 或 ROM 仍可能自行跳转到主屏，需要实测。点击与返回直接注入带显示 ID 的事件，旋转或逻辑尺寸变化后拒绝按帧坐标点击。
- **权限**在两端检查 Unix socket 的对端 UID 为 0。不监听任何网络接口。执行动作和读取观察前检查主用户及锁定状态，不修改 Keyguard，不采集物理主屏或受保护图层。固定命令集不接受任意 Shell 指令。SELinux 保持 Enforcing，模块不安装额外放行规则。

内部 socket 使用抽象命名空间 `abolt.p0a`。一个连接处理一条请求，由桥接串行执行。请求是大端 32 位参数个数，后接 Java `DataOutputStream.writeUTF` 格式参数。响应是一个成功标志字节、大端 32 位长度和原始字节内容。失败返回 UTF-8 错误。成功时 `frame` 返回 PNG，其余命令返回 UTF-8 JSON。该格式仅支持 P0a 的本机 CLI，后续正式 RPC 可重新定义。

实现参考 [LineageOS 23.2 Frameworks](https://github.com/LineageOS/android_frameworks_base/tree/lineage-23.2) 的显示、任务、输入和无障碍接口，以及 [scrcpy server](https://github.com/Genymobile/scrcpy/tree/master/server/src/main/java/com/genymobile/scrcpy) 的 `app_process` 桥接方式。
