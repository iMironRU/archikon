# Архикон на Linux

Служба под systemd, состояние в `/var/lib/archikon`, панель на `127.0.0.1:8787`.

## Установка

```sh
tar -xzf archikon-linux-amd64.tar.gz -C /tmp/archikon
cd /tmp/archikon
sudo ./install.sh --scan-dirs /srv/1c --listen 127.0.0.1:8787
```

Что делает установщик:

1. создаёт системного пользователя `archikon` (без shell и домашнего каталога);
2. раскладывает `archikond` и `archikon-1cdinfo` в `/usr/local/bin`;
3. создаёт `/var/lib/archikon` (0750, владелец — служба) и `/etc/archikon`;
4. ставит `archikon.service` и включает автозапуск;
5. если передать `ARCHIKON_PASSPHRASE='фраза'`, кладёт фразу в
   `/etc/archikon/passphrase` (0640 root:archikon) и включает
   `LoadCredential=archikon_passphrase` — systemd отдаёт её только процессу
   службы. Это аналог DPAPI на Windows: после перезапуска копии идут без человека.

Дальше — панель на `127.0.0.1:8787`: фраза шифрования, токен оператора, первое
сканирование. Если доступ к панели нужен из сети — включите его в
«Настройки → Доступ к панели» (служба поднимет гейт и подскажет про firewall).

## Снимок файловой базы

| Условие | Как снимается | Что в `meta.yml` |
|---|---|---|
| Каталог на ZFS | `zfs snapshot` — мгновенно, данные не копируются | `snapshot_mode: crash-consistent` |
| ZFS нет | каталог копируется в `staging` рядом с состоянием | `snapshot_mode: crash-consistent` |

Согласованность одинаковая: 1С не останавливается, `1Cv8.1CD` может быть в момент
записи. Продукт говорит об этом прямо — отметка у точки и предупреждение в окне
восстановления до нажатия. Отличается цена: с ZFS копия идёт один раз, без него —
дважды и временно занимает место под базу.

Чтобы заработал ZFS-снимок, службе нужны делегированные права на набор данных —
иначе она честно уйдёт на копию каталога:

```sh
zfs allow -u archikon snapshot,destroy,mount tank/1c
```

LVM thin пока не поддерживается (следующий шаг): логика тома и `dmsetup` требуют
отдельной реализации, а не ветки в этом файле.

## Файловые базы: права

Служба читает каталоги баз от пользователя `archikon`. Права — группой, а не root:

```sh
groupadd -f 1cdata
usermod -aG 1cdata archikon
chgrp -R 1cdata /srv/1c && chmod -R g+rX /srv/1c
```

## Обновление

```sh
tar -xzf archikon-linux-amd64.tar.gz -C /tmp/archikon-new
sudo /tmp/archikon-new/install.sh --no-start     # раскладывает файлы
sudo systemctl restart archikon
journalctl -u archikon -n 20
```

Состояние в `/var/lib/archikon` установщик не трогает: миграции базы выполняются
при старте службы.

## Что смотреть, если не работает

```sh
systemctl status archikon
journalctl -u archikon -n 100
curl -s http://127.0.0.1:8787/api/v1/state
```

- `mode: LOCKED` — нет фразы: либо `ARCHIKON_PASSPHRASE` в `/etc/archikon/passphrase`
  с `LoadCredential`, либо разблокировка в панели.
- Копия падает на pre-flight «нет доступа к каталогу» — права группы, см. выше.
- ZFS-снимок не снимается — `zfs allow` на набор данных; продукт уйдёт на копию.

## Удаление

```sh
sudo ./uninstall.sh          # служба и программы, состояние остаётся
sudo ./uninstall.sh --purge  # вместе с /var/lib/archikon
```

Копии в хранилище удаление не трогает.
