@echo off
rem Archikon: uninstall. Asks for administrator rights itself (UAC).
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0archikon.ps1" uninstall %*
