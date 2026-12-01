<#
.SYNOPSIS
  Архикон — установка, обновление и удаление на Windows (design-doc v1.17).

.DESCRIPTION
  install    поставить службу Archikon: exe в Program Files, состояние в ProgramData
             (доступ только SYSTEM и администраторам), автозапуск и перезапуск при сбое.
             Фраза шифрования и первый токен оператора задаются в браузере при первом
             открытии — установщик их не спрашивает и нигде не хранит.
  update     обновить с канала обновлений (или из -ZipPath): копия exe и базы,
             замена, запуск, проверка версии; не поднялось — откат exe и базы.
  uninstall  снять службу и программу; данные остаются, если не указан -RemoveData.
  status     что установлено и отвечает ли служба.
  download   скачать свежий релиз с GitHub в текущую папку (без установки и без прав
             администратора) — например, чтобы перенести на машину без доступа к GitHub.

  Без команды: если Архикон не установлен — install, иначе update.

.EXAMPLE
  .\archikon.ps1 install
  .\archikon.ps1 install -Access lan -ScanDirs "D:\Bases;E:\1C"
  .\archikon.ps1 update
  .\archikon.ps1 update -ZipPath .\archikon-windows-amd64.zip
  .\archikon.ps1 uninstall -RemoveData
#>
[CmdletBinding()]
param(
  [Parameter(Position = 0)]
  [ValidateSet("install", "repair", "update", "uninstall", "status", "download", "account", "")]
  [string]$Action = "",
  # local — интерфейс только с этой машины; lan — из локальной сети (правило брандмауэра).
  [ValidateSet("local", "lan", "")]
  [string]$Access = "",
  # Кому открыть панель при -Access lan: адреса или подсети через «;». Пусто — любому,
  # кого пустит брандмауэр.
  [string]$Allow = "",
  [int]$Port = 8787,
  # Каталоги с файловыми базами 1С через «;» — для сканера.
  [string]$ScanDirs = "",
  # Не искать базы в реестре кластера 1С, даже если сервер 1С найден.
  [switch]$NoSrvinfo,
  # Обновить из этого архива, а не с GitHub.
  [string]$ZipPath = "",
  # Конкретная версия релиза (например 0.1.0); пусто — последняя.
  [string]$Version = "",
  # Токен GitHub с правом чтения репозитория (он приватный).
  [string]$ChannelUrl = "https://dl.ubitek.ru/archikon/latest.json",
  # Запомнить токен GitHub для следующих обновлений (под DPAPI машины).
  # Переустановить ту же версию.
  [switch]$Force,
  # При удалении стереть и данные (ключи, состояние, журналы).
  [switch]$RemoveData,
  # Учётка службы: имя локальной или DOMAIN\имя. Пусто — LocalSystem.
  [Alias("Name")]
  [string]$ServiceAccount = "",
  # Пароль учётки службы. Пусто и вместе с -CreateAccount — пароль генерируется.
  [Alias("Password")]
  [string]$ServicePassword = "",
  # Создать локальную учётку, если её нет.
  [switch]$CreateAccount,
  # Ставить службу от LocalSystem явно (сетевые базы работать не будут).
  [switch]$LocalSystem,
  # Не добавлять учётку в группу администраторов (команда account на хосте СУБД).
  [switch]$NoAdmin,
  # Переустановить заново (сменить учётку/каталоги), а не обновить поверх.
  [switch]$Reconfigure,
  # Не задавать вопросов: значения по умолчанию.
  [switch]$Yes,
  # Служебный: запущен повторно с правами администратора.
  [switch]$Elevated
)

$ErrorActionPreference = "Stop"
Set-StrictMode -Version 1

$ServiceName = "Archikon"
$DisplayName = "Архикон"
$AssetName = "archikon-windows-amd64.zip"
$InstallDir = Join-Path $env:ProgramFiles "Archikon"
$StateRoot = Join-Path $env:ProgramData "Archikon"
$DataDir = Join-Path $StateRoot "data"
$BackupDir = Join-Path $StateRoot "backups"
$ConfigFile = Join-Path $StateRoot "install.json"
$ExePath = Join-Path $InstallDir "archikond.exe"
$ShortcutPath = Join-Path $env:ProgramData "Microsoft\Windows\Start Menu\Programs\Архикон.url"
$PackageFiles = @("archikond.exe", "archikon-1cdinfo.exe", "archikon.ps1", "install.cmd", "update.cmd", "uninstall.cmd", "README.txt")
# archikon-1cdinfo.exe — помощник чтения конфигурации файловых баз (LGPL-3).
# Лежит рядом со службой; без него Архикон работает, но не показывает
# конфигурацию. Отдельный процесс: его падение не роняет службу.

# ── Вывод ────────────────────────────────────────────────────────────────────

function Say([string]$text) { Write-Host $text }
function Step([string]$text) { Write-Host ("» " + $text) -ForegroundColor Cyan }
function Ok([string]$text) { Write-Host ("+ " + $text) -ForegroundColor Green }
function Warn([string]$text) { Write-Host ("! " + $text) -ForegroundColor Yellow }
function Fail([string]$text) { throw $text }

function Finish([int]$code) {
  # Окно, открытое повышением прав, не должно закрыться раньше, чем прочитают итог.
  if ($Elevated) { [void](Read-Host "Нажмите Enter, чтобы закрыть окно") }
  exit $code
}

# ── Права администратора ─────────────────────────────────────────────────────

function Test-Admin {
  $id = [Security.Principal.WindowsIdentity]::GetCurrent()
  return ([Security.Principal.WindowsPrincipal]$id).IsInRole([Security.Principal.WindowsBuiltInRole]::Administrator)
}

# Ensure-Admin перезапускает скрипт с повышением прав (UAC) с теми же параметрами.
function Ensure-Admin {
  if (Test-Admin) { return }
  if ($Action -eq "status" -or $Action -eq "download") { return }
  Step "Нужны права администратора — Windows спросит разрешение"
  $argList = @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", ('"' + $PSCommandPath + '"'))
  if ($Action) { $argList += $Action }
  foreach ($kv in $PSBoundParameters.GetEnumerator()) {
    if ($kv.Key -eq "Action") { continue }
    if ($kv.Value -is [System.Management.Automation.SwitchParameter]) {
      if ($kv.Value.IsPresent) { $argList += ("-" + $kv.Key) }
    } else {
      $argList += ("-" + $kv.Key)
      $argList += ('"' + [string]$kv.Value + '"')
    }
  }
  $argList += "-Elevated"
  $proc = Start-Process -FilePath "powershell.exe" -ArgumentList $argList -Verb RunAs -PassThru -Wait
  exit $proc.ExitCode
}

