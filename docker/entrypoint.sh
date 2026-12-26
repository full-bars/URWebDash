#!/bin/sh
# Container entrypoint: make sure a credential exists before handing off to
# the real command. The credential is a session JWT, a long-lived account API
# key, or a user auth/password pair in secret files. Order of preference:
#   1. URNETWORK_API_KEY env var (validated, saved owner-only)
#   2. URNETWORK_API_KEY_FILE file (validated, used in place, never copied)
#   3. USER_AUTH_FILE and PASSWORD_FILE secret files (password sign-in)
#   4. credential already in the data volume (survives restarts)
#   5. host jwt bind-mounted at /host-jwt (copied in once)
#   6. URNETWORK_AUTH_CODE env var, exchanged for a session token once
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

# is_valid_api_key VALUE: the shape the server accepts (urn_ + 52 letters or
# digits), checked without ever echoing the value.
is_valid_api_key() {
  case "$1" in
    urn_*) ;;
    *) return 1 ;;
  esac
  [ "${#1}" -eq 56 ] || return 1
  case "${1#urn_}" in
    *[!A-Za-z0-9]*) return 1 ;;
  esac
  return 0
}

URNETWORK_API_KEY="$(trim "${URNETWORK_API_KEY:-}")"
URNETWORK_AUTH_CODE="$(trim "${URNETWORK_AUTH_CODE:-}")"
URNETWORK_API_KEY_FILE="${URNETWORK_API_KEY_FILE:-}"
USER_AUTH_FILE="${USER_AUTH_FILE:-}"
PASSWORD_FILE="${PASSWORD_FILE:-}"
# Older password builds used the prefixed names; accept them as aliases when
# the documented names are unset.
if [ -z "$USER_AUTH_FILE" ] && [ -n "${URNETWORK_USER_AUTH_FILE:-}" ]; then
  USER_AUTH_FILE="$URNETWORK_USER_AUTH_FILE"
fi
if [ -z "$PASSWORD_FILE" ] && [ -n "${URNETWORK_PASSWORD_FILE:-}" ]; then
  PASSWORD_FILE="$URNETWORK_PASSWORD_FILE"
fi

# Both password secret files or neither: one alone is a configuration error
# even when another credential is set.
if [ -n "$USER_AUTH_FILE" ] && [ -z "$PASSWORD_FILE" ]; then
  echo "[entrypoint] USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither" >&2
  exit 1
fi
if [ -z "$USER_AUTH_FILE" ] && [ -n "$PASSWORD_FILE" ]; then
  echo "[entrypoint] USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither" >&2
  exit 1
fi

if [ -n "$URNETWORK_API_KEY" ]; then
  # Validate the same shape the server accepts (urn_ + 52 letters/digits)
  # without ever echoing the key.
  if ! is_valid_api_key "$URNETWORK_API_KEY"; then
    echo "[entrypoint] URNETWORK_API_KEY is not a valid API key" >&2
    exit 1
  fi
  if [ -n "$URNETWORK_API_KEY_FILE" ]; then
    echo "[entrypoint] URNETWORK_API_KEY wins over URNETWORK_API_KEY_FILE; $URNETWORK_API_KEY_FILE is ignored" >&2
  fi
  (umask 077; mkdir -p "$(dirname "$API_KEY_FILE")")
  # Write a private temporary file in the same directory and rename it over
  # the destination only after a successful write, so a failed write leaves
  # any saved key untouched and a rename replaces an old symlink instead of
  # writing through it.
  key_tmp="$(umask 077; mktemp "$(dirname "$API_KEY_FILE")/.api_key.XXXXXX")"
  trap 'rm -f "$key_tmp"' EXIT
  if ! printf '%s' "$URNETWORK_API_KEY" > "$key_tmp"; then
    rm -f "$key_tmp"
    echo "[entrypoint] could not save the API key to $API_KEY_FILE" >&2
    exit 1
  fi
  chmod 600 "$key_tmp" 2>/dev/null || true
  if ! mv -f "$key_tmp" "$API_KEY_FILE"; then
    rm -f "$key_tmp"
    echo "[entrypoint] could not save the API key to $API_KEY_FILE" >&2
    exit 1
  fi
  # The saved key is now the credential. Clear every lower-priority source so
  # the child cannot pick a shadowed file variable ahead of the saved key.
  unset URNETWORK_API_KEY URNETWORK_AUTH_CODE URNETWORK_API_KEY_FILE \
    USER_AUTH_FILE PASSWORD_FILE URNETWORK_USER_AUTH_FILE URNETWORK_PASSWORD_FILE
  echo "[entrypoint] API key saved to $API_KEY_FILE"
