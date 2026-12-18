#!/usr/bin/env bash
# Nightly online SQLite backup for Mailchute.
# Uses sqlite3 VACUUM INTO (fallback .backup) under a restrictive umask,
# verifies integrity, enforces 14-day local retention, and optionally runs
# an offsite Kopia snapshot.

set -euo pipefail

umask 077

DB_PATH="${DB_PATH:-/srv/apps/mailchute/data/mailchute.db}"
BACKUP_DIR="${BACKUP_DIR:-/srv/apps/mailchute/backups}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"
KOPIA_ENABLED="${KOPIA_ENABLED:-0}"
KOPIA_CONFIG_FILE="${KOPIA_CONFIG_FILE:-}"
KOPIA_TAGS="${KOPIA_TAGS:-app:mailchute,type:sqlite}"

log() {
  printf '%s [backup-sqlite] %s\n' "$(date -u +%Y-%m-%dT%H:%M:%SZ)" "$*" >&2
}

die() {
  log "ERROR: $*"
  exit 1
}

validate_positive_int() {
  case "$1" in
    '' | *[!0-9]*) return 1 ;;
    0) return 1 ;;
    *) return 0 ;;
  esac
}

validate_safe_path() {
  case "$1" in
    '' | -* | *$'\n'* | *$'\r'* | *\'* | *\"* | *\;*) return 1 ;;
    /*) return 0 ;;
    *) return 1 ;;
  esac
}

command -v sqlite3 >/dev/null 2>&1 || die "sqlite3 binary is required"
validate_safe_path "$DB_PATH" || die "DB_PATH must be a clean absolute path"
validate_safe_path "$BACKUP_DIR" || die "BACKUP_DIR must be a clean absolute path"
validate_positive_int "$RETENTION_DAYS" || die "RETENTION_DAYS must be a positive integer"

[ -f "$DB_PATH" ] || die "database file not found: $DB_PATH"
[ ! -L "$DB_PATH" ] || die "refusing symlinked database file: $DB_PATH"

mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
tmp_file="${BACKUP_DIR}/.mailchute-${timestamp}.sqlite3.tmp"
dest_file="${BACKUP_DIR}/mailchute-${timestamp}.sqlite3"

cleanup() {
  rm -f -- "$tmp_file"
}
trap cleanup EXIT

# Prefer VACUUM INTO for a compact, WAL-free standalone snapshot; fall back to
# .backup if the host sqlite3 build does not support VACUUM INTO.
if sqlite3 -bail "$DB_PATH" "PRAGMA busy_timeout = 5000; VACUUM INTO '${tmp_file}';" 2>/dev/null; then
  log "created online snapshot via VACUUM INTO"
else
  rm -f -- "$tmp_file"
  sqlite3 -bail "$DB_PATH" ".timeout 5000" ".backup '${tmp_file}'"
  log "created online snapshot via .backup"
fi

chmod 600 "$tmp_file"

integrity="$(sqlite3 -readonly "$tmp_file" "PRAGMA quick_check;")"
if [ "$integrity" != "ok" ]; then
  die "snapshot failed PRAGMA quick_check: $integrity"
fi

mv -f -- "$tmp_file" "$dest_file"
chmod 600 "$dest_file"
log "verified snapshot: $dest_file"

# Prune local snapshots older than RETENTION_DAYS.
find "$BACKUP_DIR" -maxdepth 1 -type f -name 'mailchute-*.sqlite3' -mtime "+${RETENTION_DAYS}" -delete

if [ "$KOPIA_ENABLED" = "1" ]; then
  command -v kopia >/dev/null 2>&1 || die "KOPIA_ENABLED=1 but kopia binary not found"
  kopia_args=(snapshot create "$BACKUP_DIR" --tags "$KOPIA_TAGS")
  if [ -n "$KOPIA_CONFIG_FILE" ]; then
    validate_safe_path "$KOPIA_CONFIG_FILE" || die "KOPIA_CONFIG_FILE must be a clean absolute path"
    kopia_args+=(--config-file "$KOPIA_CONFIG_FILE")
  fi
  kopia "${kopia_args[@]}"
  log "completed offsite Kopia snapshot"
fi
