# Архикон — Design Doc (технический проект)

- **Версия:** 1.0
- **Дата:** 2026-07-14
- **Основание:** `archikon.md` v1.0 (концепция, грамматика, контракты). Шаг 7 дорожной карты.
- **Что это:** перевод модели в физическую схему, API и SDK-интерфейсы. Ссылки «инв. N» — на §4 мастер-документа.

---

## 0. Отличия от черновой версии

Каркас (префиксы `R_`/`D_`/`S_`, SQLite, Go-SDK) сохранён. Исправлено:

| Что | Было | Стало |
|-----|------|-------|
| `R_Policies` PK | `id` PK + `UNIQUE(id, version)` — взаимоисключающе, две версии не сохранить | `PRIMARY KEY (id, version)` |
| GFS-флаги | отсутствовали → движок ротации неработоспособен | `is_daily_keep` / `is_weekly_keep` / `is_monthly_keep` в `R_RecoveryPoints` |
| `Restore(finalStep bool)` | рудимент цепочек (NORECOVERY/RECOVERY) | убран — restore одношаговый (инв. 3) |
| `NotifierPlugin` | отсутствовал | добавлен (§4.3) |
| `Produce(writer, tempPath)` | оба сразу — стратегия не знает, куда писать | `ProduceTarget` — строго либо поток, либо путь |
| Restore/verify для MS SQL | принимали `io.Reader` | `RestoreRequiresFile` / `VerifyRequiresFile` — ядро стейджит и даёт путь |
| `S_CoordinateHistory` | `PK(coordinate, native_id)` — одна запись на пару, не история | автоинкремент + временная ось |
| Дерево распознавания | «отпечаток не совпал → тихий аларм»; `DISPLACED` на текущую базу | **громкий governance**; `DISPLACED` — на **вытесненный** источник |
| Самобэкап | при каждом закрытии любой задачи | по расписанию |
| Секреты | таблицы нет | `S_Secrets` (§1.5) |

Вшито из рецензий: retry на WORM (§5.3), два сканера (§5.2), LOCKED vs RECOVERY (§6), GFS не ретроактивно (§5.4).

## 0.1 Правки от реализации

