# abolt P4 · 安装、升级、运维与紧急恢复手册

适用版本：`0.4.0-p4`（`versionCode=10`）。目标设备：小米 11（`venus`，内核 5.4）与 LG G8（内核 4.14），LineageOS 23.2（Android 16 / SDK 36）、`arm64-v8a`、主用户 0、KernelSU Next 3.4.0。

---

## 1. 首次安装与初始配置

1. **校验与刷入**：核对构建目录中的 `SHA256SUMS.txt` 与 `abolt-p4.zip`，通过 KernelSU Next 管理器（或 `ksud module install`）刷入并重启手机。
2. **本地解锁**：重启后在手机上完成首次解锁（BFU），若设置了系统锁屏凭据，请先在手机本机解锁。
3. **打开手机本地管理页（推荐）**：
   - 在手机上的 **KernelSU Next 管理器 → 模块 → abolt → WebUI** 打开离线本地管理页（`module/webroot/`），无需接电脑即可完成监听地址切换、无人值守开关、启动黑屏开关、配对码/MCP 令牌管理、紧急恢复与日志查看。
4. **或通过手机 Root 终端配置**：
   ```sh
   AB=/data/adb/modules/abolt/bin/abolt
   "$AB" doctor                   # 一键检查版本、服务、日志、温度与桥接状态
   "$AB" listen 192.168.2.11      # 替换为手机局域网 IPv4（默认仅 127.0.0.1）
   "$AB" pair                     # 生成一次性配对码并显示 HTTPS 证书指纹
   "$AB" mcp-token                # 开启 MCP 并生成 64 位 Bearer 令牌（仅显示一次）
   "$AB" unattended on 180        # 可选：允许闲置休眠后由外部 AI 自动唤醒（空闲 180s 释放）
   ```
5. **电脑端外部 AI 接入**：
   - 导出手机公钥证书：`"$AB" mcp-cert > abolt.pem`（核对指纹与 `abolt mcp-status` 一致）。
   - 在支持 MCP（stdio）的外部 AI 客户端中配置 `abolt-mcp.exe`，并设置环境变量 `ABOLT_MCP_URL`（如 `https://192.168.2.11:8443/mcp`）、`ABOLT_MCP_TOKEN`、`ABOLT_MCP_CERT`。

---

## 2. 升级与配置迁移

- **直接覆盖刷入新版本 ZIP 即可**，`customize.sh` 会自动执行升级迁移：
  - 检测旧版本并打印升级路径（如 `0.3.5-p2.5 -> 0.4.0-p4`）。
  - 保留 `/data/adb/abolt/` 下的 `listen`、`web-tls.pem`、`bridge.key`、`mcp.sha256`、`web-token.bin`、`ai.hold`、`human.managed`、`startup-black`、`unattended`、`lock-policy` 等持久化配置。
  - 校验无符号链接、清理崩溃残留临时文件（`.write.*` / `.abolt-*`）、统一配置权限为 `0600`，写入 `config.version=4`。
  - 自动配置 `webroot/` 权限（`0755`/`0644`）与 `uninstall.sh`（`0700`）。
- 升级重启后运行 `abolt doctor` 与 `abolt health` 确认新版本号、TLS 指纹与两屏状态正常。

---

## 3. 日常运维、日志轮转与健康遥测

- **一键体检**：
  ```sh
  /data/adb/modules/abolt/bin/abolt doctor
  ```
  汇总模块版本、监听地址、开关、MCP/网页密码状态、supervisor 重启与恢复次数、日志大小、电池温度/电量及桥接完整状态（绝不输出凭据明文）。
- **机器可读健康快照（JSON）**：
  ```sh
  /data/adb/modules/abolt/bin/abolt health
  ```
  输出单行 JSON，包含系统运行时间、电池温度与电量、Bridge/Agent PID 与 VmRSS 内存、supervisor 异常重启与面板恢复计数、日志字节数以及桥接状态。
