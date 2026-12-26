#!/bin/sh
# Container entrypoint: make sure a credential exists at $JWT_PATH before
# handing off to the real command. The credential is a session JWT or a
# long-lived account API key. Order of preference:
#   1. URNETWORK_API_KEY env var (validated, saved owner-only)
#   2. credential already in the data volume (survives restarts)
#   3. host jwt bind-mounted at /host-jwt (copied in once)
#   4. URNETWORK_AUTH_CODE env var, exchanged for a session token once
set -eu

# If running as root (default), take ownership of a possibly root-created bind
# mount and drop privileges. PUID/PGID let users match their host account.
if [ "$(id -u)" = "0" ]; then
  chown -R "${PUID:-1000}:${PGID:-1000}" /data 2>/dev/null || true
  exec su-exec "${PUID:-1000}:${PGID:-1000}" "$0" "$@"
fi

JWT="${JWT_PATH:-/data/jwt}"
API_KEY_FILE="${API_KEY_PATH:-/data/.urwebdash/api_key}"

# Trim leading and trailing whitespace the way the binary does for values read
# from the environment. Newlines inside a value become spaces so they still
# fail the shape checks instead of hiding a second line.
trim() {
  printf '%s' "$1" | tr '\n\r' '  ' | sed 's/^[[:space:]]*//;s/[[:space:]]*$//'
}

URNETWORK_API_KEY="$(trim "${URNETWORK_API_KEY:-}")"
URNETWORK_AUTH_CODE="$(trim "${URNETWORK_AUTH_CODE:-}")"

if [ -n "$URNETWORK_API_KEY" ]; then
  # Validate the same shape the server accepts (urn_ + 52 letters/digits)
  # without ever echoing the key.
  case "$URNETWORK_API_KEY" in
    urn_*) ;;
    *) echo "[entrypoint] URNETWORK_API_KEY is not a valid API key" >&2; exit 1 ;;
  esac
  if [ "${#URNETWORK_API_KEY}" -ne 56 ]; then
    echo "[entrypoint] URNETWORK_API_KEY is not a valid API key" >&2
    exit 1
  fi
  case "${URNETWORK_API_KEY#urn_}" in
    *[!A-Za-z0-9]*)
      echo "[entrypoint] URNETWORK_API_KEY is not a valid API key" >&2
      exit 1 ;;
  esac
  (umask 077; mkdir -p "$(dirname "$API_KEY_FILE")")
  # Remove any old file first, so a wider mode or symlink is never written to.
  rm -f "$API_KEY_FILE"
  (umask 077; printf '%s' "$URNETWORK_API_KEY" > "$API_KEY_FILE")
  chmod 600 "$API_KEY_FILE" 2>/dev/null || true
  unset URNETWORK_API_KEY URNETWORK_AUTH_CODE
  echo "[entrypoint] API key saved to $API_KEY_FILE"
elif [ -s "$API_KEY_FILE" ]; then
  echo "[entrypoint] using saved API key at $API_KEY_FILE"
  if [ -n "${URNETWORK_AUTH_CODE:-}" ]; then
    echo "[entrypoint] saved API key wins over URNETWORK_AUTH_CODE; remove $API_KEY_FILE to go back to an auth code" >&2
  fi
elif [ -s "$JWT" ]; then
  echo "[entrypoint] using existing JWT at $JWT"
elif [ -s /host-jwt ]; then
  cp /host-jwt "$JWT"
  chmod 600 "$JWT" 2>/dev/null || true
  echo "[entrypoint] copied host JWT from /host-jwt"
elif [ -n "${URNETWORK_AUTH_CODE:-}" ]; then
  # Sanity-check the code before use; also keeps malformed values out of the request.
  case "$URNETWORK_AUTH_CODE" in
    ''|*[!A-Za-z0-9._=+-]*)
      echo "[entrypoint] URNETWORK_AUTH_CODE contains unexpected characters" >&2
      exit 1 ;;
  esac

  echo "[entrypoint] exchanging URNETWORK_AUTH_CODE for a session token..."
  # Body goes via a file so the auth code never appears in process args (ps).
  BODY="$(mktemp)"
  trap 'rm -f "$BODY"' EXIT
  printf '{"auth_code":"%s"}' "$URNETWORK_AUTH_CODE" > "$BODY"

  RESP_FILE="$(mktemp)"
  wget -qO "$RESP_FILE" --no-hsts --timeout=20 --tries=2 \
    --header='Content-Type: application/json' --header='Accept: */*' \
    --post-file="$BODY" \
    https://api.bringyour.com/auth/code-login </dev/null || {
    rm -f "$BODY" "$RESP_FILE"
    echo "[entrypoint] auth code exchange failed" >&2; exit 1; }

  BY_JWT="$(urwebdash extract-by-jwt < "$RESP_FILE")"
  rm -f "$BODY" "$RESP_FILE"

  # A JWT has three dot-separated segments; anything else is an error body.
  case "$BY_JWT" in
    *.*.*)
      printf '%s' "$BY_JWT" > "$JWT"
      chmod 600 "$JWT" 2>/dev/null || true
      unset URNETWORK_AUTH_CODE
      echo "[entrypoint] session token saved to $JWT" ;;
    *)
      # never print BY_JWT/RESP: may contain account details
      echo "[entrypoint] auth code rejected by the API" >&2
      exit 1 ;;
  esac
else
  echo "[entrypoint] no credential found."
  echo "  Mount your host jwt:      -v ~/.urnetwork/jwt:/host-jwt:ro"
  echo "  Or set URNETWORK_AUTH_CODE (get one at https://ur.io)."
  echo "  Or set URNETWORK_API_KEY (create one at https://ur.io/app/account/api-keys)."
  exit 1
fi

# One container does both jobs: poller in the background, dashboard in the
# foreground. Override with an explicit command if you want only one:
#   docker run ... urwebdash run          # poller only (foreground)
#   docker run ... urwebdash serve 3001   # dashboard only (foreground)
if [ "$#" -eq 0 ] || [ "$*" = "urwebdash serve" ] || [ "$*" = "urwebdash serve 3001" ]; then
  echo "[entrypoint] starting poller (background) + dashboard"
  # Restart the poller when it stops. The container only watches the dashboard,
  # so without this a dead poller would leave it serving old figures for good.
  while :; do
    urwebdash run || true
    echo "[entrypoint] poller stopped, starting it again in 30 seconds" >&2
    sleep 30
  done &
  # Give the poller a moment to create/init the SQLite DB so serve does not
  # race it on first boot (SQLITE_BUSY on a brand-new database file).
  sleep 3
  exec urwebdash serve 3001
fi

exec "$@"
