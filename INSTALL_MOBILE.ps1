param([string]$Serial = '')

$ErrorActionPreference = 'Stop'
$apk = Join-Path $PSScriptRoot 'dist\mobile\CLP-Mobile-0.1.1-debug.apk'
$adb = Join-Path $env:LOCALAPPDATA 'Android\Sdk\platform-tools\adb.exe'

if (-not (Test-Path -LiteralPath $apk)) {
  throw "APK не найден: $apk. Сначала выполните .\BUILD_ANDROID.ps1"
}
if (-not (Test-Path -LiteralPath $adb)) {
  throw 'Android Debug Bridge не найден. Установите Android SDK Platform Tools.'
}

$deviceLines = @(& $adb devices | Select-Object -Skip 1 | Where-Object { $_ -match '\S' })
$ready = @($deviceLines | Where-Object { $_ -match "\sdevice$" })
if ($Serial) {
  if (-not ($ready | Where-Object { $_ -match "^$([regex]::Escape($Serial))\sdevice$" })) {
    throw "Устройство '$Serial' не подключено или не подтвердило отладку. Проверьте USB-отладку и запрос на экране телефона."
  }
} elseif ($ready.Count -eq 1) {
  $Serial = ($ready[0] -split '\s+')[0]
} elseif ($ready.Count -gt 1) {
  throw "Найдено несколько устройств: $(($ready | ForEach-Object { ($_ -split '\s+')[0] }) -join ', '). Запустите скрипт с -Serial <номер>."
} else {
  $details = if ($deviceLines.Count) { $deviceLines -join '; ' } else { 'устройства не найдены' }
  throw "Нет готового Android-устройства ($details). Подключите телефон по USB, включите USB-отладку и подтвердите запрос на телефоне."
}

& $adb -s $Serial install -r $apk
if ($LASTEXITCODE -ne 0) { throw 'Установка APK завершилась ошибкой.' }
& $adb -s $Serial shell am start -n ru.vladikgolosnoi.clp/.MainActivity
if ($LASTEXITCODE -ne 0) { throw 'APK установлен, но Android не смог открыть приложение.' }
Write-Host "CLP Mobile установлено и запущено на устройстве $Serial."
