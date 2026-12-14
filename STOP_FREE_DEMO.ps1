$ErrorActionPreference = 'Stop'
$statePath = Join-Path (Join-Path $env:APPDATA 'CLP') 'free-demo.json'
if (-not (Test-Path -LiteralPath $statePath)) { Write-Host 'Сценарий не запускал отдельный сервер CLP.'; exit 0 }
$state = Get-Content -LiteralPath $statePath -Raw -Encoding UTF8 | ConvertFrom-Json
if ($state.serverPid) {
    $process = Get-CimInstance Win32_Process -Filter "ProcessId = $($state.serverPid)" -ErrorAction SilentlyContinue
    if ($process -and $process.Name -eq 'clp.exe' -and $process.CommandLine -and $process.CommandLine.Contains('127.0.0.1:18787')) {
        Stop-Process -Id $state.serverPid -ErrorAction SilentlyContinue
        Write-Host 'Остановлен локальный сервер, запущенный для демонстрации.'
    }
}
Remove-Item -LiteralPath $statePath -Force -ErrorAction SilentlyContinue
Write-Host 'Готово. Окно LocalTunnel закрывается сочетанием Ctrl+C.'
