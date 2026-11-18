<#
.SYNOPSIS
  Архикон — установка, обновление и удаление на Windows (design-doc v1.17).

.DESCRIPTION
  install    поставить службу Archikon: exe в Program Files, состояние в ProgramData
             (доступ только SYSTEM и администраторам), автозапуск и перезапуск при сбое.
             Фраза шифрования и первый токен оператора задаются в браузере при первом
             открытии — установщик их не спрашивает и нигде не хранит.
  update     обновить до свежего релиза с GitHub (или из -ZipPath): копия exe и базы,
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
  [string]$GitHubToken = "",
  # Запомнить токен GitHub для следующих обновлений (под DPAPI машины).
  [switch]$SaveToken,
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
$Repo = "iMironRU/archikon"
$AssetName = "archikon-windows-amd64.zip"
$InstallDir = Join-Path $env:ProgramFiles "Archikon"
$StateRoot = Join-Path $env:ProgramData "Archikon"
$DataDir = Join-Path $StateRoot "data"
$BackupDir = Join-Path $StateRoot "backups"
$ConfigFile = Join-Path $StateRoot "install.json"
$TokenFile = Join-Path $StateRoot "github.token"
$ExePath = Join-Path $InstallDir "archikond.exe"
$ShortcutPath = Join-Path $env:ProgramData "Microsoft\Windows\Start Menu\Programs\Архикон.url"
$PackageFiles = @("archikond.exe", "archikon.ps1", "install.cmd", "update.cmd", "uninstall.cmd", "README.txt")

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

# ── Пакет: рядом со скриптом, из архива или с GitHub ─────────────────────────

