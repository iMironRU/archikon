# Сборка оснастки MMC «Архикон» (Windows, MSVC).
#
#   .\build.ps1              # DLL + тест разбора JSON
#   .\build.ps1 -NoTest      # только DLL
#   .\build.ps1 -Dist dist   # ещё и положить DLL в каталог поставки
[CmdletBinding()]
param(
  [switch]$NoTest,
  [string]$Dist = ""
)

$ErrorActionPreference = "Stop"
$root = Split-Path $PSScriptRoot -Parent
$here = $PSScriptRoot
$build = Join-Path $here "build"

if (-not (Get-Command cmake -ErrorAction SilentlyContinue)) {
  throw "нужен CMake (входит в Visual Studio 2022 и в образ windows-2022)"
}

Write-Host "» Конфигурация"
& cmake -S $here -B $build -A x64 -DCMAKE_BUILD_TYPE=Release
if ($LASTEXITCODE -ne 0) { throw "cmake configure не прошёл" }

Write-Host "» Сборка ArchikonSnapin.dll"
& cmake --build $build --config Release --target ArchikonSnapin
if ($LASTEXITCODE -ne 0) { throw "сборка оснастки не прошла" }

$dll = Get-ChildItem -Path $build -Recurse -Filter ArchikonSnapin.dll |
  Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
if (-not $dll) { throw "ArchikonSnapin.dll не найдена после сборки" }
Write-Host "+ $($dll.FullName)"

if (-not $NoTest) {
  Write-Host "» Тест разбора JSON"
  & cmake --build $build --config Release --target json_test
  if ($LASTEXITCODE -ne 0) { throw "сборка теста не прошла" }
  $test = Get-ChildItem -Path $build -Recurse -Filter json_test.exe |
    Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
  if (-not $test) { throw "json_test.exe не найден" }
  & $test.FullName
  if ($LASTEXITCODE -ne 0) { throw "тест разбора JSON провалился" }
}

Write-Host "» Трей (archikon-tray.exe)"
$trayBuild = Join-Path $root "tray\build"
& cmake -S (Join-Path $root "tray") -B $trayBuild -A x64 -DCMAKE_BUILD_TYPE=Release | Out-Null
if ($LASTEXITCODE -ne 0) { throw "cmake configure трея не прошёл" }
& cmake --build $trayBuild --config Release --target ArchikonTray
if ($LASTEXITCODE -ne 0) { throw "сборка трея не прошла" }
$tray = Get-ChildItem -Path $trayBuild -Recurse -Filter archikon-tray.exe |
  Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
if (-not $tray) { throw "archikon-tray.exe не найден" }
Write-Host "+ $($tray.FullName)"

Write-Host "» Харнесс оснастки"
& cmake --build $build --config Release --target component_test
if ($LASTEXITCODE -ne 0) { throw "сборка харнесса не прошла" }
$harness = Get-ChildItem -Path $build -Recurse -Filter component_test.exe |
  Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
& $harness.FullName $dll.FullName
if ($LASTEXITCODE -ne 0) { throw "харнесс оснастки провалился" }

Write-Host "» Дымовая проверка (сборка)"
& cmake --build $build --config Release --target ArchikonSnapinSmoke | Out-Null
if ($LASTEXITCODE -ne 0) { throw "сборка дымовой проверки не прошла" }

if ($Dist) {
  $target = Join-Path $root $Dist
  New-Item -ItemType Directory -Force -Path (Join-Path $target "console") | Out-Null
  Copy-Item $dll.FullName (Join-Path $target "console\ArchikonSnapin.dll") -Force
  Write-Host "+ DLL в поставке: $target\console\ArchikonSnapin.dll"
  $smoke = Get-ChildItem -Path $build -Recurse -Filter ArchikonSnapinSmoke.exe |
    Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
  if ($smoke) { Copy-Item $smoke.FullName (Join-Path $target "console\ArchikonSnapinSmoke.exe") -Force }
  if ($tray) { Copy-Item $tray.FullName (Join-Path $target "archikon-tray.exe") -Force; Write-Host "+ трей в поставке: $target\archikon-tray.exe" }
}
