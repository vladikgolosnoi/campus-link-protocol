$ErrorActionPreference = 'Stop'
Set-Location $PSScriptRoot

$oldGoos = [Environment]::GetEnvironmentVariable('GOOS', 'Process')
$oldGoarch = [Environment]::GetEnvironmentVariable('GOARCH', 'Process')
$oldCgo = [Environment]::GetEnvironmentVariable('CGO_ENABLED', 'Process')

try {
  $env:GOOS = 'linux'
  $env:CGO_ENABLED = '0'
  New-Item -ItemType Directory -Force -Path '.\bin' | Out-Null

  foreach ($architecture in @('amd64', 'arm64')) {
    $env:GOARCH = $architecture
    $output = ".\bin\clp-linux-$architecture"
    & go build -trimpath -ldflags='-s -w' -o $output .\cmd\clp
    if ($LASTEXITCODE -ne 0) {
      throw "Не удалось собрать Linux $architecture"
    }
    Write-Host "Собран $output"
  }
}
finally {
  foreach ($setting in @(
    @{ Name = 'GOOS'; Value = $oldGoos },
    @{ Name = 'GOARCH'; Value = $oldGoarch },
    @{ Name = 'CGO_ENABLED'; Value = $oldCgo }
  )) {
    if ($null -eq $setting.Value) {
      Remove-Item "Env:$($setting.Name)" -ErrorAction SilentlyContinue
    }
    else {
      Set-Item "Env:$($setting.Name)" $setting.Value
    }
  }
}