# ── Установленное ────────────────────────────────────────────────────────────

function Get-ArchikonService { return Get-Service -Name $ServiceName -ErrorAction SilentlyContinue }

function Read-Config {
  if (Test-Path $ConfigFile) { return Get-Content $ConfigFile -Raw -Encoding UTF8 | ConvertFrom-Json }
  return $null
}

function Write-Config($cfg) {
  $cfg | ConvertTo-Json | Set-Content -Path $ConfigFile -Encoding UTF8
}

# Get-ExeVersion — «archikond 0.1.0» → «0.1.0».
function Get-ExeVersion([string]$exe) {
  if (-not (Test-Path $exe)) { return "" }
  $out = & $exe -version 2>$null
  if ($out -match "archikond\s+(\S+)") { return $Matches[1] }
  return ""
}

# Wait-Api ждёт ответа /state; с $expect — именно этой версии.
function Wait-Api([int]$port, [string]$expect, [int]$seconds = 90) {
  $deadline = (Get-Date).AddSeconds($seconds)
  while ((Get-Date) -lt $deadline) {
    try {
      $st = Invoke-RestMethod -Uri ("http://127.0.0.1:{0}/api/v1/state" -f $port) -TimeoutSec 5
      if (-not $expect -or $st.version -eq $expect) { return $st }
    } catch { }
    Start-Sleep -Seconds 2
  }
  return $null
}

function Stop-ArchikonService {
  $svc = Get-ArchikonService
  if (-not $svc -or $svc.Status -eq "Stopped") { return }
  Step "Останавливаю службу (идущая копия закроется штатно)"
  Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
  try {
    $svc.WaitForStatus("Stopped", [TimeSpan]::FromMinutes(3))
  } catch {
    Fail "Служба не остановилась за 3 минуты. Обновление прервано, ничего не менялось."
  }
}

function Show-LogTail {
  $log = Join-Path $DataDir "archikond.log"
  if (Test-Path $log) {
    Say "Последние строки журнала ($log):"
    Get-Content $log -Tail 15 -Encoding UTF8 | ForEach-Object { Say ("  " + $_) }
  }
}

# ── Пакет: рядом со скриптом, из файла или с канала обновлений ───────────────

function Enable-Tls12 {
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
}

# Get-ChannelPackage — архив релиза с канала обновлений (docs/distribution.md §3).
# Манифест latest.json несёт версию, ссылки и sha256 каждого файла: сумму берём
# из манифеста, поэтому подменённый по дороге архив не установится. Наш GitHub
# тут больше не нужен — у заказчика не будет ни токена, ни доступа к репозиторию.
function Get-ChannelPackage([string]$tmp) {
  if (-not $ChannelUrl) { Fail "Канал обновлений не задан: укажите -ChannelUrl, а в закрытом контуре обновитесь из файла (-ZipPath)." }
  Enable-Tls12
  Step "Читаю канал обновлений"
  try {
    $manifest = Invoke-RestMethod -Uri $ChannelUrl -ErrorAction Stop
  } catch {
    Fail ("Канал недоступен ({0}). Обновление из файла: update.cmd -ZipPath <архив>" -f $_.Exception.Message)
  }
  if (-not $manifest.version) { Fail "Манифест канала без версии — такую поставку не принимаю." }
  if ($Version -and ($manifest.version -ne $Version)) { Fail "В канале версия $($manifest.version), запрошена $Version" }
  $asset = $manifest.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
  if (-not $asset) { Fail "В выпуске $($manifest.version) нет $AssetName" }
  if (-not $asset.sha256) { Fail "В манифесте нет sha256 для $AssetName — такую поставку не принимаю." }
  # Ссылки в манифесте относительные: зеркало канала копируется одним каталогом
  # и работает без правки манифеста, а закрытый контур может раздать его у себя.
  $assetUrl = $asset.url
  if (-not [Uri]::IsWellFormedUriString($assetUrl, [UriKind]::Absolute)) {
    if (-not [Uri]::IsWellFormedUriString($ChannelUrl, [UriKind]::Absolute)) { Fail "Ссылка в манифесте относительная, а адрес канала — нет." }
    $assetUrl = ([Uri]::new([Uri]::new($ChannelUrl), $assetUrl)).AbsoluteUri
  }
  $zipPath = Join-Path $tmp $AssetName
  Step "Скачиваю $($manifest.version)"
  try { (New-Object Net.WebClient).DownloadFile($assetUrl, $zipPath) } catch { Fail ("Не удалось скачать {0}: {1}" -f $assetUrl, $_.Exception.Message) }
  $want = $asset.sha256.ToLower()
  $got = (Get-FileHash $zipPath -Algorithm SHA256).Hash.ToLower()
  if ($want -ne $got) { Fail "Контрольная сумма архива не совпала — архив повреждён или подменён." }
  Ok "Архив проверен (SHA256 из манифеста канала)"
  return $zipPath
}

# Get-Package — каталог с файлами пакета: рядом со скриптом, из -ZipPath или с GitHub.
function Get-Package([bool]$preferLocal) {
  $tmp = Join-Path $env:TEMP ("archikon-" + [guid]::NewGuid().ToString("N"))
  New-Item -ItemType Directory -Path $tmp | Out-Null
  $zip = $ZipPath
  if (-not $zip -and $preferLocal -and (Test-Path (Join-Path $PSScriptRoot "archikond.exe"))) {
    return $PSScriptRoot
  }
  if (-not $zip) { $zip = Get-ChannelPackage $tmp }
  if (-not (Test-Path $zip)) { Fail "Архив не найден: $zip" }
  $dir = Join-Path $tmp "package"
  Expand-Archive -Path $zip -DestinationPath $dir -Force
  Get-ChildItem $dir | Unblock-File
  if (-not (Test-Path (Join-Path $dir "archikond.exe"))) { Fail "В архиве нет archikond.exe" }
  return $dir
}

