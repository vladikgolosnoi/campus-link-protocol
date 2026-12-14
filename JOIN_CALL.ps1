param(
  [ValidateSet('wideband16k', 'fullband48k')]
  [string]$AudioProfile = 'fullband48k'
)

$ErrorActionPreference = 'Stop'
$exe = Join-Path $PSScriptRoot 'clp.exe'
if (-not (Test-Path -LiteralPath $exe)) {
  $exe = Join-Path $PSScriptRoot 'bin\clp.exe'
}
if (-not (Test-Path -LiteralPath $exe)) {
  throw 'clp.exe не найден. Положите его рядом с JOIN_CALL.ps1 или в папку bin.'
}

$signalEndpoint = (Read-Host 'Адрес сервера звонка (wss://.../signal)').Trim()
try { $signalUri = [System.Uri]$signalEndpoint } catch { throw 'Введите полный адрес сервера.' }
if ($signalUri.Scheme -notin @('wss', 'ws') -or $signalUri.AbsolutePath -ne '/signal') {
  throw 'Адрес должен начинаться с ws:// или wss:// и оканчиваться на /signal.'
}

$roomToken = (Read-Host 'Общий код комнаты (команда clp.exe room)').Trim()
if ([string]::IsNullOrWhiteSpace($roomToken)) { throw 'Введите код комнаты.' }

$displayName = (Read-Host 'Ваше имя в звонке').Trim()
if ([string]::IsNullOrWhiteSpace($displayName)) { throw 'Введите имя.' }

$peerFingerprint = (Read-Host 'Отпечаток собеседника (24 шестнадцатеричных символа)').Trim()
$normalizedFingerprint = $peerFingerprint -replace '[:\s-]', ''
if ($normalizedFingerprint -notmatch '^[0-9a-fA-F]{24}$') {
  throw 'Отпечаток должен содержать ровно 24 шестнадцатеричных символа.'
}

$udpServer = (Read-Host 'Публичный адрес UDP сервера хост:порт (Enter = запасной WebSocket)').Trim()
if ([string]::IsNullOrWhiteSpace($udpServer)) { $udpServer = '127.0.0.1:9' }

Write-Host 'Доступные аудиоустройства Windows:'
& $exe devices
if ($LASTEXITCODE -ne 0) { throw 'Не удалось получить список аудиоустройств.' }
$inputDevice = (Read-Host 'Номер микрофона (Enter = системный)').Trim()
$outputDevice = (Read-Host 'Номер наушников или динамиков (Enter = системные)').Trim()

$clpArgs = @(
  'call', '-signal', $signalEndpoint, '-udp', $udpServer, '-room', $roomToken,
  '-name', $displayName, '-verify-fingerprint', $normalizedFingerprint,
  '-audio-profile', $AudioProfile
)
foreach ($selection in @(@{ Flag = '-input-device'; Value = $inputDevice }, @{ Flag = '-output-device'; Value = $outputDevice })) {
  if ($selection.Value -eq '') { continue }
  $deviceID = 0
  if (-not [int]::TryParse($selection.Value, [ref]$deviceID) -or $deviceID -lt 0) {
    throw "Для $($selection.Flag) нужен неотрицательный номер; Enter выбирает системное устройство."
  }
  $clpArgs += @($selection.Flag, [string]$deviceID)
}

Write-Host "Подключаю защищённый звонок через $($signalUri.Host), профиль $AudioProfile..."
& $exe @clpArgs
exit $LASTEXITCODE