| Версия | Что | Почему |
|--------|-----|--------|
| 1.1 | `ValidateRestorability` и `Restore` принимают `ConnectionInfo` | Обе операции выполняет СУБД, а не файл: `RESTORE VERIFYONLY` и `RESTORE DATABASE` — команды сервера. Из одного артефакта координату не вывести, а знает её только ядро. Без этого реализация `mssql_native` не выражается в контракте |
| 1.1 | `R_RecoveryPoints.artifact_removed_at` | Операционная метка ротации (не третье состояние точки): повторный проход не дёргает `delete` по вычищенным ключам, а провалившееся удаление ретраится само |
| 1.1 | `R_Policies.naming_template` | Поле шаблона именования из naming §8 отсутствовало в DDL |
| 1.1 | `R_ExclusionMasks` | Журнал намерений оперирует сущностью `Mask`, таблицы проекции под неё не было (инв. 14: хранится правило, «исключён» вычисляется) |
| 1.1 | Третий источник кандидатов: `srvinfo` кластера | Реестр баз кластера даёт тип СУБД, адрес сервера и имя базы **без rac/ras** — без лицензии и совпадения версий утилит. Работает, когда Архикон на хосте сервера 1С. Подробности и ограничения — мастер §6.3 |
| 1.2 | `R_Sources.connection_1c` у файловой базы — строка подключения 1С `File="…";` | Стратегии нужен путь, по которому базу открыть, а `normalized_coordinate` приведена к нижнему регистру и `/`. Строка подключения — observed-факт вне контура идентичности: сканер пишет её при обнаружении и освежает при каждом проходе. Формат — `internal/onec` |
| 1.2 | Реализация `vss`: консистентность **CRASH**, артефакт — **tar-поток каталога базы** | Писателя VSS у 1С нет (мастер §8.1, ³). В копию идёт весь каталог базы, кроме пересоздаваемого платформой (блокировки `*.1CL`/`*.cfl`/`*.lck`, `1Cv8tmp.1CD`, `1Cv8Temp`, индексы `1Cv8FTxt*` и `1CHelpIndex`, вложенные базы): журнал регистрации и метка-файл при восстановлении нужны. **`DoNotCopy.txt` не копируется никогда** — БСП прямо требует не класть его в резервную копию: по нему восстановленный экземпляр узнаёт, что он копия, и не работает с внешними ресурсами от имени оригинала |
| 1.2 | Снимки `vss` — WMI `Win32_ShadowCopy` (ClientAccessible) + **журнал выданных снимков** | Контекст без писателей ничего не теряет (писателя нет), зато чистый Go без cgo. Снимок постоянный — переживает падение процесса; поэтому каждый записывается в журнал до работы с ним и вычёркивается после удаления, а сироты прерванных задач убираются на старте демона (инв. 23) |
| 1.2 | verify `vss` — структурный, потоком; restore — из файла | verify: архив читается целиком, есть `1Cv8.1CD`, заголовок `1CDBMSV8`, служебные страницы (`1C FF`, `1C FD`), длина = страницы × размер страницы. restore требует файл (`RestoreRequiresFile`): ядро сверяет хеш **до** первой записи в цель. Поверх живой базы: открытая база — отказ (пользователей не выгоняем, инв. 17); `DoNotCopy.txt` цели не трогается; файлы журнала регистрации цели не откатываются — только дополняются недостающими (журнал — история, не состояние) |
| 1.2 | Потоковый verify: ядро дочитывает поток и сверяет хеш | Раньше в потоковом режиме хеш не сверялся вовсе, а порча шифротекста приходила в стратегию ошибкой чтения и не снимала подтверждение. Теперь порча — приговор копии независимо от ответа стратегии (инв. 21) |
| 1.2 | Точка и её DEK — одной транзакцией | Ключ ссылается на точку внешним ключом; прежний порядок (ключ раньше точки) ронял каждую шифрованную задачу |
| 1.16 | Тело запроса — только UTF-8 | `encoding/json` молча заменяет неверные байты на «�»: имя, отправленное из консоли Windows в cp1251, сохранялось вопросиками навсегда (журнал намерений forward-only). Теперь тело не в UTF-8 или с «�» (символом или `�`) — 400 «в запросе испорченные символы», в журнал ничего не пишется; размер тела — до 1 МБ |
| 1.16 | Переименование хранилища | `PUT /destinations/{id}/name` — намерение `Destination` целиком, как правка скорости; скорость, адрес и ключи не меняются. Имя — ярлык для людей, копии лежат по ключам. Нужно, чтобы исправить имя, не заводя хранилище заново (на старом остались бы копии) |
| 1.15 | Каталог: в каком хранилище точка | `GET /catalog` отдаёт у точки `destination_id`, `destination_name` и `plugin_type` и фильтрует по `destination_id`. Экран «Копии» группирует точки по базе и показывает, где лежит каждая (S3 или папка), — без этого оператор не знает, откуда пойдёт восстановление и что потеряет при отказе хранилища |
| 1.15 | Точки версии политики | `GET /policies` отдаёт у версии `version_points_count` — живые точки, снятые именно ею (рядом с прежним `alive_points_count` по всей политике). История версий показывает, по какой схеме сколько точек ещё доживает, и что у старой версии точек не осталось |
| 1.14 | `GET /me` — кто и где | Шапке нового интерфейса нужно «srv-1c-01 · оператор» и «токен „ноутбук“»: имя машины инстанса, роль и имя токена, которым пришёл запрос (выпущенного или переменной окружения). Сам токен не отдаётся |
| 1.14 | Задача помнит, кто её запустил | `D_BackupTasks.started_by` (миграция 0011): `schedule` — планировщик, `operator` — «снять сейчас». В истории задач оператор отличает ночную копию от своей; прежние задачи считаются запущенными по расписанию |
| 1.13 | `GET /policies`: ближайший слот у действующей версии | Макетам нужно «ближайшая копия — завтра в 03:00» и «первая копия сегодня в 03:00» при выборе политики. Это `next_run_at` — следующий слот расписания от текущего момента в поясе политики; считает тот же разбор cron, что и планировщик |
| 1.13 | Каталог: флаги хранения и оценка «хранится до» | Точке отдаются её флаги (дневная / недельная / месячная), `pinned` и `retention_frozen`, а для живой незамороженной незакреплённой — `keep_until`. Это **оценка**: окно хранения — N последних слотов, в которых есть копии (§5.4), а не N дней от сегодня; при регулярных копиях точка уйдёт, когда её слот выпадет из окна. Считается от начала слота точки + N дней / недель / месяцев по схеме версии политики, снявшей точку, в её поясе; берётся самый долгий из флагов |
| 1.13 | `GET /settings/scan` — сканер глазами оператора | Сканер настраивается переменными окружения службы (пути машинно-зависимы); экран настроек их показывает только для чтения, с последним проходом: когда, что найдено, какие поставщики не отработали |
| 1.13 | Место в хранилищах — фоновый замер с порогом | Замер места заодно проверяет доступ (ключи, бакет, каталог), а у S3 с квотой считает занятое перебором объектов — делать его при каждом открытии списка нельзя. Демон замеряет хранилища периодически (`-space-every`, по умолчанию 30 мин) и запоминает итог (`S_DestinationSpace`: свободно, всего, ошибка, когда); `GET /destinations` отдаёт последний замер, `POST /destinations/{id}/check` — замер сейчас («проверить доступ»). Свободного меньше порога — операционный алерт `LOW_SPACE` раз в сутки (мастер §10.6, §11.1). Порог — флаг демона `-low-space-pct`, по умолчанию 10 %; общий вопрос порогов (мастер §15) остаётся открытым |
| 1.13 | `POST /sources/{id}/check` — проверить подключение к СУБД | Учётку и staging оператор вводит и до первой копии не знает, верны ли они. Проверка — probe стратегии с учёткой из секретов: то же, с чего начинается задача, но без копии; итог — готов / не готов с причиной |
| 1.13 | Квитирование алертов — отдельный факт | «Увидел, занимаюсь»: алерт — документ, неизменяемый факт, поэтому квитирование — отдельная запись (`D_AlertAcks`: кто, когда), а не правка алерта. `GET /alerts` фильтрует по классу, важности, базе и квитированности. Governance квитируется, но не скрывается и не удаляется (инв. 26) |
| 1.13 | Мастер RECOVERY с S3 — бэкенд уже умеет | `POST /recovery/bootstrap` собирает хранилище по `plugin_type` и вручную введённым ключам; ограничение «только папка» — в старом PWA, не в API |
| 1.12 | Восстановление — фоновая задача | `POST /restores` выполнял восстановление внутри HTTP-запроса: многочасовая база держала его до конца, а обрыв связи с телефоном оставлял оператора без итога. Теперь запрос синхронно делает только проверки (точка восстановима — иначе 412, затирание заявлено — иначе 409) и заводит документ `RUNNING`, отвечает 202 с `restore_id`; само восстановление идёт в фоне на жизни демона, вне полосы задач (авария не ждёт ночной копии). Итог и причина отказа — в документе (`D_Restores.finished_at`, `error`, миграция 0009) и в `GET /restores/{id}`, `GET /restores` |
| 1.12 | Ход идущих задач | Копия: байты, переданные в хранилище, к оценке стратегии из pre-flight (поток) или к размеру снятого файла (staging; пока СУБД пишет файл — фаза без байтов). Восстановление: байты, прочитанные из копии, к размеру точки; когда стратегии нужен файл — следом фаза «применение в СУБД» без байтов. Ход живёт в памяти демона, а не в базе: это наблюдение за процессом, после перезапуска задачи закрываются (v1.9). API отдаёт у идущих задач фазу, сделано/всего, процент (не выше 99, пока не закончено) и оценку остатка — линейную по прошедшему времени фазы, «примерно», и только после первого процента: в начале потока идут единицы байт (заголовок, пока СУБД пишет файл), и оценка дала бы недели; без оценки объёма — только сделанное. Процент считается от оценки стратегии и может не дойти до конца (оценка MS SQL — выделенный объём файлов) |
| 1.11 | Смена passphrase — перезаворачивание всех мастер-ключей под новый KEK | `Unlock` разворачивает **все** мастер-ключи одной фразой, поэтому смена фразы через ротацию мастера (новый ключ под новой фразой) оставила бы прежние ключи под старой — инстанс бы не поднялся. Смена фразы меняет только обёртку мастер-ключей; DEK, секреты и артефакты не трогаются. Требует текущую фразу. Прежние самобэкапы открываются прежней фразой (соль и KEK — из их спутника), поэтому сразу после смены снимается новый самобэкап |
| 1.11 | KEK для самобэкапа — одним срезом | Самобэкап шифровался ключом из одного вызова, а соль для спутника брал другим. Смена фразы между ними развела бы шифр и спутник — архив не открылся бы ни старой, ни новой фразой. Теперь ключ, соль, параметры и отпечаток мастера берутся одним снимком |
| 1.11 | Без подходящей `ARCHIKON_PASSPHRASE` демон стартует в LOCKED | Мастер §12.2 обещает режим LOCKED с полем passphrase, а демон без фразы или с неверной завершался. После смены фразы в интерфейсе и забытой переменной окружения сервер после перезагрузки не поднял бы защиту. Теперь API поднимается с гейтом, оператор разблокирует из PWA, дальше — обычный старт |
| 1.11 | Токены доступа — `S_ApiTokens` | Токены задавались только переменными окружения: ни выпустить второй, ни отозвать утёкший без перезапуска. Хранится SHA-256 токена, роль, имя; токен показывается один раз при выпуске; отзыв — отметка (строка остаётся для аудита); последний действующий токен оператора не отзывается. Учётные данные — в журнал намерений и git-экспорт не пишутся, в самобэкап попадают хешами. Токены из окружения работают как раньше и из интерфейса не отзываются |
| 1.11 | Настройки самобэкапа — намерение `InstanceSetting` | Назначение и период самобэкапа — desired-состояние оператора: событие `InstanceSetting` (ключ `selfbackup`) → `R_InstanceSettings`. Без настройки действуют переменные окружения, как раньше. Изменения применяются без перезапуска. Видны последний удачный самобэкап, ошибка и что лежит в назначении; «сделать сейчас». Провал — операционный алерт `SELFBACKUP_FAILED` (мастер §11.1: чинить первым), раньше была только строка в журнале демона |
| 1.10 | Новая версия политики переводит на себя источники этой политики | Проекция гасила прежнюю версию, а источники продолжали ссылаться на неё — планировщик берёт только действующие версии и молча переставал их бэкапить (тишину ловил лишь RPO-алерт через двое суток). Мастер §10.4: новые копии — по новой схеме, существующие точки доживают по своим флагам. Теперь при проекции новой версии источники политики переходят на неё; точки не трогаются. Источники, уже застрявшие на погашенной версии, переходят при следующей версии |
| 1.10 | Новая версия проверяется как назначение | Отказ заранее (мастер §8.5): класс метода новой версии должен иметь реализацию под движок каждого источника политики, назначения должны существовать и быть, если на политике есть источники. Ответ называет источники, которым версия не подходит. `POST /versions` отвечает ещё `sources_moved` |
| 1.10 | Расписание, часовой пояс и retention проверяются при создании и новой версии | Раньше политика с кривым cron или неизвестным поясом создавалась, а ошибка всплывала на каждом тике планировщика. Своя схема (`CUSTOM`) — неотрицательные числа и хотя бы один дневной слот: иначе свежая копия истекла бы сразу |
| 1.10 | `GET /policies` отдаёт версию целиком и последствия правки | Форме новой версии нужны все поля текущей (схема GFS, правила проверки, шифрование, каналы, дата версии), а UI обязан показать последствия **до** создания версии (мастер §10.4): `sources_count` — сколько источников перейдёт, `alive_points_count` — сколько точек доживут по прежней схеме |
| 1.9 | Политика при усыновлении — намерением, в одной транзакции с решением | `recognition` писал политику прямо в `R_Sources`, мимо журнала (инв. 13): назначение не попадало в git-экспорт и не переживало replay. Теперь решение и `SourceDesired` фиксируются одной транзакцией. Политика при `ADOPT_AS_FORK` необязательна (форк берут под защиту и позже), но если названа — проверяется как в `PUT /protection` (§8.5), и отказ не проводит решение наполовину. `KEEP_PARKED` и `REJECT_IGNORE` снимают политику тем же путём. PWA больше не подставляет первую попавшуюся политику — оператор выбирает |
| 1.9 | Задачи по требованию: `POST /sources/{id}/backup`, `POST /points/{id}/verify` | «Снять сейчас» и «проверить сейчас» — без них оператор не может ни проверить настройку, ни снять копию перед рискованной операцией. Ответ — 202: копия идёт часами, обработчик её не ждёт. Копия — только у источника под защитой и в статусе OK; одна задача на источник (инв. 22), повторный запрос, пока первый в очереди, — 409. Точка по требованию — обычная точка политики: участвует в ротации и сдвигает отсчёт расписания (следующая копия — от неё) |
| 1.9 | Полоса задач: копии и deep-проверки идут по одной | Задача по требованию встаёт между задачами ночного прохода, а не параллельно им: канал и место на назначении общие, а VSS не создаёт два набора снимков одновременно (вторая задача упала бы). Полосу делят копии и ротация планировщика, проход проверки и задачи по требованию (ротация — чтобы проверка не читала вычищаемый артефакт); захватывается на одну задачу, поэтому запрос оператора ждёт текущую задачу, а не весь проход. Очередь — в памяти: это не намерение, в журнал не пишется, перезапуск демона её сбрасывает |
| 1.9 | `GET /tasks` — история задач; `GET /sources` — давность копии | Ночью оператору нужно видеть, что происходит: что идёт сейчас, что упало и почему, когда была последняя удачная копия и когда следующая. `GET /sources` отдаёт `last_success_at`, `next_run_at`, `last_task` и `queued`; `GET /tasks` — задачи из `D_BackupTasks` с точкой и причиной отказа |
| 1.9 | Задачи, оборванные остановкой демона, закрываются на старте | Строка `RUNNING` в `D_BackupTasks` — это семафор источника (инв. 22). Демон упал посреди копии — строка оставалась навсегда, и планировщик молча пропускал базу как «задача ещё идёт» (тишину ловил только RPO-алерт через двое суток). На старте, до первого тика, такие задачи закрываются `FAILED` с причиной и операционным алертом. Отсчёт расписания — от последней удачной копии, так что оборванный слот остаётся неотработанным и планировщик снимает копию на ближайшем тике. Оборванные восстановления — тоже `FAILED`: документ не должен вечно говорить «идёт» |
| 1.8 | Реестр кластера — `1CV8Clst.lst`, не `1CV8Clsto.lst` | Найдено на живом кластере 8.3.27: новую базу 1С записала в `1CV8Clst.lst`, а `1CV8Clsto.lst` остался прежним (копия от прошлой правки). Сканер читал копию — и новых баз не видел. Основной реестр — `…Clst.lst`; копия читается, только если основного нет. Объединять их нельзя: из устаревшей копии всплыли бы удалённые базы |
| 1.8 | Probe `mssql_native` проверяет доступ к staging, а не только его видимость | Каталог бэкапов экземпляра процесс не под LocalSystem видит (атрибуты), но не читает и не пишет — задача упала бы после долгого BACKUP. Probe создаёт, читает и удаляет пробный файл |
| 1.7 | Расписание скорости назначения (`R_Destinations.throttle_schedule`) | Днём канал нужен людям, ночью и в выходные — копиям. Окна «дни недели (ISO, пусто — ежедневно) + время с/по + лимит» в часовом поясе расписания; проверяются по порядку, срабатывает первое подходящее; вне окон — `throttle_bps`. Окно через полночь (с > по) — вечер дня из списка и утро следующего; конец может быть 24:00; лимит окна 0 — «в это время без ограничения». Лимит спрашивается на каждом куске потока: смена окна действует **посреди** заливки. Расписание проверяется при записи (пояс, формат времени, дни, лимит ≥ 64 Кбит/с) и хранится каноничным; не разобралось при подъёме назначения — громкий отказ, а не заливка на полной скорости. Задаётся вместе с обычным лимитом (`PUT /destinations/{id}/throttle`, запрос задаёт скорость целиком); список назначений показывает действующий сейчас лимит. Намерение — переживает DR |
| 1.7 | Бинарник несёт базу часовых поясов (`time/tzdata`) | Без неё на сервере без Go `time.LoadLocation` отвечает «unknown time zone»: у каждой политики есть пояс, и планировщик не запустил бы ни одной задачи. На машине разработки ошибка не видна — Go берёт базу из своего каталога. Тест собирает программу с `-trimpath` и запускает без `GOROOT`/`ZONEINFO` |
| 1.6 | Ограничение скорости назначения (`throttle_bps`) применяет ядро | Колонка была с первой версии, но её никто не читал. Теперь реестр отдаёт плагин в обёртке-ограничителе (ведро жетонов, одно на назначение — задача, проверка и самобэкап делят одну полосу). Плагину уметь это не нужно: ограничение одинаково действует на папку, S3 и будущие SFTP/FTP — поэтому это не возможность манифеста плагина (мастер §9.1), а свойство назначения. Действует на заливку и чтение при проверке; **восстановление — без ограничения** (при аварии важна скорость). Единица — бит/с, в PWA — Мбит/с; меньше 64 Кбит/с — отказ (почти наверняка не те единицы). Задаётся при создании назначения и `PUT /destinations/{id}/throttle`; правка — намерение, переживает DR |
| 1.5 | Плагин-назначение `s3` | AWS S3 и совместимые (проверено на Garage 2.4). Запись — multipart из потока неизвестной длины: незавершённая загрузка объекта не создаёт, обрубка под ключом не остаётся. Перезапись запрещена (naming §4): до заливки — проверка, что ключа нет. Префикс назначения приписывается к ключам ядра, ключ в неканонической форме отвергается. Бакет по умолчанию адресуется путём (совместимые хранилища поддоменов обычно не понимают), регион — у хранилища, если не задан. Ключи доступа — в `S_Secrets`; S3 поднимается и в DR-bootstrap |
| 1.5 | Место на S3 — от квоты, заданной оператором | S3 API квот не сообщает. Задана `quota_bytes` — свободно = квота − сумма объектов бакета; не задана — для pre-flight место неограниченно. `CheckQuota` заодно проверяет ключи и бакет до заливки |
| 1.5 | S3 пока не immutable | WORM требует Object Lock (compliance) — versioning без lock не защита (§9.2). Пока lock не проверяется и не ставится, манифест честно говорит `is_immutable=false`, ротация удаляет вычищенное |
| 1.4 | Реализация `pg_dump` | Архив `--format=custom` (сжат, читается выборочно) — из `pg_dump` прямо в поток назначения; `--lock-wait-timeout`, чтобы не встать навечно за чужим DDL с занятым семафором (инв. 22). Подключение — переменными окружения, пароль — `PGPASSWORD`, не аргументом (аргументы видит вся машина); чужие `PG*` из окружения демона отбрасываются. Утилиты — из `method_settings.pg_bin_dir` или PATH; probe проверяет, что `pg_dump` не младше сервера |
| 1.4 | verify `pg_dump` — `pg_restore` архива целиком в никуда | Каждый блок данных читается и распаковывается, оборванный или испорченный архив не проходит; СУБД при этом не трогается и подключения не нужно. Глубже (восстановление во временную базу) — дороже и требует прав; не делаем |
| 1.4 | restore `pg_dump` — во временную базу, затем подмена | `CREATE DATABASE … TEMPLATE template0` с кодировкой и локалью исходной базы (от них зависит сортировка в 1С) → `pg_restore --single-transaction --exit-on-error` → безопасный режим: переименовать в цель (цели быть не должно); затирание: к цели нет сеансов (инв. 17) → цель отодвигается, временная встаёт на место, прежняя удаляется; при сбое — возврат. Владельцы объектов сохраняются: роль восстановления должна уметь их назначать |
| 1.4 | Адрес PostgreSQL из 1С и координата PG | 1С пишет `host port=5433`; порт по умолчанию 5432. Раньше координата PG-базы считалась по правилам MSSQL — с портом 1433. Имя базы PostgreSQL регистрозависимо и не приводится |
| 1.4 | Права роли бэкапа PostgreSQL (мастер §14) | Копия — `pg_read_all_data` (PG14+), суперпользователь или владелец базы; probe проверяет до задачи. Восстановление — `CREATEDB`. Restore-детектор PG (мастер §15) не определён — манифест сигнала не объявляет |
| 1.3 | `mssql_native` переводит адрес из формата 1С | 1С пишет `host\instance,port` и `.`/`(local)`; драйвер ждёт экземпляр путём URL и порт через двоеточие. Без перевода именованный экземпляр (`.\SQLEXPRESS` — типичный у клиентов 1С) не подключался. Разбор — `internal/onec`, общий со сканером |
| 1.3 | Staging `mssql_native`: для SQL Server на этой же машине — каталог бэкапов экземпляра | «Эта же машина» — по `SERVERPROPERTY('MachineName')`, а не по адресу из 1С. Каталог — `InstanceDefaultBackupPath` (SQL 2019+): служба SQL туда пишет, Архикон-служба читает, путь один. SQL Server на другой машине — staging обязан задать оператор (пара путей), иначе probe DEGRADED с причиной до всякого BACKUP |
| 1.3 | `R_Sources.method_settings` — настройки метода как **намерение** | staging, сжатие, раскладка при восстановлении знает только оператор → desired-поле, приходит из `SourceDesired`, переживает DR. Событие `SourceDesired` несёт desired-состояние **целиком** (поменять одно поле — прочитать, поправить, записать всё). Стратегии ядро отдаёт слияние: настройки + observed `connection_db`; адрес и имя базы — **только** observed (инв. 10) |
| 1.3 | `sdk.ArtifactPlacer` — необязательное дополнение стратегии | `RESTORE VERIFYONLY` / `RESTORE DATABASE` читает SQL Server: файл должен лежать в его staging, а не в staging ядра. Стратегия называет каталог, ядро материализует туда и убирает после. Раньше это работало только случайно — когда staging ядра и SQL Server совпадали |
| 1.3 | verify `mssql_native`: «не могу проверить» ≠ «копия битая» | Нет прав (262 — нужно CREATE DATABASE), файл не виден серверу (3201), нет связи — ошибка вызова, точка не понижается. Остальные отказы `VERIFYONLY` — приговор копии (инв. 21). Иначе неверный staging выглядел бы порчей всех копий разом |
| 1.3 | `mssql_native` отдаёт файл копии потоком | Копия ложится в staging SQL Server, а оттуда уходит в назначение потоком — без второй копии в staging ядра. Мастер §8.1 так и обещал (поток ✔); код теперь совпадает |
| 1.3 | Родословная MSSQL — с первой задачи | На обнаружении кред нет, база заводится самореферентной. Первая задача читает `family_guid` и пишет в отпечаток (обещание из `scan/cycle.go`, которое код не выполнял). Отпечаток есть и **не совпал** — базу затёрли мимо Архикона: копия не снимается, громкий governance `OVERWRITE_DETECTED`, решение за оператором (инв. 2, 7, 12) |
| 1.3 | Restore `mssql_native`: раскладка файлов и место | Без `MOVE` восстановление рядом с оригиналом упирается в его `.mdf`. Раскладка: цель есть — её же файлы; цели нет — каталоги данных/журналов экземпляра с именем цели. Безопасный режим отказывает, если база-цель уже есть. Восстановление — на сервер источника; координату цели строит сервер API |
| 1.3 | `PUT /sources/{id}/credentials`, `PUT /sources/{id}/method-settings` | Учётку бэкапа и staging задать было нечем — путь MSSQL до точки не проходил через API. Учётка — в `S_Secrets` (`DB_BACKUP_USER`), не в журнал и не в ответ; `GET /sources` показывает только факт `has_credentials`. Права учётки (мастер §14): `db_backupoperator` в базе; для verify и restore — `dbcreator` |
| 1.2 | `PUT/DELETE /sources/{id}/protection` | Взять обнаруженный источник под защиту было нечем: политика назначалась только усыновлением копии. Назначение — намерение `SourceDesired`; несбыточная пара «класс метода × движок» и политика без назначений отвергаются сразу (мастер §8.5) |