function Enable-Tls12 {
  [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
}

function Protect-Text([string]$text) {
  Add-Type -AssemblyName System.Security
  $bytes = [Text.Encoding]::UTF8.GetBytes($text)
  $enc = [Security.Cryptography.ProtectedData]::Protect($bytes, $null, [Security.Cryptography.DataProtectionScope]::LocalMachine)
  return [Convert]::ToBase64String($enc)
}

function Unprotect-Text([string]$b64) {
  Add-Type -AssemblyName System.Security
  $bytes = [Security.Cryptography.ProtectedData]::Unprotect([Convert]::FromBase64String($b64), $null, [Security.Cryptography.DataProtectionScope]::LocalMachine)
  return [Text.Encoding]::UTF8.GetString($bytes)
}

# Get-GitHubToken: параметр → переменные окружения → сохранённый → gh → вопрос.
function Get-GitHubToken {
  $token = $GitHubToken
  foreach ($name in @("ARCHIKON_GITHUB_TOKEN", "GH_TOKEN", "GITHUB_TOKEN")) {
    if (-not $token) { $token = [Environment]::GetEnvironmentVariable($name) }
  }
  if (-not $token -and (Test-Path $TokenFile)) {
    try { $token = Unprotect-Text (Get-Content $TokenFile -Raw).Trim() } catch { Warn "Сохранённый токен GitHub не читается — спрошу заново" }
  }
  if (-not $token -and (Get-Command gh -ErrorAction SilentlyContinue)) {
    $out = & gh auth token 2>$null
    if ($LASTEXITCODE -eq 0 -and $out) { $token = ([string]$out).Trim() }
  }
  if (-not $token) {
    if ($Yes) { Fail "Нужен токен GitHub: репозиторий $Repo приватный. Передайте -GitHubToken или задайте ARCHIKON_GITHUB_TOKEN." }
    Say "Репозиторий $Repo приватный: нужен токен GitHub с правом чтения (Contents: Read-only)."
    $secure = Read-Host "Токен GitHub" -AsSecureString
    $token = [Runtime.InteropServices.Marshal]::PtrToStringBSTR([Runtime.InteropServices.Marshal]::SecureStringToBSTR($secure))
  }
  if (-not $token) { Fail "Токен GitHub не задан." }
  if ($SaveToken) {
    New-Item -ItemType Directory -Force -Path $StateRoot | Out-Null
    Set-Content -Path $TokenFile -Value (Protect-Text $token) -Encoding ASCII
    Ok "Токен GitHub запомнен (DPAPI машины, $TokenFile)"
  }
  return $token
}

function Invoke-GitHub([string]$url, [string]$token) {
  $headers = @{ Authorization = "Bearer $token"; Accept = "application/vnd.github+json"; "User-Agent" = "archikon-installer"; "X-GitHub-Api-Version" = "2022-11-28" }
  return Invoke-RestMethod -Uri $url -Headers $headers
}

# Save-Asset скачивает файл релиза. GitHub отвечает переадресацией на
# хранилище с подписанной ссылкой: туда идём уже без токена — иначе отказ.
function Save-Asset($asset, [string]$token, [string]$out) {
  $req = [Net.HttpWebRequest]::Create($asset.url)
  $req.AllowAutoRedirect = $false
  $req.Accept = "application/octet-stream"
  $req.UserAgent = "archikon-installer"
  $req.Headers.Add("Authorization", "Bearer $token")
  $resp = $req.GetResponse()
  try {
    $code = [int]$resp.StatusCode
    $location = $resp.Headers["Location"]
  } finally { $resp.Close() }
  if ($code -ge 300 -and $code -lt 400 -and $location) {
    (New-Object Net.WebClient).DownloadFile($location, $out)
  } else {
    Fail ("Не удалось скачать {0}: ответ {1}" -f $asset.name, $code)
  }
}

# Get-ReleasePackage — архив релиза с GitHub, проверенный по SHA256SUMS.
function Get-ReleasePackage([string]$tmp) {
  Enable-Tls12
  $token = Get-GitHubToken
  $url = "https://api.github.com/repos/$Repo/releases/latest"
  if ($Version) { $url = "https://api.github.com/repos/$Repo/releases/tags/v$($Version.TrimStart('v'))" }
  Step "Ищу релиз на GitHub ($Repo)"
  try { $rel = Invoke-GitHub $url $token } catch { Fail ("Релиз не найден или нет доступа: {0}" -f $_.Exception.Message) }
  $zip = $rel.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
  $sums = $rel.assets | Where-Object { $_.name -eq "SHA256SUMS" } | Select-Object -First 1
  if (-not $zip) { Fail "В релизе $($rel.tag_name) нет $AssetName" }
  $zipPath = Join-Path $tmp $AssetName
  Step "Скачиваю $($rel.tag_name)"
  Save-Asset $zip $token $zipPath
  if ($sums) {
    $sumsPath = Join-Path $tmp "SHA256SUMS"
    Save-Asset $sums $token $sumsPath
    $line = Get-Content $sumsPath | Where-Object { $_ -match [regex]::Escape($AssetName) } | Select-Object -First 1
    $want = ($line -split "\s+")[0].ToLower()
    $got = (Get-FileHash $zipPath -Algorithm SHA256).Hash.ToLower()
    if ($want -ne $got) { Fail "Контрольная сумма архива не совпала — архив повреждён или подменён." }
    Ok "Архив проверен (SHA256)"
  } else {
    Warn "В релизе нет SHA256SUMS — архив не проверен"
  }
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
  if (-not $zip) { $zip = Get-ReleasePackage $tmp }
  if (-not (Test-Path $zip)) { Fail "Архив не найден: $zip" }
  $dir = Join-Path $tmp "package"
  Expand-Archive -Path $zip -DestinationPath $dir -Force
  Get-ChildItem $dir | Unblock-File
  if (-not (Test-Path (Join-Path $dir "archikond.exe"))) { Fail "В архиве нет archikond.exe" }
  return $dir
}

function Copy-Package([string]$from) {
  New-Item -ItemType Directory -Force -Path $InstallDir | Out-Null
  foreach ($name in $PackageFiles) {
    $src = Join-Path $from $name
    if (Test-Path $src) {
      if ((Resolve-Path $src).Path -ne (Join-Path $InstallDir $name)) { Copy-Item $src (Join-Path $InstallDir $name) -Force }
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
      Say "Откуда открывать интерфейс Архикона?"
      Say "  1 — только с этой машины (по умолчанию, безопаснее)"
      Say "  2 — из локальной сети, например с телефона (соединение без TLS)"
      $answer = Read-Host "Выбор [1]"
      if ($answer -eq "2") { $access = "lan" } else { $access = "local" }
    }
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

  if ($access -eq "lan") {
    New-NetFirewallRule -Name "Archikon-$Port" -DisplayName "Архикон (порт $Port)" -Direction Inbound -Protocol TCP `
      -LocalPort $Port -Action Allow -Profile Private, Domain | Out-Null
    Ok "Брандмауэр: порт $Port открыт для частных и доменных сетей"
  }

  Set-Content -Path $ShortcutPath -Value @("[InternetShortcut]", "URL=http://127.0.0.1:$Port/") -Encoding ASCII
  Write-Config ([ordered]@{ port = $Port; access = $access; version = $newVersion; installed_at = (Get-Date).ToString("s") })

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
  $zip = Get-ReleasePackage $tmp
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
