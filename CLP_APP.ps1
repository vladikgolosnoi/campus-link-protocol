$ErrorActionPreference = 'Stop'
$exe = @(
  (Join-Path $PSScriptRoot 'clp.exe'),
  (Join-Path $PSScriptRoot 'dist\CLP10-Windows-x64\clp.exe'),
  (Join-Path $PSScriptRoot 'bin\clp.exe')
) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
if (-not $exe) { throw 'clp.exe не найден. Распакуйте архив CLP рядом с START_CLP.cmd.' }
$windowScript = Join-Path $PSScriptRoot 'CLP_WINDOW.ps1'
$identityDir = Join-Path $env:APPDATA 'CLP'
$identityFile = Join-Path $identityDir 'identity.key'
$localSignal = 'ws://127.0.0.1:28787/signal'
$localUDP = '127.0.0.1:28788'

function Start-CLPWindow([string[]]$clpArgs) {
  $json = ConvertTo-Json -InputObject $clpArgs -Compress
  $encoded = [Convert]::ToBase64String([Text.Encoding]::UTF8.GetBytes($json))
  $arguments = @('-NoExit', '-ExecutionPolicy', 'Bypass', '-File', ('"' + $windowScript + '"'), '-Executable', ('"' + $exe + '"'), '-ArgumentsBase64', $encoded)
  return Start-Process powershell.exe -ArgumentList $arguments -WindowStyle Normal -PassThru
}

function Test-LocalServer {
  $client = [Net.Sockets.TcpClient]::new()
  try {
    $result = $client.BeginConnect('127.0.0.1', 28787, $null, $null)
    if (-not $result.AsyncWaitHandle.WaitOne(250)) { return $false }
    $client.EndConnect($result)
    return $true
  } catch { return $false } finally { $client.Close() }
}

function Start-LocalServer {
  if (Test-LocalServer) {
    Write-Host 'Локальный сервер уже работает.' -ForegroundColor Green
    return
  }
  [void](Start-CLPWindow @('server', '-signal', '127.0.0.1:28787', '-udp', $localUDP))
  for ($i = 0; $i -lt 20; $i++) {
    Start-Sleep -Milliseconds 250
    if (Test-LocalServer) {
      Write-Host 'Локальный сервер запущен.' -ForegroundColor Green
      return
    }
  }
  throw 'Сервер не открыл порт 28787. Проверьте его окно.'
}

function Read-Device([string]$prompt, [string]$flag, [string[]]$currentArgs) {
  $value = (Read-Host $prompt).Trim()
  if (-not $value) { return ,$currentArgs }
  $number = 0
  if (-not [int]::TryParse($value, [ref]$number) -or $number -lt 0) {
    throw 'Номер устройства должен быть целым неотрицательным числом.'
  }
  return ,($currentArgs + @($flag, [string]$number))
}

while ($true) {
  Write-Host ''
  Write-Host '========== CLP / ЗВОНКИ ==========' -ForegroundColor Cyan
  Write-Host '1. Послушать свой голос на этом ПК'
  Write-Host '2. Войти в звонок по коду комнаты'
  Write-Host '3. Запустить локальный сервер'
  Write-Host '4. Создать код комнаты'
  Write-Host '5. Показать аудиоустройства'
  Write-Host '6. Показать мой отпечаток личности'
  Write-Host '0. Выход из меню'
  $choice = (Read-Host 'Выберите пункт').Trim()
  try {
    switch ($choice) {
      '1' {
        Start-LocalServer
        $room = (& $exe room | Out-String).Trim()
        $mic = Start-CLPWindow @('call', '-signal', $localSignal, '-udp', $localUDP, '-stun=', '-room', $room, '-name', 'Микрофон', '-audio-profile', 'fullband48k', '-no-playback')
        Start-Sleep -Milliseconds 400
        $listen = Start-CLPWindow @('call', '-signal', $localSignal, '-udp', $localUDP, '-stun=', '-room', $room, '-name', 'Прослушивание', '-audio-profile', 'fullband48k', '-mute')
        Write-Host "Окна открыты. Комната: $room" -ForegroundColor Green
        Write-Host 'Скажите фразу в микрофон. Используйте наушники, чтобы избежать эха.'
      }
      '2' {
        $signal = (Read-Host 'Адрес звонка (wss://.../signal или локальный ws://...)').Trim()
        $uri = $null
        if (-not [Uri]::TryCreate($signal, [UriKind]::Absolute, [ref]$uri) -or $uri.Scheme -notin @('ws', 'wss') -or $uri.AbsolutePath -ne '/signal') { throw 'Нужен адрес ws:// или wss://, оканчивающийся на /signal.' }
        $room = (Read-Host 'Код комнаты').Trim()
        if ($room -notmatch '^[A-Z2-7]{26}$') { throw 'Код комнаты должен содержать 26 символов A–Z и 2–7.' }
        $name = (Read-Host 'Ваше имя в звонке').Trim()
        if (-not $name) { throw 'Введите имя.' }
        $fingerprint = ((Read-Host 'Отпечаток собеседника (24 hex символа)').Trim() -replace '[:\s-]', '')
        if ($fingerprint -notmatch '^[0-9a-fA-F]{24}$') { throw 'Нужен отпечаток собеседника из 24 шестнадцатеричных символов.' }
        $udp = (Read-Host 'Адрес UDP сервера host:port (Enter = WebSocket fallback)').Trim()
        if (-not $udp) { $udp = '127.0.0.1:9' }
        Write-Host 'Доступные устройства:'
        & $exe devices
        $args = @('call', '-signal', $signal, '-udp', $udp, '-room', $room, '-name', $name, '-verify-fingerprint', $fingerprint, '-identity-file', $identityFile, '-audio-profile', 'fullband48k')
        $args = Read-Device 'Номер микрофона (Enter = системный)' '-input-device' $args
        $args = Read-Device 'Номер динамиков (Enter = системные)' '-output-device' $args
        [void](New-Item -ItemType Directory -Force -Path $identityDir)
        [void](Start-CLPWindow $args)
        Write-Host 'Окно звонка открыто.' -ForegroundColor Green
      }
      '3' { Start-LocalServer }
      '4' { & $exe room }
      '5' { & $exe devices }
      '6' {
        [void](New-Item -ItemType Directory -Force -Path $identityDir)
        & $exe identity -file $identityFile
      }
      '0' { return }
      default { Write-Host 'Выберите номер из меню.' -ForegroundColor Yellow }
    }
  } catch { Write-Host "Ошибка: $_" -ForegroundColor Red }
}