---

## 1. Физическая схема (SQLite DDL)

Префиксы: `R_` — справочники (существительные), `D_` — документы (неизменяемые факты), `S_` — регистры/состояние.

### 1.1 Журнал намерений (append-only)

```sql
-- Единый журнал (инв. 13): сквозная хронология для replay read-model и git-экспорта
CREATE TABLE S_IntentJournal (
    id          INTEGER PRIMARY KEY AUTOINCREMENT,
    event_time  TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    entity_type TEXT NOT NULL,   -- 'Policy' | 'Destination' | 'Channel' | 'SourceDesired' | 'Mask' | 'InstanceSetting' (v1.11)
    entity_id   TEXT NOT NULL,   -- GUID
    action      TEXT NOT NULL,   -- 'CREATE' | 'UPDATE' | 'DELETE'
    payload     TEXT NOT NULL    -- JSON desired-state (БЕЗ секретов)
);
```

### 1.2 Справочники

```sql
-- Источники (инв. 6: native_id присвоен нами, не заимствован)
CREATE TABLE R_Sources (
    native_id             TEXT PRIMARY KEY,
    name                  TEXT NOT NULL,
    source_type           TEXT NOT NULL,  -- 'FILE' | 'CLIENT_SERVER'
    engine                TEXT NOT NULL,  -- 'MSSQL' | 'POSTGRESQL' | 'NONE'
    -- роль и lineage: ПРОЕКЦИЯ над D_LineageRecognitions, материализуется при проведении (§5.5)
    role                  TEXT NOT NULL DEFAULT 'ORIGINAL',  -- 'ORIGINAL'|'COPY'|'FORK'
    lineage_ref           TEXT,
    -- ВНЕ контура идентичности: дрейф 1С-адреса не порождает событий распознавания
    connection_1c         TEXT,           -- файловые: строка подключения 1С File="…"; (v1.2)
    connection_db         TEXT,           -- JSON; NULL для файловых
    method_settings       TEXT,           -- desired: staging, сжатие, раскладка (v1.3); без секретов
    -- В контуре идентичности: только СУБД-адрес / файловый путь (инв. 11)
    normalized_coordinate TEXT NOT NULL,
    coordinate_form       TEXT NOT NULL,  -- 'LOCAL_PATH' | 'UNC' | 'SQL'
    lineage_fingerprint   TEXT,           -- family_guid (MSSQL) | NULL (1С/PG: = native_id, самореферентно)
    data_category         TEXT NOT NULL DEFAULT 'PDN',  -- 'PDN'|'NON_PDN'
    status                TEXT NOT NULL DEFAULT 'DISCOVERED',
        -- 'DISCOVERED'|'OK'|'DEGRADED'|'LOST'|'DISPLACED'|'PARKED'|'IGNORED'|'ABSORBED'
    active_policy_id      TEXT,
    active_policy_version INTEGER,
    last_scan_at          TIMESTAMP,
    FOREIGN KEY (lineage_ref) REFERENCES R_Sources(native_id) ON DELETE SET NULL,
    FOREIGN KEY (active_policy_id, active_policy_version)
        REFERENCES R_Policies(id, version)
);

-- Политики: forward-only версии (инв. 13). PK составной — иначе версии не сохранить.
CREATE TABLE R_Policies (
    id                  TEXT NOT NULL,
    version             INTEGER NOT NULL,
    name                TEXT NOT NULL,
    is_active           INTEGER NOT NULL DEFAULT 1,  -- активна одна версия
    cron_schedule       TEXT NOT NULL,
    timezone            TEXT NOT NULL DEFAULT 'UTC',
    method_class        TEXT NOT NULL,  -- 'PHYSICAL'|'LOGICAL'|'SNAPSHOT'
    retention_preset    TEXT NOT NULL,  -- 'SIMPLE'|'GFS_CLASSIC'|'LONG'|'CUSTOM'
    retention_gfs       TEXT NOT NULL,  -- JSON {daily:7, weekly:4, monthly:12}
    verification_rules  TEXT NOT NULL,  -- JSON {deep_verify_days:7, sampling:'ALL'|'SAMPLE'}
    encryption_enabled  INTEGER NOT NULL DEFAULT 1,
    destinations_json   TEXT NOT NULL,  -- JSON [dest_id] — ссылается, не владеет
    channels_json       TEXT NOT NULL,  -- JSON [channel_id]
    created_at          TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    PRIMARY KEY (id, version)
);

CREATE TABLE R_Destinations (
    id                  TEXT PRIMARY KEY,
    name                TEXT NOT NULL,
    plugin_type         TEXT NOT NULL,  -- 'local'|'s3'|'sftp'|'ftp'|'yandex_disk'
    connection_endpoint TEXT NOT NULL,  -- JSON БЕЗ секретов (креды → S_Secrets)
    capabilities_json   TEXT NOT NULL,  -- манифест плагина
    throttle_bps        INTEGER         -- троттлинг — свойство транспорта, не политики
);

CREATE TABLE R_NotificationChannels (
    id                 TEXT PRIMARY KEY,
    name               TEXT NOT NULL,
    plugin_type        TEXT NOT NULL,  -- 'email'|'telegram'|'max'|'web_push'
    subscribed_classes TEXT NOT NULL   -- JSON ['OPERATIONAL','GOVERNANCE','INFO']
);

-- Точки: справочник (существительное-результат), неистребимы через состояние (инв. 1, 5)
CREATE TABLE R_RecoveryPoints (
    id                 TEXT PRIMARY KEY,
    source_ref         TEXT NOT NULL,   -- по идентичности, НЕ по координате (инв. 2)
    task_ref           TEXT NOT NULL,   -- происхождение, не владение
    class_type         TEXT NOT NULL,   -- 'PHYSICAL'|'LOGICAL'|'SNAPSHOT' — всегда FULL (инв. 3)
    destination_ref    TEXT NOT NULL,
    artifact_key       TEXT NOT NULL,   -- непрозрачен для плагина; иерархия строится ядром
    artifact_hash      TEXT NOT NULL,
    artifact_size      INTEGER NOT NULL,
    trust_status       TEXT NOT NULL DEFAULT 'UNCONFIRMED',  -- ⇄ 'CONFIRMED' (обратим, инв. 21)
    artifact_state     TEXT NOT NULL DEFAULT 'ALIVE',        -- → 'EXPIRED' (запись не удаляем)
    meta_yml_written   INTEGER NOT NULL DEFAULT 0,           -- маркер завершённости (инв. 4)
    -- GFS-флаги: проставляются ОДИН РАЗ при закрытии задачи по версии политики (§5.4).
    -- Смена политики НЕ ретроактивна: старые точки доживают по своим флагам.
    is_daily_keep      INTEGER NOT NULL DEFAULT 1,
    is_weekly_keep     INTEGER NOT NULL DEFAULT 0,
    is_monthly_keep    INTEGER NOT NULL DEFAULT 0,
    retention_frozen   INTEGER NOT NULL DEFAULT 0,  -- 1 при списании источника / merge (§5.4)
    pinned             INTEGER NOT NULL DEFAULT 0,  -- ручной pin: вечный архив
    expiration_date    TIMESTAMP,
    created_at         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref)      REFERENCES R_Sources(native_id),      -- БЕЗ каскада (инв. 5)
    FOREIGN KEY (destination_ref) REFERENCES R_Destinations(id),
    FOREIGN KEY (task_ref)        REFERENCES D_BackupTasks(id)
);
```

