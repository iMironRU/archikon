<#
.SYNOPSIS
  Собрать релиз Архикона для Windows и (с -Publish) выложить на GitHub.

.DESCRIPTION
  dist\archikon-windows-amd64.zip — archikond.exe с вшитой версией, установщик
  и обновлятор (deploy\windows), README; dist\SHA256SUMS — контрольная сумма.
  С -Publish: тег v<версия>, push тега, релиз на GitHub через gh. Имя архива
  постоянное — обновлятор ищет его в последнем релизе (design-doc v1.17).

.EXAMPLE
  .\deploy\release.ps1 -Version 0.1.0
  .\deploy\release.ps1 -Version 0.1.0 -Publish
#>
param(
  [Parameter(Mandatory = $true)][string]$Version,
  [switch]$Publish,
  # Описание релиза (Markdown, без BOM); не задано — список коммитов с прошлого тега.
  [string]$Notes
)

$ErrorActionPreference = "Stop"
$Version = $Version.TrimStart("v")
if ($Version -notmatch '^\d+\.\d+\.\d+$') { throw "Версия — три числа: 0.1.0" }

$root = Split-Path $PSScriptRoot -Parent
$dist = Join-Path $root "dist"
$stage = Join-Path $dist "stage"
$zip = Join-Path $dist "archikon-windows-amd64.zip"

$go = Join-Path $root "..\.tools\go\bin\go.exe"
if (-not (Test-Path $go)) { $go = "go" }

Remove-Item $stage -Recurse -Force -ErrorAction SilentlyContinue
New-Item -ItemType Directory -Force -Path $stage | Out-Null

Write-Host "» Сборка archikond.exe $Version"
$env:GOOS = "windows"; $env:GOARCH = "amd64"; $env:CGO_ENABLED = "0"
Push-Location $root
try {
  & $go build -trimpath -ldflags "-s -w -X main.version=$Version" -o (Join-Path $stage "archikond.exe") ./cmd/archikond
  if ($LASTEXITCODE -ne 0) { throw "go build не прошёл" }
} finally { Pop-Location }

$built = & (Join-Path $stage "archikond.exe") -version
if ($built -ne "archikond $Version") { throw "Собранный exe говорит «$built», ожидалось «archikond $Version»" }

Copy-Item (Join-Path $root "deploy\windows\*") $stage
Remove-Item $zip -ErrorAction SilentlyContinue
Compress-Archive -Path (Join-Path $stage "*") -DestinationPath $zip
$hash = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
Set-Content -Path (Join-Path $dist "SHA256SUMS") -Value "$hash  archikon-windows-amd64.zip" -Encoding ASCII
Write-Host "+ $zip"
Write-Host "+ SHA256 $hash"

if (-not $Publish) { return }

$tag = "v$Version"
Push-Location $root
# git и gh пишут обычный ход работы в stderr; при Stop PowerShell 5.1 счёл бы
# это ошибкой посреди публикации (так тег v0.1.2 ушёл, а релиз — нет).
# Дальше успех решает код возврата.
$ErrorActionPreference = "Continue"
try {
  if (git status --porcelain) { throw "В рабочем каталоге есть незакоммиченное — релиз собирается из чистого дерева" }
  # Прошлый релиз — последний тег v*; первого релиза тегов ещё нет.
  $prev = git tag --list "v*" --sort=-v:refname | Select-Object -First 1
  git tag -a $tag -m "Архикон $Version"
  if ($LASTEXITCODE -ne 0) { throw "git tag не прошёл" }
  git push origin $tag 2>&1 | ForEach-Object { "$_" } | Write-Host
  if ($LASTEXITCODE -ne 0) { throw "git push тега не прошёл" }
  if ($Notes) {
    $notesFile = (Resolve-Path $Notes).Path
  } else {
    $range = if ($prev) { "$prev..$tag" } else { $tag }
    $notesFile = Join-Path $dist "notes.md"
    $log = git log $range --pretty="- %s" --no-merges
    # Без BOM: Set-Content -Encoding UTF8 в PowerShell 5.1 пишет его, и он попадает в описание релиза.
    [IO.File]::WriteAllLines($notesFile, [string[]](@("Установка: распакуйте архив и запустите install.cmd. Обновление: update.cmd.", "") + $log), (New-Object Text.UTF8Encoding $false))
  }
  gh release create $tag $zip (Join-Path $dist "SHA256SUMS") --title "Архикон $Version" --notes-file $notesFile
  if ($LASTEXITCODE -ne 0) { throw "gh release create не прошёл" }
  Write-Host "+ Релиз $tag выложен"
} finally { Pop-Location }
