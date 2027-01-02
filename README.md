# abolt

把闲置 Android 手机变成 AI 可以操作的工作设备。你在浏览器里用一块虚拟屏，外部 AI 客户端通过 MCP 在另一块屏查看画面、读控件、操作应用。你可以旁观 AI 的进度，接管它的屏幕处理一步，再交还给它。

**小米 11 已完成 P2.1 至 P2.5、P4.0–P4.5 及 P5.1 / P5.2 / P5.3 核心实测，最终保留 P5.3（`0.5.3-p5.3`，`versionCode=18`）。** 双屏协作、WebRTC / 纯 TCP WSS 公网穿透视频流（自动回退）、可选 Opus 声音回传、剪贴板双向同步与 `/Download` 流式文件互传、网页只读实时旁观 AI 屏、`wait_for_handback` 自动续做、纯密码登录、2K/120 FPS 自动码率与自定义画质配置、WebCodecs 防闪帧、移动端快捷操控栏与沉浸全屏、WebView 自动真实触摸点击、控件树剪枝/Diff 增量模式与带逻辑坐标网格的紧凑 JPEG 截图、方案 A 受控 ADB 白名单与受控系统通知/验证码读取（`device_action`）、可复用动作流脚本引擎（支持条件分支/重试/提取输出、5 段 Cron 定时调度与一键操作录制）、WebUI 右侧三 Tab、无人值守自动唤醒、桌面端「设备管理」控制台、Nginx HTTPS 公网反代白名单、日志轮转与自愈均已验证通过。整夜过夜压测、实体按键手按复测、真实 Wi-Fi 断网与 LG G8（内核 4.14）仍待补测。