### 1.3 Документы (неизменяемые)

```sql
CREATE TABLE D_BackupTasks (
    id                TEXT PRIMARY KEY,
    source_ref        TEXT NOT NULL,
    policy_id         TEXT NOT NULL,
    policy_version    INTEGER NOT NULL,
    start_time        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    end_time          TIMESTAMP,
    status            TEXT NOT NULL,  -- 'RUNNING'|'SUCCESS'|'FAILED'
    step_log          TEXT,
    created_point_ref TEXT,
    FOREIGN KEY (source_ref) REFERENCES R_Sources(native_id)
);
-- Инв. 22: не более одной активной задачи на источник
CREATE UNIQUE INDEX UQ_ActiveTask_PerSource
    ON D_BackupTasks(source_ref) WHERE status = 'RUNNING';

CREATE TABLE D_Restores (
    id                 TEXT PRIMARY KEY,
    point_ref          TEXT NOT NULL,
    initiator_user     TEXT NOT NULL,
    target_coordinate  TEXT NOT NULL,  -- JSON, полиморфно
    -- Заполняется ЯДРОМ после прогона дерева (инв. 19) — стратегия отдаёт лишь сырьё
    recognized_type    TEXT,           -- 'ROLLBACK'|'RENAME'|'FORK'|'OVERWRITE'
    replacement_mode   TEXT NOT NULL,  -- 'SAFE_NEW_INSTANCE'|'DESTRUCTIVE_OVERWRITE'
    idempotency_key    TEXT UNIQUE NOT NULL,
    status             TEXT NOT NULL,  -- 'PENDING'|'RUNNING'|'SUCCESS'|'FAILED'|'CANCELLED'
    created_at         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (point_ref) REFERENCES R_RecoveryPoints(id)
);

-- Источник правды для R_Sources.role / lineage_ref (инв. 12: решает оператор)
CREATE TABLE D_LineageRecognitions (
    id                TEXT PRIMARY KEY,
    source_ref        TEXT NOT NULL,  -- Y
    lineage_ref       TEXT NOT NULL,  -- X
    nature            TEXT NOT NULL,  -- 'COPY'|'FORK'
    detection_method  TEXT NOT NULL,  -- 'CREATED_BY_ARCHIKON'|'DETECTED_BY_SCANNER'
    operator_decision TEXT NOT NULL,  -- 'PENDING'|'ADOPT'|'REJECT'|'KEEP_PARKED'
    decided_at        TIMESTAMP,
    created_at        TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref)  REFERENCES R_Sources(native_id),
    FOREIGN KEY (lineage_ref) REFERENCES R_Sources(native_id)
);

-- Учётный акт, НЕ data-merge (инв. 20)
CREATE TABLE D_LineageMerges (
    id                 TEXT PRIMARY KEY,
    lineage_a_ref      TEXT NOT NULL,  -- закрывается → status='ABSORBED'
    lineage_b_ref      TEXT NOT NULL,  -- наследник
    merge_date         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    freeze_retention_a INTEGER NOT NULL DEFAULT 1,
    FOREIGN KEY (lineage_a_ref) REFERENCES R_Sources(native_id),
    FOREIGN KEY (lineage_b_ref) REFERENCES R_Sources(native_id)
);

CREATE TABLE D_Alerts (
    id           TEXT PRIMARY KEY,
    alert_class  TEXT NOT NULL,  -- 'OPERATIONAL'|'GOVERNANCE'|'INFO' (инв. 26)
    alert_type   TEXT NOT NULL,
    severity     TEXT NOT NULL,  -- 'HIGH'|'MEDIUM'|'LOW'
    source_ref   TEXT,
    payload_json TEXT NOT NULL,
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    FOREIGN KEY (source_ref) REFERENCES R_Sources(native_id)
);
-- Связь алерт↔канал НЕ хранится: маршрутизация динамическая по подпискам
```

