param(
  [string]$Ver  = '5.2.4',
  [string]$BT   = 'D:\sdk\build-tools\36.0.0',
  [string]$JAR  = 'D:\sdk\platforms\android-36\android.jar',
  [string]$JDK  = 'D:\jdk21\bin',
  [string]$KS   = "$env:USERPROFILE\.android\debug.keystore"
)
# Native APK build: aapt2 shell -> javac -> d8 -> add arm64 engine -> zipalign -> apksigner
# No Gradle, no Chinese literals in this file (PS 5.1 reads scripts as ANSI).
$ErrorActionPreference = 'Stop'
$P   = $PSScriptRoot
$TOP = Split-Path $P -Parent
$B   = Join-Path $P 'build'
$BIN = Join-Path $TOP 'bin\android-arm64'
$OUT = Join-Path $TOP 'dist'

Remove-Item $B -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $B,"$B\classes","$B\dex","$B\lib\arm64-v8a" | Out-Null

# 1) binaries into lib/
Copy-Item (Join-Path $BIN 'aespeed') "$B\lib\arm64-v8a\libaespeed.so" -Force
Copy-Item (Join-Path $BIN 'mihomo')  "$B\lib\arm64-v8a\libmihomo.so"  -Force

# 2) resource shell
& "$BT\aapt2.exe" link -o "$B\base.apk" -I $JAR --manifest "$P\AndroidManifest.xml" --min-sdk-version 26 --target-sdk-version 34
if ($LASTEXITCODE -ne 0) { throw "aapt2 link failed" }

# 3) java
$srcs = Get-ChildItem (Join-Path $P 'src') -Recurse -Filter *.java | Select-Object -ExpandProperty FullName
& "$JDK\javac.exe" -source 8 -target 8 -nowarn -encoding UTF-8 -classpath $JAR -d "$B\classes" $srcs
if ($LASTEXITCODE -ne 0) { throw "javac failed" }

# 4) dex
& "$JDK\jar.exe" cf "$B\classes.jar" -C "$B\classes" .
& "$JDK\java.exe" -cp "$BT\lib\d8.jar" com.android.tools.r8.D8 --release --min-api 26 --lib $JAR --output "$B\dex" "$B\classes.jar"
if ($LASTEXITCODE -ne 0) { throw "d8 failed" }

# 5) assemble
Copy-Item "$B\base.apk" "$B\unsigned.apk" -Force
Add-Type -AssemblyName System.IO.Compression.FileSystem
$zip = [System.IO.Compression.ZipFile]::Open("$B\unsigned.apk", 'Update')
[System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, "$B\dex\classes.dex", 'classes.dex') | Out-Null
Get-ChildItem "$B\lib\arm64-v8a" -File | ForEach-Object {
  [System.IO.Compression.ZipFileExtensions]::CreateEntryFromFile($zip, $_.FullName, "lib/arm64-v8a/$($_.Name)") | Out-Null
}
$zip.Dispose()

# 6) align + sign
& "$BT\zipalign.exe" -f -p 4 "$B\unsigned.apk" "$B\aligned.apk"
if ($LASTEXITCODE -ne 0) { throw "zipalign failed" }
New-Item -ItemType Directory -Force -Path $OUT | Out-Null
$apk = Join-Path $OUT ("aespeed-v{0}.apk" -f $Ver)
& "$BT\apksigner.bat" sign --ks $KS --ks-pass pass:android --key-pass pass:android --v1-signing-enabled true --v2-signing-enabled true --out $apk "$B\aligned.apk"
if ($LASTEXITCODE -ne 0) { throw "apksigner failed" }
& "$BT\apksigner.bat" verify --print-certs $apk | Select-Object -First 3

Get-Item $apk | ForEach-Object { "APK: {0:N0} B" -f $_.Length }
"sha256: " + (Get-FileHash $apk -Algorithm SHA256).Hash.ToLower()
