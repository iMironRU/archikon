#!/bin/sh
# Архикон: установка службы на Linux (systemd).
#
#   ./install.sh                          # поставить из каталога со скриптом
#   ./install.sh --scan-dirs /srv/1c      # сразу указать каталоги с базами
#   ARCHIKON_PASSPHRASE='фраза' ./install.sh   # разрешить старт без оператора
#
# Скрипт ставит бинарь в /usr/local/bin, состояние — в /var/lib/archikon,
# службу — в systemd. Данные заказчика не трогает: файловые базы только читаются.
set -eu

PREFIX=/usr/local/bin
DATA_DIR=/var/lib/archikon
ETC_DIR=/etc/archikon
SERVICE_USER=archikon
LISTEN=127.0.0.1:8787
SCAN_DIRS=""
START=1
SRC_DIR=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)

while [ $# -gt 0 ]; do
  case "$1" in
    --prefix) PREFIX=$2; shift 2 ;;
    --data) DATA_DIR=$2; shift 2 ;;
    --listen) LISTEN=$2; shift 2 ;;
    --scan-dirs) SCAN_DIRS=$2; shift 2 ;;
    --no-start) START=0; shift ;;
    -h|--help) sed -n '2,10p' "$0"; exit 0 ;;
    *) echo "неизвестный параметр: $1" >&2; exit 2 ;;
  esac
done

say() { printf '%s\n' "$*"; }
fail() { printf 'ошибка: %s\n' "$*" >&2; exit 1; }

[ "$(id -u)" = "0" ] || fail "нужны права root: sudo ./install.sh"

for f in archikond archikon-1cdinfo; do
  [ -f "$SRC_DIR/$f" ] || fail "нет файла $SRC_DIR/$f — распакуйте архив целиком"
done
command -v systemctl >/dev/null 2>&1 || fail "нужен systemd: без него службу поставить некуда"

# Учётная запись службы: без домашнего каталога и без shell — только служба.
if ! id "$SERVICE_USER" >/dev/null 2>&1; then
  useradd --system --no-create-home --shell /usr/sbin/nologin --home-dir "$DATA_DIR" "$SERVICE_USER"
  say "+ создан пользователь $SERVICE_USER"
fi

install -d -m 0750 -o "$SERVICE_USER" -g "$SERVICE_USER" "$DATA_DIR"
install -d -m 0750 -o root -g "$SERVICE_USER" "$ETC_DIR"
install -m 0755 "$SRC_DIR/archikond" "$PREFIX/archikond"
install -m 0755 "$SRC_DIR/archikon-1cdinfo" "$PREFIX/archikon-1cdinfo"
say "+ программы: $PREFIX/archikond, $PREFIX/archikon-1cdinfo"
say "+ состояние: $DATA_DIR"

UNIT=/etc/systemd/system/archikon.service
install -m 0644 "$SRC_DIR/archikon.service" "$UNIT"

# Фраза шифрования: файл читает systemd как root и отдаёт только службе.
if [ -n "${ARCHIKON_PASSPHRASE:-}" ]; then
  umask 077
  printf '%s' "$ARCHIKON_PASSPHRASE" > "$ETC_DIR/passphrase"
  chown root:"$SERVICE_USER" "$ETC_DIR/passphrase"
  chmod 0640 "$ETC_DIR/passphrase"
  sed -i 's|^# LoadCredential=archikon_passphrase:/etc/archikon/passphrase|LoadCredential=archikon_passphrase:/etc/archikon/passphrase|' "$UNIT"
  say "+ авторазблокировка: фраза в $ETC_DIR/passphrase (LoadCredential)"
else
  say "· фразы нет: после первого запуска панель попросит её, а после перезапуска — снова"
  say "  чтобы служба поднималась сама, переустановите с ARCHIKON_PASSPHRASE='фраза'"
fi

# Слушатель, каталог состояния и каталоги с базами — в unit, чтобы не
# разъезжались с systemd. Каталог состояния обязательно: ReadWritePaths с чужим
# путём роняет службу с 226/NAMESPACE ещё до старта (проверено на живом прогоне).
sed -i "s|-data /var/lib/archikon|-data $DATA_DIR|" "$UNIT"
sed -i "s|^ReadWritePaths=/var/lib/archikon|ReadWritePaths=$DATA_DIR|" "$UNIT"
sed -i "s|^WorkingDirectory=/var/lib/archikon|WorkingDirectory=$DATA_DIR|" "$UNIT"
sed -i "s|-listen 127.0.0.1:8787|-listen $LISTEN|" "$UNIT"
if [ -n "$SCAN_DIRS" ]; then
  sed -i "s|^# Environment=ARCHIKON_SCAN_DIRS=.*|Environment=ARCHIKON_SCAN_DIRS=$SCAN_DIRS|" "$UNIT"
  say "+ каталоги с базами: $SCAN_DIRS"
fi

systemctl daemon-reload
systemctl enable archikon.service >/dev/null 2>&1 || true

if [ "$START" = "1" ]; then
  systemctl restart archikon.service
  sleep 2
  if systemctl is-active --quiet archikon.service; then
    say "+ служба Archikon запущена"
  else
    say "! служба не поднялась — смотрите: journalctl -u archikon -n 50"
  fi
fi

MODE=$(curl -fsS -m 5 "http://$LISTEN/api/v1/state" 2>/dev/null || true)
say ""
say "Панель: http://$LISTEN/"
if printf '%s' "$MODE" | grep -q '"mode"'; then
  say "Состояние: $MODE"
else
  say "Панель ещё не отвечает: journalctl -u archikon -n 50"
fi
say "Журнал: journalctl -u archikon -f"
say "Удалить: ./uninstall.sh   (с данными — ./uninstall.sh --purge)"