### 1.4 Регистры

```sql
-- DEK вне артефакта и вне точки: разрешает конфликт «ротация ключа vs WORM» (инв. 27)
CREATE TABLE S_PointKeys (
    point_id               TEXT PRIMARY KEY,
    wrapped_dek            BLOB NOT NULL,
    master_key_fingerprint TEXT NOT NULL,  -- каким KEK разворачивать перед re-wrap
    rewrapped_at           TIMESTAMP,
    FOREIGN KEY (point_id) REFERENCES R_RecoveryPoints(id) ON DELETE CASCADE
);

-- История: нужна временная ось (не PK по паре!) — питается observed-событиями сканера
CREATE TABLE S_CoordinateHistory (
    id                    INTEGER PRIMARY KEY AUTOINCREMENT,
    native_id             TEXT NOT NULL,
    normalized_coordinate TEXT NOT NULL,
    coordinate_form       TEXT NOT NULL,
    observed_from         TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    observed_to           TIMESTAMP,     -- NULL = текущая
    FOREIGN KEY (native_id) REFERENCES R_Sources(native_id)
);

-- Память привязок координата↔id: ответ оператора запоминается, повтор не дёргает
CREATE TABLE S_CoordinateBindings (
    normalized_coordinate TEXT PRIMARY KEY,
    native_id             TEXT NOT NULL,
    confirmed_by_operator INTEGER NOT NULL DEFAULT 0,
    confirmed_at          TIMESTAMP,
    FOREIGN KEY (native_id) REFERENCES R_Sources(native_id)
);
```

### 1.5 Секреты

```sql
-- Креды назначений и прочее. Envelope: значение зашифровано под KEK из passphrase.
-- В git-экспорт НЕ попадает. При DR вводится вручную (bootstrap, §6.2).
CREATE TABLE S_Secrets (
    id                     TEXT PRIMARY KEY,
    scope                  TEXT NOT NULL,  -- 'DESTINATION'|'DB_BACKUP_USER'|'CHANNEL'
    owner_ref              TEXT NOT NULL,  -- id назначения/канала/источника
    encrypted_value        BLOB NOT NULL,
    master_key_fingerprint TEXT NOT NULL,
    updated_at             TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);

-- Токены доступа к API (v1.11). Только хеш: сам токен показывается один раз.
-- В журнал намерений и git-экспорт НЕ попадает; в самобэкап — хешами.
CREATE TABLE S_ApiTokens (
    id           TEXT PRIMARY KEY,
    name         TEXT NOT NULL,
    role         TEXT NOT NULL CHECK (role IN ('viewer','operator')),
    token_hash   TEXT NOT NULL UNIQUE,   -- hex SHA-256
    created_at   TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP,
    last_used_at TIMESTAMP,
    revoked_at   TIMESTAMP              -- отзыв — отметка, строка остаётся для аудита
);

-- Настройки инстанса — проекция события InstanceSetting (v1.11).
CREATE TABLE R_InstanceSettings (
    key        TEXT PRIMARY KEY,         -- 'selfbackup'
    value      TEXT NOT NULL,            -- JSON desired-state
    updated_at TIMESTAMP NOT NULL DEFAULT CURRENT_TIMESTAMP
);
```

### 1.6 Индексы

```sql
CREATE INDEX IDX_Points_Source     ON R_RecoveryPoints(source_ref, expiration_date);
CREATE INDEX IDX_Points_Restorable ON R_RecoveryPoints(artifact_state, trust_status, meta_yml_written);
CREATE INDEX IDX_Points_Rotation   ON R_RecoveryPoints(is_daily_keep, is_weekly_keep, is_monthly_keep, retention_frozen, pinned);
CREATE INDEX IDX_Tasks_Source      ON D_BackupTasks(source_ref, status);
CREATE INDEX IDX_CoordHist_Lookup  ON S_CoordinateHistory(normalized_coordinate, observed_to);
CREATE INDEX IDX_Alerts_Class      ON D_Alerts(alert_class, created_at);
```

### 1.7 Проекция: КаталогТочек

Не таблица — VIEW над справочником (инв. 1).

```sql
CREATE VIEW V_Catalog AS
SELECT p.*, d.plugin_type,
       -- restorable = жив И подтверждена И yml дописан.
       -- WORM-исключение: на immutable точка может быть EXPIRED логически,
       -- но физически жива → фактическую доступность даёт check_integrity (§5.3)
       CASE WHEN p.artifact_state='ALIVE'
             AND p.trust_status='CONFIRMED'
             AND p.meta_yml_written=1
            THEN 1 ELSE 0 END AS restorable
FROM R_RecoveryPoints p
JOIN R_Destinations d ON d.id = p.destination_ref;
```

---

## 2. Ключ артефакта

Строит **ядро**; для плагина ключ непрозрачен (строка, §9.1 мастера).

**Гибрид: машинный префикс + человеческое имя** (детали — `archikon-naming.md`).

```
sources/{native_id}/{ИМЯ_ПО_ШАБЛОНУ}.bin       — артефакт
sources/{native_id}/{ИМЯ_ПО_ШАБЛОНУ}.meta.yml  — метаданные (ПОСЛЕДНИМ, инв. 4; DEK внутри НЕТ)
__archikon_self__/{timestamp}.selfbackup       — самобэкап (шаблон не применяется)

пример: sources/4a1102cd-.../Бухгалтерия_20260714_0300_a1b2.bin
```

- **Префикс машинный** (`native_id`) — стабилен, переживает переименование базы, даёт эффективный `list(префикс)` при DR.
- **Имя файла — по шаблону оператора** (`naming_template` в политике). Обязан содержать `{short}`/`{point_id}` — иначе уникальность не гарантирована. Санитизация: кириллица/пробелы/запрещённые символы (см. naming §5).
- **Имя — ярлык, не состояние** (инв. 1): парсить его для логики запрещено; правда — в каталоге и `meta.yml`.
- Перезапись запрещена; `attempt-N` при ретрае на WORM — техническая метка ядра (§5.6).

---

## 3. API (OpenAPI 3.0, локальный)

