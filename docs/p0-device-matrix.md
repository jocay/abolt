# abolt P0a 真机验证

P0a 先验证一个 `human` 虚拟屏在物理面板短时断电后的运行情况。测试用普通 App 或测试 App，避免使用支付、密码或带有敏感信息的界面。

> 本文保留 P0a 和 P0b 的历史实测环境与命令。使用新版本补测时，请按[当前构建说明](./p1-browser-control.md#构建与安装)选择模块包，在[开发进度](./progress.md)中注明实际测试版本。

## 构建和安装

Windows 准备 JDK 17、Android SDK Platform 36、Build-Tools 36.0.0。真机调试还需 Android SDK Platform-Tools。PowerShell 可从仓库根目录执行以下打包命令。如果自动路径无效，可指定 `-AndroidSdk` 和 `-JavaHome`。

~~~powershell
.\scripts\build-module.ps1
~~~

P0b 当时的脚本在 `dist/p0b-*/` 下生成 `abolt-p0b.zip`，每次使用新目录。通过 KernelSU Next 3.4.0 管理器安装 ZIP 后重启。模块等 Android 启动完成和显示服务就绪后拉起桥接，不会自动关闭物理面板。APK、Gradle、常驻 ADB 和网络监听均不在此阶段的运行依赖内。ADB 仅用于以下手工验收。

## 亮屏基线

先完成本机解锁，确认 USB 调试授权已经可用。记录系统版本、内核、KernelSU Next 版本与 SELinux 模式。下面的示例假定 `com.android.settings/.Settings` 在该系统存在，且未在主屏运行。如果被拒绝，请选择另一个明确的普通启动组件，并确认其未在主屏运行。

~~~powershell
$ctl = '/data/adb/modules/abolt/bin/abolt'
adb shell "su -c '$ctl status'"
adb shell "su -c '$ctl launch com.android.settings/.Settings'"
adb shell "su -c '$ctl controls'"
cmd.exe /d /c "adb exec-out su 0 $ctl frame > p0a-lit.png"
~~~

Windows PowerShell 5.1 的普通重定向会破坏二进制输出，示例用 `cmd.exe` 原样保存 PNG。如果本机 ADB 连接多台设备，请显式指定目标。把下面的 `X Y` 换成从副屏 PNG 或控件树确认的坐标。

~~~powershell
adb shell "su -c '$ctl tap X Y'"
adb shell "su -c '$ctl back'"
adb shell "su -c '$ctl status'"
~~~

检查输出的 `display_id` 大于 0，前台任务与 PNG、控件树相符。退出调试客户端后再次执行 `status` 与 `frame`，核对显示 ID 和应用界面仍然保持。遇到启动失败或显示不符时，检查主屏是否发生应用跳转，记录结果，再决定该 App 是否纳入首版。

## 限时面板断电

操作前保持 ADB 可用，并在另一个终端先确认以下恢复路径。LineageOS 23.2 使用 `cmd display power-reset 0` 恢复系统管理的面板电源状态。系统若已经休眠或弹出锁屏，仍可能需要常规唤醒和本机解锁。

~~~powershell
adb shell "su -c '/system/bin/cmd display power-reset 0'"
~~~

亮屏链路通过、手机仍处于解锁且可交互状态后，再发起 15 秒测试。以下命令只表示已提交请求，是否执行看 `panel.log`。若命令返回后无关屏动作，先读日志，勿连续发起多次。

~~~powershell
adb shell "su -c '$ctl panel-off 15'"
adb shell "su -c '$ctl status'"
cmd.exe /d /c "adb exec-out su 0 $ctl frame > p0a-dark.png"
adb shell "su -c '$ctl controls'"
adb shell "su -c 'cat /data/adb/modules/abolt/runtime/panel.log'"
~~~

在物理面板保持黑屏期间至少完成一次副屏点击、返回和重新取帧。用实际画面变化验证，单凭 `frame_sequence` 不变无法判断静止画面是否冻结。从不打开敏感内容开始，观察普通触摸和双击唤醒会不会影响主屏或副屏。首轮没有触控拦截，不将其视为满足部署要求。

- 独立恢复进程在短时唤醒租约获批后才发出断电命令。它检查恢复命令能否执行，并在超时、模块停止或收到可处理的退出信号时尝试复位。休眠会延迟软件定时器。整机重启、命令无响应或恢复进程被强杀时，不能依靠该定时器。
- 手动恢复可执行上面的 Android 命令、`$ctl panel-restore`，或在可操作 KernelSU Next 管理器时使用模块 Action。请在确认过常规本机唤醒和重启路径后再测试。该阶段没有硬件组合键。
- 如果需要停用，先恢复面板，在已授权的 Root 会话中创建 `/data/adb/modules/abolt/disable`，或在 KernelSU Next 管理器中禁用模块。守护脚本会观察标记并停止桥接。重新启用模块后重启。
- `primary_logical_display_state` 表示框架逻辑状态。单独请求面板断电时，它可能仍显示 ON。记录肉眼看到的面板状态，并与 `interactive`、`keyguard_locked`、`device_locked`、`credential_storage_unlocked` 分开填写。

## 真机验收表

目标系统为 LineageOS 23.2（Android 16 / SDK 36）+ KernelSU Next 3.4.0，SELinux 保持 `Enforcing`。

- **小米 11 实测环境**：`M2011K2C`，`LineageOS 23.2-20261111-NIGHTLY-venus`（`BP4A.251205.006`，SDK 36），内核 `5.4.302-qgki`，KernelSU Next `3.4.0`，SELinux `Enforcing`。

| 场景 | 预期或记录内容 | LG G8 / 4.14 | 小米 11 / 5.4 |
| --- | --- | --- | --- |
| 启动并首次解锁 | 模块自启，桥接持有一个非零显示 ID | 待验证 | 通过：`service.sh` 开机自启 `abolt-bridge`（`u:r:ksu:s0`），创建虚拟屏 `display_id=2`（重启桥接后为 `3`），`display_valid=true` |
| 正常亮屏 | 普通 App 定向运行，PNG 与控件树正常，点击返回只作用于副屏 | 待验证 | 通过：计算器定向运行于副屏，720×1280 PNG 与无障碍控件树准确，`tap`（`7+8=15`）与菜单 `back` 仅作用于副屏，主屏未跳转；同包已在主屏运行时按预期拒绝 |
| 客户端断开与重连 | 副屏 ID、任务与画面保持 | 待验证 | 通过：多次独立 CLI 调用后 `display_id`、前台任务与界面状态均保持 |
| 面板手动断电，系统保持可交互 | 主屏肉眼黑屏，副屏状态、取帧、控件与输入仍可用 | 待验证 | 通过：`panel-off 15` 后主屏肉眼全黑（SF `powerMode=Off`，`primary_logical_display_state=1`），副屏保持 `powerMode=On`、`virtual_display_state=2`、`interactive=true`、`wake_lease_held=true`；黑屏期间完成 `+7=`（`20→27`）、菜单 `back`、控件读取与取帧（`frame_sequence` 持续增长） |
| 物理触摸和双击唤醒 | 记录有无误触、焦点切换、面板重新亮起 | 待验证 | 通过：黑屏期间持续物理滑动与双击均无误触、无焦点切换、未亮屏；`InputReader` 将 `fts` 置为 `DISABLED`，驱动捕获的 `double tap` 未解除面板断电（仍不视为满足跨机型部署要求，P0b 仍需独立防护） |
| 自动和手动恢复 | 面板回到系统当前电源状态，记录恢复耗时 | 待验证 | 通过：15 秒自动触发 `power-reset 0`（attempt 1 成功）并迅速亮屏；SF 断电约 177 ms、恢复约 153 ms；手动 `$ctl panel-restore` 返回 0 |
| 常规锁屏 | 状态可区分，控件、画面和动作在锁定期间被拒绝 | 待验证 | 通过：`interactive=false`、`credential_storage_unlocked=true`、`keyguard_locked=true`、`device_locked=true`；`launch`/`controls`/`frame` 均被拒绝 |
| 重启后未首次解锁（BFU） | 记录桥接是否可查询，记录 USB 是否可用；观察与操作不可用 | 待验证 | 通过：重启未解锁下 `abolt-bridge` 自启成功（`display_id=2`），持久 TCP ADB 在线可查 `status`（`credential_storage_unlocked=false`、`keyguard_locked=true`、`device_locked=true`）；`launch`/`controls`/`frame`/`tap`/`back`/`wake-for` 全部被拒绝（USB BFU 未单测） |
| 普通 App 的页面跳转 | 记录是否离开副屏、转向物理屏或被系统拒绝 | 待验证 | 通过：计算器→`Licenses`、文件管理器 `LauncherActivity`→`FilesActivity`、浏览器菜单、时钟首次启动→系统权限弹窗 `GrantPermissionsActivity` 均留在副屏、主屏零跳转 |

> 小米 11 验收过程中发现并修复的三个真机问题：
> 1. SELinux `Enforcing` 下 `/system/bin/cmd` 通过 Binder 向 `system_server` 传递日志 FD（`u:object_r:system_file:s0`）会被拒绝并返回退出码 `2`，已改为隔离 `cmd` 的 stdio（[Main.java](../android/bridge/src/dev/abolt/bridge/Main.java)、[panel-lease.sh](../module/bin/panel-lease.sh)、[abolt](../module/bin/abolt)、[action.sh](../module/action.sh)）。
> 2. Android `mksh` 对 `exec 9>...` 默认加 `FD_CLOEXEC` 导致 `busybox flock -n 9` 报 `Bad file descriptor`，已在 [panel-lease.sh](../module/bin/panel-lease.sh) 改为 `flock -n 9 9>&9`。
> 3. App 首次启动立即顶出跨包权限弹窗（如 `GrantPermissionsActivity`）时，原 `launch` 只校验 `topActivity` 包名会误报超时，已在 [Main.java](../android/bridge/src/dev/abolt/bridge/Main.java) 改为按目标包可见任务栈（`baseActivity`/`topActivity`）判定，并在响应中返回实际 `top_activity`。

## P0b 扩展验收（双虚拟屏、触控防护与视频/静帧切换）

~~~powershell
$ctl = '/data/adb/modules/abolt/bin/abolt'
adb shell "su -c '$ctl launch human com.android.calculator2/.Calculator'"
adb shell "su -c '$ctl launch ai com.android.documentsui/.LauncherActivity'"
adb shell "su -c '$ctl status'"
adb shell "su -c '$ctl mode ai video'"
cmd.exe /d /c "adb exec-out su 0 $ctl video-sample ai 1500 > p0b-ai.h264"
adb shell "su -c '$ctl mode ai still'"
cmd.exe /d /c "adb exec-out su 0 $ctl frame ai > p0b-ai.png"
adb shell "su -c '$ctl touch-guard status'"
~~~

黑屏期间如需立即人工中断，可**同时按住 音量上 + 音量下 ≥ 0.5 秒**，桥接会立刻解除物理触控禁用、释放唤醒租约并执行 `cmd display power-reset 0`。

| P0b 场景 | 预期或记录内容 | LG G8 / 4.14 | 小米 11 / 5.4 |
| --- | --- | --- | --- |
| 双虚拟屏并发与隔离 | `human` / `ai` 同时持独立非零显示 ID，独立取帧/控件/输入，同包跨工作区被拒 | 待验证 | 通过：`human`（`display 7`，计算器）与 `ai`（`display 8`，文件管理）并发运行、独立取帧与控件读取，主屏零干扰；同包跨工作区启动准确拒绝 |
| 静态页 `still ↔ video` 切换 | 同虚拟屏无缝切换，硬件 H.264 立即出首帧不黑屏，切回 `still` 释放编码器并立即出 PNG | 待验证 | 通过：`still→video` 约 250 ms（`c2.qti.avc.encoder` 首帧 93–107 ms），支持双屏同时硬编与静态页 `SPS/PPS + IDR` 采样；`video→still` 约 215 ms，释放编码器后立即可取 720×1280 PNG；`video` 模式下拒绝 `frame` 且 `controls`/`tap` 正常 |
| 显式物理触控防护（`touch-guard`） | `panel-off` 自动禁用物理触控屏，退出/恢复/BFU 兜底均可恢复 | 待验证 | 通过：`touch-guard on` 同步禁用物理触控 `fts`（`id=5, enabled=false`），`touch-guard off` 同步恢复 `enabled=true`，零 SELinux 拒绝；BFU 下允许 `touch-guard off` 兜底 |
| 黑屏期间双屏切换与不误亮主屏 | 主屏 `powerMode=Off` + `touch-guard` 开启期间，`human` 静帧操作与 `ai` 视频/静帧切换均正常，且不唤醒主屏 | 待验证 | 通过：黑屏期间 `human` 点击 `+3=` 更新至 `18` 并出图，`ai` 完成 `still→video`（251 ms / 首帧 93 ms）→ `video-sample`（20.6 KB，`SPS/PPS/IDR/non-IDR`）→ `still`（219 ms）并出图，`logcat` 证实仅翻转虚拟屏电源、主屏保持黑屏 |
| 硬件组合键紧急恢复 | 黑屏期间同时长按音量上 + 音量下 ≥ 0.5 秒，立即亮屏并解除触控防护 | 待验证 | 通过：纯 Java 只读监听 `event0(qpnp_pon)` + `event2(gpio-keys)`，黑屏约 12 秒时实测长按组合键立即亮屏恢复、`touch_guard` 解除、`trigger_count=1` |

> P0b 实测发现并解决的 Android 16 底层行为：
> 1. `VirtualDisplay.setSurface(...)` 切换 Surface 时，Android 16 SurfaceFlinger 会重建虚拟屏并将该虚拟屏的 `powerMode` 置为 `Off`（而 `DisplayManagerService` 缓存仍为 `ON`），导致切换后静/动画面均不出帧。已在 [Workspace.java](../android/bridge/src/dev/abolt/bridge/Workspace.java) 切换 Surface 后仅对该虚拟屏 ID 执行 `power-off` → `power-reset`，同时彻底解决静态页面首帧黑屏问题且不影响主屏 `display 0`。
> 2. 高通平台 `KEY_VOLUMEDOWN`（114）与 `KEY_VOLUMEUP`（115）分别位于不同输入节点（`event0 qpnp_pon` 与 `event2 gpio-keys`），[EmergencyKeyWatcher.java](../android/bridge/src/dev/abolt/bridge/EmergencyKeyWatcher.java) 已做跨节点联合状态监听。

调试优先查看 `/data/adb/modules/abolt/runtime/bridge.log` 和 `panel.log`。如果 ROM 拒绝 Binder 调用或出现 SELinux 拒绝，先记录异常和必要的权限诊断，不修改全局权限。
