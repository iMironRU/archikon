# Архикон — журнал передачи (состояние работ)

> Этот файл — для продолжения работы на другой машине или в новой сессии.
> Прочитай его первым после `CLAUDE.md` и трёх документов-источников правды.
> Дата снимка: 2026-10-04 (вечер).

## Где правда

- `docs/archikon.md` — мастер: границы MVP, **инварианты §4** (на них ссылается весь код как «инв. N»), грамматика сущностей, контракты.
- `docs/archikon-design-doc.md` — схема БД (§1), API (§3), Go-SDK (§4), алгоритмы ядра (§5); раздел **§0.1** — правки по ходу реализации (v1.1–v1.5).
- `docs/archikon-naming.md` — именование артефактов.
- Правило из `CLAUDE.md`: расхождение кода с документом чинится в документе first, потом в коде. Открытые вопросы не закрывать догадкой.

## Репозиторий

`github.com/iMironRU/archikon` (private), ветка `master`. Remote — HTTPS
(SSH-ключа на машине нет, авторизация через `gh`).

## Что это и как устроено

Система резервного копирования баз 1С на Go. Единый бинарник без cgo (SQLite —
`modernc.org/sqlite`), состояние в SQLite, локальный инстанс. Собирается и под
Windows, и под Linux одинаково (Windows-код — за build-тегами).

| Пакет | Что | Ключевые инварианты |
|-------|-----|---------------------|
| `pkg/sdk` | контракты стратегий, плагинов хранилищ и уведомлений; `ArtifactPlacer` (v1.3) | 24 |
| `internal/store` | схема SQLite + миграции (embed), снимок `VACUUM INTO` | 1 |
| `internal/naming` | шаблоны имён, санитизация, ключи артефактов | 1, 4 |
| `internal/intent` | журнал намерений + проекция; `SourceDesired` — состояние целиком | 13, 14 |
| `internal/crypto` | envelope: KEK → мастер-ключ → DEK точки; секреты; поток AES-GCM | 27 |
| `internal/plugins/local` | назначение «папка» | 9 |
| `internal/plugins/s3` | назначение S3 (minio-go): multipart, запрет перезаписи, квота от оператора | 9, 24 |
| `internal/runtime` | реестр назначений (local, s3), `Methods{StateDir}`, `MergeConnDB` | 10, 24, §8.5 |
| `internal/core` | pre-flight, задача, ротация GFS, планировщик, verify, restore, распознавание, алерты | 2,3,4,17,19,21,22,23,26 |
| `internal/methods/mssql` | `mssql_native`: адрес 1С, staging, поток, разбор ошибок verify, раскладка | 3, 16, 17 |
| `internal/methods/pgdump` | `pg_dump`: custom-архив потоком, verify через pg_restore, restore с подменой | 3, 17, 21 |
| `internal/methods/vss` | `vss`: файловая база из снимка тома, tar-поток, журнал снимков | 3, 17, 21, 23 |
| `internal/onec` | форматы 1С: строка подключения, адрес MSSQL и PostgreSQL | 10 |
| `internal/scan` | обнаружение баз, дерево распознавания, координаты по движку | 6, 9, 10, 11, 12 |
| `internal/selfbackup` | самобэкап и DR | 28 |
| `internal/api` | локальный API: защита, учётка бэкапа, настройки метода, restore | 25 |
| `internal/webui` | встроенный PWA | 25, §13 |
| `cmd/archikond` | демон: уборка сирот → скан → планировщик → verify → самобэкап | — |

## Что готово и проверено вживую

| Путь | Код | Живая проверка |
|---|---|---|
| Файловая база → папка (`vss`) | ✅ | ✅ 2026-10-04, повышенный процесс, вся цепочка через PWA, побайтное совпадение |
| PostgreSQL → S3 (`pg_dump` + `s3`) | ✅ | ✅ 2026-10-04: фикстура реестра кластера → сканер → PWA → копия в Garage → verify из S3 → restore рядом; данные и владельцы совпали, FORK + governance |
| MS SQL (`mssql_native`) | ✅ | ⏳ **ждёт SQL Server** (см. ниже) |
| Самобэкап / DR | ✅ | ✅ ранее (папка) |

