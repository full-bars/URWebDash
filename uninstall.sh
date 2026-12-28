#!/usr/bin/env bash
# URWebDash uninstaller - removes the binary, systemd services, and (optionally) data.
# Safe to run as a regular user; sudo only needed if system services were installed.
set -euo pipefail

BIN_NAME="urwebdash"

log() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*"; }

# --- protected paths and installed unit settings ---------------------------
# Collect these before the unit files are removed: a supplied secret or a
# provider JWT recorded in an installed unit must stay protected even when
# uninstall runs without the original environment variables. Compare paths and
# file identity (-ef) so an aliased path cannot bypass the protection.
LEGACY_DATA_DIR="$HOME/.urnetwork"
LEGACY_STATE_DIR="$HOME/.urwebdash"
STATE_DIR="${URWEBDASH_HOME:-}"
UNIT_DIR="${URWEBDASH_UNIT_DIR:-/etc/systemd/system}"

declare -a PROTECTED=()
add_protected() {
  if [ -n "${1:-}" ]; then
    PROTECTED+=("$1")
  fi
}
add_protected "${URNETWORK_API_KEY_FILE:-}"
add_protected "${USER_AUTH_FILE:-}"
add_protected "${PASSWORD_FILE:-}"
# Older password builds used the prefixed names; keep accepting them as aliases.
add_protected "${URNETWORK_USER_AUTH_FILE:-}"
add_protected "${URNETWORK_PASSWORD_FILE:-}"
add_protected "${JWT_PATH:-}"
add_protected "$LEGACY_DATA_DIR/jwt"

UNIT_STATE_DIR=""
UNIT_API_KEY_PATH=""
read_unit_env() {
  local file line name value
  for file in "$UNIT_DIR/urwebdash-run.service" "$UNIT_DIR/urwebdash-serve.service"; do
    [ -r "$file" ] || continue
    while IFS= read -r line || [ -n "$line" ]; do
      case "$line" in
        Environment=*) ;;
        *) continue ;;
      esac
      line="${line#Environment=}"
      name="${line%%=*}"
      value="${line#*=}"
      [ -n "$value" ] || continue
      case "$name" in
        URNETWORK_API_KEY_FILE|USER_AUTH_FILE|PASSWORD_FILE|URNETWORK_USER_AUTH_FILE|URNETWORK_PASSWORD_FILE|JWT_PATH)
          add_protected "$value"
          ;;
        URWEBDASH_HOME)
          [ -n "$UNIT_STATE_DIR" ] || UNIT_STATE_DIR="$value"
          ;;
        API_KEY_PATH)
          [ -n "$UNIT_API_KEY_PATH" ] || UNIT_API_KEY_PATH="$value"
          ;;
      esac
    done < "$file"
  done
}
read_unit_env

if [ -z "$STATE_DIR" ] && [ -n "$UNIT_STATE_DIR" ]; then
  STATE_DIR="$UNIT_STATE_DIR"
fi
STATE_DIR="${STATE_DIR:-$LEGACY_STATE_DIR}"
API_KEY_PATH_SELECTED="${API_KEY_PATH:-$UNIT_API_KEY_PATH}"

# --- systemd services (if present) ----------------------------------------
if [ "$(id -u)" -eq 0 ] && command -v systemctl >/dev/null 2>&1; then
  systemctl stop urwebdash-run.service urwebdash-serve.service 2>/dev/null || true
  systemctl disable urwebdash-run.service urwebdash-serve.service 2>/dev/null || true
  rm -f /etc/systemd/system/urwebdash-run.service /etc/systemd/system/urwebdash-serve.service
  systemctl daemon-reload
  log "Removed systemd services"
elif command -v systemctl >/dev/null 2>&1 && systemctl list-unit-files 2>/dev/null | grep -q urwebdash; then
  warn "System services exist but you are not root. Remove with:"
  echo "  sudo systemctl stop urwebdash-run urwebdash-serve"
  echo "  sudo systemctl disable urwebdash-run urwebdash-serve"
  echo "  sudo rm /etc/systemd/system/urwebdash-{run,serve}.service"
fi

# --- binary ----------------------------------------------------------------
if [ -f "$HOME/.local/bin/$BIN_NAME" ]; then
  rm -f "$HOME/.local/bin/$BIN_NAME"
  log "Removed $HOME/.local/bin/$BIN_NAME"
fi

# --- data (opt-in) ---------------------------------------------------------
# Explicit list of files the dashboard owns, in the current state directory
# (URWEBDASH_HOME or ~/.urwebdash) and the legacy locations. Provider files
# such as jwt are never on this list, and paths supplied as secret files or
# provider JWTs are protected even if a variable points at one of them.
is_protected() {
  local p="$1" x
  local count="${#PROTECTED[@]}"
  [ "$count" -gt 0 ] || return 1
  for x in "${PROTECTED[@]}"; do
    if [ "$p" = "$x" ] || [ "$p" -ef "$x" ]; then
      return 0
    fi
  done
  return 1
}

