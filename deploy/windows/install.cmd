@echo off
rem Archikon: install. Asks for administrator rights itself (UAC).
powershell.exe -NoProfile -ExecutionPolicy Bypass -File "%~dp0archikon.ps1" install %*
