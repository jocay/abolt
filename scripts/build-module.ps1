[CmdletBinding()]
param(
    [string] $AndroidSdk,
    [string] $JavaHome = $env:JAVA_HOME,
    [string] $Go = 'go.exe',
    [switch] $BuildWindowsClient
)

$ErrorActionPreference = 'Stop'
$root = Split-Path -Parent $PSScriptRoot

if (-not $AndroidSdk) { $AndroidSdk = $env:ANDROID_HOME }
if (-not $AndroidSdk) { $AndroidSdk = $env:ANDROID_SDK_ROOT }
if (-not $AndroidSdk -and $env:LOCALAPPDATA) {
    $AndroidSdk = Join-Path $env:LOCALAPPDATA 'Android\Sdk'
}
if (-not $AndroidSdk -or -not (Test-Path -LiteralPath $AndroidSdk -PathType Container)) {
    throw 'Set ANDROID_HOME or pass -AndroidSdk to an Android SDK directory.'
}
$AndroidSdk = (Resolve-Path -LiteralPath $AndroidSdk).Path
$androidJar = Join-Path $AndroidSdk 'platforms\android-36\android.jar'
$buildTools = Join-Path $AndroidSdk 'build-tools\36.0.0'
$d8Jar = Join-Path $buildTools 'lib\d8.jar'
if (-not (Test-Path -LiteralPath $androidJar -PathType Leaf) -or
    -not (Test-Path -LiteralPath $d8Jar -PathType Leaf)) {
    throw 'Install Android SDK Platform 36 and Android SDK Build-Tools 36.0.0.'
}

if ($JavaHome) {
    $JavaHome = (Resolve-Path -LiteralPath $JavaHome).Path
    $java = Join-Path $JavaHome 'bin\java.exe'
    $javac = Join-Path $JavaHome 'bin\javac.exe'
    if (-not (Test-Path -LiteralPath $java -PathType Leaf) -or
        -not (Test-Path -LiteralPath $javac -PathType Leaf)) {
        throw 'Pass a JDK installation directory with -JavaHome.'
    }
} else {
    $java = (Get-Command java.exe -CommandType Application -ErrorAction Stop).Source
    $javac = (Get-Command javac.exe -CommandType Application -ErrorAction Stop).Source
}

# A fresh output directory avoids touching previous packages or intermediate files.
$goCommand = (Get-Command $Go -CommandType Application -ErrorAction Stop).Source
$output = Join-Path $root ('dist\p4.2-' + (Get-Date -Format 'yyyyMMdd-HHmmss') + '-' +
    ([Guid]::NewGuid().ToString('N').Substring(0, 8)))
$classes = Join-Path $output 'classes'
$stage = Join-Path $output 'module'
New-Item -ItemType Directory -Path $classes, $stage | Out-Null
$moduleSource = Join-Path $root 'module'
$files = @('module.prop', 'service.sh', 'customize.sh', 'uninstall.sh', 'action.sh', 'bin\abolt', 'bin\panel-lease.sh')
$webroot = Join-Path $moduleSource 'webroot'
if (Test-Path -LiteralPath $webroot -PathType Container) {
    $files += @(Get-ChildItem -LiteralPath $webroot -Recurse -File -Force |
        ForEach-Object { $_.FullName.Substring($moduleSource.Length + 1) })
}
$utf8 = [System.Text.UTF8Encoding]::new($false)
foreach ($file in $files) {
    $source = Join-Path $moduleSource $file
    $destination = Join-Path $stage $file
    [System.IO.Directory]::CreateDirectory([System.IO.Path]::GetDirectoryName($destination)) | Out-Null
    $content = [System.IO.File]::ReadAllText($source) -replace '\r\n?', "`n"
    [System.IO.File]::WriteAllText($destination, $content, $utf8)
}

$sourceRoot = Join-Path $root 'android\bridge\src'
$sources = @(Get-ChildItem -LiteralPath $sourceRoot -Recurse -Filter '*.java' -File |
    ForEach-Object { $_.FullName })
if ($sources.Count -eq 0) { throw 'No bridge sources found.' }
& $javac --release 17 -encoding UTF-8 -classpath $androidJar -d $classes @sources
if ($LASTEXITCODE -ne 0) { throw "javac failed with exit code $LASTEXITCODE" }

$classFiles = @(Get-ChildItem -LiteralPath $classes -Recurse -Filter '*.class' -File |
    ForEach-Object { $_.FullName })
if ($classFiles.Count -eq 0) { throw 'javac did not produce bridge classes.' }
$bridge = Join-Path $stage 'bin\core-bridge.jar'
& $java -cp $d8Jar com.android.tools.r8.D8 --min-api 36 --lib $androidJar --output $bridge @classFiles
if ($LASTEXITCODE -ne 0) { throw "D8 failed with exit code $LASTEXITCODE" }

# Resolve dependencies in a disposable copy so a build never rewrites source go.mod/go.sum.
$agentSource = Join-Path $root 'agent'
$agentBuild = Join-Path $output 'agent-build'
Copy-Item -LiteralPath $agentSource -Destination $agentBuild -Recurse
$agentBinary = Join-Path $stage 'bin\abolt-agent'
$goEnvironment = @{}
foreach ($name in @('GOOS', 'GOARCH', 'GOARM64', 'CGO_ENABLED', 'GOWORK', 'GOFLAGS')) {
    $goEnvironment[$name] = [Environment]::GetEnvironmentVariable($name, 'Process')
}
Push-Location $agentBuild
try {
    # Static Linux ELF runs directly on Android without a libc/NDK dependency.
    $env:GOOS = 'linux'
    $env:GOARCH = 'arm64'
    $env:GOARM64 = 'v8.0'
    $env:CGO_ENABLED = '0'
    $env:GOWORK = 'off'
    $env:GOFLAGS = ''
    & $goCommand build -mod=mod -trimpath -buildvcs=false -ldflags '-s -w' -o $agentBinary .
    if ($LASTEXITCODE -ne 0) { throw "Go build failed with exit code $LASTEXITCODE" }
    if ($BuildWindowsClient) {
        # Host tool is a sibling of the ZIP and never installed on the phone.
        $env:GOOS = 'windows'
        $env:GOARCH = 'amd64'
        $client = Join-Path $output 'abolt-mcp.exe'
        & $goCommand build -mod=mod -trimpath -buildvcs=false -ldflags '-s -w' -o $client ./cmd/abolt-mcp
        if ($LASTEXITCODE -ne 0) { throw "Windows MCP build failed with exit code $LASTEXITCODE" }
    }
} finally {
    Pop-Location
    foreach ($name in $goEnvironment.Keys) {
        [Environment]::SetEnvironmentVariable($name, $goEnvironment[$name], 'Process')
    }
}

Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem
$zip = Join-Path $output 'abolt-p4.2.zip'
$archive = [System.IO.Compression.ZipFile]::Open($zip, [System.IO.Compression.ZipArchiveMode]::Create)
try {
    foreach ($file in ($files + 'bin\core-bridge.jar' + 'bin\abolt-agent')) {
        $entry = $file.Replace('\', '/')
        [System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile(
            $archive, (Join-Path $stage $file), $entry,
            [System.IO.Compression.CompressionLevel]::Optimal) | Out-Null
    }
} finally {
    $archive.Dispose()
}
Write-Output $zip
