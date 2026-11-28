#!/bin/sh
# Архикон: удаление службы на Linux.
#
#   ./uninstall.sh           # снять службу и программы, данные оставить
#   ./uninstall.sh --purge   # вместе с состоянием и настройками
#
# Копии в хранилище (S3, SMB, отдельный диск) удаление не трогает — они ваши.
set -eu

DATA_DIR=/var/lib/archikon
ETC_DIR=/etc/archikon
PREFIX=/usr/local/bin
SERVICE_USER=archikon
PURGE=0

for arg in "$@"; do
  case "$arg" in
    --purge) PURGE=1 ;;
    -h|--help) sed -n '2,8p' "$0"; exit 0 ;;
    *) echo "неизвестный параметр: $arg" >&2; exit 2 ;;
  esac
done

[ "$(id -u)" = "0" ] || { echo "нужны права root: sudo ./uninstall.sh" >&2; exit 1; }

if systemctl list-unit-files 2>/dev/null | grep -q '^archikon.service'; then
  systemctl disable --now archikon.service 2>/dev/null || true
fi
rm -f /etc/systemd/system/archikon.service
# Drop-in каталог тоже наш: если его оставить, следующий systemctl будет
# ругаться на висящие настройки, а следы установки останутся (найдено живым
# прогоном: после uninstall оставался archikon.service.d).
rm -rf /etc/systemd/system/archikon.service.d
systemctl daemon-reload 2>/dev/null || true

rm -f "$PREFIX/archikond" "$PREFIX/archikon-1cdinfo"
rm -rf "$ETC_DIR"
echo "+ служба и программы удалены"

if [ "$PURGE" = "1" ]; then
  rm -rf "$DATA_DIR"
  id "$SERVICE_USER" >/dev/null 2>&1 && userdel "$SERVICE_USER" 2>/dev/null || true
  echo "+ состояние и пользователь $SERVICE_USER удалены"
else
  echo "· состояние оставлено в $DATA_DIR (удалить: --purge)"
fi
