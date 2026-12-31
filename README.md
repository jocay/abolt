# abolt

abolt 把闲置 Android 手机用作一台可以远程操作的 AI 工作设备。你可以通过浏览器操作人工屏，AI 通过 MCP 在另一个虚拟屏查看画面、读取控件、操作应用。你也可以在网页接管 AI 屏，处理完成后交还。

**当前版本 P2.2（0.3.2-p2.2）已打包，待真机验收。** 新增[启动黑屏与远控性能设置](./docs/p2.2-performance.md)。网页默认使用持久输入连接、低延迟缓冲请求、动态码率和 WebRTC 原生播放，可切换固定码率或 WebCodecs 实验渲染。

P2.1 新增[网页固定密码及锁屏策略](./docs/p2-mcp.md#网页固定密码)，调整空工作区首帧等待。默认仍使用一次性配对码和严格锁屏策略。手机 Root 终端执行 `/data/adb/modules/abolt/bin/abolt web-token set` 后即可选择「固定密码 · Token」登录。

**P2 核心流程已在小米 11 验证。** [MCP 接入与接管指南](./docs/p2-mcp.md)涵盖令牌、证书、六个工具和测试步骤。MCP 默认关闭。网页切到 AI 屏时默认只读，点击「接管 AI 屏」后才开启实时视频和输入，点击「退出接管」才允许 AI 恢复操作。人工屏沿用原来的操作方式。

**当前已完成 P1（含 P1.1 实时输入与低延迟推流优化）在小米 11 上的全量真机验收，LG G8 待补测。** 已接入 HTTPS 浏览器配对、H.264 → WebRTC 实时画面、WebRTC DataChannel 实时键鼠/滚轮/中文插入交互、断线重连、`human` / `ai` 切屏、应用列表与启动、横竖屏处理；模块同时管理 Android 桥接与 Go 服务。网页资源直接嵌入 Go 服务，无需单独部署前端。

**P1.2 已在小米 11 刷入，用户反馈测试正常。** 浏览器可分别为两屏选择 540p、720p 或 1080p，设置 30/60 FPS 和目标码率。初始仍为 720p、30 FPS、2 Mbps。详见[画质设置与实时性能](./docs/p1-browser-control.md#画质设置与实时性能)。

启动黑屏默认关闭。本机 Root 执行 `/data/adb/modules/abolt/bin/abolt startup-black on`，下次模块服务启动并完成本地解锁后生效。同时按住两个音量键至少 0.5 秒可恢复，使用 `startup-black off` 可关闭并恢复面板。黑屏时系统可能保持解锁。网页连接不会切换面板电源。高清兼容模式和终端留在 P3。

## 首版目标环境

| 项目 | 目标 |
| --- | --- |
| 手机 | LG G8（内核 4.14）、小米 11（内核 5.4） |
| 系统 | LineageOS 23.2（Android 16，SDK 36） |
| 安装 | KernelSU Next 3.4.0 模块 |
| 访问方式 | HTTPS 默认仅监听本机，可显式配置手机局域网 IPv4。浏览器支持配对码或固定密码。MCP Bearer 令牌独立管理。 |

## 目录

| 路径 | 用途 |
| --- | --- |
| `android/bridge/` | Android 桥接，负责虚拟屏、合成画面、控件读取和定向输入 |
| `agent/` | Go HTTPS 服务、配对、MCP、控制权互斥、WebRTC 信令与 H.264 发送 |
| `agent/web/` | 嵌入服务的纯浏览器远控台，无前端构建依赖 |
| `module/` | KernelSU Next 模块元信息、守护脚本和面板恢复入口 |
| `scripts/` | Windows 打包脚本 |
| `docs/` | 项目进度和真机验收文档 |

本地的 `ScrcpyOverWebRTC/` 是 Web 控制台的参考项目，已从 abolt 的 Git 跟踪范围排除。

## 文档

- [项目开发进度](./docs/progress.md)
- [P2.2 启动黑屏、性能设置与实机验收](./docs/p2.2-performance.md)
- [P2 MCP 接入、人工接管与验收](./docs/p2-mcp.md)
- [P1 构建、浏览器配对与真机验收](./docs/p1-browser-control.md)
- [开发计划 v2](./开发计划v2.md)
- [P0a 构建、安装、恢复与双机验收](./docs/p0-device-matrix.md)
- [Android 桥接接口和边界](./android/bridge/README.md)