```yaml
openapi: 3.0.3
info:
  title: Архикон Local API
  version: 1.0.0
paths:
  /api/v1/state:
    get:
      summary: Режим инстанса
      description: |
        NORMAL — работает. LOCKED — ключи есть, ждёт passphrase.
        RECOVERY — чистый инстанс: намерения нет, нужен bootstrap (§6).
      responses:
        '200':
          content:
            application/json:
              schema:
                type: object
                properties:
                  mode: { type: string, enum: [NORMAL, LOCKED, RECOVERY] }

  /api/v1/auth/unlock:
    post:
      summary: Ввод passphrase (LOCKED → NORMAL)
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [passphrase]
              properties:
                passphrase: { type: string, format: password }
      responses:
        '200': { description: Разблокирован }
        '401': { description: Неверная фраза }

  /api/v1/recovery/bootstrap:
    post:
      summary: 'DR шаг 0: ручной ввод creds назначения (минует envelope)'
      description: Разрывает круг «creds внутри самобэкапа». Только в режиме RECOVERY.
      requestBody:
        required: true
        content:
          application/json:
            schema:
              type: object
              required: [plugin_type, endpoint, credentials]
              properties:
                plugin_type: { type: string }
                endpoint:    { type: object }
                credentials: { type: object }
      responses:
        '200':
          description: Список найденных самобэкапов (list __archikon_self__/)
        '409': { description: Инстанс не в режиме RECOVERY }

  /api/v1/sources:
    get:
      summary: Источники с фильтрами
      parameters:
        - { name: status, in: query, schema: { type: string } }
        - { name: red_only, in: query, schema: { type: boolean } }

  /api/v1/sources/pending-decisions:
    get:
      summary: Распознавания, ждущие ответа оператора
      description: Один вопрос за раз (анти-фатиг). Ответ запоминается в S_CoordinateBindings.

  /api/v1/sources/{native_id}/recognition:
    post:
      summary: Решение оператора по природе источника
      description: |
        Создаёт D_LineageRecognitions и МАТЕРИАЛИЗУЕТ проекцию role/lineage_ref (§5.5).
        Переход копия→форк — только этим вызовом (инв. 12), автоматом никогда.
        Политика — намерение SourceDesired в той же транзакции (v1.9): при
        ADOPT_AS_FORK необязательна, но названная проверяется как в PUT /protection;
        KEEP_PARKED и REJECT_IGNORE снимают политику, если она была.
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [decision]
              properties:
                decision: { type: string, enum: [ADOPT_AS_FORK, REJECT_IGNORE, KEEP_PARKED] }
                active_policy_id:      { type: string, format: uuid }
                active_policy_version: { type: integer }
      responses:
        '200': { description: 'Решение проведено; при назначенной политике ответ называет method' }
        '404': { description: 'Нет источника, ожидающего решения, или версии политики' }
        '409': { description: 'Версия политики не активна' }
        '422': { description: 'Несбыточная политика: нет назначений или реализации под движок' }

  /api/v1/sources/{native_id}/backup:
    post:
      summary: Снять копию сейчас — вне расписания (v1.9)
      description: |
        Задача встаёт в полосу задач и ждёт текущую (копии и deep-проверки идут
        по одной). Точка — обычная точка активной политики: ротация, отсчёт
        расписания от неё. Очередь в памяти, перезапуск демона её сбрасывает.
      responses:
        '202': { description: 'Поставлено в очередь; ответ несёт task_id' }
        '404': { description: Источник не найден }
        '409': { description: 'Не под защитой, статус не OK, задача уже идёт или уже в очереди' }
        '503': { description: 'Инстанс без исполнителя задач' }

  /api/v1/points/{point_id}/verify:
    post:
      summary: Проверить точку сейчас — shallow, затем deep (v1.9)
      description: |
        Итог — в trust_status и last_deep_verify_at точки и, при провале, в
        алерте (регрессия подтверждённой точки — громко, инв. 21).
      responses:
        '202': { description: Поставлено в очередь }
        '404': { description: Точка не найдена }
        '409': { description: 'Артефакт не жив или meta.yml не дописан; точка уже в очереди' }

  /api/v1/tasks:
    get:
      summary: История задач бэкапа (D_BackupTasks), новые первыми (v1.9)
      parameters:
        - { name: source_id, in: query, schema: { type: string } }
        - { name: limit, in: query, schema: { type: integer, default: 50, maximum: 500 } }
      description: |
        Каждая задача — статус, время начала и конца, созданная точка (ключ,
        размер) и причина отказа. GET /sources дополнительно отдаёт по источнику
        last_success_at, next_run_at, last_task и queued.

  /api/v1/catalog:
    get:
      summary: Точки восстановления, новые первыми (до 200)
      parameters:
        - { name: restorable, in: query, schema: { type: boolean }, description: 'true — только восстанавливаемые' }
        - { name: source_id, in: query, schema: { type: string } }
        - { name: destination_id, in: query, schema: { type: string }, description: 'v1.15' }
      description: |
        Точка — база, класс метода, ключ и размер артефакта, доверие и состояние,
        restorable, последняя проверка, флаги хранения и оценка «хранится до»
        (v1.13), хранилище — destination_id, destination_name, plugin_type (v1.15).

  /api/v1/settings/selfbackup:
    get:
      summary: Самобэкап — настройка, её источник и статус (v1.11)
      description: |
        destination_id, every, source ('setting'|'env'|'none'), последний удачный
        (время, ключ), последняя ошибка, следующий запуск и что лежит в назначении.
    put:
      summary: Задать назначение и период — намерение InstanceSetting (v1.11)
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                destination_id: { type: string, description: 'Пусто — самобэкап выключен' }
                every:          { type: string, description: 'Go-длительность, не реже раза в 15 минут: 6h, 24h' }
      responses:
        '200': { description: Записано в журнал намерений }
        '400': { description: Период не разобрать или слишком частый }
        '422': { description: Назначение не найдено }

  /api/v1/destinations/{id}/name:
    put:
      summary: Переименовать хранилище (v1.16)
      requestBody:
        content:
          application/json:
            schema: { type: object, properties: { name: { type: string, description: 'от 1 до 100 символов' } } }
      responses:
        '200': { description: Записано в журнал намерений }
        '400': { description: Пустое или длинное имя }
        '404': { description: Хранилище не найдено }

  /api/v1/destinations/{id}/check:
    post:
      summary: Проверить доступ — замер места сейчас (v1.13)
      description: |
        CheckQuota плагина: место и заодно доступ (ключи, бакет, каталог). Итог
        запоминается в S_DestinationSpace; GET /destinations отдаёт последний замер
        (space: free_bytes, total_bytes, unlimited, error, checked_at). Фоном замер
        идёт раз в -space-every; свободно меньше -low-space-pct — алерт LOW_SPACE раз в сутки.
      responses:
        '200': { description: 'ok и space; провал проверки — ok=false с error, не ошибка запроса' }
        '404': { description: Хранилище не найдено }

  /api/v1/sources/{native_id}/check:
    post:
      summary: Проверить подключение к СУБД — probe с учёткой, без копии (v1.13)
      responses:
        '200': { description: 'ok, status OK|DEGRADED|IMPOSSIBLE|ERROR, reasons, method' }
        '404': { description: Источник не найден }
        '422': { description: Нет реализации метода под движок }

  /api/v1/alerts:
    get:
      summary: Алерты, новые первыми; фильтры class, severity, source_id, acked=true|false (v1.13)
      description: У квитированного — acked_at и acked_by; governance квитируется, но не пропадает.

  /api/v1/alerts/{id}/ack:
    post:
      summary: Квитировать — «увидел, занимаюсь» (v1.13); отдельный факт в D_AlertAcks, повтор ничего не меняет
      responses:
        '200': { description: 'id и acked_by — имя токена' }
        '404': { description: Алерт не найден }

  /api/v1/settings/scan:
    get:
      summary: Сканер — настройка из окружения и последний проход (v1.13, только чтение)
      description: |
        enabled, every, source='env', providers [{kind dirs|srvinfo|v8i, paths, default}],
        last_run_at, last_found {seen, new, copies, moves, overwrites, questions, missing},
        failures — поставщики, которые не отработали.

  /api/v1/settings/selfbackup/run:
    post:
      summary: Сделать самобэкап сейчас (v1.11)
      responses:
        '202': { description: Запущено }
        '409': { description: Самобэкап не настроен }

  /api/v1/instance/passphrase:
    put:
      summary: Сменить passphrase (v1.11)
      description: |
        Перезаворачивает все мастер-ключи под новый KEK; DEK и артефакты не
        трогаются. Сразу после смены снимается самобэкап: прежние открываются
        прежней фразой. ARCHIKON_PASSPHRASE службы оператор меняет сам —
        иначе после перезапуска инстанс встанет в LOCKED и попросит фразу.
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [current, new]
              properties:
                current: { type: string }
                new:     { type: string, minLength: 12 }
      responses:
        '200': { description: 'Сменена; ответ говорит, запущен ли самобэкап' }
        '400': { description: 'Новая фраза короче 12 символов или совпадает с текущей' }
        '403': { description: 'Текущая фраза неверна (не 401: токен верен, клиент не должен выкидывать на вход)' }

  /api/v1/tokens:
    get:
      summary: Токены доступа — без значений (v1.11, только оператор)
      description: Из S_ApiTokens и из окружения (source='env'); current — токен этого запроса.
    post:
      summary: Выпустить токен — значение показывается один раз
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [name, role]
              properties:
                name: { type: string }
                role: { type: string, enum: [viewer, operator] }
      responses:
        '201': { description: 'id и token' }

  /api/v1/tokens/{id}:
    delete:
      summary: Отозвать токен
      responses:
        '200': { description: Отозван }
        '404': { description: Не найден }
        '409': { description: 'Токен из окружения или последний действующий токен оператора' }

  /api/v1/sources/{native_id}/protection:
    put:
      summary: Взять источник под защиту — назначить версию политики (v1.2)
      description: |
        Пишет намерение SourceDesired (инв. 13). Отказ заранее (мастер §8.5):
        у класса метода политики нет реализации под движок источника или
        платформу; у политики нет назначений. Копию под защиту берут только
        решением recognition (инв. 12).
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [policy_id, policy_version]
              properties:
                policy_id:      { type: string }
                policy_version: { type: integer }
      responses:
        '200': { description: 'Назначено; ответ называет подобранную реализацию (method)' }
        '404': { description: Нет источника или версии политики }
        '409': { description: 'Источник — копия, или версия политики не активна' }
        '422': { description: 'Несбыточная комбинация: нет метода или нет назначений' }
    delete:
      summary: Снять с защиты (точки остаются и доживают по своим флагам, инв. 5)

  /api/v1/sources/{native_id}/credentials:
    put:
      summary: Учётка бэкапа СУБД (v1.3) — в S_Secrets, не в журнал и не в ответ
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [user]
              properties:
                user:     { type: string }
                password: { type: string, format: password }
      responses:
        '200': { description: Сохранена }
        '422': { description: Источник не клиент-серверный }

  /api/v1/sources/{native_id}/method-settings:
    put:
      summary: Настройки метода — намерение (v1.3); пустой объект — сбросить
      requestBody:
        content:
          application/json:
            schema:
              type: object
              properties:
                staging:
                  type: object
                  properties:
                    sql_server_path: { type: string, description: 'куда пишет BACKUP DATABASE' }
                    local_path:      { type: string, description: 'тот же каталог глазами Архикона' }
                compression: { type: boolean }
                relocations:
                  type: array
                  items:
                    type: object
                    properties:
                      logical_name: { type: string }
                      target_path:  { type: string }
      responses:
        '200': { description: Записано в журнал намерений }
        '400': { description: 'staging задан наполовину или неизвестное поле' }

  /api/v1/restores:
    post:
      summary: Запуск восстановления (одношаговое, локальное)
      requestBody:
        content:
          application/json:
            schema:
              type: object
              required: [point_id, replacement_mode, idempotency_key]
              properties:
                point_id:          { type: string, format: uuid }
                target_coordinate: { type: string, description: 'Для файловой точки можно опустить — сервер нормализует target_database (v1.2)' }
                target_database:   { type: string, description: 'Имя базы на СУБД; для файловой — каталог восстановления' }
                replacement_mode:  { type: string, enum: [SAFE_NEW_INSTANCE, DESTRUCTIVE_OVERWRITE] }
                idempotency_key:   { type: string, format: uuid }
                source_still_alive: { type: boolean, description: 'По умолчанию — статус источника ≠ ABSORBED (v1.2)' }
      responses:
        '202': { description: 'Проверки пройдены, документ RUNNING, восстановление идёт в фоне (v1.12); ответ — restore_id' }
        '409': { description: 'Конфликт idempotency_key ИЛИ overwrite без DESTRUCTIVE_OVERWRITE' }
        '412': { description: 'Точка не restorable (verify не пройден)' }
        '503': { description: 'Инстанс без исполнителя фоновых задач' }
    get:
      summary: Восстановления, новые первыми (v1.12)
      parameters:
        - { name: limit, in: query, schema: { type: integer, default: 20, maximum: 200 } }

  /api/v1/restores/{restore_id}:
    get:
      summary: Документ восстановления и ход (v1.12)
      description: |
        status RUNNING | SUCCESS | FAILED, recognized_type после успеха, error при
        отказе, started_at / finished_at; у идущего — progress (phase, done_bytes,
        total_bytes, percent, eta_seconds). Тот же progress — у RUNNING-задач копии
        в GET /tasks и в last_task из GET /sources.

  /api/v1/policies/{id}/versions:
    post:
      summary: Новая версия политики (forward-only)
      description: |
        НЕ ретроактивно: новая схема retention — только для будущих копий.
        Ответ содержит affected_points_count — сколько существующих точек
        доживут по старой схеме. UI обязан это показать.
        Источники политики переходят на новую версию (v1.10). Версия
        проверяется как назначение: cron, пояс, retention; назначения есть и
        существуют; класс метода подходит движку каждого источника (§8.5).
      responses:
        '201':
          content:
            application/json:
              schema:
                type: object
                properties:
                  version: { type: integer }
                  affected_points_count: { type: integer }
                  sources_moved: { type: integer }
                  warning: { type: string }
        '400': { description: 'Расписание, пояс или retention не разобрать' }
        '404': { description: Политика не найдена }
        '422': { description: 'Нет назначений или неизвестное назначение; класс метода не подходит источникам — ответ их называет' }
```