- **日志查看与轮转**：
  - `service.sh` 启动时、子进程重启前及主循环每 60 秒自动检查 `bridge.log`、`agent.log`、`panel.log`，单文件超过 **1 MiB** 自动 `copytruncate` 轮转并最多保留 `.1`～`.3` 三代归档（权限 `0600`），避免长期运行撑爆存储。
  - 手动查看与轮转：
    ```sh
    /data/adb/modules/abolt/bin/abolt logs all 80     # 查看全部日志最近 80 行
    /data/adb/modules/abolt/bin/abolt logs bridge 120 # 单独查看桥接日志
    /data/adb/modules/abolt/bin/abolt logs rotate     # 手动立即轮转非空日志
    ```
- **Wi-Fi / IP 变化与服务自愈**：
  - 开机或 Wi-Fi 重连期间，若配置的局域网 IP 尚未就绪，`service.sh` 会静默等待地址出现后再启动 Web 服务，不触发崩溃退避。
  - `abolt-bridge` 或 `abolt-agent` 异常崩溃时，各自监督进程独立按指数退避（2→4→8→16→32→60 秒，稳定满 60 秒重置回 2 秒）自动拉起并记录在 `runtime/supervisor.state`；桥接崩溃时自动跳过启动黑屏并先执行面板复位保护。
  - 若路由器给手机分配了新 IPv4，请在手机本地管理页一键切换，或运行 `abolt listen NEW_IP`（随后重新配对并核对新证书指纹）。

---

## 4. 整夜黑屏长稳监测（小米 11 / LG G8）

使用仓库自带的 [soak-monitor.ps1](../scripts/soak-monitor.ps1) 定期采集 `abolt health`，记录温度、电量、Bridge/Agent 内存（VmRSS）、空闲编码器状态、异常重启次数与面板恢复次数：

```powershell
# 示例：连续监测 8 小时（每 60 秒采样一次）
.\scripts\soak-monitor.ps1 -Serial 192.168.2.11:5555 -DurationMinutes 480 -IntervalSeconds 60

# 示例：快速验收采样 10 次（每 10 秒一次）
.\scripts\soak-monitor.ps1 -Serial 192.168.2.11:5555 -Samples 10 -IntervalSeconds 10
```

采样完成后会在输出目录生成 `samples.csv`、`samples.jsonl` 与 `summary.md`。空闲且无浏览器观看时，`idle_video_active` 应为 `0`（两屏保持 `still`），`delta restarts` 与 `delta panel recoveries` 应为 `0`。

---

## 5. 紧急恢复、停用与卸载清理

当物理屏幕黑屏、触控异常或需要立刻退出控机时，按以下任意路径即可恢复：

1. **物理按键紧急恢复（无需电脑/终端）**：同时按住手机**音量上 + 音量下键至少 0.5 秒**，桥接直接恢复实体屏供电、解除物理触控禁用并释放唤醒锁。
2. **KernelSU Next 管理器**：
   - 点模块卡片上的 **Action** 按钮（运行 `action.sh` → `panel-restore` + 兜底 `cmd display power-reset 0`）；
   - 或进入模块 **WebUI** 点击「紧急恢复实体屏与触控」；
   - 或点击**禁用模块**（写入 `$MODDIR/disable`）：`service.sh` 检测到停用后优雅终止 Web 与桥接（最长等待 5 秒后强杀）并自动执行实体面板复位。
3. **Root 终端命令恢复**：
   ```sh
   /data/adb/modules/abolt/bin/abolt startup-black off   # 关闭启动黑屏并恢复面板
   /data/adb/modules/abolt/bin/abolt panel-restore       # 单独恢复面板、触控与唤醒锁
   ```
4. **完全卸载清理**：
   - 在 KernelSU Next 中卸载 `abolt` 模块并重启；
   - 模块自带 `uninstall.sh` 会在卸载时执行面板电源复位，并安全删除 `/data/adb/abolt` 全部配置、TLS 私钥、桥接密钥与令牌哈希（严格校验非符号链接），不在手机遗留敏感数据。