elif [ -n "$URNETWORK_API_KEY_FILE" ]; then
  # A Docker/Swarm secret file or a mounted host file. The key is read only
  # for validation and is never copied into the data volume, exported or
  # printed. A set variable never falls back to another credential.
  if [ ! -f "$URNETWORK_API_KEY_FILE" ] || [ ! -r "$URNETWORK_API_KEY_FILE" ]; then
    echo "[entrypoint] URNETWORK_API_KEY_FILE $URNETWORK_API_KEY_FILE is not a readable file." >&2
    echo "[entrypoint] The container user (PUID/PGID, default 1000) must be able to read the mounted secret file." >&2
    exit 1
  fi
  FILE_API_KEY="$(trim "$(cat "$URNETWORK_API_KEY_FILE")")"
  if ! is_valid_api_key "$FILE_API_KEY"; then
    echo "[entrypoint] API key in URNETWORK_API_KEY_FILE $URNETWORK_API_KEY_FILE is not a valid API key" >&2
    exit 1
  fi
  unset FILE_API_KEY
  # The key file wins: clear lower-priority sources the child would prefer
  # over it. Keep URNETWORK_API_KEY_FILE for the child to read in place.
  unset URNETWORK_API_KEY URNETWORK_AUTH_CODE USER_AUTH_FILE PASSWORD_FILE URNETWORK_USER_AUTH_FILE URNETWORK_PASSWORD_FILE
  if [ -s "$API_KEY_FILE" ] || [ -s "$JWT" ] || [ -s /host-jwt ]; then
    echo "[entrypoint] using URNETWORK_API_KEY_FILE; another saved credential is ignored while it is set" >&2
  fi
  echo "[entrypoint] using API key from $URNETWORK_API_KEY_FILE"
elif [ -n "$USER_AUTH_FILE" ]; then
  # Password sign-in from secret files. The files are only checked for
  # readability here: the password is never read into the shell, printed or
  # exported. The binary signs in and saves only the returned session token.
  for secret_var in USER_AUTH_FILE PASSWORD_FILE; do
    case "$secret_var" in
      USER_AUTH_FILE) secret_path="$USER_AUTH_FILE" ;;
      *) secret_path="$PASSWORD_FILE" ;;
    esac
    if [ ! -f "$secret_path" ] || [ ! -r "$secret_path" ] || [ ! -s "$secret_path" ]; then
      echo "[entrypoint] $secret_var $secret_path is not a readable non-empty file." >&2
      echo "[entrypoint] The container user (PUID/PGID, default 1000) must be able to read the mounted secret file." >&2
      exit 1
    fi
  done
  unset secret_var secret_path URNETWORK_AUTH_CODE URNETWORK_API_KEY URNETWORK_API_KEY_FILE
  unset URNETWORK_USER_AUTH_FILE URNETWORK_PASSWORD_FILE
  # Export the resolved names so the binary sees the pair even when it came
  # from the older aliases.
  export USER_AUTH_FILE PASSWORD_FILE
  if [ -s "$API_KEY_FILE" ] || [ -s "$JWT" ] || [ -s /host-jwt ]; then
    echo "[entrypoint] using the password secret files; another saved credential is ignored while they are set" >&2
  fi
  echo "[entrypoint] using password sign-in from USER_AUTH_FILE and PASSWORD_FILE"
elif [ -s "$API_KEY_FILE" ]; then
  echo "[entrypoint] using saved API key at $API_KEY_FILE"
  if [ -n "${URNETWORK_AUTH_CODE:-}" ]; then
    echo "[entrypoint] saved API key wins over URNETWORK_AUTH_CODE; remove $API_KEY_FILE to go back to an auth code" >&2
  fi
  unset URNETWORK_AUTH_CODE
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
  echo "  Or mount an API key file and set URNETWORK_API_KEY_FILE."
  echo "  Or set USER_AUTH_FILE and PASSWORD_FILE."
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
