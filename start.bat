@echo off
title sshlive
rem Launcher: build and ensure background Manager + open WebUI.
rem v0.3: system tray starts inside Manager; non-Windows falls back to headless.
cd /d %~dp0

echo [sshlive] Building...
go build -o bin\sshlive.exe ./cmd/sshlive || (
  echo Build failed. Check Go installation and PATH.
  pause
  exit /b 1
)

echo [sshlive] Starting...
bin\sshlive.exe start -w

echo.
echo Manager is running: http://localhost:8534
echo Closing the browser does not stop the service; use: sshlive shutdown
pause
