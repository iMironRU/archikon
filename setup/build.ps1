# build.ps1 — сборка установщика Архикона (Windows x64, MSVC).
#
#   .\build.ps1 [-Dist <каталог dist>]
#
# Берёт archikond.exe и archikon.ps1 из dist (их готовит deploy/release.ps1), зашивает их в
# ArchikonSetup.exe и кладёт его в dist\downloads. Сохранять в UTF-8 with BOM.

param(
    [string]$Dist = (Join-Path $PSScriptRoot "..\dist")
)

$ErrorActionPreference = "Stop"

$src = $PSScriptRoot
$Dist = (Resolve-Path $Dist).Path
$version = (Get-Content -LiteralPath (Join-Path $src "..\VERSION") -TotalCount 1 -ErrorAction SilentlyContinue).Trim()
if (-not $version) { $version = "0.0.0-dev" }

# Полезная нагрузка — каталог латиницей: ресурс-компилятор и не-ASCII пути не дружат.
$payload = Join-Path $env:LOCALAPPDATA "archikon-setup-payload"
$bin = Join-Path $env:LOCALAPPDATA "archikon-setup-build"
Remove-Item -LiteralPath $payload -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force $payload | Out-Null
Copy-Item -LiteralPath (Join-Path $Dist "archikond.exe") $payload -ErrorAction Stop
Copy-Item -LiteralPath (Join-Path $Dist "archikon.ps1") $payload -ErrorAction Stop

$payloadFwd = $payload -replace '\\', '/'
cmake -S $src -B $bin -G "Visual Studio 17 2022" -A x64 "-DPAYLOAD_DIR=$payloadFwd"
if ($LASTEXITCODE -ne 0) { throw "cmake configure: код $LASTEXITCODE" }
# Ресурсы с нагрузкой пересобираем всегда: у VS-генератора нет зависимости от файлов RCDATA.
cmake --build $bin --config Release
if ($LASTEXITCODE -ne 0) { throw "cmake build: код $LASTEXITCODE" }
ctest --test-dir $bin -C Release --output-on-failure
if ($LASTEXITCODE -ne 0) { throw "ctest: код $LASTEXITCODE" }

$exe = Join-Path $bin "Release\ArchikonSetup.exe"
New-Item -ItemType Directory -Force (Join-Path $Dist "downloads") | Out-Null
Copy-Item -LiteralPath $exe (Join-Path $Dist "downloads\ArchikonSetup_${version}.exe") -Force
$mb = [Math]::Round((Get-Item -LiteralPath $exe).Length / 1MB, 1)
Write-Host "Установщик: ArchikonSetup_${version}.exe ($mb МБ)" -ForegroundColor Green
