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
  [string]$Notes,
  # Базовый адрес канала — только для справки в выводе: ссылки в манифесте относительные.
  [string]$ChannelBase = "https://dl.ubitek.ru/archikon",
  # Готовый установщик (ArchikonSetup_<версия>.exe): кладём в канал рядом с архивом,
  # чтобы новый заказчик скачивал мастер, а не zip. Собирается в CI (windows-2022).
  [string]$SetupExe = "",
  # Каталог с уже собранной оснасткой MMC (ArchikonSnapin.dll, ArchikonSnapinSmoke.exe):
  # C++ под Windows собирается только в CI, а в поставку он должен попасть.
  [string]$ConsoleDir = ""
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

  # Помощник чтения конфигурации файловых баз — отдельный процесс (LGPL-3).
  # Без него служба работает, но не знает, что за конфигурация в базе.
  Write-Host "» Сборка archikon.exe (консоль)"
  & $go build -trimpath -ldflags "-s -w -X github.com/archikon/archikon/internal/cli.BuildVersion=$Version" -o (Join-Path $stage "archikon.exe") ./cmd/archikon
  if ($LASTEXITCODE -ne 0) { throw "Сборка консоли archikon.exe не прошла" }

  Write-Host "» Сборка archikon-1cdinfo.exe"
  Push-Location (Join-Path $root "third_party\1cdinfo")
  try {
    & $go build -trimpath -ldflags "-s -w" -o (Join-Path $stage "archikon-1cdinfo.exe") .
    if ($LASTEXITCODE -ne 0) { throw "go build помощника не прошёл" }
  } finally { Pop-Location }
} finally { Pop-Location }

# Проверка версии: собранный под Windows exe на не-Windows машине не запустить
# («Exec format error»), а версия в нём — та же вшитая строка. Поэтому ту же
# сборку с теми же -ldflags делаем под хост и спрашиваем у неё.
$hostExe = Join-Path $stage "archikond-host"
Push-Location $root
try {
  $saved = @{ GOOS = $env:GOOS; GOARCH = $env:GOARCH }
  Remove-Item Env:GOOS, Env:GOARCH -ErrorAction SilentlyContinue
  & $go build -trimpath -ldflags "-s -w -X main.version=$Version" -o $hostExe ./cmd/archikond
  if ($LASTEXITCODE -ne 0) { throw "go build (хост) не прошёл" }
  $built = & $hostExe -version
  Remove-Item $hostExe -ErrorAction SilentlyContinue
  $env:GOOS = $saved.GOOS; $env:GOARCH = $saved.GOARCH
} finally { Pop-Location }
if ($built -ne "archikond $Version") { throw "Собранный exe говорит «$built», ожидалось «archikond $Version»" }

Copy-Item (Join-Path $root "deploy\windows\*") $stage
if ($ConsoleDir) {
  $snapin = Join-Path $ConsoleDir "ArchikonSnapin.dll"
  if (-not (Test-Path $snapin)) { throw "в $ConsoleDir нет ArchikonSnapin.dll — оснастка не попадёт в поставку" }
  New-Item -ItemType Directory -Force -Path (Join-Path $stage "console") | Out-Null
  Copy-Item $snapin (Join-Path $stage "console\ArchikonSnapin.dll") -Force
  # Трей лежит либо рядом с DLL, либо уровнем выше (так его кладёт артефакт CI).
  $tray = Join-Path $ConsoleDir "archikon-tray.exe"
  if (-not (Test-Path $tray)) { $tray = Join-Path (Split-Path $ConsoleDir -Parent) "archikon-tray.exe" }
  if (Test-Path $tray) {
    Copy-Item $tray (Join-Path $stage "archikon-tray.exe") -Force
    Write-Host "+ трей в поставке ($((Get-Item $tray).Length) байт)"
  }
  $smoke = Join-Path $ConsoleDir "ArchikonSnapinSmoke.exe"
  if (Test-Path $smoke) { Copy-Item $smoke (Join-Path $stage "console\ArchikonSnapinSmoke.exe") -Force }
  Write-Host "+ оснастка MMC в поставке ($((Get-Item $snapin).Length) байт)"
}
Remove-Item $zip -ErrorAction SilentlyContinue
Compress-Archive -Path (Join-Path $stage "*") -DestinationPath $zip
$hash = (Get-FileHash $zip -Algorithm SHA256).Hash.ToLower()
Set-Content -Path (Join-Path $dist "SHA256SUMS") -Value "$hash  archikon-windows-amd64.zip" -Encoding ASCII
# Скриншоты для страницы продукта лежат в deploy\site\screens и публикуются рядом с архивом.
$screensSrc = Join-Path $root "deploy\site\screens"
if (Test-Path $screensSrc) {
  $screensDst = Join-Path $dist "screens"
  New-Item -ItemType Directory -Force -Path $screensDst | Out-Null
  Copy-Item (Join-Path $screensSrc "*") $screensDst -Force
  Write-Host "+ скриншоты: $screensDst"
}
Write-Host "+ $zip"
Write-Host "+ SHA256 $hash"

