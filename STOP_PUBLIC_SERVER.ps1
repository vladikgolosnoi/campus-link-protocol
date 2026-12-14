$ErrorActionPreference = 'Stop'
$statePath = Join-Path (Join-Path $env:APPDATA 'CLP') 'public-server.json'
if (-not (Test-Path -LiteralPath $statePath)) { Write-Host 'Сохранённого состояния запуска нет.'; exit 0 }
$state = Get-Content -LiteralPath $statePath -Raw -Encoding UTF8 | ConvertFrom-Json
foreach ($entry in @(@{ Id = $state.tunnelPid; Name = 'cloudflared.exe'; Match = 'cloudflared-clp.yml' }, @{ Id = $state.serverPid; Name = 'clp.exe'; Match = '127.0.0.1:18787' })) {
    if (-not $entry.Id) { continue }
    $process = Get-CimInstance Win32_Process -Filter "ProcessId = $($entry.Id)" -ErrorAction SilentlyContinue
    if ($process -and $process.Name -eq $entry.Name -and $process.CommandLine -and $process.CommandLine.Contains($entry.Match)) {
        Stop-Process -Id $entry.Id -ErrorAction SilentlyContinue
        Write-Host "Остановлен процесс $($entry.Name)."
    }
}
Remove-Item -LiteralPath $statePath -Force -ErrorAction SilentlyContinue
Write-Host 'Готово.'