declare -a FILES=()
is_listed() {
  local p="$1" f
  local count="${#FILES[@]}"
  [ "$count" -gt 0 ] || return 1
  for f in "${FILES[@]}"; do
    if [ "$f" = "$p" ]; then
      return 0
    fi
  done
  return 1
}
add_candidate() {
  local p="${1:-}"
  [ -n "$p" ] || return 0
  if is_protected "$p"; then
    return 0
  fi
  if [ -f "$p" ] || [ -L "$p" ]; then
    if ! is_listed "$p"; then
      FILES+=("$p")
    fi
  fi
}

STATE_FILES=(
  wallet_stats.db wallet_stats.db-shm wallet_stats.db-wal wallet_stats.db-journal
  payout_notified.json discord_webhook spike_threshold webhook_style webhook_payout_here timezone
  rootwatch_notified.json
  password_session_token password_session_account password_signin.json password_signin.lock
  api_key
)
add_state_dir() {
  local d="$1" name
  [ -n "$d" ] || return 0
  [ "$d" != "/" ] || return 0
  for name in "${STATE_FILES[@]}"; do
    add_candidate "$d/$name"
  done
}
add_state_dir "$STATE_DIR"
add_state_dir "$LEGACY_STATE_DIR"
add_state_dir "$LEGACY_DATA_DIR"
add_state_dir "$STATE_DIR/.urnetwork"
add_state_dir "$HOME/.urwebdash/.urnetwork"

if [ -n "$API_KEY_PATH_SELECTED" ]; then
  add_candidate "$API_KEY_PATH_SELECTED"
fi
if [ -n "${STATS_DB:-}" ]; then
  add_candidate "$STATS_DB"
  add_candidate "$STATS_DB-shm"
  add_candidate "$STATS_DB-wal"
  add_candidate "$STATS_DB-journal"
fi
if [ -n "${PAYOUT_NOTIFY_STORE:-}" ]; then
  add_candidate "$PAYOUT_NOTIFY_STORE"
fi

is_state_file() {
  local p="$1" name="$2" d
  for d in "$STATE_DIR" "$LEGACY_STATE_DIR" "$LEGACY_DATA_DIR" "$STATE_DIR/.urnetwork" "$HOME/.urwebdash/.urnetwork"; do
    [ "$p" = "$d/$name" ] && return 0
  done
  return 1
}
is_key_path() {
  local p="$1"
  is_state_file "$p" api_key && return 0
  if [ -n "$API_KEY_PATH_SELECTED" ] && { [ "$p" = "$API_KEY_PATH_SELECTED" ] || [ "$p" -ef "$API_KEY_PATH_SELECTED" ]; }; then
    return 0
  fi
  return 1
}
is_token_path() {
  local p="$1"
  is_state_file "$p" password_session_token && return 0
  return 1
}

declare -a KEY_FILES=() TOKEN_FILES=()
if [ "${#FILES[@]}" -gt 0 ]; then
  for f in "${FILES[@]}"; do
    if is_key_path "$f"; then
      KEY_FILES+=("$f")
    elif is_token_path "$f"; then
      TOKEN_FILES+=("$f")
    fi
  done
fi

if [ "${#FILES[@]}" -gt 0 ]; then
  echo
  log "URWebDash will remove these files:"
  for f in "${FILES[@]}"; do
    printf '  %s\n' "$f"
  done
  echo
  printf 'Delete these URWebDash files? This cannot be undone. [y/N] '
  if [ -t 0 ]; then
    read -r ANSWER
    ANSWER="${ANSWER:-n}"
  else
    ANSWER="n"
  fi
  case "$ANSWER" in
    y|Y|yes|YES)
      for f in "${FILES[@]}"; do
        rm -f -- "$f"
        if is_key_path "$f"; then
          log "Deleted saved API key file $f"
        elif is_token_path "$f"; then
          log "Deleted saved password sign-in token $f"
        else
          log "Deleted $f"
        fi
      done
      log "Deleted URWebDash data"
      ;;
    *)
      for f in "${FILES[@]}"; do
        if is_key_path "$f"; then
          log "Kept saved API key file $f"
        elif is_token_path "$f"; then
          log "Kept saved password sign-in token $f"
        else
          log "Kept $f"
        fi
      done
      ;;
  esac
  if [ "${#KEY_FILES[@]}" -gt 0 ]; then
    log "Remove the API key at https://ur.io/app/account/api-keys even if the file is deleted; deleting the file does not revoke it."
  fi
  if [ "${#TOKEN_FILES[@]}" -gt 0 ]; then
    log "Remove the password sign-in token's session or change the account password at https://ur.io even if the token file is deleted; deleting the file does not revoke the session."
  fi
fi

# The secret files named by URNETWORK_API_KEY_FILE, USER_AUTH_FILE and
# PASSWORD_FILE are the user's own files, wherever they live. This
# script never reads, deletes or changes them.
if [ -n "${URNETWORK_API_KEY_FILE:-}" ] || [ -n "${USER_AUTH_FILE:-}" ] || [ -n "${PASSWORD_FILE:-}" ] || [ -n "${URNETWORK_USER_AUTH_FILE:-}" ] || [ -n "${URNETWORK_PASSWORD_FILE:-}" ]; then
  log "The secret files you provided (URNETWORK_API_KEY_FILE, USER_AUTH_FILE, PASSWORD_FILE) were not touched. Delete them yourself, and revoke the API key or change the password at https://ur.io."
fi

echo
log "Uninstall complete."