# latest.json — манифест канала обновлений (docs/distribution.md §3): по нему
# служба заказчика узнаёт о выпуске, а человек скачивает архив. Ссылки
# абсолютные, sha256 обязателен — манифест без него служба не примет.
$manifest = [ordered]@{
  version   = $Version
  published = (Get-Date).ToUniversalTime().ToString("yyyy-MM-ddTHH:mm:ssZ")
  notes     = if ($Notes) { $Notes.Trim() } else { "Выпуск $Version" }
  assets    = @(
    [ordered]@{
      name   = "archikon-windows-amd64.zip"
      url    = "archikon-windows-amd64.zip"
      sha256 = $hash
      size   = (Get-Item $zip).Length
    }
  )
}
if ($SetupExe) {
  if (-not (Test-Path $SetupExe)) { throw "Установщик не найден: $SetupExe" }
  $setupName = Split-Path $SetupExe -Leaf
  Copy-Item $SetupExe (Join-Path $dist $setupName) -Force
  $setupHash = (Get-FileHash (Join-Path $dist $setupName) -Algorithm SHA256).Hash.ToLower()
  $manifest.assets += [ordered]@{
    name   = $setupName
    url    = $setupName
    sha256 = $setupHash
    size   = (Get-Item (Join-Path $dist $setupName)).Length
  }
  Add-Content -Path (Join-Path $dist "SHA256SUMS") -Value "$setupHash  $setupName" -Encoding ASCII
  Write-Host "+ $setupName"
}

$manifestPath = Join-Path $dist "latest.json"
$manifest | ConvertTo-Json -Depth 5 | Set-Content -Path $manifestPath -Encoding UTF8
Write-Host "+ $manifestPath"
Write-Host "  канал: $($ChannelBase.TrimEnd('/'))/latest.json"

# index.html — страница загрузки (#21). Собирается из того же манифеста, поэтому
# версия, дата, суммы и заметки не расходятся с тем, что увидит служба.
$assetsRows = ($manifest.assets | ForEach-Object {
  $sizeMb = [math]::Round($_.size / 1MB, 1)
  "<tr><td><a href=`"$($_.url)`">$($_.name)</a></td><td class=`"num`">$sizeMb МБ</td><td class=`"sha`">$($_.sha256)</td></tr>"
}) -join "`n"
$notesHtml = ($manifest.notes -split "`n" | ForEach-Object { "<p>$_</p>" }) -join "`n"
$published = [datetime]::Parse($manifest.published).ToLocalTime().ToString("d MMMM yyyy, HH:mm")
$setupAsset = $manifest.assets | Where-Object { $_.name -like "*.exe" } | Select-Object -First 1
$zipAsset   = $manifest.assets | Where-Object { $_.name -like "*.zip" } | Select-Object -First 1
$mainButton = if ($setupAsset) {
  "<a class=`"btn primary`" href=`"$($setupAsset.url)`">Скачать установщик<small>ArchikonSetup $Version · $([math]::Round($setupAsset.size/1MB,0)) МБ</small></a>"
} else {
  "<a class=`"btn primary`" href=`"$($zipAsset.url)`">Скачать архив<small>archikon-windows-amd64.zip</small></a>"
}
$zipButton = if ($setupAsset -and $zipAsset) {
  "<a class=`"btn`" href=`"$($zipAsset.url)`">Архив для тихой установки<small>install.cmd, archikon.ps1, update.cmd</small></a>"
} else { "" }

