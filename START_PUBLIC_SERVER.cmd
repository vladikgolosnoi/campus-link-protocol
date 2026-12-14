@echo off
setlocal
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0START_PUBLIC_SERVER.ps1"
if errorlevel 1 (
  echo.
  echo Не удалось подготовить публичный сервер. Прочитайте сообщение выше.
  pause
)
