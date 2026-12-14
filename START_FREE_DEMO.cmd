@echo off
setlocal
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0START_FREE_DEMO.ps1"
if errorlevel 1 (
  echo.
  pause
)