$html = @"
<!DOCTYPE html>
<html lang="ru"><head><meta charset="utf-8">
<meta name="viewport" content="width=device-width, initial-scale=1">
<title>Архикон — резервное копирование баз 1С для Windows</title>
<meta name="description" content="Архикон сам находит базы 1С, снимает копии, проверяет их восстановлением и хранит неизменяемые копии. Устанавливается на Windows заказчика, без облака и внешних сервисов.">
<meta property="og:title" content="Архикон — резервное копирование баз 1С">
<meta property="og:description" content="Копии 1С с проверкой восстановлением, неизменяемые копии (WORM), топология заказчика. Панель, консоль и оснастка MMC.">
<meta property="og:image" content="screens/console.png">
<style>
:root{--fg:#12161c;--muted:#5b6675;--line:#e3e7ee;--bg:#fff;--card:#f7f9fc;--accent:#0b6b3a}
*{box-sizing:border-box}
body{margin:0;background:var(--bg);color:var(--fg);font:16px/1.6 system-ui,-apple-system,"Segoe UI",Roboto,sans-serif}
main{max-width:52rem;margin:0 auto;padding:3rem 1.25rem 4rem}
h1{font-size:2rem;margin:0 0 .25rem}
h2{font-size:1.1rem;margin:2.5rem 0 .75rem;text-transform:uppercase;letter-spacing:.04em;color:var(--muted)}
p{margin:.4rem 0}
.ver{display:inline-block;background:var(--card);border:1px solid var(--line);border-radius:999px;padding:.15rem .7rem;font-size:.9rem;color:var(--muted)}
.lead{color:var(--muted);margin-top:.75rem}
.dl{display:flex;gap:.75rem;flex-wrap:wrap;margin:2rem 0 1rem}
.btn{display:block;flex:1 1 16rem;padding:.9rem 1.1rem;border:1px solid var(--line);border-radius:.7rem;text-decoration:none;color:inherit;background:var(--card)}
.btn.primary{background:var(--accent);color:#fff;border-color:var(--accent)}
.btn small{display:block;font-size:.8rem;opacity:.8;margin-top:.15rem}
.btn.primary::before{content:"↓ "}
table{width:100%;border-collapse:collapse;font-size:.9rem}
th,td{text-align:left;padding:.5rem .4rem;border-bottom:1px solid var(--line);vertical-align:top}
th{color:var(--muted);font-weight:600}
td.num{white-space:nowrap}
td.sha{font-family:ui-monospace,SFMono-Regular,Menlo,monospace;font-size:.78rem;word-break:break-all;color:var(--muted)}
ol{padding-left:1.3rem}
li{margin:.35rem 0}
.note{background:var(--card);border:1px solid var(--line);border-left:3px solid var(--accent);border-radius:.5rem;padding:.8rem 1rem;margin:1rem 0}
footer{margin-top:3rem;color:var(--muted);font-size:.85rem}
figure.shot{margin:1rem 0 0}
figure.shot img{width:100%;height:auto;border:1px solid var(--line);border-radius:.6rem;display:block}
figcaption{color:var(--muted);font-size:.85rem;margin-top:.5rem}
pre.code{background:var(--card);border:1px solid var(--line);border-radius:.6rem;padding:.9rem 1rem;overflow:auto;font-size:.82rem;line-height:1.5}
a{color:var(--accent)}
@media (prefers-color-scheme:dark){
  :root{--fg:#e9edf3;--muted:#98a3b3;--line:#2a3240;--bg:#12161c;--card:#1a2130;--accent:#3fb27f}
  .btn.primary{color:#0b1a12}
}
</style></head><body><main>
<h1>Архикон</h1>
<div><span class="ver">версия $Version</span> <span class="ver">$published</span></div>
<p class="lead">Резервное копирование баз 1С: само находит базы, снимает полные копии, проверяет их и восстанавливает.
Ставится у заказчика без внешних сервисов — нужны только Windows и права администратора.</p>

<div class="dl">$mainButton$zipButton</div>
<p style="font-size:.85rem;color:var(--muted)">Контрольные суммы ниже: сверьте их после скачивания (<code>certutil -hashfile archikon-windows-amd64.zip SHA256</code>).</p>

<h2>Что делает</h2>
<ul>
<li><b>Находит базы сам.</b> Локальные каталоги, шары кластера 1С, RAS — база появляется в списке
без ручного заведения. Координата базы — её идентичность, вручную не меняется.</li>
<li><b>Снимает согласованные копии.</b> Файловые базы — через VSS, базы SQL — штатным средством СУБД.
Расписание, окна, цепочки GFS: сколько держать дней, недель, месяцев.</li>
<li><b>Проверяет восстановлением.</b> Копия не считается сделанной, пока из неё не развернули базу
и не убедились, что она открывается.</li>
<li><b>Неизменяемые копии.</b> S3 с Object Lock (WORM): даже администратор Архикона не удалит копию
до истечения срока — защита от шифровальщиков.</li>
<li><b>Замечает тишину.</b> Нет копии дольше срока, копия не снялась, проверка ухудшилась — событие
и уведомление, а не надежда, что кто-то посмотрит.</li>
<li><b>Работает в топологии заказчика.</b> Машина Архикона, сервер приложений и СУБД могут быть
разными хостами. Облако, Vault и наш мониторинг не нужны.</li>
<li><b>Три лица — одна правда.</b> Панель в браузере, консоль <code>archikon</code> и оснастка MMC
читают один API: что видно в одном месте, то и в другом.</li>
</ul>

<h2>Как это выглядит</h2>
<figure class="shot"><img src="screens/console.png" alt="Оснастка MMC «Архикон»: дерево разделов и список баз">
<figcaption>Оснастка MMC: сводка, базы, точки, алерты и задачи — те же данные, что в панели и консоли.</figcaption></figure>

<pre class="code">C:\&gt; archikon status
Архикон 0.1.42, режим: работает
API: http://127.0.0.1:8787
Панель: 127.0.0.1:8787 (только с этой машины)
Баз под защитой: 27 из 27 найденных
Алертов, требующих внимания: 0

C:\&gt; archikon alerts -n 3
Важность  База            Что случилось            Когда
────────  ──────────────  ───────────────────────  ─────────
важно     buh_stimul      давно нет копии (206 ч)  8 дн назад</pre>

<h2>Что в этом выпуске</h2>
$notesHtml

<h2>Файлы</h2>
<table><thead><tr><th>Файл</th><th>Размер</th><th>SHA256</th></tr></thead><tbody>
$assetsRows
</tbody></table>

<h2>Документация</h2>
<ul>
<li><a href="https://github.com/iMironRU/archikon#readme">README</a> — что это и как устроено.</li>
<li><a href="https://github.com/iMironRU/archikon/blob/master/docs/install.md">Установка</a> — сценарии, учётная запись службы, тихая установка.</li>
<li><a href="https://github.com/iMironRU/archikon/blob/master/docs/cli.md">Консоль archikon</a> — команды, вывод, токен оператора.</li>
<li><a href="https://github.com/iMironRU/archikon/releases">Все выпуски</a> и <a href="https://github.com/iMironRU/archikon/issues">замечания</a>.</li>
</ul>

<h2>Что нужно на машине</h2>
<ul>
<li>Windows Server 2016 или новее, либо Windows 10/11.</li>
<li>Права администратора: установка службы, VSS для файловых баз, доступ к папкам состояния.</li>
<li>Учётная запись для службы. Мастер спросит, как установщик сервера 1С: создать локальную,
указать существующую или работать от системы.</li>
<li>Место под копии: бакет S3, сетевая папка или диск — по выбору на шаге «куда складывать».</li>
</ul>

<h2>Три шага после установки</h2>
<ol>
<li>Открыть <code>http://127.0.0.1:8787</code> и задать фразу шифрования — без неё копии не расшифровать,
поэтому запишите её отдельно от машины.</li>
<li>Сказать, где искать базы: локальные каталоги, шары кластера 1С или RAS.</li>
<li>Принять базы под защиту одной пачкой и назначить расписание.</li>
</ol>

<div class="note"><b>Обновление.</b> Служба раз в сутки читает манифест канала и сообщает о новом выпуске.
Скачивает и ставит человек — тихо подменённый exe антивирус справедливо считает подозрительным.
В закрытом контуре интернета нет: положите архив рядом и запустите
<code>update.cmd -ZipPath D:\archikon-windows-amd64.zip</code>.</div>

<footer>Манифест канала: <a href="latest.json">latest.json</a> · суммы: <a href="SHA256SUMS">SHA256SUMS</a> · <a href="https://github.com/iMironRU/archikon">исходный код</a> · imiron.ru</footer>
</main></body></html>
"@
$pagePath = Join-Path $dist "index.html"
Set-Content -Path $pagePath -Value $html -Encoding UTF8
Write-Host "+ $pagePath"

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