[安装与恢复手册](./docs/p4-operations-manual.md) · [真机自主调试手册](./docs/device-debug.md) · [开发计划](./开发计划v2.md) · [项目进度与实测包](./docs/progress.md) · [验收表](./docs/progress.md#本轮验收表) · [已知问题](./docs/progress.md#已知问题)

## 两块屏怎么用

| 工作区 | 初始分工 | 另一方能做什么 |
| --- | --- | --- |
| `human` 人工屏 | 你通过网页操作 | 已授权的 AI 可以读取控件，并在系统支持时查看该虚拟屏画面 |
| `ai` AI 屏 | AI 通过 MCP 操作 | 你可以在网页侧栏看低频预览，或切到该屏**只读实时观看（WebRTC）**并在需要时一键接管 |

每块屏同时只允许一方操作，另一方只读。切换查看对象、关网页和断线都不会自动交权。你可以调换两屏的分工。两屏共享 Android 主用户和应用数据，同一个应用已在其他屏运行时，跨屏启动会被拒绝。

- **网页远控**提供一路 H.264 WebRTC 实时视频：查看人工屏时可键鼠交互、滚轮、中文输入、旋转、一键运行快捷脚本和调节画质（最高 2K `1440×2560`、120 FPS、默认自动码率并支持保存多套自定义画质配置）；切到 AI 屏时为**只读实时旁观**（不注入输入、不中断 AI 操作，失败自动回退 PNG）。支持移动端吸底快捷栏与双轨沉浸全屏，以及 WebCodecs 独立线程解码。
- **AI 接入**提供 14 个 MCP 工具（见[MCP 说明](./docs/p2-mcp.md#八个工具)与[P2.5 说明](./docs/p2.5-live-watch-handback.md)），涵盖控件树剪枝过滤与紧凑 JPEG 截图、WebView 自动触摸点击、`open_url`、`wait_for_text`、方案 A 受控设备能力 `device_action`（应用包列表、第三方强停、下载列表、静默 APK 安装、剪贴板读写、DeepLink）、可复用动作流脚本 `manage_script` / `run_script`、`request_help` / `wait_for_handback` 人工交还等待及降噪诊断。手机模块负责控机，任务理解和调度由你的外部 AI 客户端完成。
- **需要帮忙时**，AI 用 `request_help` 暂停该屏写操作并给出网页入口，随后调用 `wait_for_handback` 等待。网页显示「需协助」，你点击接管、处理完再点「交给 AI 操作」，AI 会立刻被唤醒并基于新现场继续。

## 安装与连接

目标设备为小米 11（内核 5.4）和 LG G8（4.14），系统为 LineageOS 23.2（Android 16 / SDK 36）、arm64、主用户 0、KernelSU Next 3.4.0。

1. **手机**用 KernelSU Next 安装 `abolt-p5.3.zip`，重启后确认主用户已解锁，若系统要求认证则在手机上完成；可直接打开 KernelSU Next 模块 **WebUI** 或在电脑浏览器登录后的 **「设备管理」** 页管理全部服务配置。完整安装、升级、Nginx 公网反代、过夜监测与恢复步骤见[P4 安装运维与恢复手册](./docs/p4-operations-manual.md)，自行构建见[构建说明](./docs/p1-browser-control.md#构建与安装)。
2. **浏览器**按[监听与登录说明](./docs/p2-mcp.md#网页固定密码)连接。HTTPS 默认仅监听本机，需要局域网访问时显式指定手机 IPv4；在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt web-token set`（或 `generate`）设置网页密码后直接登录。
3. **AI 客户端**按[双屏指南](./docs/p2.3-dual-screen.md#接入-ai)选择 HTTPS 直连，或在 Windows x64 通过 `abolt-mcp.exe` 接入本地 stdio。MCP 默认关闭，使用独立的 Bearer 令牌。已启用 MCP 的设备升级后，原令牌也能旁观人工屏，写操作仍以每屏归属为准。

## 黑屏与锁屏

**普通休眠与无人值守。** 未开启无人值守时，系统普通休眠会暂停虚拟屏，`get_workspace` 与 `get_diagnostics` 均报告 `can_act=false`（`device_asleep`）并拒绝写入。需要手机空闲后继续接单时，可在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt unattended on`（默认关闭，空闲 180 秒自动释放，与 `startup-black` 独立，详见[P2.4 说明](./docs/p2.4-unattended-stability.md)）。排查休眠与黑屏步骤见[调试手册](./docs/device-debug.md#普通休眠与启动黑屏)。

[启动黑屏](./docs/p2.2-performance.md#实体屏黑屏)默认关闭。确认音量组合键能恢复后，可在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt startup-black on`。下次模块服务启动并满足本机解锁等条件后，才尝试关闭实体面板并防止误触。**黑屏期间手机可能保持解锁。** 同时按住音量上、下键至少 0.5 秒可紧急恢复，`startup-black off` 可关闭设置并请求恢复。

默认采用[严格锁屏策略](./docs/p2-mcp.md#主屏锁屏策略)。`swipe` 仅适用于无需认证的滑动锁屏。系统要求凭据或重启后尚未首次解锁时，需要在手机上解锁。当前版本不保存或代输锁屏密码。

## 代码与文档

| 路径 | 职责与入口 |
| --- | --- |
| [module/](./module/) | KernelSU Next 模块、服务监督、日志轮转、升级迁移、卸载清理与[本地管理页](./module/webroot/) |
| [scripts/soak-monitor.ps1](./scripts/soak-monitor.ps1) | Windows 端 ADB 长稳监测脚本（记录温度、内存、空闲编码、重启与恢复次数） |
| [android/bridge/](./android/bridge/README.md) | Java 桥接、虚拟屏、画面采集、控件树和定向输入 |
| [agent/](./agent/) | Go HTTPS 服务、配对、[MCP](./docs/p2-mcp.md)、每屏控制权和 WebRTC |
| [agent/web/](./agent/web/) | 嵌入 Go 服务的浏览器控制台，无需单独部署。参见[画质与性能](./docs/p2.2-performance.md#画质与性能)和[延迟与诊断](./docs/p2.3-dual-screen.md#延迟与诊断) |
| [agent/cmd/abolt-mcp/](./agent/cmd/abolt-mcp/) | Windows 本地 MCP 接入与只读诊断 |
| [scripts/build-module.ps1](./scripts/build-module.ps1) | Windows 打包脚本，加 `-BuildWindowsClient` 可同时生成桌面客户端 |
| [docs/](./docs/) | [P0 双机记录](./docs/p0-device-matrix.md)、[P1 浏览器验收](./docs/p1-browser-control.md)、[P2.3 双屏协作](./docs/p2.3-dual-screen.md) |

本地 `ScrcpyOverWebRTC/` 仅作为交互参考，已从 Git 跟踪范围排除。
