#!/usr/bin/env bash
# URWebDash uninstaller - removes the binary, systemd services, and (optionally) data.
# Safe to run as a regular user; sudo only needed if system services were installed.
set -euo pipefail

BIN_NAME="urwebdash"

log() { printf '\033[1;32m==>\033[0m %s\n' "$*"; }
warn() { printf '\033[1;33mwarning:\033[0m %s\n' "$*"; }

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
DATA_DIR="$HOME/.urnetwork"
API_KEY_FILE="$HOME/.urwebdash/api_key"
PASSWORD_TOKEN_FILE="$HOME/.urwebdash/password_session_token"
HAS_KEY_FILE=0
[ -f "$API_KEY_FILE" ] && HAS_KEY_FILE=1
HAS_PASSWORD_TOKEN=0
[ -f "$PASSWORD_TOKEN_FILE" ] && HAS_PASSWORD_TOKEN=1
if [ -d "$DATA_DIR" ] || [ -f "$DATA_DIR" ] || [ "$HAS_KEY_FILE" -eq 1 ] || [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
  echo
  WHAT="Delete all URWebDash data ($DATA_DIR)?"
  if [ "$HAS_KEY_FILE" -eq 1 ] && [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
    WHAT="Delete URWebDash data ($DATA_DIR). This also deletes the dashboard-owned saved API key file ($API_KEY_FILE) and saved password sign-in token ($PASSWORD_TOKEN_FILE). This cannot be undone. [y/N] "
  elif [ "$HAS_KEY_FILE" -eq 1 ]; then
    WHAT="Delete URWebDash data ($DATA_DIR) and the saved API key file ($API_KEY_FILE)? This cannot be undone. [y/N] "
  elif [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
    WHAT="Delete URWebDash data ($DATA_DIR) and the saved password sign-in token ($PASSWORD_TOKEN_FILE)? This cannot be undone. [y/N] "
  else
    WHAT="Delete all URWebDash data ($DATA_DIR)? This cannot be undone. [y/N] "
  fi
  printf '%s' "$WHAT"
  if [ -t 0 ]; then
    read -r ANSWER
    ANSWER="${ANSWER:-n}"
  else
    ANSWER="n"
  fi
  case "$ANSWER" in
    y|Y|yes|YES)
      # only delete files WE own; never touch a jwt that might belong to a provider install
      for f in wallet_stats.db wallet_stats.db-shm wallet_stats.db-wal \
               payout_notified.json discord_webhook spike_threshold; do
        [ -f "$DATA_DIR/$f" ] && rm -f "$DATA_DIR/$f"
      done
      rmdir "$DATA_DIR" 2>/dev/null || true   # remove dir only if empty (provider jwt left intact)
      log "Deleted URWebDash data"
      if [ "$HAS_KEY_FILE" -eq 1 ]; then
        rm -f "$API_KEY_FILE"
        rmdir "$HOME/.urwebdash" 2>/dev/null || true
        log "Deleted saved API key file $API_KEY_FILE"
      fi
      if [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
        rm -f "$PASSWORD_TOKEN_FILE"
        rmdir "$HOME/.urwebdash" 2>/dev/null || true
        log "Deleted saved password sign-in token $PASSWORD_TOKEN_FILE"
      fi
      ;;
    *)
      log "Kept $DATA_DIR"
      if [ "$HAS_KEY_FILE" -eq 1 ]; then
        log "Kept saved API key file $API_KEY_FILE"
      fi
      if [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
        log "Kept saved password sign-in token $PASSWORD_TOKEN_FILE"
      fi
      ;;
  esac
  if [ "$HAS_KEY_FILE" -eq 1 ]; then
    log "Remove the API key at https://ur.io/app/account/api-keys even if the file is deleted; deleting the file does not revoke it."
  fi
  if [ "$HAS_PASSWORD_TOKEN" -eq 1 ]; then
    log "Remove the password sign-in token's session or change the account password at https://ur.io even if the token file is deleted; deleting the file does not revoke the session."
  fi
fi

# The secret files named by URNETWORK_API_KEY_FILE, URNETWORK_USER_AUTH_FILE and
# URNETWORK_PASSWORD_FILE are the user's own files, wherever they live. This
# script never reads, deletes or changes them.
if [ -n "${URNETWORK_API_KEY_FILE:-}" ] || [ -n "${URNETWORK_USER_AUTH_FILE:-}" ] || [ -n "${URNETWORK_PASSWORD_FILE:-}" ]; then
  log "The secret files you provided (URNETWORK_API_KEY_FILE, URNETWORK_USER_AUTH_FILE, URNETWORK_PASSWORD_FILE) were not touched. Delete them yourself, and revoke the API key or change the password at https://ur.io."
fi

echo
log "Uninstall complete."
