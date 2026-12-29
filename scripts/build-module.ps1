[CmdletBinding()]
param(
    [string] $AndroidSdk,
    [string] $JavaHome = $env:JAVA_HOME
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
$output = Join-Path $root ('dist\p0a-' + (Get-Date -Format 'yyyyMMdd-HHmmss') + '-' +
    ([Guid]::NewGuid().ToString('N').Substring(0, 8)))
$classes = Join-Path $output 'classes'
$stage = Join-Path $output 'module'
New-Item -ItemType Directory -Path $classes, $stage | Out-Null
$moduleSource = Join-Path $root 'module'
$files = @('module.prop', 'service.sh', 'customize.sh', 'action.sh', 'bin\abolt', 'bin\panel-lease.sh')
New-Item -ItemType Directory -Path (Join-Path $stage 'bin') | Out-Null
$utf8 = [System.Text.UTF8Encoding]::new($false)
foreach ($file in $files) {
    $source = Join-Path $moduleSource $file
    $destination = Join-Path $stage $file
    $content = [System.IO.File]::ReadAllText($source).Replace(([string][char]13 + [char]10), [string][char]10)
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

Add-Type -AssemblyName System.IO.Compression
Add-Type -AssemblyName System.IO.Compression.FileSystem
$zip = Join-Path $output 'abolt-p0a.zip'
$archive = [System.IO.Compression.ZipFile]::Open($zip, [System.IO.Compression.ZipArchiveMode]::Create)
try {
    foreach ($file in ($files + 'bin\core-bridge.jar')) {
        $entry = $file.Replace('\', '/')
        [System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile(
            $archive, (Join-Path $stage $file), $entry,
            [System.IO.Compression.CompressionLevel]::Optimal) | Out-Null
    }
} finally {
    $archive.Dispose()
}
Write-Output $zip
