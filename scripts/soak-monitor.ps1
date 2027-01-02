[CmdletBinding()]
param(
    [Parameter(Mandatory = $true)]
    [string] $Serial,
    [double] $DurationMinutes = 480,
    [int] $IntervalSeconds = 30,
    [int] $Samples = 0,
    [string] $OutDir
)

$ErrorActionPreference = 'Stop'
if ($IntervalSeconds -lt 5) { throw 'IntervalSeconds must be at least 5.' }
if ($Samples -lt 0) { throw 'Samples must be >= 0.' }
if ($Samples -eq 0 -and $DurationMinutes -le 0) { throw 'DurationMinutes must be > 0.' }

$root = Split-Path -Parent $PSScriptRoot
if (-not $OutDir) {
    $OutDir = Join-Path $root ('dist\soak-' + (Get-Date -Format 'yyyyMMdd-HHmmss'))
}
New-Item -ItemType Directory -Path $OutDir -Force | Out-Null
$jsonlPath = Join-Path $OutDir 'samples.jsonl'
$csvPath = Join-Path $OutDir 'samples.csv'
$summaryPath = Join-Path $OutDir 'summary.md'

if ($Serial -match '^\d+\.\d+\.\d+\.\d+:\d+$') {
    & adb connect $Serial | Out-Null
}
$model = (& adb -s $Serial shell getprop ro.product.model 2>$null | Out-String).Trim()
$device = (& adb -s $Serial shell getprop ro.product.device 2>$null | Out-String).Trim()
$sdk = (& adb -s $Serial shell getprop ro.build.version.sdk 2>$null | Out-String).Trim()
$kernel = (& adb -s $Serial shell uname -r 2>$null | Out-String).Trim()

$csvHeader = 'local_time,adb_ok,bridge_reachable,battery_temp_c,battery_level,bridge_rss_kb,agent_rss_kb,bridge_restarts,web_restarts,panel_recoveries,human_mode,ai_mode,idle_video_active,wake_lease_held,startup_black,bridge_log_bytes,agent_log_bytes,panel_log_bytes'
$utf8 = [System.Text.UTF8Encoding]::new($false)
[System.IO.File]::WriteAllText($csvPath, $csvHeader + "`n", $utf8)

$startedAt = Get-Date
$deadline = if ($Samples -gt 0) { [datetime]::MaxValue } else { $startedAt.AddMinutes($DurationMinutes) }
$rows = New-Object System.Collections.Generic.List[object]
$count = 0

Write-Host "Starting abolt soak monitor on $Serial ($model / $device / SDK $sdk / $kernel)"
Write-Host "Output directory: $OutDir"