Баги, найденные живыми и сквозными прогонами в эту сессию (все исправлены, с
регрессионными тестами): DEK писался раньше точки (каждая шифрованная задача
падала); потоковый verify не сверял хеш; restore PG не мог назначить владельцев
(PG15+, схема public); координата PG считалась с портом MSSQL; родословная MSSQL
никогда не записывалась; verify MSSQL путал «нет прав / не виден файл» с порчей.

`go build ./... && go vet ./... && go test ./...` — зелёное; `GOOS=linux go build ./...` — тоже.

## MS SQL — что осталось сделать (код готов, нужен живой прогон)

SQL Server на машине не установлен (системная служба → нужен UAC пользователя;
обойти нельзя). Всё подготовлено:

- `C:\.dev\.sandbox\sql2022\` — официальный ISO SQL Server 2022 Developer
  (1 163 053 056 байт, с download.microsoft.com), `install-sql.ps1` (тихая
  установка: экземпляр `SQL2022`, смешанная аутентификация, TCP, Browser,
  память 2 ГБ; проверяет подпись `setup.exe`), `sqladmin/` (утилита: `info`,
  `login`, `dbuser`, `dbs`).
- Пароли — `C:\.dev\archikon\var\live-sql.local.yml` (в git не попадает).

Порядок, когда пользователь подтвердит UAC:
1. `Start-Process powershell -Verb RunAs -ArgumentList '-NoProfile','-ExecutionPolicy','Bypass','-File','C:\.dev\.sandbox\sql2022\install-sql.ps1'`
   → статус в `install-status.txt` рядом. Проверить, что поставился OLE DB
   Driver для 1С (сейчас в системе только старый ODBC «SQL Server»).
2. `sqladmin info`, `sqladmin login` (логин `archikon_backup`, `dbcreator`).
3. База 1С: `1cv8.exe CREATEINFOBASE Srvr="localhost";Ref="archikon_test";DBMS="MSSQLServer";DBSrvr="localhost\SQL2022";DB="archikon_test";DBUID="sa";DBPwd="…";CrSQLDB="Y"`
   (лицензия не нужна; путь `C:\Program Files\1cv8\8.3.27.2325\bin`).
4. `sqladmin dbuser` (`db_backupoperator` в базе).
5. Демон с `ARCHIKON_SCAN_SRVINFO=1` → PWA: учётка бэкапа, политика PHYSICAL,
   «Взять под защиту» → копия → verify → restore рядом (`archikon_test_copy`).
   Staging задавать не нужно: SQL на этой машине → каталог бэкапов экземпляра.

## Что осталось против границы MVP (мастер §2)

| Что в §2 | Есть | Нет |
|---|---|---|
| Методы | `vss`, `pg_dump`, `mssql_native` (не живой) | `fs_snapshot` (Linux) |
| Назначения | папка, **S3** | SFTP, FTP, Яндекс Диск |
| Уведомления | контракт в SDK | почта, Telegram, MAX — **по решению пользователя в самом конце** |
| Контроль места | pre-flight | фоновый `check_quota` с порогом |

Ещё: WORM на S3 (Object Lock) — не реализован, манифест честно `is_immutable=false`;
экспорт метрик и выгрузка на передачу — post-MVP. Открытые вопросы §15, поднятые
недавно: транзакционно тихий снимок (`.1CL`), глубокая проверка файловой копии
(`ibcmd infobase dump`), restore-детектор PG. Мелкое: в RECOVERY каталог отдаёт
401 вместо 423; нижняя панель PWA видна на экране входа; PREFLIGHT_REFUSED
каждый тик (дедупликация алертов §15); в карточке PG-источника движок
показывается как `POSTGRESQL`.

## Тестовые стенды (живые прогоны)

- **S3**: Garage 2.4.1 пользователя, `https://s3.send2me.ru`, бакет `test`
  (квота 4 ГБ). Ключ — `var/live-s3.local.yml`. Живой тест плагина:
  `ARCHIKON_S3_ENDPOINT/_BUCKET/_KEY/_SECRET [ARCHIKON_S3_QUOTA]`. Тестовые
  объекты после прогонов удалены (бакет пуст). Ключ попал в историю чата —
  после тестов его стоит перевыпустить.
