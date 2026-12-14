param(
  [Parameter(Mandatory = $true)][string]$Executable,
  [Parameter(Mandatory = $true)][string]$ArgumentsBase64
)

$ErrorActionPreference = 'Stop'
try {
  $json = [Text.Encoding]::UTF8.GetString([Convert]::FromBase64String($ArgumentsBase64))
  [string[]]$clpArgs = ConvertFrom-Json -InputObject $json
  & $Executable @clpArgs
  Write-Host "`nЗвонок завершён. Окно можно закрыть." -ForegroundColor Cyan
} catch {
  Write-Host "`nОшибка запуска CLP: $_" -ForegroundColor Red
}