---

## 4. Go SDK

### 4.1 Стратегия метода

```go
package sdk

import ("context"; "io")

type MethodManifest struct {
    ClassType            string `json:"class_type"`             // PHYSICAL|LOGICAL|SNAPSHOT
    ConsistencyLevel     string `json:"consistency_level"`      // APPLICATION|CRASH
    SupportsStreaming    bool   `json:"supports_streaming"`     // пишет в io.Writer
    Platform             string `json:"platform"`               // windows|linux|any
    ProvidesLineage      bool   `json:"provides_lineage"`       // family_guid
    ProvidesRestoreSignal bool  `json:"provides_restore_signal"`// restorehistory / pg_controldata
    VerifyRequiresFile   bool   `json:"verify_requires_file"`   // RESTORE VERIFYONLY, chdbfl → нужен путь
    RestoreRequiresFile  bool   `json:"restore_requires_file"`  // RESTORE DATABASE читает файл, не поток
    ManagedCompatible    bool   `json:"managed_compatible"`     // MVP: bool; при managed → перечисление
    // Цепочек/инкремента НЕТ (инв. 3): снимки ФС используются ТОЛЬКО как полные
}

// Куда писать — решает ЯДРО (инв. 24). Заполнено строго одно поле.
type ProduceTarget struct {
    Writer    io.Writer // потоковый режим: подключён к put() плагина через io.Pipe
    LocalPath string    // непотоковый: ядро стейджит, затем put() целиком
}

type EstimateSize struct {
    StagingBytes int64 // место на источнике под temp; 0 если потоковый
    FinalBytes   int64 // итог на назначении
}

// Сырьё для классификации. Тип события определяет ЯДРО (инв. 19):
// стратегия не знает, «сам ли Архикон это делал».
type RestoreEvidence struct {
    ActualCoordinate   string
    LineageOnTarget    string // родословная целевой базы ПОСЛЕ восстановления
    ForeignRestoreSeen bool
}

type MethodStrategy interface {
    Manifest() MethodManifest
    Probe(ctx context.Context, conn ConnectionInfo) (ProbeResult, error)
    Estimate(ctx context.Context, conn ConnectionInfo) (EstimateSize, error)

    // Полная копия (инв. 3). Живая база, пользователей не выгоняем (инв. 17).
    Produce(ctx context.Context, conn ConnectionInfo, target ProduceTarget) (ProduceResult, error)

    // Deep-проверка. Артефакт даёт ядро: поток ИЛИ путь (если VerifyRequiresFile).
    // conn — v1.1: проверку выполняет СУБД, а не файл сам по себе
    // (RESTORE VERIFYONLY — операция сервера), координату знает только ядро.
    ValidateRestorability(ctx context.Context, conn ConnectionInfo, artifact ArtifactSource) (bool, error)

    // Одношаговый (цепочек нет → нет finalStep/NORECOVERY).
    // Возвращает СЫРЬЁ, не тип события. conn — координата ЦЕЛИ (v1.1).
    Restore(ctx context.Context, conn ConnectionInfo, artifact ArtifactSource, target string, mode string) (RestoreEvidence, error)

    // Зовутся и из цикла скана, не только из backup/restore
    ReadLineage(ctx context.Context, conn ConnectionInfo) (string, error)
    ReadRestoreSignal(ctx context.Context, conn ConnectionInfo) (RestoreSignal, error)

    // Ядро вызывает ВСЕГДА, включая аварийный путь (инв. 23)
    Cleanup(ctx context.Context, tempPath string) error
}

type ArtifactSource struct {
    Reader    io.Reader // если VerifyRequiresFile/RestoreRequiresFile = false
    LocalPath string    // ядро сматериализовало из fetch()
}

// v1.3: необязательное дополнение. Файл читает внешняя система (SQL Server) —
// стратегия называет каталог (как его видит Архикон), ядро кладёт туда
// сматериализованный артефакт и убирает после. Транспорт по-прежнему у ядра.
type ArtifactPlacer interface {
    ArtifactDir(ctx context.Context, conn ConnectionInfo) (string, error)
}
type ProbeResult struct { Status string; Reasons []string } // OK|DEGRADED|IMPOSSIBLE
type ProduceResult struct { BytesWritten int64; Hash string }
type RestoreSignal struct { Detected bool; At string; Source string }
type ConnectionInfo struct { Conn1C, ConnDB string; Creds []byte }
```

### 4.2 Плагин хранилища

```go
type StorageManifest struct {
    PluginType        string `json:"plugin_type"`
    SupportsStreaming bool   `json:"supports_streaming"`
    IsImmutable       bool   `json:"is_immutable"`   // WORM: гарантия против удаления, включая злоумышленника с кредами
    ServerSideEncrypt bool   `json:"server_side_encrypt"` // ДОПОЛНИТЕЛЬНО к нашему envelope
    SupportsResume    bool   `json:"supports_resume"`
    SupportsRangeRead bool   `json:"supports_range_read"`
}

type StoragePlugin interface {
    Manifest() StorageManifest
    Put(ctx context.Context, key string, r io.Reader, creds []byte) (int64, error)
    Fetch(ctx context.Context, key string, creds []byte) (io.ReadCloser, error)
    FetchRange(ctx context.Context, key string, offset, length int64, creds []byte) (io.ReadCloser, error)
    List(ctx context.Context, prefix string, creds []byte) ([]string, error)
    Delete(ctx context.Context, key string, creds []byte) error // ядро НЕ зовёт при IsImmutable
    CheckIntegrity(ctx context.Context, key string, expectedSize int64, creds []byte) (bool, error) // shallow: без хеша
    CheckQuota(ctx context.Context, creds []byte) (free, total int64, err error)
}
```

### 4.3 Плагин уведомлений

```go
type NotifierManifest struct {
    PluginType      string `json:"plugin_type"`
    RichFormat      bool   `json:"rich_format"`   // плагин рендерит САМ
    Attachments     bool   `json:"attachments"`
    DeliveryReceipt bool   `json:"delivery_receipt"`
    RateLimited     bool   `json:"rate_limited"`
}

// Ядро формирует структурированное сообщение; плагин рендерит под свой формат.
// Ядро не знает, как рендерить под Telegram.
type Message struct {
    ID        string
    Class     string // OPERATIONAL|GOVERNANCE|INFO — уже отфильтровано ядром по подписке
    Severity  string
    Subject   string
    BodyPlain string // ОБЯЗАТЕЛЬНЫЙ fallback
    BodyRich  string // если RichFormat
    Payload   map[string]string
    Attachment []byte
}

type NotifierPlugin interface {
    Manifest() NotifierManifest
    Send(ctx context.Context, msg Message, config []byte) error // упал → очередь ретрая, бэкап не страдает
}
```

---

## 5. Алгоритмы ядра

### 5.1 Pre-flight (функция ядра)

Сравнивает и решает **ядро** — ни стратегия, ни плагин не знают друг о друге.

```
1. Захват семафора lock:source:native_id       → занят? отложить (инв. 22)
2. strategy.Probe()                             → DEGRADED/IMPOSSIBLE? отказ + алерт
3. est := strategy.Estimate()                   → StagingBytes, FinalBytes
4. free := storage.CheckQuota()
5. est.FinalBytes + запас > free                → ОТКАЗ + операционный алерт «мало места»
6. est.StagingBytes > свободного на источнике   → ОТКАЗ (только если !SupportsStreaming)
7. Выбор транспорта:
     method.SupportsStreaming && storage.SupportsStreaming
        → io.Pipe: ProduceTarget{Writer} ⇄ storage.Put()
        → иначе:   ProduceTarget{LocalPath} → storage.Put(temp)
8. defer strategy.Cleanup()                     ← ВСЕГДА, включая панику (инв. 23)
```

