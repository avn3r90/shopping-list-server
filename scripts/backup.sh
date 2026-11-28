#!/bin/sh
set -eu

# Spójna kopia zapasowa bazy SQLite (WAL-safe) z użyciem polecenia .backup
DB_PATH="${DB_PATH:-./data/shoplist.db}"
BACKUP_DIR="${BACKUP_DIR:-./backups}"
STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT_FILE="${BACKUP_DIR}/shoplist-${STAMP}.db"

mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

sqlite3 "$DB_PATH" ".backup '$OUT_FILE'"
chmod 600 "$OUT_FILE"

# Weryfikacja integralności kopii
INTEGRITY="$(sqlite3 "$OUT_FILE" 'PRAGMA integrity_check;')"
if [ "$INTEGRITY" != "ok" ]; then
    echo "BŁĄD: integralność kopii nie przeszła: $INTEGRITY" >&2
    exit 1
fi

echo "Kopia zapasowa utworzona i zweryfikowana: $OUT_FILE"
