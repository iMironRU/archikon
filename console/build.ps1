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
& cmake -S $here -B $build -A x64 -DCMAKE_BUILD_TYPE=Release | Out-Null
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
  & cmake --build $build --config Release --target json_test | Out-Null
  if ($LASTEXITCODE -ne 0) { throw "сборка теста не прошла" }
  $test = Get-ChildItem -Path $build -Recurse -Filter json_test.exe |
    Where-Object { $_.FullName -match "Release" } | Select-Object -First 1
  if (-not $test) { throw "json_test.exe не найден" }
  & $test.FullName
  if ($LASTEXITCODE -ne 0) { throw "тест разбора JSON провалился" }
}

if ($Dist) {
  $target = Join-Path $root $Dist
  New-Item -ItemType Directory -Force -Path (Join-Path $target "console") | Out-Null
  Copy-Item $dll.FullName (Join-Path $target "console\ArchikonSnapin.dll") -Force
  Write-Host "+ DLL в поставке: $target\console\ArchikonSnapin.dll"
}
