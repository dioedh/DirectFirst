# 编译 aeui（Android / arm64），产物落到模块根 bin\aeui。
# 骨架打包由根 build.ps1 转发共享基线脚本，这里只管源码编译。
$ErrorActionPreference = "Stop"
$src = $PSScriptRoot
$out = Join-Path (Split-Path $src -Parent) "bin\aeui"

$env:GOOS = "android"
$env:GOARCH = "arm64"
$env:CGO_ENABLED = "0"
$env:GOTOOLCHAIN = "local"
$env:GOFLAGS = "-mod=mod"
$env:GOPROXY = "off"

Push-Location $src
& "D:\实用软件\Go\bin\go.exe" build -trimpath -ldflags "-s -w" -o $out .
if ($LASTEXITCODE -ne 0) { Pop-Location; throw "go build 失败: $LASTEXITCODE" }
Pop-Location
Get-Item $out | ForEach-Object { "aeui {0:N0} B  {1}" -f $_.Length, $_.LastWriteTime }

# 壳 APK 与 aeui 同源同版：源码在 src\apkshell，每次打包一并重建，
# 避免改了页面保存逻辑却把旧壳打进包（装上去按钮还是老行为）。
& (Join-Path $src "apkshell\build-apk.ps1")
if ($LASTEXITCODE -ne 0) { throw "shell.apk 构建失败: $LASTEXITCODE" }
