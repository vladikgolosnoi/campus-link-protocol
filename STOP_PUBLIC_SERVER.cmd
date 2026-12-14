@echo off
setlocal
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0STOP_PUBLIC_SERVER.ps1"
pause
