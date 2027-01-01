# abolt 真机自主调试手册

适用于 Windows 工作区和已授权 ADB 的测试机。下次可直接给出这样的任务。

> 按 `docs/device-debug.md` 自主排查小米 11 的休眠问题。复用在机版本，比较普通休眠、唤醒和启动黑屏，记录两屏状态与真实操作结果。结束后恢复现场。先报告证据和原因，不改代码。

要验收新包时，在任务中指定版本或构建目录及是否包含刷入、重启。只排查在机问题时跳过安装。项目的改文件、执行测试与运行监测范围以用户当次指示为准。

| 要排查的现象 | 从哪里开始 |
| --- | --- |
| 手机放一段时间后 AI 看不到页面 | [普通休眠与启动黑屏](#普通休眠与启动黑屏) |
| 能看到画面却不能操作，接管后 AI 仍在点击 | [双屏协作与快照](#双屏协作与快照) |
| 浏览器重连、报离线、令牌失效 | [断网与恢复](#断网与恢复) |
| 输入确认很快，画面反应慢 | [性能对照](#性能对照) |
| 准备装指定 ZIP | [刷入与重启](#刷入与重启) |
| 需要恢复实体屏 | [恢复与收尾](#恢复与收尾) |

## 连接与记录现场

以下 PowerShell 命令在仓库根目录执行。`192.168.2.11:5555` 是上次实测的地址。每次用序列号定向，结合机型、设备代号和系统版本核实目标。不要依赖上次的显示 ID、端口转发、登录态或令牌。

```powershell
$serial = '192.168.2.11:5555'
$moduleDir = '/data/adb/modules/abolt'
$ab = "$moduleDir/bin/abolt"
adb connect $serial
adb devices -l
if ((adb -s $serial get-state) -ne 'device') { throw '目标设备尚未就绪' }
if ((adb -s $serial shell getprop ro.product.device) -ne 'venus') { throw '设备代号不符' }
adb -s $serial shell 'getprop ro.product.model; getprop ro.lineage.version; getprop ro.build.version.sdk; uname -r'
adb -s $serial shell "su -c 'id; cat $moduleDir/module.prop; ls -A /data/adb/modules_update'"
git status --short --branch
git log -1 --format="%h %as %s"
```

上次为小米 11 `M2011K2C`、代号 `venus`、SDK 36、主用户 0。Root 操作前确认 `su -c id` 为 UID 0。若 ADB 为 `offline`，重新连接并等待设备完成启动。若为 `unauthorized`，需手机本地确认授权。仅有网络 ADB 时保留这条连接，断网测试放在独立浏览器中做。

```powershell
function Get-AboltDeviceState {
    $raw = adb -s $serial shell "su -c '$ab status'"
    if ($LASTEXITCODE -ne 0 -or !$raw) { throw '桥接状态读取失败' }
    $s = ($raw -join "`n") | ConvertFrom-Json
    foreach ($name in 'human','ai') {
        $w = $s.workspaces.$name
        [pscustomobject]@{
            Time = (Get-Date -Format 'HH:mm:ss.fff')
            Bridge = $s.bridge_version
            Screen = $name
            Interactive = $s.interactive
            FirstUnlock = $s.credential_storage_unlocked
            DeviceLocked = $s.device_locked
            Keyguard = $s.keyguard_locked
            Access = $s.workspace_access
            Panel = $s.startup_black
            TouchGuard = $s.touch_guard.active
            WakeLease = $s.wake_lease_held
            Display = $w.display_id
            DisplayValid = $w.display_valid
            DisplayState = $w.virtual_display_state
            Capture = $w.capture_mode
            Geometry = $w.geometry_id
            Foreground = $w.visible_top_activity
            Frame = $w.frame_sequence
            AgeMs = $w.frame_age_ms
        }
    }
}
$before = Get-AboltDeviceState
$before | Format-List
adb -s $serial shell "su -c '$ab listen; $ab mcp-status; $ab web-token status; $ab lock-policy'"
adb -s $serial shell "su -c '$ab startup-black status'"
```

以上为 P2.3 的字段与命令。`web-token`、`lock-policy` 从 P2.1 开始，`startup-black` 从 P2.2 开始。旧版本缺字段记为「不可用」。保存初始分工、前台应用、开关、设备原先是否休眠和正在进行的任务，避免接管使用中的工作区。仅在本地看所需状态，报告只保留测试应用和脱敏数据。

## 刷入与重启

1. 对照[构建清单](./progress.md#候选构建)锁定完整路径、版本、字节数与哈希。两份 P2.2 的 `versionCode` 相同。新构建以本轮实际产物为准，勿按文件名选包。若需构建，参见[打包说明](./p1-browser-control.md#构建与安装)。
2. 检查 `/data/adb/modules_update`。若已有无关待生效模块，先查清重启影响，保留现场。确认有可用的重新连接路径。上次小米 11 的 ADB 在重启后自行恢复。
3. 以下示例仅用于任务指定该构建时。替换包时同时更新预期哈希和版本字符串。安装后核对暂存的 `module.prop` 再重启。`$remote` 只指向本次生成的临时文件。

```powershell
$zip = 'dist/p2.3-20270101-081509-9d57a468/abolt-p2.3.zip'
$expected = 'b128d22b404844f2ec2b480e7553e0245772ed5c387e8563533cf319b607d598'
if ((Get-FileHash -LiteralPath $zip -Algorithm SHA256).Hash -ne $expected) { throw '本地包不匹配' }
$remote = '/data/local/tmp/abolt-qa-' + [guid]::NewGuid().ToString('N') + '.zip'
adb -s $serial push $zip $remote
if ($LASTEXITCODE -ne 0) { throw '推送失败' }
try {
    $sum = adb -s $serial shell "sha256sum $remote"
    if ($LASTEXITCODE -ne 0 -or ($sum -split '\s+')[0] -ne $expected) { throw '手机包不匹配' }
    adb -s $serial shell "su -c '/data/adb/ksud module install $remote'"
    if ($LASTEXITCODE -ne 0) { throw '模块安装失败，保留当前运行版本' }
    $pending = adb -s $serial shell "su -c 'cat /data/adb/modules_update/abolt/module.prop'"
    if ($LASTEXITCODE -ne 0 -or $pending -notcontains 'id=abolt' -or $pending -notcontains 'version=0.3.3-p2.3') {
        throw '暂存模块或版本未确认，先排查再重启'
    }
    $pending
} finally {
    if ($remote -match '^/data/local/tmp/abolt-qa-[0-9a-f]{32}\.zip$') {
        adb -s $serial shell "unlink $remote"
    }
}
```

记录 `adb -s $serial shell cat /proc/sys/kernel/random/boot_id`，再执行 `adb -s $serial reboot`。等待数秒后按 2～3 秒间隔在有限时间内重试 `adb connect $serial` 与 `get-state`。确认启动 ID 改变、`getprop sys.boot_completed` 为 `1`，再运行上面的状态采集，核对生效版本、桥接、监听地址与证书指纹。上次从重启到系统就绪约 37～43 秒。Web 服务在 Wi-Fi 地址就绪前可能短暂绑定失败，结合后续监听日志判断。

## 接入 MCP 与网页

- **先查已有凭据。** `mcp-status` 显示地址、证书指纹、启用状态和当前分工。已有令牌时复用获授权的客户端或秘密存储。再次执行 `mcp-token` 会轮换并撤销旧令牌。找不到原令牌时仍可做 ADB 和已有网页会话的检查，报告 MCP 覆盖缺口。网页配对、网页固定密码与 MCP 令牌分别管理。
- **临时接入。** 初始 MCP 关闭且任务包含 MCP 实测时，可用下面的方式在独立 PowerShell 进程中接入。以 `mcp-status` 给出的 URL 和已核对的公钥证书为准。临时令牌只保存在本次进程内，禁止打印、写进仓库或放入命令行参数。已有客户端配置见[双屏指南](./p2.3-dual-screen.md#接入-ai)。

下面是 **P2.3 临时诊断示例**。使用已信任的 ADB 连接导出公钥。示例会在 `finally` 中撤销本次令牌。要做多步 MCP 回归，把实际客户端调用放在 `try` 内，结束客户端后再清理。无需改动或打印用户已有的环境变量。

```powershell
$client = (Resolve-Path 'dist/p2.3-20270101-081509-9d57a468/abolt-mcp.exe').Path
$state = (adb -s $serial shell "su -c '$ab mcp-status'") -join "`n"
if ($LASTEXITCODE -ne 0 -or $state -notmatch '(?m)^MCP enabled: false\s*$') {
    throw '已有凭据或状态不明，改用已有客户端'
}
if ($env:ABOLT_MCP_TOKEN -or $env:ABOLT_MCP_URL -or $env:ABOLT_MCP_CERT) {
    throw '进程已有 MCP 配置，复用已有配置或改用独立进程'
}
$url = [regex]::Match($state, '(?m)^URL: (https://\S+/mcp)\s*$').Groups[1].Value
if (!$url) { throw '未取得 MCP 地址' }
$pem = Join-Path ([IO.Path]::GetTempPath()) ('abolt-' + [guid]::NewGuid().ToString('N') + '.pem')
$issued = $false
try {
    $pub = adb -s $serial exec-out "su -c '$ab mcp-cert'"
    if ($LASTEXITCODE -ne 0 -or !$pub) { throw '读取公钥证书失败' }
    Set-Content -LiteralPath $pem -Value $pub -Encoding ascii
    $reply = (adb -s $serial shell "su -c '$ab mcp-token'") -join "`n"
    $issued = $reply -match '(?m)^MCP enabled: true\s*$'
    $env:ABOLT_MCP_TOKEN = [regex]::Match($reply, 'shown once\): ([0-9a-fA-F]{64})').Groups[1].Value
    if (!$issued -or !$env:ABOLT_MCP_TOKEN) { throw '临时凭据未确认，复查 mcp-status' }
    $env:ABOLT_MCP_URL = $url
    $env:ABOLT_MCP_CERT = $pem
    & $client -doctor
    if ($LASTEXITCODE -ne 0) { throw '诊断失败，检查地址、证书、服务及凭据' }
} finally {
    $reply = $null
    $env:ABOLT_MCP_TOKEN = $null
    $env:ABOLT_MCP_URL = $null
    $env:ABOLT_MCP_CERT = $null
    if ($issued) {
        $revoked = (adb -s $serial shell "su -c '$ab mcp-revoke'") -join "`n"
        if ($LASTEXITCODE -ne 0 -or $revoked -notmatch '(?m)^MCP enabled: false\s*$') {
            Write-Warning '撤销未确认，恢复 ADB 连接后先检查本次临时令牌'
        }
    }
    if (Test-Path -LiteralPath $pem) { Remove-Item -LiteralPath $pem }
}
```

- `-doctor` 是只读诊断，只覆盖两次 `get_diagnostics`。成功输出 JSON 后仍要看 `bridge_reachable`、`workspace.display_valid`、`control_mode`、`can_act` 和 `hints`。正常 stdio 接入去掉 `-doctor`，客户端发起 `initialize`、`notifications/initialized`、`tools/list`、`tools/call`。P2.3 预期[八个工具](./p2-mcp.md#八个工具)，P2.1 和 P2.2 为六个。
- P2.3 在同一屏按顺序调用 `get_workspace`、`get_diagnostics`、`observe`。不同屏可以并行。`workspace_busy` 时等当前调用结束再查状态。`stale_snapshot`、`access_changed` 或结果不确定时重新观察。`human_intervention` 等待明确交还。不要自动重发未确认的写入。
- 网页用独立 Chrome 用户目录或临时 Playwright 上下文。按[配对说明](./p2-mcp.md#刷入和浏览器配对)核对证书，优先使用临时配对码，将本地命令 `pair` 输出中 `Pairing code` 一行的码值在内存中传给 `#code`。固定密码回归仅用测试凭据。若用户已有活动会话，先保留该会话，避免另行配对把它挤掉。
- 首次排查登录或空屏时，验证固定密码改动后旧会话失效、`web-restart` 后新密码仍可用、网页凭据不能调用 MCP。仅在专用测试凭据上验证[冷却行为](./p2-mcp.md#真机验收)。空屏从 WebRTC 连通后计时至少 30 秒，应保持登录和可启动应用，无重复建流或 UDP 误报。

## 普通休眠与启动黑屏

这是 P2.4 首要回归项。用无敏感内容的计算器，先通过 `list_apps` 查组件，再用 `launch_app` 在托管的 `ai` 屏打开。上次为 `com.android.calculator2/.Calculator`。保持网页关闭，按下表逐步操作。每步运行 `Get-AboltDeviceState`，并在同一屏顺序调用两个状态工具与 `observe({"workspace":"ai","mode":"both"})`。

| 步骤 | 操作 | 记录或判定 |
| --- | --- | --- |
| 1 正常亮屏 | 确认主用户已解锁且 `startup_black` 未激活。观察计算器并点击一个数字 | 记录目标屏、前台、帧序号、图像大小、节点数、可操作控件数、是否获得快照和实际结果 |
| 2 普通休眠 | 在测试机上执行 `adb -s $serial shell input keyevent KEYCODE_SLEEP`。等约 2 秒再读，约 10 秒后复查 | 上次出现 `interactive=false`、`virtual_display_state=1`、控件归零，两个工具仍报 `can_act=true`。暂停普通任务。若专门复现启动失败，仅尝试在同一测试屏重新启动一次计算器，记录结果，勿重发旧输入 |
| 3 恢复 | 在 `finally` 中用 `adb -s $serial shell input keyevent KEYCODE_WAKEUP` 恢复测试前的清醒状态。遇系统认证等待本机处理 | 重新检查归属、解锁状态、应用与新快照，核实按键后结果实际变化。单独记录是否需要人工干预 |
| 4 限时黑屏 | 在已解锁且可交互时，确认 `emergency_keys.combo_available=true` 和可用的本机恢复入口，再执行 `adb -s $serial shell "su -c '$ab panel-off 9'"` | 系统保持交互，虚拟屏可用，实体触控受保护。到期后确认触控恢复、唤醒锁释放 |
| 5 启动黑屏 | 需要启动回归时，记录原值。本机命令 `startup-black on` 后重启。确认 `active`，超过 120 秒再重复计算和网页输入 | 用 `panel-restore` 恢复本次面板，重连网页不应二次黑屏。按初始值恢复持久开关。若初始为关闭，再验证 `startup-black off` 后重启保持关闭 |

需要核对面板时，用 `adb -s $serial shell "su -c 'dumpsys SurfaceFlinger --display-id'"` 与 `dumpsys SurfaceFlinger` 中的显示信息和 `powerMode` 交叉确认。按显示标识与名称匹配，避免仅依赖输出顺序。启动黑屏时实体面板关闭、系统仍可交互。系统普通休眠则可能连虚拟屏一起停用。P2.4 后续回归还需在无人值守开关关闭、开启两种条件下分别测空闲后接单。当前 P2.3 没有 `unattended` 命令。

**定位顺序**　先对照 [Main.java](../android/bridge/src/dev/abolt/bridge/Main.java) 的系统状态和 [Workspace.java](../android/bridge/src/dev/abolt/bridge/Workspace.java) 的虚拟屏状态，再追踪 [mcp.go](../agent/mcp.go) 与 [diagnostics.go](../agent/diagnostics.go) 的 `can_act` 判断。P2.3 仅看 `-doctor` 可能漏掉休眠。空栈、静态画面和自绘页面分别可能没有前台、帧更新或控件，需结合预期动作与实际结果判断。

## 双屏协作与快照

1. 记录两屏原始归属。用 `human` 屏的设置首页和 `ai` 屏的计算器。网页在设置页上下滚动，避免点击开关。AI 在计算器按 `18 + 24 =`，每次从**最新观察**中定位控件，最后读取结果 42。不要复用上一轮的 `control_id` 或显示 ID。
2. AI 旁观正在推流的人工屏，应为 `read_only=true`，不发可写快照，不能启动应用或输入。网页的 `#companion-frame` 应能显示托管屏，旁观不应消耗 AI 快照。实时截图不受支持时检查 `image_error` 和控件，不切去手机主屏。
3. 计算器输入 `18 + 24` 后调用 `request_help`。检查 `#help-note`、AI 写入被拒绝、人工屏仍可操作。网页切到 `ai`，点击 `#owner-button` 接管，把末位改成 5 并按等号。交还后先确认旧快照失效，再重新观察，预期结果 43。
4. 交换两屏分工，再分别验证两屏均归 AI、两屏均归人工。用一屏快照向另一屏发无副作用的测试动作应被拒。检查同包跨屏启动拦截、首次消费后重用、等待超过 60 秒后重用。旋转后确认显示宽高顺序、坐标与新 `geometry_id`。
5. 滑动中接管时，让 AI 在设置页发 700 ms 滑动，约 170 ms 后由网页直接点击接管。记录旧请求是否中断、归属变化耗时和首个可输入画面耗时。不要在手势中先等待同屏 MCP 查询，以免 `workspace_busy` 干扰计时。

## 断网与恢复

用独立 [Playwright 浏览器上下文](https://github.com/microsoft/playwright/blob/main/docs/src/api/class-browsercontext.md)和另一条独立 MCP 连接。以下片段假设 `page` 已连接手机网页。浏览器离线会影响网页请求，WebRTC 媒体是否同时中断要另看连接和接收统计。

```javascript
const context = page.context()
try {
  await context.setOffline(true)
  await page.waitForTimeout(10000)
  console.log(await page.locator('#conn').innerText(), await page.locator('#message').innerText())
} finally {
  await context.setOffline(false)
}
```

- **离线期间**同步从独立进程调用 `get_diagnostics`，并用 ADB 读取设备状态。若桥接仍可达而页面提示桥接离线，检查 [app.js](../agent/web/app.js) 的 `refreshStatus`、`statusFresh` 与 `connect`。恢复后核对配对、原应用、归属、新流与确认数，确保没有重放输入。
- **服务重启**用 `adb -s $serial shell "su -c '$ab web-restart'"`。单独测正常分工和 `request_help` 等待中两种情况。重新登录后，正常分工应保留，等待协助的目标屏应归人工，协助说明不落盘。桥接重启时页面可能重建，重新定位应用后才能继续。
- **弱网对照**在本次 Chromium 会话用 `context.newCDPSession(page)`，启用 `Network.enable`，用 `Network.emulateNetworkConditionsByRule` 对该测试上下文模拟网络条件。上次使用空 `urlPattern`、`latency=50`、`packetLoss=8`、上下行吞吐量均为 `-1`，然后重新建流。先确认 RTT 或实际丢包率变化，再记录 `target_bitrate`、`bitrate_updates` 和 `bitrate_rejected`。动态档与固定档使用同样参数。结束时在 `finally` 清空 `matchedNetworkConditions` 并断开 CDP 会话。未观察到网络变化时标记仿真未生效。
- **按层查日志**。先看浏览器的会话、状态、建流和租约请求，再看 `/data/adb/modules/abolt/runtime/` 中的 `agent.log`、`bridge.log`、`panel.log`。只截取问题前后必要的脱敏行，统一手机和电脑时区。启动时一次 `bind` 失败后若出现正常监听，记录重试间隔。持续失败再核对手机地址、证书和进程状态。

## 性能对照

使用相同手机、应用、局域网、Chrome 版本、测试窗口和启动条件。每次只改变一个变量。复用[性能记录](./progress.md#性能记录)的两组测试并分别报告。

**连续滑动。** 打开 `#stats-toggle`，在画质设置中选 720p60、动态上限 4 Mbps、原生播放。依次测稳定、低延迟、极低延迟。每档重连后确认 `#target`、`#playback`、`#resolution` 和实际渲染器。设置页视频中心上下各约 125 CSS 像素，交替拖动 28 次，每次 23 个移动步骤，间隔约 130 ms。统计实际发送和确认数，移动事件可能合并。每约 1 秒记显示 FPS、输入 P95、抖动缓冲和队列丢帧。用 `/api/status` 的 `input_transport` 核对长连接建连、确认和回退，点击 `#export-stats` 验证近 60 秒 JSON。

**间隔点击。** 网页接管计算器，使用相同画质。重连后等待画面可输入，清空本次测试算式，按当前控件边界定位数字 7 和删除键。每档交替按 10 次，间隔约 1.1 秒。以 `pointerdown.timeStamp` 为起点，使用原生视频的 `requestVideoFrameCallback` 观察显示区，记录与基准帧首次明显变化的回调时间差。

- 上次 720 × 1280 竖屏截取原视频 `x=0, y=42, w=720, h=345`，缩至 240 × 115，在内存比对绿色通道。超过 15 个像素的差值大于 58 才计作变化。只采样计算器显示区，不包含按键动画。应用布局改变后重定位。
- 每次点击使用独立序号，超时或下次点击前无变化记为缺失，不能记成零。单列首个点击、完整样本与中位数。浏览器回调时间、输入确认、建流首帧和物理设备端到端延迟各自独立。物理端到端数据需外部拍摄。
- 延迟异常时对照 [VideoPipeline.java](../android/bridge/src/dev/abolt/bridge/VideoPipeline.java)、[stream.go](../agent/stream.go)、[stats.js](../agent/web/stats.js) 的编码、帧间时间、发送、缓冲、解码和丢帧。补测静止再点击、720p30、1080p60、WebCodecs 和原生回退。测试浏览器可临时阻止 `decoder.js` 加载以验证回退，随后撤销拦截。

## 恢复与收尾

1. **先恢复实体屏。** 异常时用 `adb -s $serial shell "su -c '$ab panel-restore'"`，也可用 KernelSU Next 的 Action 或同时按住音量上、下键至少 0.5 秒。核对实体触控 `enabled=true`、`touch_guard.active=false`、`wake_lease_held=false`。`panel-restore` 保留持久设置。若仍在等待本次自动黑屏且原开关为关闭，执行 `startup-black off` 取消。未确认恢复时暂停后续黑屏测试，及时报告。
2. **恢复原分工。** 交还本次接管的工作区，退出测试应用，关闭测试浏览器和客户端。仅处理本次创建的会话、临时文件及令牌。按初始值恢复启动黑屏和锁屏策略。仅当对应认证是本次新建时，使用 `web-token off`、`unpair`、`mcp-revoke` 分别停用临时密码、撤销配对和撤销令牌。不要轮换或撤销用户原有凭据。若中途断连，重连后先复核状态再清理。
3. **核对终态。** 比较 `Get-AboltDeviceState` 与 `$before`，再看 `mcp-status`、`web-token status`、`startup-black status`、`lock-policy`。核对最终运行的模块、两屏归属和空闲编码状态。按任务约定保留目标版本，不自动降级。若初始为休眠且无人接手，恢复普通休眠。
4. **报告结果。** 区分已通过、已复现、未复现、未覆盖和需要本机协助。实体按键、肉眼亮灭、手指触控、真实 Wi-Fi 中断与凭据锁屏需有对应证据。按任务约定记录结果，无需自动追加类型检查或持续监测。

| 日期与机型 | 版本、构建目录与哈希 | 初始状态 | 操作与预期 | 实际结果和脱敏证据 | 复现次数 | 收尾与未测项 |
| --- | --- | --- | --- | --- | --- | --- |
| 待填写 |  |  |  |  |  |  |