### 5.2 Сканеры — два разных, не один

**Клиент-серверный** (rac/ras применимы — есть кластер):
```
rac/ras → «с какой СУБД работаешь?» → тип, адрес, имя базы
       → идём к SQL напрямую по сети (тем же маршрутом, что 1С)
       → ReadLineage() → family_guid (MSSQL) | none (PG)
1С видна, СУБД недостижима/нет прав → DEGRADED
```

**Клиент-серверный на хосте сервера 1С** (v1.1, предпочтительный — rac/ras не нужны):
```
реестр служб → ragent → каталог данных кластера (-d)
       → srvinfo/reg_NNNN/1CV8Clst.lst (копия …o.lst — только без основного, v1.8) → кластер: uuid, имя, порт, сервер
                                        → базы: uuid, имя, тип СУБД, сервер СУБД, имя базы
       → далее как выше: идём к SQL, ReadLineage()
формат внутренний → не разобрали = ОТКАЗ с причиной, НЕ «баз не найдено»
```

**Файловый** (rac/ras НЕприменимы — кластера нет!):
```
обход каталогов (локальных и UNC) → поиск *.1CD
       → чтение заголовка .1CD (версия, идентификатор)
       → поиск нашей метки-файла рядом (несёт native_id + путь-на-момент)
       → нормализация координаты (UNC-канон → UUID тома)
Родословной от СУБД нет → = native_id (самореферентно)
```

Оба зовут `ReadRestoreSignal()` **периодически**, не только при бэкапе.

### 5.3 Дерево распознавания (исправленное)

```
Скан нашёл базу на координате C (нормализованной)
│
├─ C есть в S_CoordinateBindings?
│   │
│   ├─ ДА → сверяем отпечаток (lineage_fingerprint / метка / сохранённый id)
│   │       │
│   │       ├─ совпал → штатно. ReadRestoreSignal()?
│   │       │            ├─ сигнал есть, Архикон сам НЕ делал
│   │       │            │    → ВОПРОС оператору: «откат Y или иное?» (не решаем молча)
│   │       │            └─ нет → status=OK
│   │       │
│   │       └─ НЕ совпал (ЧУЖАЯ родословная) → OVERWRITE, линия рвётся
│   │            ├─ прежний источник Y → status='DISPLACED' (вытеснен ОН, не новая база)
│   │            │   его точки ЖИВЫ и restorable (точка ≠ координата, инв. 2)
│   │            ├─ ГРОМКИЙ GOVERNANCE-алерт (возможно уничтожена боевая) — не «тихий»
│   │            └─ авто-действий НЕТ; предлагаем форс-бэкап — кнопку жмёт человек
│   │
│   └─ НЕТ → ReadLineage()
│           │
│           ├─ есть family_guid → ищем источник с той же родословной
│           │    ├─ найден на ДРУГОЙ живой координате (сосуществует)
│           │    │    → КОПИЯ (инв. 9). role='COPY', status='PARKED', не бэкапим.
│           │    │      D_LineageRecognitions(PENDING) → вопрос оператору.
│           │    │      «Живая» = статус ≠ ABSORBED (DEGRADED/LOST тоже живые).
│           │    ├─ найден, но старая координата ИСЧЕЗЛА → ПЕРЕЕЗД/ПЕРЕИМЕНОВАНИЕ
│           │    │    → обновляем координату, S_CoordinateHistory, ИНФО-алерт
│           │    └─ не найден → новая база
│           │
│           └─ родословной нет (1С/PG) → ищем нашу метку рядом
│                ├─ метка есть, путь-в-метке ≠ фактический
│                │    → «метка помнит другое место»: копия или переезд?
│                │      ВОПРОС оператору, ответ → S_CoordinateBindings (больше не спросим)
│                ├─ метка есть, путь совпал → штатно
│                └─ метки нет → НОВАЯ база: native_id = GUID,
│                     status='DISCOVERED', пишем метку, предлагаем план
```

### 5.4 Ротация

```
Проставление флагов — ОДИН РАЗ при закрытии D_BackupTasks по policy_version задачи:
  is_daily_keep = 1 (всегда для новой)
  пересчёт слотов: последняя копия дня/недели/месяца в окне → соответствующий флаг
  вытесненные за окно → флаг снимается

Смена версии политики НЕ ретроактивна:
  новые копии → новая схема; существующие доживают по СВОИМ флагам.
  API возвращает affected_points_count; UI обязан показать:
  «новая схема — для будущих копий; N точек доживут по старой».

Заморозка (retention_frozen=1): при списании источника / merge линии A.
  Флаги фиксируются как есть, пересчёта не будет — точки естественно стареют.

Движок (периодический):
  SELECT ... WHERE is_daily_keep=0 AND is_weekly_keep=0 AND is_monthly_keep=0
              AND pinned=0
  → artifact_state = 'EXPIRED'
  → if !destination.IsImmutable: storage.Delete(key)
    else: НЕ удаляем — «EXPIRED» логический; физически жив, пока хранилище не подчистит;
          restorable для WORM определяется фактическим наличием (check_integrity)
```

### 5.5 Материализация проекции role/lineage_ref

```
POST /sources/{id}/recognition (decision) →
  1. INSERT D_LineageRecognitions (факт — правда)
  2. UPDATE R_Sources SET role=?, lineage_ref=?, status=?   ← материализация проекции
       ADOPT_AS_FORK → role='FORK',  status='OK', назначить политику
       REJECT_IGNORE → role='COPY',  status='IGNORED'  (алерт гашен НАВСЕГДА)
       KEEP_PARKED   → role='COPY',  status='PARKED'
  3. INSERT S_CoordinateBindings (запомнили — повторно не спросим)
```
Поле в справочнике — **кэш документа**; править его в UI напрямую нельзя.

### 5.6 Retry `put` — ветка WORM

Разрешение противоречия «идемпотентный retry vs запрет delete на immutable»:

```
Обрыв put(key):
  ├─ SupportsResume         → докачка со смещения
  ├─ !Resume && !Immutable  → Delete(key) + Put(key) заново
  └─ !Resume && Immutable   → Delete ЗАПРЕЩЁН.
       → Put под НОВЫМ ключом: {point_id}-attempt-{N}.bin
       → недописанный orphan бросаем: он безвреден (нет meta.yml → в каталог не попадёт),
         но НЕ вычищаем — только retention самого хранилища.
       ⚠ orphan'ы копятся → CheckQuota/pre-flight обязаны это учитывать.
```

---

## 6. Режимы инстанса и DR

### 6.1 Три режима (LOCKED ≠ RECOVERY)

| Режим | Состояние | UI |
|-------|-----------|-----|
| `NORMAL` | работает, KEK в памяти | обычные экраны |
| `LOCKED` | **намерение и ключи есть**, ждёт passphrase | одно поле passphrase |
| `RECOVERY` | **чистый инстанс**: намерения нет, ключей нет | мастер DR (§6.2) |

Не путать: LOCKED — «расшифруй меня», RECOVERY — «восстанови меня с нуля».

### 6.2 DR-bootstrap

```
1. Чистый бинарь стартует → RECOVERY (API 423, кроме /recovery/*)
2. Админ выбирает тип назначения, ВРУЧНУЮ вводит creds
   → минует envelope (иначе круг: creds внутри самобэкапа, до которого без creds не добраться)
3. storage.List("__archikon_self__/") → выбор архива → Fetch()
4. Импорт намерения (S_IntentJournal replay → read-model)
5. Passphrase → KEK → unwrap S_PointKeys, S_Secrets
6. → NORMAL
```

**Самобэкап:** по расписанию (не при каждой задаче) — дамп SQLite, шифрование под KEK, `put` в `__archikon_self__/`.

---

## 7. Открытые вопросы реализации

- ~~**VSS-писатель 1С**~~ — *снято v1.2:* писателя нет, `vss` объявляет CRASH (§0.1).
- **Транзакционно тихий снимок** (короткая блокировка `.1CL` на момент снимка) и **глубокая проверка файловой копии** (`ibcmd infobase dump` по распакованной копии) — мастер §15.
- **PG restore-детектор на уровне базы** (не кластера): `pg_controldata` кластерный; вероятно смена OID / mtime в `PGDATA/base/{oid}`. Проверить.
- **Таблица алиасов СУБД:** 1С отдаёт `.\SQLEXPRESS` / `localhost` / NetBIOS — не резолвятся из сегмента Архикона. Нужна карта трансляции.
- **Сетевой namespace:** канон UNC → UUID тома/шары (Windows `\\fs\share` vs Linux mount-point).
- **«Живая координата»** (инв. 9): считаем живыми DEGRADED и LOST (иначе граница «дрейф vs копия» зависит от таймингов скана); не-живые — только ABSORBED.
  **Следствие реализации (v1.1):** раз LOST считается живым, автоматический ПЕРЕЕЗД распознаётся только когда прежний экземпляр ABSORBED. Обычная миграция сервера, где старая база просто исчезла (стала LOST), классифицируется как КОПИЯ и выносится оператору вопросом. Это сознательный размен в пользу «спросить один раз» (анти-фатиг, §11.4), а не догадки. Если он окажется избыточным на практике — пересмотреть критерий живости, а не чинить догадкой в коде.
- Дедупликация алертов: упала одна СУБД → 50 баз не бэкапились → один сводный или 50?
- GFS: границы недели/месяца (календарные vs скользящие, TZ); «последняя копия слота» при нескольких за день.
- Частота deep-verify vs нагрузка (главный operational cost).
- Гонка: ротация vs незавершённый verify.
- Идемпотентность `put` при `attempt-N`: как ядро находит «свой» последний удачный ключ.
