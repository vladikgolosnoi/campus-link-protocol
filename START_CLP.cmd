@echo off
cd /d "%~dp0"
if exist "%~dp0CLP-Desktop.exe" (
  start "" "%~dp0CLP-Desktop.exe"
) else (
  powershell.exe -STA -NoProfile -ExecutionPolicy Bypass -File "%~dp0CLP_DESKTOP.ps1"
)