function Copy-Package([string]$from) {
  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  # Копируем всё, что пришло в архиве, а не только $PackageFiles: список
  # файлов может расшириться в новом выпуске, а обновление запускает СТАРЫЙ,
  # уже установленный archikon.ps1 — его список об этом ещё не знает. Так при
  # 0.1.3 → 0.1.4 не скопировался помощник archikon-1cdinfo.exe: exe обновился,
  # а конфигурация баз перестала читаться — без единой ошибки в журнале.
  # В архиве лежат только файлы продукта, поэтому лишнего здесь не окажется.
  Get-ChildItem -Path $from -File -Recurse | ForEach-Object {
    $relative = $_.FullName.Substring($from.Length).TrimStart("\")
    $dst = Join-Path $InstallDir $relative
    if ($_.FullName -eq $dst) { return }
    $dir = Split-Path $dst -Parent
    if (-not (Test-Path $dir)) { New-Item -ItemType Directory -Force -Path $dir | Out-Null }
    try {
      Copy-Item $_.FullName $dst -Force -ErrorAction Stop
    } catch {
      # Оснастку держит открытая консоль MMC. Это не повод откатывать службу:
      # служба от DLL не зависит, а файл подменится после закрытия консоли.
      if ($relative -like "console*") {
        Warn ("Не удалось обновить " + $relative + ": файл занят (открыта консоль MMC). Закройте консоль и повторите: archikon.ps1 update -Force")
      } else {
        throw
      }
    }
  }
}

# ── Учётная запись службы ────────────────────────────────────────────────────
#
# Как установщик сервера 1С: он спрашивает, от кого будет работать служба
# агента, и выдаёт этой учётке права. Так же и здесь — потому что под
# LocalSystem служба ходит в сеть от имени компьютера (HOST$), и шары SQL-хоста
# (srvinfo, ArchikonStage) не открываются: сетевой SQL просто не подключится.
# Любая другая учётка требует трёх вещей, и все три обязательны:
#   * право «вход в качестве службы» — иначе logon failure при старте;
#   * группа администраторов — VSS без неё отказывает файловым базам;
#   * права на каталог состояния — иначе демон не поднимается за 30 с.

function Get-AccountSid([string]$name) {
  $account = $name
  if ($name -notmatch "\\") { $account = "$env:COMPUTERNAME\$name" }
  try {
    return (New-Object System.Security.Principal.NTAccount($account)).Translate(
      [System.Security.Principal.SecurityIdentifier]).Value
  } catch { Fail "Учётная запись $name не найдена на этой машине" }
}

function Test-LocalAccount([string]$name) {
  return [bool](Get-LocalUser -Name $name -ErrorAction SilentlyContinue)
}

# New-RandomPassword: без кавычек, пробелов и обратных слэшей — такой пароль
# безопасно передать службе и записать в файл.
function New-RandomPassword {
  $alphabet = "abcdefghijkmnopqrstuvwxyzABCDEFGHJKLMNPQRSTUVWXYZ23456789-_."
  $bytes = New-Object byte[] 24
  [System.Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
  return (-join ($bytes | ForEach-Object { $alphabet[$_ % $alphabet.Length] }))
}

function New-ServiceAccount([string]$name, [string]$password) {
  if (Test-LocalAccount $name) {
    Warn "Локальная учётка $name уже есть — пароль не меняю"
    return
  }
  $secure = ConvertTo-SecureString $password -AsPlainText -Force
  New-LocalUser -Name $name -Password $secure -PasswordNeverExpires -UserMayNotChangePassword `
    -Description "Архикон: служба резервного копирования баз 1С" | Out-Null
  Ok "Создана локальная учётка $name"
}

# Grant-SeServiceLogonRight — через локальную политику безопасности: другого
# способа выдать SeServiceLogonRight без домена нет.
function Grant-SeServiceLogonRight([string]$name) {
  $sid = "*" + (Get-AccountSid $name)
  $tmp = Join-Path $env:TEMP ("archikon-rights-" + [guid]::NewGuid().ToString("N"))
  New-Item -ItemType Directory -Path $tmp | Out-Null
  $inf = Join-Path $tmp "sec.inf"
  $db = Join-Path $tmp "sec.sdb"
  try {
    & secedit /export /cfg $inf /quiet | Out-Null
    $lines = Get-Content -Path $inf -Encoding Unicode
    $found = $false
    $lines = @($lines | ForEach-Object {
      if ($_ -match "^SeServiceLogonRight\s*=") {
        $script:found = $true
        if ($_ -notmatch [regex]::Escape($sid)) { $_ + "," + $sid } else { $_ }
      } else { $_ }
    })
    if (-not $script:found) { $lines += "SeServiceLogonRight = $sid" }
    Set-Content -Path $inf -Value $lines -Encoding Unicode
    & secedit /import /cfg $inf /db $db /quiet | Out-Null
    & secedit /configure /db $db /cfg $inf /areas USER_RIGHTS /quiet | Out-Null
    Ok "Право «вход в качестве службы» выдано: $name"
  } finally {
    Remove-Item -Recurse -Force $tmp -ErrorAction SilentlyContinue
  }
}

function Add-ServiceAccountToAdmins([string]$name) {
  # По SID: локализованное имя группы («Администраторы») через имя не находится.
  # Повторный вызов — не ошибка: «Исправить и обновить» зовёт это же.
  $sid = Get-AccountSid $name
  $already = @(Get-LocalGroupMember -SID S-1-5-32-544 | Where-Object { $_.SID.Value -eq $sid })
  if ($already.Count -gt 0) {
    Ok "$name уже в группе администраторов"
    return
  }
  $member = $name
  if ($name -notmatch "\\") { $member = "$env:COMPUTERNAME\$name" }
  Add-LocalGroupMember -SID S-1-5-32-544 -Member $member -ErrorAction Stop
  Ok "$name — в группе администраторов (без этого VSS откажет файловым базам)"
}

# Resolve-ServiceIdentity — от чьего имени пойдёт служба.
function Resolve-ServiceIdentity {
  if ($LocalSystem -or -not $ServiceAccount) {
    if (-not $LocalSystem -and -not $Yes) {
      Say ""
      Say "От чьего имени работать службе?"
      Say "  1 — создать локальную учётку archkon (нужно, если базы берутся по сети)"
      Say "  2 — указать существующую учётку"
      Say "  3 — LocalSystem (только локальные базы: в сеть от имени компьютера)"
      $answer = Read-Host "Выбор [1]"
      switch ($answer) {
        "2" {
          $name = Read-Host "Учётка (локальная или DOMAIN\имя)"
          $secure = Read-Host "Пароль" -AsSecureString
          $script:ServiceAccount = $name
          $script:ServicePassword = [Runtime.InteropServices.Marshal]::PtrToStringAuto(
            [Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure))
        }
        "3" { $script:LocalSystem = $true }
        default { $script:CreateAccount = $true; $script:ServiceAccount = "archkon" }
      }
    }
    if ($LocalSystem -or -not $ServiceAccount) {
      return @{ Mode = "LocalSystem"; User = "LocalSystem"; Password = "" }
    }
  }

  $name = $ServiceAccount.Trim()
  $password = $ServicePassword
  if ($CreateAccount) {
    if (Test-LocalAccount $name) {
      # Учётка уже есть — у неё свой пароль, генерацию не делаем (она дала бы
      # службе чужой пароль, см. 18.11.2026). Требуем явный.
      if (-not $password) {
        Fail "Локальная учётка $name уже существует. Укажите её пароль: -ServicePassword <пароль> (или -LocalSystem, если сетевые базы не нужны)."
      }
      Warn "Учётка $name уже есть — пароль не меняю, служба пойдёт под заданным"
    } elseif (-not $password) {
      $password = New-RandomPassword
      Warn "Пароль учётки сгенерирован: $password"
      Warn "Запишите этот пароль: он больше не покажется. В рабочей группе такую же учётку с ТЕМ ЖЕ паролем надо завести на хосте СУБД."
    }
    New-ServiceAccount $name $password
  } elseif ($name -notmatch "\\" -and -not (Test-LocalAccount $name)) {
    Fail "Локальной учётки $name нет. Добавьте -CreateAccount, чтобы создать, или укажите DOMAIN\имя"
  }
  if (-not $password) { Fail "Для учётки $name нужен пароль: -ServicePassword" }
  return @{ Mode = "Account"; User = $name; Password = $password }
}

# Install-ServiceAccount — только учётка, без установки службы: эту же команду
# запускают на хосте СУБД, чтобы имя и пароль совпали (в рабочей группе SMB
# аутентифицирует по ним, домена нет).
function Install-ServiceAccount {
  if (-not $ServiceAccount) { Fail "Укажите имя учётки: -ServiceAccount archkon" }
  $password = $ServicePassword
  if (-not $password) { $password = New-RandomPassword; Warn "Пароль сгенерирован: $password" }
  New-ServiceAccount $ServiceAccount $password
  if (-not $NoAdmin) { Add-ServiceAccountToAdmins $ServiceAccount }
  Say ""
  Ok "Учётка готова. Дальше:"
  Say "  • на хосте СУБД заведите такую же учётку с тем же паролем:"
  Say "      archikon.ps1 account -ServiceAccount $ServiceAccount -NoAdmin"
  Say "  • поставьте службу от неё:"
  Say "      archikon.ps1 install -ServiceAccount $ServiceAccount -ServicePassword <пароль> -Yes"
}

# ── Установка ────────────────────────────────────────────────────────────────

function Test-PortFree([int]$port) {
  $l = New-Object Net.Sockets.TcpListener([Net.IPAddress]::Any, $port)
  try { $l.Start(); $l.Stop(); return $true } catch { return $false }
}

# Find-OneCServer — есть ли на машине агент сервера 1С (ragent): тогда базы
# ищутся в реестре кластера (srvinfo).
function Find-OneCServer {
  $svc = Get-CimInstance Win32_Service -ErrorAction SilentlyContinue | Where-Object { $_.PathName -match "ragent" } | Select-Object -First 1
  return [bool]$svc
}

function Protect-StateDir([string]$account) {
  # Только SYSTEM (S-1-5-18), администраторы (S-1-5-32-544) и учётка службы:
  # здесь ключи и состояние. SID-ы — чтобы не зависеть от языка Windows;
  # учётку службы добавляем по SID, иначе после перезапуска демон не прочитает
  # своё состояние и SCM покажет 7000/7009.
  & icacls $StateRoot /inheritance:r /grant:r "*S-1-5-18:(OI)(CI)F" "*S-1-5-32-544:(OI)(CI)F" | Out-Null
  if ($LASTEXITCODE -ne 0) { Warn "Права на $StateRoot не ограничены (icacls вернул $LASTEXITCODE)" }
  if ($account) {
    $sid = "*" + (Get-AccountSid $account)
    & icacls $StateRoot /grant "${sid}:(OI)(CI)F" /T | Out-Null
    if ($LASTEXITCODE -ne 0) { Warn "Права на $StateRoot для $account не выданы (icacls вернул $LASTEXITCODE)" }
  }
}

function Set-ServiceEnvironment([string[]]$vars) {
  $key = "HKLM:\SYSTEM\CurrentControlSet\Services\$ServiceName"
  if ($vars.Count -gt 0) {
    New-ItemProperty -Path $key -Name "Environment" -PropertyType MultiString -Value $vars -Force | Out-Null
  } else {
    Remove-ItemProperty -Path $key -Name "Environment" -ErrorAction SilentlyContinue
  }
}

function Register-Snapin {
  # Оснастка MMC «Архикон — консоль» (issue #39): регистрируем DLL и ставим ярлык
  # в меню Пуск. Вызывается из установки, починки и обновления: при обновлении
  # со старой версии оснастки в каталоге ещё нет.
  #
  # .msc сами не пишем: файл консоли MMC — это XML с бинарными блоками, и
  # собранный руками он открывается пустым. Готовый файл лежит в поставке
  # (Archikon.msc) и сделан самой MMC.
  # Каталог установки в реестре: по нему оснастка находит archikon.exe, даже
  # если DLL лежит отдельно от консоли.
  New-Item -Path "HKLM:\SOFTWARE\Archikon" -Force | Out-Null
  New-ItemProperty -Path "HKLM:\SOFTWARE\Archikon" -Name "InstallDir" -Value $InstallDir -PropertyType String -Force | Out-Null
  New-ItemProperty -Path "HKLM:\SOFTWARE\Archikon" -Name "Version" -Value (Get-ExeVersion $ExePath) -PropertyType String -Force | Out-Null

  $snapin = Join-Path $InstallDir "console\ArchikonSnapin.dll"
  if (-not (Test-Path $snapin)) { return }
  & regsvr32.exe /s "$snapin"
  if ($LASTEXITCODE -ne 0) {
    Warn "Оснастка не зарегистрирована (regsvr32 вернул $LASTEXITCODE): продукт работает и без неё"
    return
  }
  Ok "Оснастка MMC зарегистрирована"

  # Ярлыки — одной папкой «Архикон» в меню «Пуск» (как у Эмулкона). Готового
  # .msc может не оказаться: файл консоли MMC — XML с бинарными блоками, и
  # собранный не самой MMC она отвергает («не может открыть файл»). Тогда пункт
  # консоли не создаётся, оснастка добавляется вручную.
  Register-ControlPanel
  Register-StartMenu
}

function Register-StartMenu {
  # Папка «Архикон» в меню «Пуск» — как «Эмулкон»: консоль, значок состояния,
  # панель управления, проверка работы, обновление, README.
  #
  # Корень меню «Пуск» общий (CommonPrograms), а не пользовательский: продукт
  # ставят для всех, и «Пуск» должен выглядеть одинаково у любого, кто войдёт.
  $menu = Join-Path ([Environment]::GetFolderPath("CommonPrograms")) "Архикон"
  New-Item -ItemType Directory -Path $menu -Force | Out-Null
  $shell = New-Object -ComObject WScript.Shell
  $tray = Join-Path $InstallDir "archikon-tray.exe"
  $msc = Join-Path $InstallDir "Archikon.msc"
  $make = {
    param($path, $target, $args, $desc)
    $link = $shell.CreateShortcut($path)
    $link.TargetPath = $target
    if ($args) { $link.Arguments = $args }
    $link.Description = $desc
    if (Test-Path $tray) { $link.IconLocation = "$tray,0" }
    $link.Save()
  }
  try {
    if (Test-Path $msc) {
      & $make (Join-Path $menu "Архикон — консоль.lnk") "$env:SystemRoot\System32\mmc.exe" ("`"$msc`"") "Консоль управления: базы, точки, алерты, задачи (MMC)"
    }
    if (Test-Path $tray) {
      & $make (Join-Path $menu "Архикон — значок состояния.lnk") $tray "" "Значок Архикона в области уведомлений: состояние копий"
    }
    # Веб-панель — .url: адрес разрешает браузер, а не наш exe (иначе ярлык
    # открывает бинарь с аргументом-адресом и падает).
    $panelPort = if ($Port) { $Port } else { 8787 }
    $url = '[InternetShortcut]' + "`r`n" + "URL=http://127.0.0.1:$panelPort/"
    [IO.File]::WriteAllText((Join-Path $menu "Архикон — панель управления.url"), $url)
    # Проверка работы: doctor в своём окне, чтобы человек прочитал вывод.
    $exe = Join-Path $InstallDir "archikon.exe"
    if (Test-Path $exe) {
      & $make (Join-Path $menu "Архикон — проверка работы.lnk") "$env:SystemRoot\System32\cmd.exe" ("/k `"`"$exe`" doctor`"") "Проверить службу, хранилища и алерты (нужен вход: archikon login)"
      & $make (Join-Path $menu "Архикон — обновить.lnk") "$env:SystemRoot\System32\cmd.exe" ("/k `"`"$InstallDir\update.cmd`"`"") "Обновить Архикон с канала обновлений"
    }
    $readme = Join-Path $InstallDir "README.txt"
    if (Test-Path $readme) {
      & $make (Join-Path $menu "Архикон — README.lnk") $readme "" "Что делает Архикон и как его настроить"
    }
    Ok "Меню «Пуск»: папка «Архикон» — консоль, значок, панель, проверка работы, обновление"
  } catch {
    Warn "Папка «Архикон» в меню «Пуск» создана не полностью: $($_.Exception.Message)"
  }
  # Ярлык прежних версий лежал прямо в корне меню — убираем, чтобы не было двух.
  $legacy = Join-Path ([Environment]::GetFolderPath("Programs")) "Архикон — консоль.lnk"
  if (Test-Path $legacy) { Remove-Item $legacy -Force -ErrorAction SilentlyContinue }
}

function Register-ControlPanel {
  # Элемент «Панель управления» → консоль управления (как у Эмулкона).
  #
  # Windows показывает в «Оборудование и звук» и «Программы» не файл .cpl, а
  # элемент пространства имён: CLSID в Classes\CLSID с командой открытия плюс
  # ссылка на тот же CLSID в Explorer\ControlPanel\NameSpace. CLSID постоянный:
  # по нему Windows узнаёт элемент при обновлении — новый CLSID даёт второй
  # значок в панели вместо замены прежнего.
  $cpl = "{6F1C7A3E-2B4D-4E8A-9C51-8A2F4B0D7E31}"
  $msc = Join-Path $InstallDir "Archikon.msc"
  if (-not (Test-Path $msc)) { return }
  $icon = Join-Path $InstallDir "archikon-tray.exe"
  if (-not (Test-Path $icon)) { $icon = $ExePath }
  $command = "`"%SystemRoot%\System32\mmc.exe`" `"$msc`""
  $cls = "HKLM:\SOFTWARE\Classes\CLSID\$cpl"
  $ns = "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\ControlPanel\NameSpace\$cpl"
  try {
    New-Item -Path $cls -Force | Out-Null
    Set-Item -Path $cls -Value "Архикон"
    New-ItemProperty -Path $cls -Name "LocalizedString" -Value "Архикон" -PropertyType ExpandString -Force | Out-Null
    New-ItemProperty -Path $cls -Name "InfoTip" -Value "Резервное копирование баз 1С: состояние, копии, восстановление" -PropertyType ExpandString -Force | Out-Null
    New-ItemProperty -Path $cls -Name "System.ApplicationName" -Value "Imiron.Archikon" -PropertyType String -Force | Out-Null
    # 2 — «Оборудование и звук», 8 — «Программы» (те же категории, что у Эмулкона).
    New-ItemProperty -Path $cls -Name "System.ControlPanel.Category" -Value "2,8" -PropertyType String -Force | Out-Null
    New-Item -Path "$cls\DefaultIcon" -Force | Out-Null
    Set-Item -Path "$cls\DefaultIcon" -Value "$icon,0"
    New-Item -Path "$cls\Shell\Open\Command" -Force | Out-Null
    Set-Item -Path "$cls\Shell\Open\Command" -Value $command
    New-Item -Path $ns -Force | Out-Null
    Set-Item -Path $ns -Value "Архикон"
    Ok "Панель управления: элемент «Архикон» — открывает консоль"
  } catch {
    Warn "Элемент Панели управления не создан: $($_.Exception.Message)"
  }
}

function Register-Tray {
  # Трей «Архикон» — значок состояния рядом с часами (issue #39).
  #
  # Автозапуск — общий ключ HKLM\…\Run, а не ярлык в папке «Автозагрузка»:
  # папка принадлежит тому, кто ставил (при тихой установке это служебная
  # учётка), и обычный пользователь значка не получал вовсе — после
  # перезагрузки трей не появлялся, и это выглядело как «Архикон не работает».
  $tray = Join-Path $InstallDir "archikon-tray.exe"
  if (-not (Test-Path $tray)) { return }

  $run = "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run"
  try {
    New-ItemProperty -Path $run -Name "ArchikonTray" -Value "`"$tray`"" -PropertyType String -Force | Out-Null
    Ok "Трей «Архикон» — в автозапуске (для всех пользователей)"
  } catch {
    Warn "Автозапуск трея не записан: $($_.Exception.Message)"
  }

  # Ярлыки прежних версий убираем: иначе после входа поднимаются два трея.
  foreach ($dir in @([Environment]::GetFolderPath("Startup"),
                     (Join-Path $env:ProgramData "Microsoft\Windows\Start Menu\Programs\StartUp"))) {
    $legacy = Join-Path $dir "Архикон — значок состояния.lnk"
    if (Test-Path $legacy) { Remove-Item $legacy -Force -ErrorAction SilentlyContinue }
  }

  # Запускаем сразу, чтобы значок был виден без перезагрузки.
  if (-not (Get-Process archikon-tray -ErrorAction SilentlyContinue)) {
    Start-Process -FilePath $tray -WindowStyle Hidden
    # Ждём дольше, чем трей пытается добавить значок (10 попыток по 0,5 с): в
    # сеансе без панели задач он выйдет, и обещать «запущен» нельзя.
    Start-Sleep -Seconds 7
    if (Get-Process archikon-tray -ErrorAction SilentlyContinue) {
      Ok "Трей запущен: значок в области уведомлений"
    } else {
      Warn "Трей запустится при входе пользователя: автозапуск в реестре уже на месте"
    }
  }
}

function Stop-Tray {
  Get-Process archikon-tray -ErrorAction SilentlyContinue | Stop-Process -Force -ErrorAction SilentlyContinue
}

function Install-Archikon {
  if (Get-ArchikonService -and -not $Reconfigure) {
    Warn "Архикон уже установлен — обновляю"
    Update-Archikon
    return
  }
  if ($Reconfigure -and (Get-ArchikonService)) {
    Step "Смена настроек: останавливаю и снимаю прежнюю службу"
    Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
    & sc.exe delete $ServiceName | Out-Null
  }

  $access = $Access
  if (-not $access) {
    if ($Yes) { $access = "local" } else {
      Say ""
      Say "Откуда открывать панель Архикона?"
      Say "  1 — только с этой машины (по умолчанию, безопаснее)"
      Say "  2 — из локальной сети: со своего ноутбука или с телефона"
      Say "      Вход всё равно спросит passphrase и токен, но соединение идёт по HTTP."
      $answer = Read-Host "Выбор [1]"
      if ($answer -eq "2") {
        $access = "lan"
        Say ""
        Say "Кому именно открыть? Перечислите адреса или подсети через «;»."
        Say "  Например: 192.168.78.253;192.168.78.0/24"
        Say "  Пусто — любому в сети, кого пустит брандмауэр."
        $Allow = Read-Host "Адреса [любому]"
      } else { $access = "local" }
    }
  }
  if ($access -eq "lan" -and -not $Allow -and -not $Yes) {
    Say ""
    Say "Кому открыть панель? Адреса или подсети через «;», пусто — любому в сети."
    $Allow = Read-Host "Адреса [любому]"
  }
  $bind = "127.0.0.1"
  if ($access -eq "lan") { $bind = "0.0.0.0" }
  if (-not (Test-PortFree $Port)) { Fail "Порт $Port занят. Укажите другой: -Port 8788" }

  $identity = Resolve-ServiceIdentity
  if ($identity.Mode -eq "Account" -and $identity.User -notmatch "\\") {
    Add-ServiceAccountToAdmins $identity.User
    Grant-SeServiceLogonRight $identity.User
  } elseif ($identity.Mode -eq "Account") {
    Grant-SeServiceLogonRight $identity.User
  } elseif (-not $Yes) {
    Warn "Служба будет работать от LocalSystem: сетевые базы (шары srvinfo/ArchikonStage, SQL по сети) не откроются."
  }

  $pkg = Get-Package $true
  $newVersion = Get-ExeVersion (Join-Path $pkg "archikond.exe")
  Step "Ставлю Архикон $newVersion"

  New-Item -ItemType Directory -Force -Path $DataDir, $BackupDir | Out-Null
  if ($identity.Mode -eq "Account") { Protect-StateDir $identity.User } else { Protect-StateDir }
  Copy-Package $pkg
  Ok "Файлы — в $InstallDir, состояние — в $StateRoot"

  $bin = '"{0}" -data "{1}" -listen {2}:{3}' -f $ExePath, $DataDir, $bind, $Port
  $description = "Архикон — резервное копирование баз 1С. Интерфейс: http://127.0.0.1:$Port/"
  if ($identity.Mode -eq "Account") {
    # Учётку передаём службе сразу: смена её потом через sc.exe config требует
    # правки реестра и часто оставляет службу в «logon failure».
    $user = $identity.User
    if ($user -notmatch "\\") { $user = ".\" + $user }
    $secure = ConvertTo-SecureString $identity.Password -AsPlainText -Force
    $cred = New-Object System.Management.Automation.PSCredential($user, $secure)
    New-Service -Name $ServiceName -BinaryPathName $bin -DisplayName $DisplayName -StartupType Automatic `
      -Credential $cred -Description $description | Out-Null
    Ok ("Служба создана от учётки {0}" -f $identity.User)
  } else {
    New-Service -Name $ServiceName -BinaryPathName $bin -DisplayName $DisplayName -StartupType Automatic `
      -Description $description | Out-Null
    Ok "Служба создана от LocalSystem"
  }
  & sc.exe config $ServiceName start= delayed-auto | Out-Null
  & sc.exe failure $ServiceName reset= 86400 actions= restart/60000/restart/60000/restart/300000 | Out-Null
  & sc.exe failureflag $ServiceName 1 | Out-Null

  # Источники сканера — в переменных службы (секретов там нет).
  $vars = @()
  if (-not $NoSrvinfo -and (Find-OneCServer)) { $vars += "ARCHIKON_SCAN_SRVINFO=1"; Ok "Найден сервер 1С — базы кластера будут найдены сами" }
  if ($ScanDirs) { $vars += "ARCHIKON_SCAN_DIRS=$ScanDirs"; Ok "Файловые базы ищутся в: $ScanDirs" }
  if ($vars.Count -eq 0) { Warn "Где искать базы, не задано: сервер 1С не найден, -ScanDirs не указан. Добавить: .\archikon.ps1 install -ScanDirs ""D:\Bases"" после удаления, или правкой переменных службы." }
  Set-ServiceEnvironment $vars
  Ok "Служба $ServiceName создана: автозапуск, перезапуск при сбое"

  # Правило одно на продукт, с тем же именем, что пишет сама служба: иначе в
  # брандмауэре окажутся два правила, и выключение доступа из панели оставит
  # старое открытым.
  & netsh advfirewall firewall delete rule "name=Archikon panel" | Out-Null
  Remove-NetFirewallRule -Name "Archikon-$Port" -ErrorAction SilentlyContinue
  if ($access -eq "lan") {
    $remote = "any"
    if ($Allow) { $remote = ($Allow -split "[;,]\s*" | Where-Object { $_ }) -join "," }
    & netsh advfirewall firewall add rule "name=Archikon panel" "dir=in" "action=allow" `
      "protocol=TCP" "localport=$Port" "remoteip=$remote" "profile=any" | Out-Null
    if ($remote -eq "any") {
      Ok "Брандмауэр: панель открыта любому в сети (вход — passphrase и токен)"
    } else {
      Ok "Брандмауэр: панель открыта для $remote"
    }
  } else {
    Ok "Панель только с этой машины: правило брандмауэра не создано"
  }

  # Каталог установки в реестре: по нему оснастка MMC и сторонние средства
  # находят archikon.exe, даже если лежат в другом каталоге.
  $appKey = "HKLM:\SOFTWARE\Archikon"
  New-Item -Path $appKey -Force | Out-Null
  New-ItemProperty -Path $appKey -Name "InstallDir" -Value ($InstallDir.TrimEnd('\') + '\') -PropertyType String -Force | Out-Null
  New-ItemProperty -Path $appKey -Name "Version" -Value $Version -PropertyType String -Force | Out-Null

  # Каталог установки в реестре: по нему оснастка MMC и сторонние средства
  # находят archikon.exe, даже если лежат в другом каталоге.
  $appKey = "HKLM:\SOFTWARE\Archikon"
  New-Item -Path $appKey -Force | Out-Null
  New-ItemProperty -Path $appKey -Name "InstallDir" -Value $InstallDir -PropertyType String -Force | Out-Null
  New-ItemProperty -Path $appKey -Name "Version" -Value $Version -PropertyType String -Force | Out-Null

  Register-Snapin
  Register-Tray

  Set-Content -Path $ShortcutPath -Value @("[InternetShortcut]", "URL=http://127.0.0.1:$Port/") -Encoding ASCII
  Write-Config ([ordered]@{ port = $Port; access = $access; allow = $Allow; version = $newVersion; installed_at = (Get-Date).ToString("s") })

  Step "Запускаю службу"
  Start-Service -Name $ServiceName
  $st = Wait-Api $Port $newVersion 60
  if (-not $st) { Show-LogTail; Fail "Служба не ответила за минуту." }
  $actual = (Get-CimInstance Win32_Service -Filter "Name='$ServiceName'").StartName
  if ($identity.Mode -eq "Account" -and $actual -notmatch [regex]::Escape(($identity.User -split "\\")[-1])) {
    Warn "Служба работает от $actual, а не от $($identity.User) — проверьте права учётки"
  }
  Ok "Архикон $newVersion работает, режим $($st.mode)"

  Say ""
  Say "Дальше — в браузере: http://127.0.0.1:$Port/"
  Say "  «Новый экземпляр» → задайте фразу шифрования и сохраните токен оператора."
  Say "  Фраза нигде не хранится: после перезагрузки сервера Архикон попросит её снова."
  if ($access -eq "lan") {
    $ips = Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue | Where-Object { $_.IPAddress -notlike "127.*" -and $_.IPAddress -notlike "169.254.*" } | ForEach-Object { $_.IPAddress }
    foreach ($ip in $ips) { Say "  Из сети: http://${ip}:$Port/" }
  }
  Say "Обновить: $InstallDir\update.cmd · удалить: $InstallDir\uninstall.cmd"
  Start-Process "http://127.0.0.1:$Port/"
}

# ── Обновление ───────────────────────────────────────────────────────────────

function Update-Archikon {
  if (-not (Get-ArchikonService)) { Fail "Архикон не установлен. Установить: .\archikon.ps1 install" }
  $cfg = Read-Config
  $port = $Port
  if ($cfg -and $cfg.port) { $port = [int]$cfg.port }

  $oldVersion = Get-ExeVersion $ExePath
  # Запущен из распакованного архива — ставим его; из установленного
  # каталога (update.cmd там) — берём свежий релиз с GitHub.
  $fromPackage = (Test-Path (Join-Path $PSScriptRoot "archikond.exe")) -and ((Resolve-Path $PSScriptRoot).Path.TrimEnd("\") -ne $InstallDir.TrimEnd("\"))
  $pkg = Get-Package $fromPackage
  $newVersion = Get-ExeVersion (Join-Path $pkg "archikond.exe")
  if (-not $newVersion) { Fail "Не удалось узнать версию нового archikond.exe" }
  if ($oldVersion -eq $newVersion -and -not $Force) {
    Ok "Уже стоит последняя версия: $oldVersion"
    return
  }
  Step "Обновляю Архикон: $oldVersion → $newVersion"

  Stop-Tray
  Stop-ArchikonService
  $stamp = (Get-Date).ToString("yyyyMMdd-HHmmss")
  $backup = Join-Path $BackupDir ("{0}-{1}" -f $stamp, $oldVersion)
  New-Item -ItemType Directory -Force -Path $backup | Out-Null
  Copy-Item $ExePath $backup -Force
  # База — пока служба стоит: копия согласованная.
  Get-ChildItem $DataDir -Filter "archikon.db*" -ErrorAction SilentlyContinue | Where-Object { $_.Name -notlike "*.restored" } | Copy-Item -Destination $backup -Force
  Ok "Копия exe и базы: $backup"

  try {
    Copy-Package $pkg
    Register-Snapin
    Register-Tray
    Start-Service -Name $ServiceName
    $st = Wait-Api $port $newVersion 90
    if (-not $st) { throw "служба не ответила новой версией за 90 секунд" }
  } catch {
    Warn ("Обновление не встало: {0}. Откатываю на {1}" -f $_.Exception.Message, $oldVersion)
    Show-LogTail
    Stop-Service -Name $ServiceName -Force -ErrorAction SilentlyContinue
    (Get-ArchikonService).WaitForStatus("Stopped", [TimeSpan]::FromMinutes(3))
    Copy-Item (Join-Path $backup "archikond.exe") $ExePath -Force
    Get-ChildItem $backup -Filter "archikon.db*" | Copy-Item -Destination $DataDir -Force
    Start-Service -Name $ServiceName
    if (Wait-Api $port $oldVersion 60) { Fail "Обновление откатили: снова работает $oldVersion." }
    Fail "Обновление откатили, но служба не отвечает. Журнал: $DataDir\archikond.log"
  }

  # Помощник чтения конфигурации мог не доехать (так было в 0.1.4): служба
  # работает, а конфигурация баз молча пустая. Лучше сказать вслух.
  if (-not (Test-Path (Join-Path $InstallDir "archikon-1cdinfo.exe"))) {
    Warn "Нет archikon-1cdinfo.exe: конфигурация файловых баз не будет видна. Повторите: archikon.ps1 update -Force"
  }
  if (-not $cfg) { $cfg = [pscustomobject]@{ port = $port } }
  $cfg | Add-Member -NotePropertyName version -NotePropertyValue $newVersion -Force
  $cfg | Add-Member -NotePropertyName updated_at -NotePropertyValue (Get-Date).ToString("s") -Force
  Write-Config $cfg
  # Старые копии — последние пять.
  Get-ChildItem $BackupDir -Directory | Sort-Object Name -Descending | Select-Object -Skip 5 | Remove-Item -Recurse -Force
  Ok "Архикон $newVersion работает, режим $($st.mode)"
  if ($st.mode -eq "LOCKED") { Say "Разблокируйте его в браузере фразой и токеном оператора: http://127.0.0.1:$port/" }
}

# ── Удаление и состояние ─────────────────────────────────────────────────────

function Uninstall-Archikon {
  if (Get-ArchikonService) {
    Stop-ArchikonService
    & sc.exe delete $ServiceName | Out-Null
    Ok "Служба $ServiceName удалена"
  }
  Get-NetFirewallRule -Name "Archikon-*" -ErrorAction SilentlyContinue | Remove-NetFirewallRule
  Remove-Item $ShortcutPath -Force -ErrorAction SilentlyContinue
  if (Test-Path $InstallDir) { Remove-Item $InstallDir -Recurse -Force; Ok "Программа удалена: $InstallDir" }
  # Оснастка MMC: снимаем регистрацию и убираем ключ каталога установки.
  $clsid = "{1C4354F7-8B1F-4FF0-912D-50493CBE677D}"
  if (Test-Path "HKLM:\SOFTWARE\Microsoft\MMC\SnapIns\$clsid") {
    Remove-Item "HKLM:\SOFTWARE\Microsoft\MMC\SnapIns\$clsid" -Recurse -Force -ErrorAction SilentlyContinue
    Remove-Item "HKLM:\SOFTWARE\Classes\CLSID\$clsid" -Recurse -Force -ErrorAction SilentlyContinue
  }
  $menuDir = Join-Path ([Environment]::GetFolderPath("CommonPrograms")) "Архикон"
  if (Test-Path $menuDir) { Remove-Item $menuDir -Recurse -Force -ErrorAction SilentlyContinue }
  Remove-ItemProperty -Path "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Run" -Name "ArchikonTray" -ErrorAction SilentlyContinue
  $cpl = "{6F1C7A3E-2B4D-4E8A-9C51-8A2F4B0D7E31}"
  Remove-Item "HKLM:\SOFTWARE\Microsoft\Windows\CurrentVersion\Explorer\ControlPanel\NameSpace\$cpl" -Recurse -Force -ErrorAction SilentlyContinue
  Remove-Item "HKLM:\SOFTWARE\Classes\CLSID\$cpl" -Recurse -Force -ErrorAction SilentlyContinue
  Remove-Item "HKLM:\SOFTWARE\Archikon" -Recurse -Force -ErrorAction SilentlyContinue
  Remove-Item (Join-Path ([Environment]::GetFolderPath("Programs")) "Архикон — консоль.lnk") -Force -ErrorAction SilentlyContinue
  Stop-Tray
  Remove-Item (Join-Path ([Environment]::GetFolderPath("Startup")) "Архикон — значок состояния.lnk") -Force -ErrorAction SilentlyContinue
  Remove-ItemProperty -Path "HKCU:\Software\Microsoft\Windows\CurrentVersion\Run" -Name "ArchikonTray" -ErrorAction SilentlyContinue

  if (-not $RemoveData) {
    Say "Данные оставлены: $StateRoot (ключи, состояние, журналы). Стереть: .\archikon.ps1 uninstall -RemoveData"
    return
  }
  if (-not $Yes) {
    Warn "Будут стёрты ключи и состояние. Без самобэкапа и фразы копии потом не расшифровать."
    $answer = Read-Host "Введите «удалить», чтобы подтвердить"
    if ($answer -ne "удалить") { Say "Данные оставлены: $StateRoot"; return }
  }
  Remove-Item $StateRoot -Recurse -Force
  Ok "Данные удалены: $StateRoot"
}

function Repair-Archikon {
  if (-not (Get-ArchikonService)) { Install-Archikon; return }
  $pkg = Get-Package $true
  $newVersion = Get-ExeVersion (Join-Path $pkg "archikond.exe")
  Step "Восстанавливаю файлы Архикона $newVersion"
  Copy-Package $pkg
  Register-Snapin
  Register-Tray
  $svc = Get-ArchikonService
  if ($svc.Status -ne "Running") { Start-Service -Name $ServiceName }
  $cfg = Read-Config
  $port = $Port
  if ($cfg -and $cfg.port) { $port = [int]$cfg.port }
  if (-not (Wait-Api $port "" 60)) { Show-LogTail; Fail "Служба не ответила за минуту." }
  Ok "Файлы восстановлены, служба работает ($newVersion)"
}

function Show-Status {
  $svc = Get-ArchikonService
  if (-not $svc) { Say "Архикон не установлен."; return }
  $cfg = Read-Config
  $port = $Port
  if ($cfg -and $cfg.port) { $port = [int]$cfg.port }
  Say ("Служба {0}: {1}" -f $ServiceName, $svc.Status)
  $account = (Get-CimInstance Win32_Service -Filter "Name='$ServiceName'" -ErrorAction SilentlyContinue).StartName
  if ($account) { Say ("Учётка службы: {0}" -f $account) }
  Say ("Версия: {0}" -f (Get-ExeVersion $ExePath))
  if ($cfg) { Say ("Доступ: {0}, порт {1}" -f $cfg.access, $port) }
  try {
    $st = Invoke-RestMethod -Uri ("http://127.0.0.1:{0}/api/v1/state" -f $port) -TimeoutSec 5
    Say ("Отвечает: режим {0}, версия {1}" -f $st.mode, $st.version)
  } catch { Warn "Не отвечает на http://127.0.0.1:$port/" }
}

function Save-Release {
  $tmp = Join-Path $env:TEMP ("archikon-" + [guid]::NewGuid().ToString("N"))
  New-Item -ItemType Directory -Path $tmp | Out-Null
  $zip = Get-ChannelPackage $tmp
  $out = Join-Path (Get-Location) $AssetName
  Copy-Item $zip $out -Force
  Ok "Скачано: $out"
  Say "Установить: распакуйте и запустите install.cmd."
}

# ── Запуск ───────────────────────────────────────────────────────────────────

try {
  if (-not $Action) {
    if (Get-ArchikonService) { $Action = "update" } else { $Action = "install" }
  }
  Ensure-Admin
  switch ($Action) {
    "install" { Install-Archikon }
    "repair" { Repair-Archikon }
    "update" { Update-Archikon }
    "uninstall" { Uninstall-Archikon }
    "status" { Show-Status }
    "download" { Save-Release }
    "account" { Install-ServiceAccount }
  }
  Finish 0
} catch {
  Write-Host ("x " + $_.Exception.Message) -ForegroundColor Red
  Finish 1
}