- **PostgreSQL**: портативно `C:\.dev\.tools\postgres` (18.6, EDB zip).
  Живой тест стратегии сам поднимает временный кластер:
  `ARCHIKON_PG_BIN=C:\.dev\.tools\postgres\bin go test ./internal/methods/pgdump/ -run Live`.
- **VSS**: `ARCHIKON_VSS_LIVE=1 go test ./internal/methods/vss/ -run Live -v` — в повышенной консоли.
- **Реестр кластера 1С без 1С**: фикстура `reg_1541/1CV8Clsto.lst` и
  `ARCHIKON_SCAN_SRVINFO=<каталог>` — сканер находит базу как боевую.

## Грабли и неочевидные решения (чтобы не переоткрывать)

- **POSIX-пути gitbash → Windows.** Демону давать родные Windows-пути (`cygpath -w`).
- **Служебные `.1CD` — не базы** (кэши клиента в `AppData\Local\1C\1cv8`).
- **Переезд vs копия (§5.3).** LOST считается живым → автопереезд только на ABSORBED.
- **Самобэкап под KEK**; **DR не подменяет открытый файл БД** (`.restored` на старте).
- **Координата `localhost`** осмысленна только на хосте сервера 1С.
- **VSS требует повышенного процесса.** Живой прогон: скрипт в scratchpad +
  `Start-Process -Verb RunAs`; повышенный процесс из обычной сессии не убить —
  скрипт гасит демон по `stop.flag`. `.ps1` с кириллицей для WinPS 5.1 — с BOM.
- **Снимки WMI постоянные** → журнал `<data>/vss-snapshots.journal` и уборка сирот на старте.
- **`DoNotCopy.txt` (БСП) в резервную копию не класть.**
- **Заголовок `.1CD` 8.3.8:** `1CDBMSV8`, страниц × размер = размер файла;
  страница 1 — `1C FF`, страница 2 — `1C FD`.
- **Сканер пишет `.archikon-id` в каталог каждой новой файловой базы** — на
  чужих/демо-базах после прогонов убирать.
- **cron «каждую минуту/2 минуты» + GFS** — новая копия вытесняет прежнюю за
  день; перед restore снимать базу с защиты.
- **`pg_ctl start` из Go — не через пайп** (`CombinedOutput` повиснет: postgres
  наследует дескрипторы); вывод — в лог-файл.
- **psql на Windows: SQL с кириллицей — через stdin** с `PGCLIENTENCODING=UTF8`,
  не аргументом (аргументы идут в кодовой странице ОС).
- **PG15+: схема public принадлежит владельцу базы** — restore создаёт
  временную базу с владельцем исходной.
- **Сообщения утилит PG** — `LC_MESSAGES=C`, иначе gettext пишет в кодовой
  странице консоли и в алерт уходят кракозябры.
- **Expand-Archive (PS 5.1) на больших zip — часами**; `install-portable.ps1`
  теперь распаковывает `tar.exe` (bsdtar) с исключениями.
- **В этой оболочке heredoc схлопывает `\\` в `\`, а `perl -pi` превращает
  `\b` в backspace** — пути с обратными слэшами в Go-код вставлять через Edit.
- **SSEI-бутстраппер SQL Server падает без прав** — официальный ISO качается
  напрямую с download.microsoft.com.
- **CRLF-предупреждения git** — норма (autocrlf), в репо LF.

## Как запустить

```bash
go build ./... && go test ./...
```

```bash
ARCHIKON_PASSPHRASE="фраза" ARCHIKON_TOKEN_OPERATOR="токен" \
ARCHIKON_SCAN_V8I=1 ARCHIKON_SCAN_SRVINFO=1 ARCHIKON_SCAN_EVERY=30s \
go run ./cmd/archikond -data var -listen 127.0.0.1:8787
```

PWA — на том же адресе. Переменные скана: `ARCHIKON_SCAN_DIRS` (обход за
`*.1CD`, через `;`), `ARCHIKON_SCAN_SRVINFO` (`1` или пути), `ARCHIKON_SCAN_V8I`
(`1`). Самобэкап: `ARCHIKON_SELFBACKUP_DEST`, `ARCHIKON_SELFBACKUP_EVERY`.

## Чего в контексте нет

История чата в git не переносится — она в `~/.claude/`. Всё, что нужно для
продолжения, — в этом файле, коде, коммитах и трёх документах.
