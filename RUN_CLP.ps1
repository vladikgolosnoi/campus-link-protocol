param(
  [ValidateSet('build', 'server', 'call')]
  [string]$Mode = 'build',
  [Parameter(ValueFromRemainingArguments = $true)]
  [string[]]$Arguments
)

$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

New-Item -ItemType Directory -Force -Path '.\bin' | Out-Null
go build -o '.\bin\clp.exe' '.\cmd\clp'
if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
if ($Mode -eq 'build') { Write-Host 'Собран .\bin\clp.exe'; exit 0 }
& '.\bin\clp.exe' $Mode @Arguments
