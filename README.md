# abolt

abolt 面向安装了 KernelSU Next 的闲置 Android 手机。目标是让手机在物理面板关闭时，仍可通过浏览器远程控制虚拟屏，并为 AI 提供 MCP 工作区。

当前交付 P0a。它包含 KernelSU Next 模块、一个独立于客户端连接的虚拟屏、本机 Root 调试入口，以及有独立恢复进程的限时面板断电。WebUI、MCP、双虚拟屏和视频流尚未接入。

- [开发计划 v2](./开发计划v2.md)
- [P0a 构建、安装、恢复与双机验收](./docs/p0-device-matrix.md)
- [Android 桥接接口和边界](./android/bridge/README.md)

`ScrcpyOverWebRTC/` 保持原样，供后续 Web 控制台参考。
