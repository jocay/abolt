# abolt

把闲置 Android 手机变成 AI 可以操作的工作设备。你在浏览器里用一块虚拟屏，外部 AI 客户端通过 MCP 在另一块屏查看画面、读控件、操作应用。你可以旁观 AI 的进度，接管它的屏幕处理一步，再交还给它。

**小米 11 已完成 P2.1 至 P2.4 核心实测，最终保留 P2.4（`0.3.4-p2.4`）。** 双屏协作、人工求助交还、普通休眠可操作性一致、可选无人值守自动唤醒（`abolt unattended`）、静态页低延迟点击和网页故障区分均已验证通过。下一阶段为 P2.5 指令执行与人工协助，LG G8 仍待验证。

[真机自主调试手册](./docs/device-debug.md) · [开发计划](./开发计划v2.md) · [项目进度与实测包](./docs/progress.md) · [验收表](./docs/progress.md#本轮验收表) · [已知问题](./docs/progress.md#已知问题)

## 两块屏怎么用

| 工作区 | 初始分工 | 另一方能做什么 |
| --- | --- | --- |
| `human` 人工屏 | 你通过网页操作 | 已授权的 AI 可以读取控件，并在系统支持时查看该虚拟屏画面 |
| `ai` AI 屏 | AI 通过 MCP 操作 | 你可以在网页侧栏看低频预览，或切到该屏旁观、接管 |

每块屏同时只允许一方操作，另一方只读。切换查看对象、关网页和断线都不会自动交权。你可以调换两屏的分工。两屏共享 Android 主用户和应用数据，同一个应用已在其他屏运行时，跨屏启动会被拒绝。

- **网页远控**提供一路 H.264 WebRTC 实时视频，支持键鼠、滚轮、中文输入、旋转和每屏画质设置。默认 720p、30 FPS、2 Mbps 上限、动态码率、原生播放和稳定档。低延迟、极低延迟和 WebCodecs 可选。小米 11 的[同条件复测](./docs/progress.md#性能记录)尚未显示极低延迟档有稳定优势。
- **AI 接入**提供[八个 MCP 工具](./docs/p2-mcp.md#八个工具)，包含只读诊断和人工协助请求。设备保持可交互时，关闭网页后外部 AI 客户端可继续操作托管屏。手机模块负责控机，任务理解和调度在外部客户端完成。
- **需要帮忙时**，AI 用 `request_help` 暂停该屏的写操作，网页会显示「需协助」。你点击接管，处理完再点「交给 AI 操作」。AI 重新观察后继续。当前协助提示显示在网页内。

## 安装与连接

目标设备为小米 11（内核 5.4）和 LG G8（4.14），系统为 LineageOS 23.2（Android 16 / SDK 36）、arm64、主用户 0、KernelSU Next 3.4.0。

1. **手机**用 KernelSU Next 安装 `abolt-p2.4.zip`，重启后确认主用户已解锁，若系统要求认证则在手机上完成。自行构建见[构建说明](./docs/p1-browser-control.md#构建与安装)。
2. **浏览器**按[监听与配对说明](./docs/p2-mcp.md#刷入和浏览器配对)连接。HTTPS 默认仅监听本机，需要局域网访问时显式指定手机 IPv4。默认使用一次性配对码，也可在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt web-token set` 设置[网页固定密码](./docs/p2-mcp.md#网页固定密码)。
3. **AI 客户端**按[双屏指南](./docs/p2.3-dual-screen.md#接入-ai)选择 HTTPS 直连，或在 Windows x64 通过 `abolt-mcp.exe` 接入本地 stdio。MCP 默认关闭，使用独立的 Bearer 令牌。已启用 MCP 的设备升级后，原令牌也能旁观人工屏，写操作仍以每屏归属为准。

## 黑屏与锁屏

**普通休眠与无人值守。** 未开启无人值守时，系统普通休眠会暂停虚拟屏，`get_workspace` 与 `get_diagnostics` 均报告 `can_act=false`（`device_asleep`）并拒绝写入。需要手机空闲后继续接单时，可在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt unattended on`（默认关闭，空闲 180 秒自动释放，与 `startup-black` 独立，详见[P2.4 说明](./docs/p2.4-unattended-stability.md)）。排查休眠与黑屏步骤见[调试手册](./docs/device-debug.md#普通休眠与启动黑屏)。

[启动黑屏](./docs/p2.2-performance.md#实体屏黑屏)默认关闭。确认音量组合键能恢复后，可在手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt startup-black on`。下次模块服务启动并满足本机解锁等条件后，才尝试关闭实体面板并防止误触。**黑屏期间手机可能保持解锁。** 同时按住音量上、下键至少 0.5 秒可紧急恢复，`startup-black off` 可关闭设置并请求恢复。

默认采用[严格锁屏策略](./docs/p2-mcp.md#主屏锁屏策略)。`swipe` 仅适用于无需认证的滑动锁屏。系统要求凭据或重启后尚未首次解锁时，需要在手机上解锁。当前版本不保存或代输锁屏密码。

## 代码与文档

| 路径 | 职责与入口 |
| --- | --- |
| [module/](./module/) | KernelSU Next 模块、服务监督、配置与面板恢复 |
| [android/bridge/](./android/bridge/README.md) | Java 桥接、虚拟屏、画面采集、控件树和定向输入 |
| [agent/](./agent/) | Go HTTPS 服务、配对、[MCP](./docs/p2-mcp.md)、每屏控制权和 WebRTC |
| [agent/web/](./agent/web/) | 嵌入 Go 服务的浏览器控制台，无需单独部署。参见[画质与性能](./docs/p2.2-performance.md#画质与性能)和[延迟与诊断](./docs/p2.3-dual-screen.md#延迟与诊断) |
| [agent/cmd/abolt-mcp/](./agent/cmd/abolt-mcp/) | Windows 本地 MCP 接入与只读诊断 |
| [scripts/build-module.ps1](./scripts/build-module.ps1) | Windows 打包脚本，加 `-BuildWindowsClient` 可同时生成桌面客户端 |
| [docs/](./docs/) | [P0 双机记录](./docs/p0-device-matrix.md)、[P1 浏览器验收](./docs/p1-browser-control.md)、[P2.3 双屏协作](./docs/p2.3-dual-screen.md) |

本地 `ScrcpyOverWebRTC/` 仅作为交互参考，已从 Git 跟踪范围排除。
