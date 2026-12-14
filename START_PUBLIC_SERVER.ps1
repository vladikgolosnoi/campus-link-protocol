$ErrorActionPreference = 'Stop'
$root = $PSScriptRoot
$exe = Join-Path $root 'clp.exe'
$configTemplate = Join-Path $root 'cloudflared-clp.yml'
$tunnelId = $env:CLP_CLOUDFLARE_TUNNEL_ID
$hostName = $env:CLP_PUBLIC_HOSTNAME
$signalAddress = "wss://$hostName/signal"
$identityDir = Join-Path $env:APPDATA 'CLP'
$logDir = Join-Path $identityDir 'logs'
$statePath = Join-Path $identityDir 'public-server.json'
$serverLog = Join-Path $logDir 'public-server.log'
$serverErr = Join-Path $logDir 'public-server-error.log'
$tunnelLog = Join-Path $logDir 'cloudflared.log'
$tunnelErr = Join-Path $logDir 'cloudflared-error.log'
$tunnelPidFile = Join-Path $logDir 'cloudflared.pid'

try {
    if ([string]::IsNullOrWhiteSpace($tunnelId) -or $tunnelId -notmatch '^[0-9a-fA-F-]{36}$') { throw 'Задайте CLP_CLOUDFLARE_TUNNEL_ID (ID своего Cloudflare Tunnel) в переменных среды.' }
    if ([string]::IsNullOrWhiteSpace($hostName) -or $hostName -notmatch '^[a-zA-Z0-9.-]+$') { throw 'Задайте CLP_PUBLIC_HOSTNAME (свой DNS-адрес) в переменных среды.' }
    if (-not (Test-Path -LiteralPath $exe)) { throw 'clp.exe не найден. Запустите этот файл из распакованного архива CLP.' }
    if (-not (Test-Path -LiteralPath $configTemplate)) { throw 'cloudflared-clp.yml не найден рядом с программой.' }
    $credentials = Join-Path $env:USERPROFILE ".cloudflared\$tunnelId.json"
    if (-not (Test-Path -LiteralPath $credentials)) { throw 'Не найдены учётные данные Cloudflare Tunnel для этого компьютера. Установите и авторизуйте cloudflared на хосте.' }
    $cloudflared = Get-Command cloudflared.exe -ErrorAction SilentlyContinue
    if (-not $cloudflared) {
        $candidate = 'C:\Program Files (x86)\cloudflared\cloudflared.exe'
        if (Test-Path -LiteralPath $candidate) { $cloudflaredPath = $candidate }
        else { throw 'cloudflared не установлен на хосте. Участникам звонка он не нужен.' }
    } else { $cloudflaredPath = $cloudflared.Source }

    [void](New-Item -ItemType Directory -Force -Path $logDir)
    $config = Join-Path $logDir 'cloudflared-clp.yml'
    $yaml = [IO.File]::ReadAllText($configTemplate, [Text.UTF8Encoding]::new($false))
    $credentialPath = $credentials.Replace('\', '/')
    $credentialPattern = '(?m)^credentials-file:\s*.+$'
    if (-not [regex]::IsMatch($yaml, $credentialPattern)) { throw 'В cloudflared-clp.yml не найдена строка credentials-file.' }
    $updatedYaml = [regex]::Replace($yaml, $credentialPattern, "credentials-file: $credentialPath")
    $updatedYaml = [regex]::Replace($updatedYaml, '(?m)^tunnel:\s*.+$', "tunnel: $tunnelId")
    $updatedYaml = [regex]::Replace($updatedYaml, '(?m)^\s*- hostname:\s*.+$', "  - hostname: $hostName")
    [IO.File]::WriteAllText($config, $updatedYaml, [Text.UTF8Encoding]::new($false))
    $processState = [ordered]@{ serverPid = $null; tunnelPid = $null; signal = $signalAddress; started = [DateTime]::UtcNow.ToString('o') }

    try { $health = Invoke-RestMethod -Uri 'http://127.0.0.1:18787/health' -TimeoutSec 2 } catch { $health = $null }
    if (-not $health -or $health.protocol -ne 'CLP/10') {
        $server = Start-Process -FilePath $exe -ArgumentList @('server','-signal','127.0.0.1:18787','-udp','127.0.0.1:18788') -WorkingDirectory $root -WindowStyle Hidden -PassThru -RedirectStandardOutput $serverLog -RedirectStandardError $serverErr
        $processState.serverPid = $server.Id
        $ready = $false
        for ($i = 0; $i -lt 30; $i++) {
            Start-Sleep -Seconds 1
            try { $health = Invoke-RestMethod -Uri 'http://127.0.0.1:18787/health' -TimeoutSec 2; if ($health.protocol -eq 'CLP/10') { $ready = $true; break } } catch {}
            if ($server.HasExited) { break }
        }
        if (-not $ready) { throw 'Сервер CLP не открыл локальный порт 18787. Подробности: %APPDATA%\CLP\logs\public-server-error.log' }
    } else { Write-Host 'Сервер CLP уже запущен.' -ForegroundColor DarkGray }

    $processes = @(Get-CimInstance Win32_Process -ErrorAction SilentlyContinue | Where-Object { $_.Name -eq 'cloudflared.exe' -and $_.CommandLine -and $_.CommandLine.Contains('cloudflared-clp.yml') })
    if ($processes.Count -eq 0) {
        $arguments = @('--pidfile', ('"{0}"' -f $tunnelPidFile), '--config', ('"{0}"' -f $config), 'tunnel', 'run')
        $tunnel = Start-Process -FilePath $cloudflaredPath -ArgumentList $arguments -WorkingDirectory $root -WindowStyle Hidden -PassThru -RedirectStandardOutput $tunnelLog -RedirectStandardError $tunnelErr
        $processState.tunnelPid = $tunnel.Id
    } else {
        Write-Host 'Коннектор Cloudflare уже запущен; он не будет закрыт сценарием остановки.' -ForegroundColor DarkGray
    }
    [IO.File]::WriteAllText($statePath, ($processState | ConvertTo-Json), [Text.UTF8Encoding]::new($false))

    Write-Host 'Поднимаю защищённый сервер звонка…' -ForegroundColor Cyan
    Write-Host "Адрес для обоих участников: $signalAddress"
    $deadline = [DateTime]::UtcNow.AddMinutes(2)
    $publicReady = $false
    while ([DateTime]::UtcNow -lt $deadline) {
        try {
            $publicHealth = Invoke-RestMethod -Uri "https://$hostName/health" -TimeoutSec 5
            if ($publicHealth.protocol -eq 'CLP/10') {
                $client = [System.Net.WebSockets.ClientWebSocket]::new()
                try {
                    $task = $client.ConnectAsync([Uri]$signalAddress, [Threading.CancellationToken]::None)
                    if ($task.Wait([TimeSpan]::FromSeconds(7)) -and $client.State -eq [System.Net.WebSockets.WebSocketState]::Open) { $publicReady = $true }
                } finally { $client.Dispose() }
                if ($publicReady) { break }
            }
        } catch {}
        Start-Sleep -Seconds 3
    }

    if ($publicReady) {
        Write-Host ''
        Write-Host 'Сервер и защищённый WebSocket готовы.' -ForegroundColor Green
        Write-Host "В приложении обоим участникам используйте: $signalAddress"
        Write-Host 'Оставьте этот компьютер включённым и подключённым к Интернету на время демонстрации.'
        Write-Host 'Остановить сервер можно файлом STOP_PUBLIC_SERVER.cmd.'
        exit 0
    }

    Write-Host ''
    Write-Host 'Локальный сервер работает, но публичный адрес пока не прошёл проверку.' -ForegroundColor Yellow
    Write-Host 'Оставьте окно открытым; проверьте сеть и журналы в %APPDATA%\CLP\logs.'
    Write-Host "Адрес звонка: $signalAddress"
    exit 2
} catch {
    Write-Host "Ошибка запуска: $($_.Exception.Message)" -ForegroundColor Red
    exit 1
}
