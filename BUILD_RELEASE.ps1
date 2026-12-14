$ErrorActionPreference='Stop'
Set-Location $PSScriptRoot
$releaseName='CLP-0.10.0-rc.4-Windows-x64'
& go test ./...
if($LASTEXITCODE -ne 0){throw 'Тесты не прошли.'}
& go build -trimpath -o .\bin\clp-ru.exe .\cmd\clp
if($LASTEXITCODE -ne 0){throw 'Не удалось собрать движок.'}
& powershell.exe -NoProfile -ExecutionPolicy Bypass -File .\BUILD_DESKTOP.ps1
if($LASTEXITCODE -ne 0){throw 'Не удалось собрать оболочку.'}
$target=Join-Path $PSScriptRoot "dist\$releaseName"
[void](New-Item -ItemType Directory -Force -Path $target)
foreach($name in @('CLP_DESKTOP.ps1','CLP_DESKTOP.xaml','CLP.ico','README.md','DEMO_WINDOWS.md','PROTOCOL_LIMITS.md','SPEC.md','RELEASE_NOTES.md','SECURITY_REPORT.md','START_CLP.cmd','START_CLP_TEXT.cmd','START_PUBLIC_SERVER.cmd','START_PUBLIC_SERVER.ps1','STOP_PUBLIC_SERVER.cmd','STOP_PUBLIC_SERVER.ps1','START_FREE_DEMO.cmd','START_FREE_DEMO.ps1','STOP_FREE_DEMO.cmd','STOP_FREE_DEMO.ps1','cloudflared-clp.yml','CLP_APP.ps1','CLP_WINDOW.ps1','JOIN_CALL.ps1')) {
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot $name) -Destination $target -Force
}
Copy-Item -LiteralPath .\bin\clp-ru.exe -Destination (Join-Path $target 'clp.exe') -Force
Copy-Item -LiteralPath .\bin\CLP-Desktop.exe -Destination $target -Force
Copy-Item -LiteralPath .\dist\CLP10-Windows-x64\licenses -Destination $target -Recurse -Force
Copy-Item -LiteralPath .\docs -Destination $target -Recurse -Force
$check=Start-Process -FilePath (Join-Path $target 'CLP-Desktop.exe') -ArgumentList '--self-check' -WorkingDirectory $target -WindowStyle Hidden -Wait -PassThru
if($check.ExitCode -ne 0){throw 'Проверка готового приложения не прошла.'}
$lines=Get-ChildItem -LiteralPath $target -Recurse -File | Where-Object Name -ne 'SHA256SUMS.txt' | Sort-Object FullName | ForEach-Object {
    $relative=$_.FullName.Substring($target.Length+1)
    '{0}  {1}' -f (Get-FileHash -LiteralPath $_.FullName -Algorithm SHA256).Hash,$relative
}
[IO.File]::WriteAllLines((Join-Path $target 'SHA256SUMS.txt'),[string[]]$lines,[Text.UTF8Encoding]::new($false))
Compress-Archive -LiteralPath $target -DestinationPath "$target.zip" -Force
Write-Output "Готово: $target.zip"
