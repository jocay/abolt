# abolt

abolt 把闲置 Android 手机用作一台可以远程操作的 AI 工作设备。手机平时关闭物理面板，通过浏览器操作虚拟屏。AI 通过 MCP 在独立的虚拟屏工作区查看画面、读取控件、操作应用，并在获得授权后执行终端命令。人工可以在网页接管 AI 工作区，处理完成后交还。

**当前已完成 P1（含 P1.1 实时输入与低延迟推流优化）在小米 11 上的全量真机验收，LG G8 待补测。** 已接入 HTTPS 浏览器配对、H.264 → WebRTC 实时画面、WebRTC DataChannel 实时键鼠/滚轮/中文插入交互、断线重连、`human` / `ai` 切屏、应用列表与启动、横竖屏处理；模块同时管理 Android 桥接与 Go 服务。网页资源直接嵌入 Go 服务，无需单独部署前端。

**P1.2 画质与性能面板已写入源码，待构建和真机验证。** 浏览器可分别为两屏选择 540p、720p 或 1080p，设置 30/60 FPS 和目标码率。初始仍为 720p、30 FPS、2 Mbps。详见[画质设置与实时性能](./docs/p1-browser-control.md#画质设置与实时性能)。

已有 P0b 在小米 11 上的验收记录继续保留，LG G8 待补测。P1 不包含 MCP、人工接管状态机、高清兼容模式或终端；`ai` 目前只是可由浏览器选择的第二个工作区。物理黑屏仍通过本机限时命令开启，连接网页不会自动熄灭或点亮物理屏幕。

## 首版目标环境

| 项目 | 目标 |
| --- | --- |
| 手机 | LG G8（内核 4.14）、小米 11（内核 5.4） |
| 系统 | LineageOS 23.2（Android 16，SDK 36） |
| 安装 | KernelSU Next 3.4.0 模块 |
| 访问方式 | 浏览器通过显式配置的手机局域网 IPv4 + HTTPS 访问；默认仅监听本机。MCP 在 P2 接入。 |

## 目录

| 路径 | 用途 |
| --- | --- |
| `android/bridge/` | Android 桥接，负责虚拟屏、合成画面、控件读取和定向输入 |
| `agent/` | Go HTTPS 服务、配对、WebRTC 信令与 H.264 发送 |
| `agent/web/` | 嵌入服务的纯浏览器远控台，无前端构建依赖 |
| `module/` | KernelSU Next 模块元信息、守护脚本和面板恢复入口 |
| `scripts/` | Windows 打包脚本 |
| `docs/` | 项目进度和真机验收文档 |

本地的 `ScrcpyOverWebRTC/` 是 Web 控制台的参考项目，已从 abolt 的 Git 跟踪范围排除。

## 文档

- [项目开发进度](./docs/progress.md)
- [P1 构建、浏览器配对与真机验收](./docs/p1-browser-control.md)
- [开发计划 v2](./开发计划v2.md)
- [P0a 构建、安装、恢复与双机验收](./docs/p0-device-matrix.md)
- [Android 桥接接口和边界](./android/bridge/README.md)