try {
    while ($true) {
        if ($Samples -gt 0 -and $count -ge $Samples) { break }
        if ($Samples -eq 0 -and (Get-Date) -ge $deadline) { break }
        $count++
        $now = Get-Date
        $iso = $now.ToString('yyyy-MM-ddTHH:mm:ssK')

        $raw = ''
        $adbOk = $false
        $parsed = $null
        try {
            $out = & adb -s $Serial shell "su -c '/data/adb/modules/abolt/bin/abolt health'" 2>&1
            if ($LASTEXITCODE -eq 0 -and $out) {
                $raw = ($out -join "`n").Trim()
                $parsed = $raw | ConvertFrom-Json
                $adbOk = $true
            }
        } catch {
            $adbOk = $false
        }

        if (-not $adbOk -and $Serial -match '^\d+\.\d+\.\d+\.\d+:\d+$') {
            & adb connect $Serial 2>$null | Out-Null
        }

        if ($adbOk -and $parsed) {
            [System.IO.File]::AppendAllText($jsonlPath, $raw + "`n", $utf8)
            $sys = $parsed.system
            $proc = $parsed.processes
            $sup = $parsed.supervisor
            $logs = $parsed.logs
            $br = $parsed.bridge
            $hMode = if ($br -and $br.workspaces -and $br.workspaces.human) { [string]$br.workspaces.human.capture_mode } else { '' }
            $aMode = if ($br -and $br.workspaces -and $br.workspaces.ai) { [string]$br.workspaces.ai.capture_mode } else { '' }
            $videoActive = ($hMode -eq 'video') -or ($aMode -eq 'video')
            $wakeHeld = if ($br) { [bool]$br.wake_lease_held } else { $false }
            $sbState = if ($br) { [string]$br.startup_black } else { '' }

            $row = [pscustomobject]@{
                local_time        = $iso
                adb_ok            = $true
                bridge_reachable  = [bool]$parsed.bridge_reachable
                battery_temp_c    = $sys.battery_temp_c
                battery_level     = $sys.battery_level
                bridge_rss_kb     = $proc.bridge_rss_kb
                agent_rss_kb      = $proc.agent_rss_kb
                bridge_restarts   = $sup.bridge_restarts
                web_restarts      = $sup.web_restarts
                panel_recoveries  = $sup.panel_recoveries
                human_mode        = $hMode
                ai_mode           = $aMode
                idle_video_active = $videoActive
                wake_lease_held   = $wakeHeld
                startup_black     = $sbState
                bridge_log_bytes  = $logs.bridge_bytes
                agent_log_bytes   = $logs.agent_bytes
                panel_log_bytes   = $logs.panel_bytes
            }
        } else {
            $errObj = [pscustomobject]@{ local_time = $iso; adb_ok = $false; raw = $raw } | ConvertTo-Json -Compress
            [System.IO.File]::AppendAllText($jsonlPath, $errObj + "`n", $utf8)
            $row = [pscustomobject]@{
                local_time        = $iso
                adb_ok            = $false
                bridge_reachable  = $false
                battery_temp_c    = $null
                battery_level     = $null
                bridge_rss_kb     = $null
                agent_rss_kb      = $null
                bridge_restarts   = $null
                web_restarts      = $null
                panel_recoveries  = $null
                human_mode        = ''
                ai_mode           = ''
                idle_video_active = $false
                wake_lease_held   = $false
                startup_black     = ''
                bridge_log_bytes  = $null
                agent_log_bytes   = $null
                panel_log_bytes   = $null
            }
        }
        $rows.Add($row)
        $line = @(
            $row.local_time, $row.adb_ok, $row.bridge_reachable, $row.battery_temp_c, $row.battery_level,
            $row.bridge_rss_kb, $row.agent_rss_kb, $row.bridge_restarts, $row.web_restarts, $row.panel_recoveries,
            $row.human_mode, $row.ai_mode, $row.idle_video_active, $row.wake_lease_held, $row.startup_black,
            $row.bridge_log_bytes, $row.agent_log_bytes, $row.panel_log_bytes
        ) -join ','
        [System.IO.File]::AppendAllText($csvPath, $line + "`n", $utf8)
        Write-Host ("[{0}] #{1} ok={2} bridge={3} temp={4}C level={5}% brRSS={6}KB agRSS={7}KB restarts=({8}/{9}) modes=({10}/{11})" -f `
            $now.ToString('HH:mm:ss'), $count, $row.adb_ok, $row.bridge_reachable, $row.battery_temp_c, $row.battery_level, `
            $row.bridge_rss_kb, $row.agent_rss_kb, $row.bridge_restarts, $row.web_restarts, $row.human_mode, $row.ai_mode)

        if ($Samples -gt 0 -and $count -ge $Samples) { break }
        if ($Samples -eq 0 -and (Get-Date) -ge $deadline) { break }
        Start-Sleep -Seconds $IntervalSeconds
    }
} finally {
    $endedAt = Get-Date
    $okRows = @($rows | Where-Object { $_.adb_ok })
    $temps = @($okRows | Where-Object { $null -ne $_.battery_temp_c } | ForEach-Object { [double]$_.battery_temp_c })
    $brRss = @($okRows | Where-Object { $null -ne $_.bridge_rss_kb } | ForEach-Object { [double]$_.bridge_rss_kb })
    $agRss = @($okRows | Where-Object { $null -ne $_.agent_rss_kb } | ForEach-Object { [double]$_.agent_rss_kb })
    $videoActiveCount = @($okRows | Where-Object { $_.idle_video_active }).Count
    $bridgeDownCount = @($okRows | Where-Object { -not $_.bridge_reachable }).Count
    $firstOk = if ($okRows.Count -gt 0) { $okRows[0] } else { $null }
    $lastOk = if ($okRows.Count -gt 0) { $okRows[$okRows.Count - 1] } else { $null }

    $tempStat = if ($temps.Count -gt 0) {
        $m = $temps | Measure-Object -Minimum -Average -Maximum
        "{0:F1} / {1:F1} / {2:F1} C" -f $m.Minimum, $m.Average, $m.Maximum
    } else { 'N/A' }
    $brStat = if ($brRss.Count -gt 0) {
        $m = $brRss | Measure-Object -Minimum -Maximum
        "{0:F1} - {1:F1} MB" -f ($m.Minimum / 1024), ($m.Maximum / 1024)
    } else { 'N/A' }
    $agStat = if ($agRss.Count -gt 0) {
        $m = $agRss | Measure-Object -Minimum -Maximum
        "{0:F1} - {1:F1} MB" -f ($m.Minimum / 1024), ($m.Maximum / 1024)
    } else { 'N/A' }

    $deltaBridgeRestarts = if ($firstOk -and $lastOk -and $null -ne $firstOk.bridge_restarts -and $null -ne $lastOk.bridge_restarts) {
        [int]$lastOk.bridge_restarts - [int]$firstOk.bridge_restarts
    } else { 'N/A' }
    $deltaWebRestarts = if ($firstOk -and $lastOk -and $null -ne $firstOk.web_restarts -and $null -ne $lastOk.web_restarts) {
        [int]$lastOk.web_restarts - [int]$firstOk.web_restarts
    } else { 'N/A' }
    $deltaRecoveries = if ($firstOk -and $lastOk -and $null -ne $firstOk.panel_recoveries -and $null -ne $lastOk.panel_recoveries) {
        [int]$lastOk.panel_recoveries - [int]$firstOk.panel_recoveries
    } else { 'N/A' }

    $summary = @"
# abolt Soak Monitor Summary

- **Device**: $model ($device), SDK $sdk, Kernel $kernel, Serial ``$Serial``
- **Window**: $($startedAt.ToString('yyyy-MM-dd HH:mm:ss')) -> $($endedAt.ToString('yyyy-MM-dd HH:mm:ss'))
- **Samples**: $($rows.Count) total, $($okRows.Count) adb_ok, $bridgeDownCount bridge_unreachable
- **Battery Temp (min/avg/max)**: $tempStat
- **Bridge RSS**: $brStat
- **Agent RSS**: $agStat
- **Idle Video Active Samples**: $videoActiveCount
- **Delta Restarts (bridge / web)**: $deltaBridgeRestarts / $deltaWebRestarts
- **Delta Panel Recoveries**: $deltaRecoveries
- **Artifacts**: ``samples.csv``, ``samples.jsonl``
"@
    [System.IO.File]::WriteAllText($summaryPath, $summary + "`n", $utf8)
    Write-Host "`n$summary"
}
