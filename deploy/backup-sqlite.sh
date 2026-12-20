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
  local val="${1:-}"
  case "$val" in
    '' | *[!0-9]*) return 1 ;;
  esac
  if [[ "$val" =~ ^0+$ ]]; then
    return 1
  fi
  (( 10#$val > 0 ))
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
RETENTION_DAYS=$((10#$RETENTION_DAYS))

[ -f "$DB_PATH" ] || die "database file not found: $DB_PATH"
[ ! -L "$DB_PATH" ] || die "refusing symlinked database file: $DB_PATH"

mkdir -p "$BACKUP_DIR"
chmod 700 "$BACKUP_DIR"

lock_file="${BACKUP_DIR}/.backup-sqlite.lock"
if command -v flock >/dev/null 2>&1; then
  exec 9>>"$lock_file"
  flock -n 9 || die "another backup is already running (lock: $lock_file)"
else
  log "WARNING: flock not available; running without inter-process lock"
fi

timestamp="$(date -u +%Y%m%dT%H%M%SZ)"
tmp_file="${BACKUP_DIR}/.mailchute-${timestamp}-$$.sqlite3.tmp"
dest_file=""

cleanup() {
  if [ -n "${tmp_file:-}" ]; then
    rm -f -- "$tmp_file"
  fi
}
trap cleanup EXIT

[ ! -e "$tmp_file" ] || die "temporary snapshot file already exists: $tmp_file"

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

commit_snapshot() {
  local src="$1"
  local base="${BACKUP_DIR}/mailchute-${timestamp}"
  local candidate="${base}.sqlite3"
  local suffix=1
  local ln_err=""

  while true; do
    if ln_err="$(ln -- "$src" "$candidate" 2>&1)"; then
      rm -f -- "$src"
      dest_file="$candidate"
      return 0
    fi
    if [ ! -e "$candidate" ]; then
      die "failed to move snapshot to $candidate: $ln_err"
    fi
    candidate="${base}-${$}-${suffix}.sqlite3"
    suffix=$((suffix + 1))
    if [ "$suffix" -gt 100 ]; then
      die "could not allocate unique destination filename for timestamp $timestamp"
    fi
  done
}

commit_snapshot "$tmp_file"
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
