$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$exe = Join-Path $root 'clp.exe'
$identityDir = Join-Path $env:APPDATA 'CLP'
$logDir = Join-Path $identityDir 'logs'
$serverLog = Join-Path $logDir 'free-demo-server.log'
$serverErr = Join-Path $logDir 'free-demo-server-error.log'
$statePath = Join-Path $identityDir 'free-demo.json'
$settingsPath = Join-Path $identityDir 'desktop-settings.json'

function Save-DemoSignalAddress([string]$signalAddress) {
    $settings = $null
    if (Test-Path -LiteralPath $settingsPath) {
        $backupPath = $settingsPath + '.before-free-demo'
        if (-not (Test-Path -LiteralPath $backupPath)) { Copy-Item -LiteralPath $settingsPath -Destination $backupPath }
        $settings = Get-Content -LiteralPath $settingsPath -Raw -Encoding UTF8 | ConvertFrom-Json
        if (-not $settings) { throw 'Файл настроек CLP пуст.' }
        $settings | Add-Member -NotePropertyName signal -NotePropertyValue $signalAddress -Force
    } else {
        $settings = [ordered]@{ signal = $signalAddress; name = 'Участник' }
    }
    $json = $settings | ConvertTo-Json
    [IO.File]::WriteAllText($settingsPath, $json, [Text.UTF8Encoding]::new($false))
}

try {
    if (-not (Test-Path -LiteralPath $exe)) { throw 'clp.exe не найден. Распакуйте архив полностью и запустите сценарий из его папки.' }
    $npx = Get-Command npx.cmd -ErrorAction SilentlyContinue
    if (-not $npx) { throw 'Для бесплатного временного адреса нужен Node.js с командой npx. Можно запустить публичный сервер через START_PUBLIC_SERVER.cmd.' }

    [void](New-Item -ItemType Directory -Force -Path $logDir)
    $serverPid = $null
    try { $health = Invoke-RestMethod -Uri 'http://127.0.0.1:18787/health' -TimeoutSec 2 } catch { $health = $null }
    if (-not $health -or $health.protocol -ne 'CLP/10') {
        $server = Start-Process -FilePath $exe -ArgumentList @('server','-signal','127.0.0.1:18787','-udp','127.0.0.1:18788') -WorkingDirectory $root -WindowStyle Hidden -PassThru -RedirectStandardOutput $serverLog -RedirectStandardError $serverErr
        $serverPid = $server.Id
        $ready = $false
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Seconds 1
            try { $health = Invoke-RestMethod -Uri 'http://127.0.0.1:18787/health' -TimeoutSec 2; if ($health.protocol -eq 'CLP/10') { $ready = $true; break } } catch {}
            if ($server.HasExited) { break }
        }
        if (-not $ready) { throw 'Не удалось запустить локальный CLP-сервер. Журнал: %APPDATA%\CLP\logs\free-demo-server-error.log' }
    }

    [IO.File]::WriteAllText($statePath, (@{ serverPid = $serverPid } | ConvertTo-Json), [Text.UTF8Encoding]::new($false))
    Write-Host 'Сервер CLP работает. Сейчас будет создан бесплатный временный адрес.' -ForegroundColor Cyan
    Write-Host 'Когда адрес появится, он будет сохранён в настройках CLP как защищённый WSS-адрес.'
    Write-Host 'Приглашение CLP включает код комнаты и адрес сервера. Не закрывайте это окно во время звонка.'
    & $npx.Source --yes localtunnel --port 18787 --local-host 127.0.0.1 2>&1 | ForEach-Object {
        $line = $_.ToString()
        Write-Host $line
        if ($line -match '(?i)https://(?<host>[a-z0-9-]+\.loca\.lt)') {
            $publicHost = $Matches['host']
            $signalAddress = "wss://$publicHost/signal"
            try {
                Save-DemoSignalAddress $signalAddress
                Write-Host "Адрес CLP сохранён: $signalAddress" -ForegroundColor Green
                if (Get-Process -Name 'CLP-Desktop' -ErrorAction SilentlyContinue) { Write-Host 'Приложение уже открыто: перезапустите его, чтобы загрузить новый адрес.' -ForegroundColor Yellow }
            } catch {
                Write-Host "Не удалось сохранить адрес в настройках CLP: $($_.Exception.Message)" -ForegroundColor Yellow
                Write-Host "Введите этот адрес в CLP вручную: $signalAddress" -ForegroundColor Yellow
            }
        }
    }
    $tunnelExitCode = $LASTEXITCODE
    if ($tunnelExitCode -ne 0) { throw 'LocalTunnel завершился с ошибкой. Проверьте подключение к Интернету.' }
} catch {
    Write-Host "Не удалось запустить бесплатную демонстрацию: $($_.Exception.Message)" -ForegroundColor Red
    exit 1
}
