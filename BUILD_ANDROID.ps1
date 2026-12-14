$ErrorActionPreference = 'Stop'
Set-Location (Join-Path $PSScriptRoot 'mobile\android')

if (-not $env:JAVA_HOME) {
  $studioJbr = Join-Path $env:ProgramFiles 'Android\Android Studio\jbr'
  if (Test-Path (Join-Path $studioJbr 'bin\java.exe')) { $env:JAVA_HOME = $studioJbr }
}
if (-not $env:ANDROID_SDK_ROOT) {
  $defaultSdk = Join-Path $env:LOCALAPPDATA 'Android\Sdk'
  if (Test-Path $defaultSdk) { $env:ANDROID_SDK_ROOT = $defaultSdk }
}
if (-not $env:ANDROID_HOME -and $env:ANDROID_SDK_ROOT) { $env:ANDROID_HOME = $env:ANDROID_SDK_ROOT }
if (-not $env:JAVA_HOME -or -not (Test-Path (Join-Path $env:JAVA_HOME 'bin\java.exe'))) {
  throw 'Установите JDK 17+ или задайте JAVA_HOME.'
}
if (-not $env:ANDROID_SDK_ROOT -or -not (Test-Path (Join-Path $env:ANDROID_SDK_ROOT 'platforms\android-36'))) {
  throw 'Установите Android SDK Platform 36 или задайте ANDROID_SDK_ROOT.'
}

$opusFixture = Join-Path $PSScriptRoot 'mobile\android\app\src\test\resources\go-opus-48k.hex'
$opusHex = & go run ..\..\mobile\android\tools\generate_opus_vector.go
if ($LASTEXITCODE -ne 0 -or -not $opusHex) { throw 'Не удалось создать Go Opus тестовый кадр.' }
[System.IO.File]::WriteAllText($opusFixture, ($opusHex -join '').Trim(), [System.Text.Encoding]::ASCII)

& '.\gradlew.bat' --no-daemon :app:testDebugUnitTest :app:lintDebug :app:assembleDebug
if ($LASTEXITCODE -ne 0) { throw 'Не удалось собрать или проверить Android-клиент.' }

$androidPacket = Join-Path $PSScriptRoot 'mobile\android\app\build\interop\android-opus-packet.bin'
& go run ..\..\mobile\android\tools\verify_android_opus.go $androidPacket
if ($LASTEXITCODE -ne 0) { throw 'Проверка совместимости Android Opus с Go не пройдена.' }

$identityFixture = Join-Path $PSScriptRoot 'mobile\android\app\build\interop\android-identity.json'
& go run ..\..\mobile\android\tools\verify_android_identity.go $identityFixture
if ($LASTEXITCODE -ne 0) { throw 'Проверка совместимости Android Ed25519 с Go не пройдена.' }

$artifactDir = Join-Path $PSScriptRoot 'dist\mobile'
New-Item -ItemType Directory -Force -Path $artifactDir | Out-Null
$artifactPath = Join-Path $artifactDir 'CLP-Mobile-0.1.1-debug.apk'
Copy-Item -LiteralPath '.\app\build\outputs\apk\debug\app-debug.apk' -Destination $artifactPath -Force
Write-Host "APK создан: $artifactPath"
