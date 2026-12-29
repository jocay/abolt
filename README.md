# abolt

abolt 把闲置 Android 手机用作一台可以远程操作的 AI 工作设备。手机平时关闭物理面板，通过浏览器操作虚拟屏。AI 通过 MCP 在独立的虚拟屏工作区查看画面、读取控件、操作应用，并在获得授权后执行终端命令。人工可以在网页接管 AI 工作区，处理完成后交还。

**当前阶段为 P0b，双虚拟屏、显式物理触控防护（含硬件组合键紧急恢复）与视频/静帧切换已编写并在小米 11 上验收通过，LG G8 待补测。** 现有代码包含 KernelSU Next 开机自启、`human` / `ai` 双持久化虚拟屏、按屏无损 PNG 与硬件 H.264（`MediaCodec`）采集切换、跨工作区同包防冲突、按屏无障碍控件与输入注入、显式物理触控禁用与音量上下组合键紧急恢复，以及带独立恢复脚本的手动限时黑屏功能。WebUI、Go `agent/`、WebRTC 与 MCP 将在后续 P1–P3 接入。

## 首版目标环境

| 项目 | 目标 |
| --- | --- |
| 手机 | LG G8（内核 4.14）、小米 11（内核 5.4） |
| 系统 | LineageOS 23.2（Android 16，SDK 36） |
| 安装 | KernelSU Next 3.4.0 模块 |
| 访问方式 | P0a 使用本机 Root 接口。正式版计划支持浏览器和 MCP 在局域网内直连。 |

## 目录

| 路径 | 用途 |
| --- | --- |
| `android/bridge/` | Android 桥接，负责虚拟屏、合成画面、控件读取和定向输入 |
| `module/` | KernelSU Next 模块元信息、守护脚本和面板恢复入口 |
| `scripts/` | Windows 打包脚本 |
| `docs/` | 项目进度和真机验收文档 |

本地的 `ScrcpyOverWebRTC/` 是 Web 控制台的参考项目，已从 abolt 的 Git 跟踪范围排除。

## 文档

- [项目开发进度](./docs/progress.md)
- [开发计划 v2](./开发计划v2.md)
- [P0a 构建、安装、恢复与双机验收](./docs/p0-device-matrix.md)
- [Android 桥接接口和边界](./android/bridge/README.md)
