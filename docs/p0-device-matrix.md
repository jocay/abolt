# abolt P0a 真机验证

P0a 先验证一个 `human` 虚拟屏在物理面板短时断电后的运行情况。测试用普通 App 或测试 App，避免使用支付、密码或带有敏感信息的界面。

## 构建和安装

Windows 准备 JDK 17、Android SDK Platform 36、Build-Tools 36.0.0。真机调试还需 Android SDK Platform-Tools。PowerShell 可从仓库根目录执行以下打包命令。如果自动路径无效，可指定 `-AndroidSdk` 和 `-JavaHome`。

~~~powershell
.\scripts\build-module.ps1
~~~

脚本在 `dist/p0a-*/` 下生成 `abolt-p0a.zip`，每次使用新目录。通过 KernelSU Next 3.4.0 管理器安装 ZIP 后重启。模块等 Android 启动完成和显示服务就绪后拉起桥接，不会自动关闭物理面板。APK、Gradle、常驻 ADB 和网络监听均不在此阶段的运行依赖内。ADB 仅用于以下手工验收。

## 亮屏基线

先完成本机解锁，确认 USB 调试授权已经可用。记录系统版本、内核、KernelSU Next 版本与 SELinux 模式。下面的示例假定 `com.android.settings/.Settings` 在该系统存在，且未在主屏运行。如果被拒绝，请选择另一个明确的普通启动组件，并确认其未在主屏运行。

~~~powershell
$ctl = '/data/adb/modules/abolt/bin/abolt'
adb shell "su -c '$ctl status'"
adb shell "su -c '$ctl launch com.android.settings/.Settings'"
adb shell "su -c '$ctl controls'"
cmd.exe /d /c "adb exec-out su -c '$ctl frame' > p0a-lit.png"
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
cmd.exe /d /c "adb exec-out su -c '$ctl frame' > p0a-dark.png"
adb shell "su -c '$ctl controls'"
adb shell "su -c 'cat /data/adb/modules/abolt/runtime/panel.log'"
~~~

在物理面板保持黑屏期间至少完成一次副屏点击、返回和重新取帧。用实际画面变化验证，单凭 `frame_sequence` 不变无法判断静止画面是否冻结。从不打开敏感内容开始，观察普通触摸和双击唤醒会不会影响主屏或副屏。首轮没有触控拦截，不将其视为满足部署要求。

- 独立恢复进程在短时唤醒租约获批后才发出断电命令。它检查恢复命令能否执行，并在超时、模块停止或收到可处理的退出信号时尝试复位。休眠会延迟软件定时器。整机重启、命令无响应或恢复进程被强杀时，不能依靠该定时器。
- 手动恢复可执行上面的 Android 命令、`$ctl panel-restore`，或在可操作 KernelSU Next 管理器时使用模块 Action。请在确认过常规本机唤醒和重启路径后再测试。该阶段没有硬件组合键。
- 如果需要停用，先恢复面板，在已授权的 Root 会话中创建 `/data/adb/modules/abolt/disable`，或在 KernelSU Next 管理器中禁用模块。守护脚本会观察标记并停止桥接。重新启用模块后重启。
- `primary_logical_display_state` 表示框架逻辑状态。单独请求面板断电时，它可能仍显示 ON。记录肉眼看到的面板状态，并与 `interactive`、`keyguard_locked`、`device_locked`、`credential_storage_unlocked` 分开填写。

## 真机验收表

当前为待验收基线。目标系统为 LineageOS 23.2（Android 16）+ KernelSU Next 3.4.0。

| 场景 | 预期或记录内容 | LG G8 / 4.14 | 小米 11 / 5.4 |
| --- | --- | --- | --- |
| 启动并首次解锁 | 模块自启，桥接持有一个非零显示 ID | 待验证 | 待验证 |
| 正常亮屏 | 普通 App 定向运行，PNG 与控件树正常，点击返回只作用于副屏 | 待验证 | 待验证 |
| 客户端断开与重连 | 副屏 ID、任务与画面保持 | 待验证 | 待验证 |
| 面板手动断电，系统保持可交互 | 主屏肉眼黑屏，副屏状态、取帧、控件与输入仍可用 | 待验证 | 待验证 |
| 物理触摸和双击唤醒 | 记录有无误触、焦点切换、面板重新亮起 | 待验证 | 待验证 |
| 自动和手动恢复 | 面板回到系统当前电源状态，记录恢复耗时 | 待验证 | 待验证 |
| 常规锁屏 | 状态可区分，控件、画面和动作在锁定期间被拒绝 | 待验证 | 待验证 |
| 重启后未首次解锁（BFU） | 记录桥接是否可查询，记录 USB 是否可用；观察与操作不可用 | 待验证 | 待验证 |
| 普通 App 的页面跳转 | 记录是否离开副屏、转向物理屏或被系统拒绝 | 待验证 | 待验证 |

调试优先查看 `/data/adb/modules/abolt/runtime/bridge.log` 和 `panel.log`。如果 ROM 拒绝 Binder 调用或出现 SELinux 拒绝，先记录异常和必要的权限诊断，不修改全局权限。仅在上述结果明确后再进入 P0b 双虚拟屏与视频/静帧切换。
