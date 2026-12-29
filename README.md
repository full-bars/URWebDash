# URWebDash

Self-hosted wallet and payout stats dashboard for [URnetwork](https://ur.io) providers. Polls the bringyour.com API, stores history in local SQLite, and serves a dark-theme dashboard.

![Data Stats page: served bytes per day, per week and per hour, with the finalized epochs](docs/screenshots/data-stats.png)

**More pages**

| | |
|---|---|
| ![Markets page: SN25 alpha price with candles, volume and price profile](docs/screenshots/markets.png) | ![Mainnet Notices page](docs/screenshots/mainnet-notices.png) |
| Markets: SN25 alpha quote strip, Terminal candles, volume lane and price profile | Mainnet Notices: the network's notices inside the dashboard |
| ![Outages page: three months of outages by month](docs/screenshots/outages.png) | ![Data Stats page: Network Reliability and Reliability history charts](docs/screenshots/network-reliability.png) |
| Outages: the last three months, one row per month | Data Stats, lower half: Network Reliability and Reliability history |

**Features**

- Pending SN25 alpha (א) appears on Data Stats and Payout Report when the combined pending amount is positive. The cards show its value in the selected currency when a price is available. They disappear if the data is unreadable or more than 30 minutes old; Hide balances masks both amounts. The existing URnetwork session (`JWT_PATH`) is used; no separate setting is needed.
- Legacy Payouts is the last item in the sidebar.

- Served bytes from the server's per-epoch figures, which arrive about hourly and two to three hours behind live traffic: total served, this week, the open epoch, last 24 hours, daily bars against a typical day, weekly buckets and a transfer rate graph, with byte counts auto-scaled between GB and TB. The old paid and unpaid counters stopped moving when USDC payouts ended and stay as an archive
- Traffic patterns from sampled served-byte intervals: one clock per day, a race between this week and earlier weeks, and all-time records. Bytes are spread evenly across each measured interval. A gap or interval longer than three hours is spread evenly as an estimate and marked as one, up to 24 hours. Longer gaps are excluded. They use up to one year of history. Readings older than 15 days are thinned to one per half hour. A New / Classic switch brings back the earlier view of each replaced graph.
- Traffic-scaled Bittensor hero animation with bright streaks and reduced-motion support
- Mainnet Notices and Outages pages: the original ur.xyz/mainnet and ur.io/outages pages in a sandboxed frame. The dashboard fetches them on demand, keeps a copy in the state directory for 30 minutes and marks an old copy when a refresh fails. Links open the original site, except outage reports, which stay in the frame
- Release notice with install-specific update commands and checksum-verified binary updates
- Per-day served totals for the last 7 days, and every time on the page follows the browser's timezone (Discord alerts use it too)
- Full payment history: amounts, points per payment, Solana tx links
- Network reliability on the Data Stats page: the latest 15 day window as the URnetwork manager draws it, and below it a history graph of the buckets the poller saved (up to 90 days, ranges of 15, 30, 60 and 90 days). Long ranges fold buckets into groups and keep the lowest and highest value of each group, so a short dip or spike stays visible. A time with no saved bucket is a gap, never zero. The poller (`urwebdash run`) saves the data every 15 minutes, so a poller-only install keeps the history too. The page reads `GET /api/reliability?days=15|30|60|90` and never calls the URnetwork API itself
- Payout Report page: points, share, served bytes and reported alpha per epoch, with the finalizing epoch marked, the alpha price and value when the amount was first reported (newest completed interval, not the on-chain payout price), and CSV or JSON download
- Persistent price archive: every completed alpha price interval the dashboard fetches is kept in SQLite (`GET /api/price-archive`), with a long-term price chart and CSV download on the Payout Report page
- Markets page: SN25 alpha quote strip, a chart of the price at each interval end from the price archive with 1h to all-time ranges, aligned pool volume, keyboard interval readout and CSV export of the selected range
- Markets views: Close, Price Range, Move Tape and Live Quotes, with the same range control, readout and CSV export in each
- Graph styles: Terminal candles with a volume lane and price profile, Heatmap, Pulse for recorded live quotes, and Compare for SN25 alpha against TAO/USD on one time axis
- Sources page: stored status and latency for the configured RPC endpoints and REST providers, read from their real requests. It makes no probe request when the page opens
- TAO/USD history on the Markets page, with the same ranges and source labels as SN25, and a held-quote overlay that names the age of the last quote and when it was read. The live tail and overlay appear only in Live Quotes on the 1H window
- Trade mix: buy and sell transaction counts per rolling pool window, stored about once a minute in SQLite (`GET /api/trade-flow`), with a chart of the stored snapshots on the Markets page
- Price sources: the price archive keeps bittensor.ai, Taostats and GeckoTerminal intervals side by side and labels each row with its source. The two keyed sources are optional and use this install's own keys (see [Price sources and API keys](#price-sources-and-api-keys)). Markets adds a 90-day range in 4-hour intervals
- Live quote from the chain (`bittensor-rpc`): the dashboard keeps two WebSockets open to distinct public Bittensor RPC endpoints and alternates reads of the runtime's SN25 alpha price in TAO, converted to USD with the CoinGecko TAO rate. It polls every 30 seconds while idle and every 5 seconds while Markets is visible. Endpoints are ranked by health and cached `system_health` latency. When either endpoint fails or is rate limited, the other answers on the same refresh, and a replacement connects in the background. A rate-limited endpoint rests for its `Retry-After`, else 60 seconds, and a failing one for 5 minutes. When no endpoint answers, the GeckoTerminal quote is used. Each quote is drawn as a live tail after the last stored interval and is not stored as a candle. The quote readout and the Markets CSV name the endpoint, for example `Source: bittensor-rpc (openTensor archive)` or `Source: taostats-rpc`. `PRICE_RPC=off` turns it off
- Optional Discord notifications on new/completed payments and traffic spikes — configured from the dashboard's 🔔 Webhook section or the `DISCORD_WEBHOOK_URL` env var. The poller (`urwebdash run`) sends payout alerts and tries each alert up to five times
- Configurable webhook notification layouts (10 formats, defaulting to an iOS-safe Discord rich embed) persisted via `GET/POST /api/webhook-style` or the `WEBHOOK_STYLE` env var. Choosing a style on the Webhook page previews it; **Use this style** applies it
- Payout alerts can tag `@here` through a checkbox on the Webhook page (`GET`/`POST /api/webhook-payout-here`) or `WEBHOOK_PAYOUT_HERE`. The switch is off by default and saved to `~/.urwebdash/webhook_payout_here`. It applies to new and completed payout alerts. Discord reads a mention from the message text, so the payout alert puts `@here` in the content and sends `allowed_mentions` with `everyone`. Traffic spike alerts and every other message send an empty `allowed_mentions` parse list, so they cannot ping. The Send test alert button and `urwebdash testwebhook` follow the switch
- Live block progression: the active theme card (blocks done, remaining blocks, epoch percentage) advances on every 12-second chain block without a page refresh
- Real-time dashboard poller (`GET /api/dash-data`) returning live epoch geometry, wallet balances, all-time points, alpha status, prices, and traffic metrics; the frontend polls every 15 seconds to sync open tabs
- Dynamic price trend percentage on the Bittensor price chart that recalculates per active timeframe (1H, 24H, 7D, 30D)
- Mexican Peso (`MXN`, `Mex$`) currency support backed by live CoinGecko FX rates
- Dynamic data stats header: live row counts, date ranges, and polling timestamps instead of a hardcoded snapshot
- Dynamic epoch subtitle showing the live epoch number and completion percentage
- Synchronized manual Refresh button that refreshes epoch data, dashboard data, and traffic stats together
- Auto-refresh: dashboard data every 15s, payout stats every 5m. A failed payout read says so, keeps the last figures and is retried sooner
- Payments show as Completed, Pending or Canceled. A canceled payment is not counted as pending money, and an unknown amount shows a dash

## Install

Linux / macOS / WSL2:

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

The installer downloads the binary and runs `urwebdash setup` as your regular user (no sudo). Setup:

1. Asks for an auth code or an API key, only if no sign-in is set or saved. For username and password, set the two files first. See [Ways to sign in](#ways-to-sign-in).
2. Optionally asks for a Discord webhook URL and a traffic spike threshold. You can also add or change the webhook later in the dashboard under 🔔 Webhook.
3. Auto-starts the poller and dashboard, and adds `~/.local/bin` to your PATH in your shell rc. If either one exits, the other is stopped too.

When it finishes it starts the dashboard and prints the URL. The first poll happens immediately, so charts populate right away. The dashboard binds loopback only; for remote access see [Hosting options](#hosting-options).

### Ways to sign in

The dashboard needs one sign-in method. Choose one.

| Method | What you need | Use it when |
|---|---|---|
| [Auth code](#signing-in-with-an-auth-code-unchanged) (unchanged) | A one-time code from https://ur.io | You want the original method |
| [API key](#signing-in-with-an-api-key) (new) | A `urn_...` account API key from https://ur.io/app/account/api-keys | You want a sign-in that does not expire |
| [Username and password](#signing-in-with-username-and-password) (new) | Your account email or phone and your password, in two files | You cannot use a key |

If you set more than one, the dashboard uses the first one in this list:

1. `URNETWORK_API_KEY` (environment value)
2. `URNETWORK_API_KEY_FILE` (a file that holds the API key)
3. `USER_AUTH_FILE` with `PASSWORD_FILE` (password sign-in)
4. The saved API key file (`API_KEY_PATH`)
5. The saved token file (`JWT_PATH`, by default the provider's JWT)

One password file variable without the other is always an error, even with an API key set. Only `urwebdash setup` and the Docker entrypoint use `URNETWORK_AUTH_CODE`, and only when no method above is set. In Docker, there must also be no saved token and no `/host-jwt`. The running dashboard does not read it.

**Check that sign-in worked.** Open http://127.0.0.1:3001. The page shows your network name. This command also returns it:

```bash
curl -s http://127.0.0.1:3001/api/network
```

### Signing in with an auth code (unchanged)

This is the original method. It works as before. The dashboard exchanges the code one time and saves a session token.

**Script install**

1. Get a code at https://ur.io.
2. Run the installer:

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

3. Paste the code at `auth code or API key (blank to skip):`. The input is hidden.

The token is saved to `~/.urnetwork/jwt` (mode 0600). `JWT_PATH` changes the location.

**Manual binary**

1. Get a code at https://ur.io.
2. Run `./urwebdash setup` (or `urwebdash setup` if the binary is on your PATH).
3. Paste the code.

For systemd services, run setup first. Then run `sudo ~/.local/bin/urwebdash setup --install-services`. Use the full path, because `sudo` does not search `~/.local/bin`. The services use the service user's `~/.urnetwork/jwt`. `--install-services` does not write `JWT_PATH` into the services.

**Docker:** see [Docker](#docker). Instead of a code, you can mount `~/.urnetwork/jwt:/host-jwt:ro`. The token is copied to `/data/jwt` one time. The host file is not changed.

`urwebdash setup` also reads `URNETWORK_AUTH_CODE`. Paste at the prompt when you can, so the code does not stay in your shell history.

**Check it worked.** Setup prints `[setup] session token saved to <path>`. If a token file exists, setup prints `[setup] token found at <path>` and does not ask for a code. Docker logs show `[entrypoint] session token saved to /data/jwt` or `[entrypoint] using existing JWT at /data/jwt`.

**Use a new code**

1. Delete the saved token file (`JWT_PATH`). In Docker, run `docker exec urwebdash rm -f /data/jwt`.
2. Start again with the new code.

> [!WARNING]
> The default `JWT_PATH` is the provider's own token file. If you delete it, the provider also loses its session. To keep them separate, set `JWT_PATH` to a file that only the dashboard uses.

**Remove this method.** Remove `URNETWORK_AUTH_CODE` from the container or `.env`. Delete the saved token file.

**Common errors**

| Message | Fix |
|---|---|
| `URNETWORK_AUTH_CODE contains unexpected characters` (Docker) | Only letters, digits, `.`, `_`, `=`, `+` and `-` are allowed. Copy the code again from https://ur.io. |
| `auth code rejected` or `auth code <server message>` (Docker: `[entrypoint] auth code rejected by the API`) | The code expired or was used. Get a new code. |
| `code-login request failed: ...` (Docker: `[entrypoint] auth code exchange failed`) | The server could not be reached. Check the network and try again. |
| A new code is ignored (`[setup] token found at <path>` or `[entrypoint] using existing JWT at /data/jwt`) | A saved token exists. See Use a new code. |
| `read jwt: open <path>: no such file or directory` | There is no token. Run the installer or setup with a code, or copy a token from your provider machine. |
| API errors after a while | The token expired or was replaced. Use a new code, or change to an API key. |

### Signing in with an API key

An API key is a `urn_...` value from https://ur.io/app/account/api-keys. It has 56 characters: `urn_` and 52 letters or digits.

> [!IMPORTANT]
> An API key gives full control of your URnetwork account, not only read access. It never expires, and a password reset does not stop it. A person who has it can change your payout wallet, create more keys and sign-in methods, or delete the account. Make a separate key for this dashboard. Agent keys (keys with limits) do not work here. If the key leaks, remove it at ur.io, reset your password, and check your API keys, sign-in methods and payout wallet.

**Script install**

1. Make a key at https://ur.io/app/account/api-keys.
2. Run the installer:

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

3. Paste the key at `auth code or API key (blank to skip):`. The input is hidden.

The key is saved to `~/.urwebdash/api_key` (mode 0600). `API_KEY_PATH` changes the location.

**Manual binary.** Run `./urwebdash setup` and paste the key at the same prompt. Or save the key yourself, then run setup:

```bash
mkdir -p -m 700 ~/.urwebdash
touch ~/.urwebdash/api_key && chmod 600 ~/.urwebdash/api_key
$EDITOR ~/.urwebdash/api_key
./urwebdash setup
```

**Use your own secret file.** To keep the key in a file that you manage, set its path before you run the installer or setup:

```bash
export URNETWORK_API_KEY_FILE=/etc/urwebdash/urnet_key
```

For systemd services, give the path to `setup --install-services` (see [System services](#system-services)). See also [Signing in from secret files](#signing-in-from-secret-files).

**Docker:** see [Docker](#docker). Use a secret file. A `URNETWORK_API_KEY` value is visible in `docker inspect` until you remove it and make the container again.

**Check it worked.** Setup prints `[setup] API key saved to <path>` or `[setup] API key found in <path> (URNETWORK_API_KEY_FILE)`. Docker logs show `[entrypoint] using API key from /run/secrets/urnet_key` or `[entrypoint] API key saved to /data/.urwebdash/api_key`.

**Change the key.** `urwebdash setup` keeps a saved key and does not ask again. First find where the current key comes from:

1. If `URNETWORK_API_KEY` is set, it wins over all key files. Put the new key there, or remove the variable. In Docker, make the container again, because the entrypoint saves this value at each start.
2. If `URNETWORK_API_KEY_FILE` is set, edit that file.
3. If neither is set, put the new key in the saved key file.

Then restart both processes. Make sure that no setting or file holds the old key, then remove the old key at ur.io. Do not rely on deleting the key file and running setup again: when a JWT token file already exists, setup skips the prompt.

**Go back.** To go back to an auth code or JWT, delete the key file (`~/.urwebdash/api_key` or `API_KEY_PATH`; Docker: `/data/.urwebdash/api_key`). Then remove `URNETWORK_API_KEY`, `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` and `PASSWORD_FILE` from the environment, service or container, and restart. Keep the JWT token file (`JWT_PATH`, Docker `/data/jwt`): the dashboard uses it next. While the key file exists, `URNETWORK_AUTH_CODE` is ignored, and a saved key wins over an existing JWT file.

**How the key is used.** The dashboard sends the key only in the `Authorization: Bearer` header. It does not print the key or put it in a URL. It reads your network name and account user id from `/network/user`. Reliability history is keyed by that user id, so a new key or a change between key and JWT keeps your history; rows saved under an older key fingerprint are moved to the user id.

A backup of the data folder now holds a permanent key, so keep backups private. Put an API key in `JWT_PATH` only if no provider uses that file.

**Common errors**

| Message | Fix |
|---|---|
| `URNETWORK_API_KEY is not a valid API key (expected urn_ followed by 52 letters or digits)` (Docker: `[entrypoint] URNETWORK_API_KEY is not a valid API key`) | Copy the full `urn_...` key, with no quotes or spaces. |
| `URNETWORK_API_KEY_FILE: read <path>: no such file or directory` (Docker: `[entrypoint] URNETWORK_API_KEY_FILE <path> is not a readable file.`) | Fix the path or permissions. The container user is uid and gid 1000, or `PUID` and `PGID`. |
| `URNETWORK_API_KEY_FILE: <path> does not hold a valid API key` (Docker: `API key in URNETWORK_API_KEY_FILE <path> is not a valid API key`) | Put only the key in the file. Agent keys do not work. |
| `API key in <path> is not valid (expected urn_ followed by 52 letters or digits)` | Put a valid key in the saved key file and restart. |
| `[entrypoint] URNETWORK_API_KEY wins over URNETWORK_API_KEY_FILE; <path> is ignored` | Remove `URNETWORK_API_KEY` to use the file. |
| API errors after a while, or HTTP 401 or 403 | The key was removed or disabled, or is an agent key. Make a new key and restart. |

### Signing in with username and password

Put your account email or phone in one file and your password in a second file. `USER_AUTH_FILE` and `PASSWORD_FILE` give their paths. Set both or neither. There is no plain password environment variable.

> [!IMPORTANT]
> A password gives full access to your account. Use an API key if you can. If a file leaks, change your password at https://ur.io.

**Script install**

1. Make the two files. Keep them outside the repository and the Docker build context:

```bash
umask 077
mkdir -p ~/.config/urwebdash-secrets
touch ~/.config/urwebdash-secrets/urnet_user && chmod 600 ~/.config/urwebdash-secrets/urnet_user
touch ~/.config/urwebdash-secrets/urnet_password && chmod 600 ~/.config/urwebdash-secrets/urnet_password
```

2. Type your email or phone in the first file and your password in the second:

```bash
$EDITOR ~/.config/urwebdash-secrets/urnet_user
$EDITOR ~/.config/urwebdash-secrets/urnet_password
```

3. Set the two paths and run the installer:

```bash
export USER_AUTH_FILE="$HOME/.config/urwebdash-secrets/urnet_user"
export PASSWORD_FILE="$HOME/.config/urwebdash-secrets/urnet_password"
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

**Manual binary.** Do steps 1 and 2. Set the two paths, then run `./urwebdash setup`.

**Systemd services.** Give both paths:

```bash
sudo USER_AUTH_FILE="$HOME/.config/urwebdash-secrets/urnet_user" PASSWORD_FILE="$HOME/.config/urwebdash-secrets/urnet_password" ~/.local/bin/urwebdash setup --install-services
```

The services get only the paths. The service user must be able to read the files.

**Docker:** see [Docker](#docker).

Spaces at the start and end of the email or phone are removed. In the password file, only one final newline is removed. All other characters are part of the password, including spaces and tabs.

**Check it worked.** Setup prints `[setup] password sign-in configured from <user file> (USER_AUTH_FILE) and <password file> (PASSWORD_FILE)`. Docker logs show `[entrypoint] using password sign-in from USER_AUTH_FILE and PASSWORD_FILE`. At the first start, the dashboard signs in and saves only the session token to `~/.urwebdash/password_session_token` (mode 0600; Docker: `/data/.urwebdash/password_session_token`). If sign-in fails, the process prints `FATAL: <reason>` and stops.

**Change the password.** Edit the file and restart. A changed file makes the saved token invalid and allows a new try.

**Remove this method**

1. Remove both variables from the environment, service or container.
2. Delete `password_session_token` and `password_session_account` from `~/.urwebdash` (Docker: `/data/.urwebdash`).
3. Restart.
4. Delete your two files. Uninstall does not delete them.

To end the session at ur.io, sign out the session or change your password there.

**Common errors**

| Message | Fix |
|---|---|
| `USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither` | Set both variables or remove both. |
| `USER_AUTH_FILE: read <path>: no such file or directory` or `USER_AUTH_FILE: <path> is empty` (the same for `PASSWORD_FILE`; Docker: `[entrypoint] USER_AUTH_FILE <path> is not a readable non-empty file.`) | Fix the path, permissions or empty file. |
| `sign-in refused: invalid user or password` or `sign-in refused: invalid user auth` | Correct the files and restart. |
| `sign-in requires a verification code for this account; verify the address, then retry, or use an API key instead` | Verify your email or phone at https://ur.io. Then delete `~/.urwebdash/password_signin.json` and restart. |
| `sign-in refused: the account is at its session limit (Account → Sessions); sign out old sessions, or use an API key` | Sign out old sessions at https://ur.io, then try again. |
| `sign-in rate limited; retry in N minutes` or `password sign-in is waiting ... before the next attempt after a failed sign-in` | Wait. Or fix the cause, delete `~/.urwebdash/password_signin.json` and restart. |
| `sign-in failed: HTTP <n>` or `sign-in request failed: ...` | The server could not be reached or returned an error. Try again later. |

### Signing in from secret files

`URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` and `PASSWORD_FILE` can point at Docker Swarm secrets, Compose secrets, Kubernetes secret mounts or systemd credentials.

**Rules**

- When it is the selected source, a set secret-file variable is never ignored: a missing, unreadable or wrong file is a clear error, with no fallback to another credential.
- Only the selected source has to load. A higher source wins, and the dashboard does not read the lower files. See [Ways to sign in](#ways-to-sign-in) for the order.
- The password pair check always applies. Set both or neither; one alone is a clear error, even with an API key set.
- `setup --install-services` also reads both password files when they are set. Unset the variables that you do not use before you run it. `sudo -E` keeps them.
- Keep the secret files outside the repository and Docker build context. `.gitignore` and `.dockerignore` also exclude the names `urnet_key`, `urnet_user` and `urnet_password`.

**The API key file** is read where it is. It is never copied into the data folder, exported into the environment of any process, or logged. Spaces around the key are removed. `uninstall.sh` never deletes your files.

**The password files** are used to sign in one time. The dashboard saves only the session token at `~/.urwebdash/password_session_token`, never the password or user name. The token lasts 30 days. The dashboard signs in again only when the token is refused or near expiry, with backoff, never in a loop. It saves the wait after a failure in `~/.urwebdash/password_signin.json`, so a restart does not send more codes. There is no plain password environment variable.

A password is the most sensitive of the three credentials: it gives full account access and works on the https://ur.io website. An API key is the better choice, because you can remove it without a password change.

### Updating

For supported binary installs, run `urwebdash update` (or `urwebdash update --check` to check only). For systemd installs, run `sudo -v` first if sudo requires a password; the updater uses non-interactive sudo to restart the services. After a terminal-session install, stop it with Ctrl+C and run `urwebdash setup` again. The download is verified against `SHA256SUMS` published with the same release; this catches a broken or truncated download but cannot catch a compromised release. Clicking the update badge in the dashboard shows the right command for your install.

For containers, pull the new image and re-create the container:

```bash
docker compose pull && docker compose up -d
```

For a container started with `docker run`, pull the image, then recreate the container with the same ports, volume, and environment settings. The existing data volume is preserved. Older releases without checksums require the install command above.

### Uninstall

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/uninstall.sh | bash
```

It asks before deleting data and never touches the provider's JWT in `~/.urnetwork/jwt`. It offers to delete the dashboard-owned API key file (`~/.urwebdash/api_key`); whether you keep or delete it, revoke any key you used at https://ur.io/app/account/api-keys. It also offers to delete the saved password sign-in token (`~/.urwebdash/password_session_token`); if you used password sign-in, change the password or sign out the session at https://ur.io. It never deletes the secret files named by `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` or `PASSWORD_FILE`; delete those yourself.

## System services

By default `urwebdash setup` runs the poller and dashboard directly under your user session. To run them as systemd services instead, so they survive reboots and restart on failure:

```bash
sudo ~/.local/bin/urwebdash setup --install-services
```

Use the full path. Sudo does not see `~/.local/bin`. The services run the binary you invoked, so its path must not contain spaces or special characters.

This installs two units, `urwebdash-run.service` (poller) and `urwebdash-serve.service` (dashboard), managed the normal way:

```bash
sudo systemctl status urwebdash-run urwebdash-serve
sudo systemctl restart urwebdash-run urwebdash-serve
```

For secret files with the services, pass the file-path variables to the installer, for example `sudo -E URNETWORK_API_KEY_FILE=/etc/urwebdash/urnet_key ~/.local/bin/urwebdash setup --install-services` or `sudo -E USER_AUTH_FILE=/etc/urwebdash/urnet_user PASSWORD_FILE=/etc/urwebdash/urnet_password ~/.local/bin/urwebdash setup --install-services` (or pass them without `-E`: `sudo USER_AUTH_FILE=... PASSWORD_FILE=... ~/.local/bin/urwebdash setup --install-services`). The installer writes only those paths into the units as `Environment=` lines; the service user must be able to read the files. A plain `URNETWORK_API_KEY` value is not written into the units: save it first with `urwebdash setup`, or use a secret file. `JWT_PATH` is not written into the units either: the services read the service user's `~/.urnetwork/jwt`.

## Hosting options

The dashboard is unauthenticated by design. To reach it remotely, put something in front:

- **Tailscale**: install it, done. Dashboard reachable only on your tailnet. `sudo tailscale serve --bg 3001` adds HTTPS with a stable name.
- **Cloudflare Tunnel**: public hostname without open ports. Add Cloudflare Access for auth.
- **Caddy + basic auth** on a VPS with a domain:

```caddy
# /etc/caddy/Caddyfile
dash.example.com {
    # hash: caddy hash-password  (bcrypt; htpasswd -nB also works)
    basic_auth {
        admin $2a$14$Zkx19XLiW6VYouLHR5NmfOFU0z2GTNmpkT/5qqR7hx4IjWJPDhjvG
    }
    reverse_proxy localhost:3001
}
```

To let your own home IP skip the password:

```caddy
dash.example.com {
    @trusted remote_ip 203.0.113.7

    handle @trusted {
        reverse_proxy localhost:3001
    }
    handle {
        basic_auth {
            admin $2a$14$Zkx19XLiW6VYouLHR5NmfOFU0z2GTNmpkT/5qqR7hx4IjWJPDhjvG
        }
        reverse_proxy localhost:3001
    }
}
```

## Docker

One container polls in the background and serves the dashboard. Follow the steps for your sign-in method. The dashboard opens at http://127.0.0.1:3001. Run `docker logs urwebdash` to see which method it uses.

**Auth code (unchanged).** Get a code at https://ur.io, then run:

```bash
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -e URNETWORK_AUTH_CODE='AUTH_CODE_HERE' \
  ghcr.io/full-bars/urwebdash
```

Replace `AUTH_CODE_HERE` with your code and keep the single quotes. The code is used one time. The token is saved to `/data/jwt`.

**API key: make the file.** Make the file on the host, paste the key in it, and let the container user (1000) read it:

```bash
sudo mkdir -p /etc/urwebdash
sudo touch /etc/urwebdash/urnet_key && sudo chmod 600 /etc/urwebdash/urnet_key
sudo nano /etc/urwebdash/urnet_key
sudo chown 1000:1000 /etc/urwebdash/urnet_key && sudo chmod 0400 /etc/urwebdash/urnet_key
```

**API key with `docker run`.** With plain `docker run`, bind-mount the key file read-only (also an unencrypted mounted host file; only Swarm encrypts secrets). Replace `/path/on/host` with the folder of your file, for example `/etc/urwebdash`:

```bash
export URNETWORK_API_KEY_FILE=/run/secrets/urnet_key
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -v /path/on/host/urnet_key:/run/secrets/urnet_key:ro \
  -e URNETWORK_API_KEY_FILE \
  ghcr.io/full-bars/urwebdash
```

**API key with Compose.** Save this as `docker-compose.yml`, then run `docker compose up -d`:

```yaml
services:
  urwebdash:
    image: ghcr.io/full-bars/urwebdash:latest
    restart: unless-stopped
    volumes:
      - ./data:/data
    secrets:
      - urnet_key
    environment:
      - URNETWORK_API_KEY_FILE=/run/secrets/urnet_key
    ports:
      - "127.0.0.1:3001:3001"

secrets:
  urnet_key:
    file: /etc/urwebdash/urnet_key
```

**Username and password: make the files.** A password is the most sensitive credential because it gives full account access and works on the website; an API key is the better choice.

```bash
sudo mkdir -p /etc/urwebdash
sudo touch /etc/urwebdash/urnet_user && sudo chmod 600 /etc/urwebdash/urnet_user
sudo touch /etc/urwebdash/urnet_password && sudo chmod 600 /etc/urwebdash/urnet_password
sudo nano /etc/urwebdash/urnet_user
sudo nano /etc/urwebdash/urnet_password
sudo chown 1000:1000 /etc/urwebdash/urnet_user /etc/urwebdash/urnet_password
sudo chmod 0400 /etc/urwebdash/urnet_user /etc/urwebdash/urnet_password
```

**Username and password with `docker run`:**

```bash
export USER_AUTH_FILE=/run/secrets/urnet_user
export PASSWORD_FILE=/run/secrets/urnet_password
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -v /etc/urwebdash/urnet_user:/run/secrets/urnet_user:ro \
  -v /etc/urwebdash/urnet_password:/run/secrets/urnet_password:ro \
  -e USER_AUTH_FILE \
  -e PASSWORD_FILE \
  ghcr.io/full-bars/urwebdash
```

**Username and password with Compose.** To change the API key example, replace the whole service and top-level secret sections with this complete file:

```yaml
services:
  urwebdash:
    image: ghcr.io/full-bars/urwebdash:latest
    restart: unless-stopped
    volumes:
      - ./data:/data
    secrets:
      - urnet_user
      - urnet_password
    environment:
      - USER_AUTH_FILE=/run/secrets/urnet_user
      - PASSWORD_FILE=/run/secrets/urnet_password
    ports:
      - "127.0.0.1:3001:3001"

secrets:
  urnet_user:
    file: /etc/urwebdash/urnet_user
  urnet_password:
    file: /etc/urwebdash/urnet_password
```

**Notes on secret files**

- With plain Compose (not Swarm) a `file:` secret is only a mounted host file at `/run/secrets/...` that is **not encrypted**. A person who can read the host file or the container mount can read it. Only Swarm encrypts secrets.
- Compose ignores `uid`, `gid` and `mode` for file secrets, so the container user must be able to read the file. The image runs as uid and gid 1000 (or `PUID` and `PGID`): `chown 1000:1000 urnet_key && chmod 0400 urnet_key`.
- Do not put `URNETWORK_API_KEY` in the command or `.env`. If a container starts with it, the key is saved to `/data/.urwebdash/api_key` (mode 0600). Remove the variable and make the container again.
- A saved key wins over later auth codes or a host JWT. To change back, delete `/data/.urwebdash/api_key` to go back to `URNETWORK_AUTH_CODE` or `/host-jwt`. Remove keys that you do not use at https://ur.io/app/account/api-keys.

**Other settings with Compose.** Get the example files, edit `.env` (all lines are optional), then start:

```bash
mkdir urwebdash && cd urwebdash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/example.env -o .env
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/docker-compose.yml -o docker-compose.yml
$EDITOR .env
docker compose up -d
```

You can set the Discord webhook in `.env` (`DISCORD_WEBHOOK_URL`) or in the dashboard. If you set both, `.env` wins.

**Backups.** Data is in the `urwebdash-data` volume, or `./data` with Compose. Back it up with `.env`. Secret files named by `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` or `PASSWORD_FILE` live outside the volume: back them up securely too, or provide replacement credential files before restoring the container.

**Access.** The port mapping controls who can open the dashboard. `0.0.0.0` inside the container is normal.

| Mapping | Reachable from |
|---|---|
| `127.0.0.1:3001:3001` *(default)* | this machine only |
| `192.168.0.100:3001:3001` | devices on your LAN only |
| `100.x.y.z:3001:3001` | your tailnet only |
| `3001:3001` | all interfaces, public too if the host has a public IP or port-forward |

**Uninstall.** Run `docker rm -f urwebdash`. To also delete the data, run `docker volume rm urwebdash-data`.

## Price sources and API keys

The Markets and Payout Report charts use stored price history. Two keyed sources are optional:

- [bittensor.ai](https://bittensor.ai/api-plans), set with `BITTENSOR_AI_API_KEY`
- [Taostats](https://taostats.io/pro/api-keys), set with `TAOSTATS_API_KEY`

Neither source is required. Without keys the stored price history comes from GeckoTerminal, which has no key. The live quote does not use these keys: it comes from the chain first (see the live quote note above), with the GeckoTerminal pool quote as the fallback.

Each install uses its own keys. Do not copy a key to another install or share one with other people. All installs that use a key spend the same limits, so a shared key soon stops working for everyone. The dashboard never ships or stores a key. It reads the keys only from its own environment.

Where to put the keys:

- **Docker Compose**: add the lines to the `.env` file next to `docker-compose.yml`. Compose loads that file through `env_file`. Commented examples are in `example.env`.
- **docker run**: add `-e BITTENSOR_AI_API_KEY=...` and `-e TAOSTATS_API_KEY=...`.
- **systemd services**: put the lines in a file only you can read, for example `~/.urwebdash/price-keys.env` with `chmod 600`. Then run `sudo systemctl edit urwebdash-serve`, add `[Service]` and `EnvironmentFile=/home/YOUR_USER/.urwebdash/price-keys.env`, and restart the service.

The dashboard asks a source only for a stored gap. At start and when a page loads the archive, it compares the stored interval starts with the expected window (5-minute: 24 hours, hourly: 7 days, 4-hour: 90 days, daily: 365 days). When every start is stored, it makes no request. For a gap it asks for that window only, with bittensor.ai `from_time` and `to_time`, Taostats `timestamp_start` and `timestamp_end`, or GeckoTerminal `before_timestamp`. A source that has no row for an interval is recorded and not asked again for it, also after a restart. The providers publish these limits per key: bittensor.ai allows 10 requests a minute and 500 a day, and Taostats allows 5 requests a minute. Each install counts its own requests in its own database and stays within these limits: the SN25 archive path makes at most 10 requests a minute to bittensor.ai, at most 5 a minute to Taostats, and at most 48 requests per day to bittensor.ai and 12 to Taostats. The TAO/USD history the Markets page fills has no daily cap: it asks only for its bounded window and then makes no request, and its Taostats calls count against the same 5-a-minute counter, so the two paths together stay within the published limit. The per-minute limits hold even with a refresh flag set. When a limit is reached, the dashboard skips that source for the rest of the run and uses the next source. It does not wait or retry. The source is asked again on a later run, after the limit has room. A blocked source (HTTP 401, 403 or Cloudflare 1010) stays blocked on the SN25 archive path until `BITTENSOR_AI_REFRESH=1` or `TAOSTATS_REFRESH=1` is set. The TAO/USD history path lifts the block after six hours, or on the next fill while the matching refresh flag is set, and a changed key lifts it too.

Taostats rows come from `/v1/subnets/pools/history` (hourly or daily pool samples, priced in TAO). Each sample is converted to USD with the nearest TAO/USD point from `/v1/price/history`, so one Taostats fill is two requests. A Taostats row is a pool snapshot: one sampled price, with no volume and no trade count.

Each interval comes from one source, in this order: bittensor.ai, Taostats, GeckoTerminal. The dashboard never mixes values from two sources into one interval. When a key is missing, or a source refuses the request (HTTP 403, Cloudflare block 1010, or rate limit 429), the dashboard uses the next source. The chart tip and readout name the source of each interval (for example `Source: bittensor.ai`), whether it is a traded interval, a carried price or a pool snapshot, and the exact values. A gap reads "No stored interval" and names the sources already checked. `/api/price-archive` also returns the coverage per source and the missing intervals. An interval that no source holds stays a visible gap. The page does not fail.

## Reference

Commands (`urwebdash <command>`):

| Command | Description |
|---|---|
| `run` | Polling daemon. Fetches stats and served bytes every hour on the hour |
| `serve [port]` | HTTP server. Dashboard on port 3001 by default |
| `update [--check]` | Check for a release or verify and install the matching binary |
| `import <file>` | Import wallet-stats history from a JSON export |
| `history` | Print stored history |
| `cleanup` | Delete off-schedule entries for today |
| `testwebhook` | Send a sample Discord notification |

Environment variables:

| Variable | Default | Description |
|---|---|---|
| `UPDATE_CHECK` | `on` | Set to `off` to disable automatic release checks |
| `STATS_INTERVAL` | `1h` | Polling interval, minimum 1m. The server reports served bytes about hourly, so a shorter interval mostly repeats the same figure |
| `JWT_PATH` | `~/.urnetwork/jwt` | URnetwork session token file. An API key in this file also works, but only point `JWT_PATH` at a file no provider uses: the default is the provider's own token file |
| `URNETWORK_AUTH_CODE` | *(unset)* | One-time auth code from https://ur.io for `urwebdash setup` and the Docker entrypoint. Exchanged once for a session token in `JWT_PATH` (Docker `/data/jwt`); ignored when an API key, password secret files or an existing token is present. The running dashboard does not read it |
| `API_KEY_PATH` | `~/.urwebdash/api_key` | Dashboard-owned file for a long-lived API key (Docker: `/data/.urwebdash/api_key`), mode 0600. Read before `JWT_PATH` |
| `URNETWORK_API_KEY` | *(unset)* | Optional long-lived account API key (`urn_...`) from https://ur.io/app/account/api-keys. When set it wins over the files; `urwebdash setup` or the Docker entrypoint saves it to `API_KEY_PATH` (mode 0600). Never share or commit it |
| `URNETWORK_API_KEY_FILE` | *(unset)* | Path to a file holding a long-lived API key, for example a Docker secret at `/run/secrets/urnet_key`. Read in place: never copied into the data folder, exported or logged. When it is the selected source, a set but missing, unreadable or malformed file is an error with no fallback; a higher-priority credential wins without reading it (the Docker entrypoint warns). The container/service user must be able to read it |
| `USER_AUTH_FILE` | *(unset)* | Path to a file holding the account email or phone for password sign-in. Set both files or neither. A password is the most sensitive credential (full account access, works on the website); an API key is the better choice |
| `PASSWORD_FILE` | *(unset)* | Path to a file holding the account password for password sign-in, only with `USER_AUTH_FILE`. The dashboard stores only the returned session token (`~/.urwebdash/password_session_token`, mode 0600; Docker `/data/.urwebdash/password_session_token`) and never the password or user name |
| `URWEBDASH_HOME` | `~/.urwebdash` | Directory for dashboard-owned state: webhook URL, spike threshold, webhook style, payout mention switch, timezone and the payout dedup store. `STATS_DB` overrides the database path inside it |
| `STATS_DB` | `~/.urwebdash/wallet_stats.db` | SQLite database path |
| `DISCORD_WEBHOOK_URL` | *(unset)* | Webhook for alerts, or `~/.urwebdash/discord_webhook` file (Docker: `/data/.urwebdash/discord_webhook`). Get one: Server Settings -> Integrations -> Webhooks. Also configurable in the dashboard under 🔔 Webhook; the env var wins if both are set |
| `SPIKE_THRESHOLD` | `1GB` | Traffic delta per poll window (`STATS_INTERVAL`, one hour by default) that triggers an alert. An interval of another length is scaled to one window before it is compared. Accepts `500M`, `0.5G`, `1.5GB`, plain bytes |
| `WEBHOOK_STYLE` | `embed` | Webhook notification layout (`embed`, `hero-card`, `ascii-table`, `plain-lines`, `bullets`, `local-clock`, `story`, `quote`, `ansi`, `box-table`). Saved choice in `~/.urwebdash/webhook_style` wins only when this is unset |
| `WEBHOOK_PAYOUT_HERE` | *(unset)* | Set to `1` to tag `@here` on new and completed payout alerts. The saved switch in `~/.urwebdash/webhook_payout_here` is used while this is unset |
| `PAYOUT_NOTIFY_STORE` | `~/.urwebdash/payout_notified.json` | Notification dedup store |
| `HOST` | `127.0.0.1` | Listen address. Inside Docker set `0.0.0.0`; exposure is controlled by the port mapping |
| `EPOCH_FIRST_V2` | `4` | First SN25 epoch that settled under the v2 payout model. Epochs at or after it are labelled `v2`, earlier ones `v1` |
| `COINGECKO_API_KEY` | *(unset)* | Optional CoinGecko demo key for the TAO/USD history on the Markets page. Unkeyed requests work but share CoinGecko's public rate limit |
| `BITTENSOR_AI_API_KEY` | *(unset)* | Optional SN25 price-history key for bittensor.ai. Per install: never share one key between installs. Without it the archive uses Taostats or GeckoTerminal |
| `TAOSTATS_API_KEY` | *(unset)* | Optional Taostats key for SN25 and TAO/USD history. Its calls on both paths share the published 5-a-minute limit |
| `BITTENSOR_AI_REFRESH` | *(unset)* | Set to `1` to ask bittensor.ai again after it refused this install's key (HTTP 401, 403 or a Cloudflare block). The per-minute and daily limits still hold |
| `TAOSTATS_REFRESH` | *(unset)* | Set to `1` to ask Taostats again after a refusal. The per-minute and daily limits still hold |
| `PRICE_RPC` | `on` | Set to `off` to skip the live chain quote; Markets then shows the GeckoTerminal pool quote |
| `BT_RPC_URL` | `https://entrypoint-finney.opentensor.ai:443` | Bittensor RPC endpoint for on-chain wallet and alpha reads |
| `ROOTWATCH_RPC` | `https://bittensor-finney.api.onfinality.io/public,https://lite.chain.opentensor.ai` | Comma-separated Bittensor EVM (chain 964) JSON-RPC endpoints for the SN25 payout root watcher. The primary endpoint must serve `eth_getLogs` (queried in chunks of at most 3,000 blocks) |

The dashboard asks GitHub's public releases API for the latest version about every 6 hours. The request carries nothing about the install beyond what any web request carries: GitHub sees the IP address. Set `UPDATE_CHECK=off` to stop it.

### Bittensor (SN25) data

Two tables, separate from `wallet_stats`, which is never modified by this path:

| Table | Key | Written |
|---|---|---|
| `epoch_stats` | epoch number | hourly, overwritten in place |
| `sn_epoch_state` | single row | hourly |

Epochs are keyed by number because an open epoch reports partial points; a row has to be
correctable until the epoch closes. The traffic table is keyed by time for the opposite
reason, so the two never share a merge or cleanup path.

`/sn/epoch` reports `commit_deadline_block` and `finalize_block` but not the end of the
earning window, so that boundary is derived as `start_block + t_epoch_blocks` (falling
back to `commit - 1200` when the length is missing).

| Endpoint | Returns |
|---|---|
| `GET /api/epochs` | Finalized epoch history plus the live epoch geometry |
| `POST /api/refresh-epochs` | Forces a fetch, then returns the same document |

Epoch data refreshes hourly: an epoch is seven days long, so a faster interval
would only repeat the same request.

### SN25 payout root watcher

URWebDash polls the Bittensor EVM (chain 964) settlement vault v2 (`0xe4865eb1bebdf5c6a10c9d37f3ccdd59aee8f20c`, provider pool `noId` 1) every 60 seconds and exposes the latest cached state at `GET /api/rootwatch`. It tracks the current open epoch and the last four closed epochs. Epoch states are decided from vault `eth_call` state reads (`rootCount`, `roots`, `pending`, and `lastFundedEpoch`) with fallback across the `ROOTWATCH_RPC` list; `eth_getLogs` is fetched best-effort only to add capture, commit, and finalize block detail and never blocks a state decision.

The same poll also reads the pool's funding. It calls `pools(uint256)` for `firstEpoch`, then `fundedThrough(uint256,uint256)` at `latest` for `noId` 1 and each of the newest 16 funded epochs (one extra read for the epoch before the window, unless the window starts at `firstEpoch`). Epochs before `firstEpoch` are not read. The result is the `poolFunding` block: the head block of the poll, the read time in Unix milliseconds, and per epoch the cumulative snapshot and the amount added. Amounts are decimal rao strings (1 alpha = 1e9 rao), with `addedAlpha` as a 4-decimal alpha string for display. A failed read or a negative difference gives `null` for that value, never zero. A poll with no successful funding read keeps the previous block, marked `stale`.

Operator note on root states:

| State | Meaning | Dashboard and Discord behavior |
|---|---|---|
| `committed` | A root for the epoch was filed (seen in `DistributionCommitted`, `pending`, or `roots`). | Top banner stays hidden when the latest closed epoch is committed. Epochs row shows the commit block and UTC time when logs are available, or vault state confirmation otherwise. |
| `covered` | A later finalized or pending root already covers this epoch (for example, an earlier missed epoch paid with a later root). | Shown in the epochs row as `paid with a later root` in a neutral colour, with no banner and no alarm. |
| `window_open` | The epoch closed and the 1,200-block (~4 hour) commit window is still open with no commit yet. | Top banner turns amber when fewer than 300 blocks (~1 hour) remain. Discord posts one warning when fewer than 100 blocks remain. |
| `missed` | Vault state confirms the epoch was funded (`lastFundedEpoch` or `EmissionCaptured`) and the 1,200-block window ended with no root covering the epoch. | Top banner turns red with the due-by block, UTC time, and hours overdue. Discord posts one `MISSED` alert (and one `RECOVERED` alert if a later root covers the epoch). |
| `not_closed` | The current earning epoch has not reached its closing block yet. | Shown in the epochs row with its scheduled end block. |
| `unknown` | Vault state `eth_call` reads failed (or emission was deferred). | Shown in grey as `unknown, chain read failed`, never red, and never triggers a false `MISSED` alert. |

Discord alert state is persisted to `rootwatch_notified.json` in `URWEBDASH_HOME` so restarts never repeat an alert.

The Payout Report table also joins the shared `/api/rootwatch` data by epoch in a `Root` column after `Status` (marking missed rows with a red left edge and leaving unlisted epochs blank). Payout Report CSV and JSON exports append `root_status` and `root_due_block` at the end of each epoch record, leaving both empty when the watcher has no data for that epoch.

The table also keeps a row for an epoch that the root watch tracks, or that the server sent running bytes for, but that the coordinator's `/account/epochs` does not list (for example an epoch that missed its root and is paid with a later root). The row shows the last running served figure the server sent for that epoch and its dates when the dashboard stored them. Points, share and alpha show a dash until the coordinator reports them, the status reads `awaiting payout`, and a note under the table says which later filed root pays it. Epochs outside the range of listed epochs get no such row.

The Payout Report has a `Pool` column after `Alpha`. It shows the pool-wide funds added to each epoch's payout pool. This is public pool data, not your payout, so Hide balances does not mask it. A dash means the figure is unknown, never zero. The total is the chain figure: the funding added to the epoch, read from the settlement vault (see the rootwatch section above). The tooltip starts with the vault block of that read. When the notice has a confirmed addition, the cell also shows a yellow `includes X` line, the part of the total that the operator added under the total. An addition the operator has announced but not confirmed shows as a yellow `Scheduled +X` line. It is not on chain until it runs, so it is not in the total. An operator's demand deposit is locked as conviction and is not added to the payout pool, so it appears only in the tooltip. When the chain total and the notice total (captured at close plus the confirmed addition) differ by more than 0.02 alpha, the cell keeps the chain total and the tooltip gives the difference. A chain read older than 10 minutes shows `chain read N min ago` in the cell. All vault reads of one poll name the same block. With no chain figure for an epoch, the cell shows the notice total, and the tooltip says the figure is from the operator's notices. The column is not part of the CSV or JSON exports.

The Payout Report table fits the page width. Headers and the Root column wrap onto two lines, so the table needs no sideways scroll on a normal desktop window. A very narrow window still scrolls the table sideways.

The breakdown comes from `pool_notices.json` in the repo root. Each epoch lists the notice it came from. The file no longer sets the total. It supplies the notice total for the mismatch check and the fallback when there is no chain figure, and the breakdown lines. The file is embedded in the binary, so a change needs a rebuild. To update an epoch, copy its `capture_alpha`, `assignment_state`, `assigned_alpha` and `components` from the notice. The components must add up to `assigned_alpha`, within 0.02. `go test` checks this rule and the file format.

### Served bytes

Provider payouts in USDC ended on 2026-11-13, so `unpaid_bytes_provided` is always 0.
`GET /account/epochs` now reports the bytes the network served that the weekly operator-block
points are shared by: `served_byte_count` for each finalized epoch, plus `current_epoch` and
`current_block` for the open epoch and the current Sunday to Sunday block. The running
figures are about two to three hours behind live traffic. Each carries `as_of_millis`, the
time the traffic is counted through.

The poller reads these figures every `STATS_INTERVAL` and keeps one `block_samples` row per
distinct as-of time. The bytes between two samples of the same block are one interval, with the
span taken from the server's as-of times. A change of block has no measurable interval, and a
figure that goes down is shown as a server revision, not as traffic.

The Data Stats page replaces the old paid and unpaid boxes and charts, which stopped moving when
USDC payouts ended, with figures that keep counting:

| Component | What it shows |
|---|---|
| Total served | The old paid plus unpaid counter at a week boundary, plus every week the server has counted since. The two count the same bytes and agree to within a fraction of a gigabyte where they overlap |
| Served this week, Open epoch | The running week and the finished weeks of the open epoch |
| Last 24 hours | Newest sample against one a day earlier in the same week |
| Per day | Bytes per local calendar day, with the hours counted. Recent days show a 7-day total, and the arrows move one week at a time. **Daily history** opens a calendar of earlier months, as far back as this install has saved readings |
| Served per week | One bucket per week for the whole history, labelled with its dates, amount and epoch. Weeks before the switch come from the old counter and later weeks from the server |
| Transfer rate | Bytes per second for each measured interval, with the usual, fastest, slowest and latest readings named |

The join point is found from the data. The old counter and the server's weekly figures count the
same bytes, so the join is the latest week where the counter's growth matches that week's
`served_byte_count` (within half a percent, at least 2 GB). A week the old counter cannot be read for
never matches, so the join falls back to an older matching week and the server's later weeks fill the
rest. If no week matches, the last Sunday before the old counter dropped by a tenth or more (and at least a gigabyte) is used
and the total is marked as using that weaker rule. With neither, the total is the server's figures alone.

The stored poll windows stay in an archive section. It ends one row after the drop, so the transition
row is visible and the rows of zeros after it are not. They stay in the database.

Every epoch on the page has its date range next to it, in the browser's timezone.

Every time on the page is in the browser's own timezone. The page tells the server that zone once,
and the server uses it for the text in Discord alerts. The alert examples on the Webhook tab and
the test message use the latest real interval. The spike alert compares the interval scaled to one poll
window with `SPIKE_THRESHOLD`, skips block changes, server revisions and gaps over six hours, and
says which time the traffic is counted through.

| Endpoint | Returns |
|---|---|
| `GET /api/served` | Newest sample, up to one year of intervals (one per half hour beyond 15 days, 20,000-sample cap), the total, the weekly series, the closed epoch that is not finalized yet (`pending`) and older epochs the coordinator never listed (`unlisted`, last running figure each) |
| `GET /api/served/days?start=&end=` | Saved intervals for one range of at most 35 days, for the Daily history calendar. `start` and `end` are Unix milliseconds |
| `GET /api/alert-sample` | The latest real interval, for the alert examples |
| `GET`, `POST /api/timezone` | The zone alerts are written in. The page sets it |

Rows recorded at the old 15 minute default stay as they are. `urwebdash cleanup` is a manual
command that deletes only today's rows that sit on neither the configured grid nor the 15 minute grid.

### Leaderboard

The Leaderboard page has three tabs. Each tab loads when you open it.

- **Protocol** lists networks by projected score, with the margin to the head-seat line, the trend and a status: Estimate, Likely, Borderline, Unlikely or Not measurable. It also shows your own standing card, the snapshot age and a labelled 90-day rank chart, laid out like the mobile app. A **Head tier status** card lists what the server reports about your network: whether it is inside the top 200, its estimated rank and score, the score of the last network inside, whether the validator can measure it, whether it is eligible for a spot, its binding and UID, and the settlement epoch. Hide balances masks the rank and score.
- **Points** lists points, blocks and streak rankings. A name appears only when the network opted in.
- **Data** lists public earners by data served, in the dashboard's GB and TB units. The list has no paging.

The `UID <n>` badge after the network name shows when the server reports the network as bound and in the head tier. A UID of 0 shows as `UID 0`. An unbound projection never shows a badge. Hide balances does not mask the badge.

Privacy rules:

- The server drops private network names before the page receives them.
- The dashboard token stays on the server. The browser never receives it. The server refuses an upstream reply that echoes the token.
- The leaderboard endpoints only read. They never change a network's leaderboard settings.

| Endpoint | Returns |
|---|---|
| `GET /api/leaderboard/protocol` | Public head-tier rows. Takes `filter` (`all`, `claimed` or `unclaimed`) and `cursor`. |
| `GET /api/leaderboard/protocol/me` | Your row, the snapshot and up to 90 days of history. Needs the dashboard token. |
| `GET /api/leaderboard/points` | Public points rows. Takes `sort` (`points`, `blocks` or `streak`), `cursor` and `limit` (1 to 200). |
| `GET /api/leaderboard/data` | Public earners, filtered on the server. Needs the dashboard token. |
| `GET /api/leaderboard/head` | Head-tier and binding status, and the UID when bound. Needs the dashboard token. |

Each endpoint caches the upstream answer for five minutes. Add `refresh=1` to fetch again. A second refresh within a minute returns `429`.

### Dashboard data endpoints

| Endpoint | Returns |
|---|---|
| `GET /api/dash-data` | Live epoch geometry, wallet balances, all-time points, alpha status, prices, and traffic metrics |
| `GET /api/price-archive` | Stored SN25 price intervals, coverage per source and the missing intervals |
| `GET /api/price-history` | Stored price history for one timeframe |
| `GET /api/price-live` | The live chain quote and its held state |
| `GET /api/tao-archive` | Stored TAO/USD intervals, coverage per source and the missing intervals |
| `GET /api/tao-live` | The live TAO/USD quote |
| `GET /api/reliability` | Latest saved reliability window and the saved history for `days=15`, `30`, `60` or `90`, with the time of the last save |
| `GET /api/trade-flow` | Stored trade-mix snapshots for the rolling pool windows |
| `GET /api/sources-status` | Stored status and latency for each configured RPC endpoint and REST provider |
| `GET /api/rootwatch` | Cached SN25 payout root status for the current epoch and last four closed epochs, and the pool's chain funding (`poolFunding`) |
| `GET /api/pending-payout` | Account-scoped pending payout data from the URnetwork relay; returns an error if the response is incomplete or unreadable |
| `GET /api/webhook-style` | Active webhook notification layout |
| `POST /api/webhook-style` | Persist a new webhook notification layout |
| `GET /api/webhook-payout-here` | Saved payout `@here` switch and the value in force |
| `POST /api/webhook-payout-here` | Persist the payout `@here` switch |

Troubleshooting:

| Symptom | Fix |
|---|---|
| `read jwt: open <path>: no such file or directory` | No credential at `~/.urnetwork/jwt`. Re-run the installer, paste an API key, or copy a token from your provider machine. |
| `URNETWORK_API_KEY_FILE ... is not a readable file` | The dashboard or container user cannot read the secret file. Make it readable by that user (Docker image uid/gid 1000 or `PUID`/`PGID`; Compose ignores `uid`, `gid` and `mode` for file secrets), then restart. |
| Empty charts | The poller fetches immediately on start. If still empty, wait for the next hour or lower `STATS_INTERVAL`. |
| API errors after a while | JWT expired or rotated. Get a fresh one and restart. With an API key, check it still lists at https://ur.io/app/account/api-keys, replace it, and restart. |
| Port already in use | `urwebdash serve 3002` |
| No Discord notifications | Run `urwebdash testwebhook`, or open the dashboard's 🔔 Webhook section and click 📣 Send Test — it reports Discord's actual response. |
| Duplicate rows today | `urwebdash cleanup` |

## Building from source

Go 1.27+, no CGO:

```bash
git clone https://github.com/full-bars/URWebDash.git && cd URWebDash
go build -o urwebdash .
```

## License

Copyright (c) 2026 full-bars.

GNU Affero General Public License, version 3 only. See [LICENSE](LICENSE). You may run and change it for your own use. If you change it and run it as a service for other people, or give copies to others, you must offer them your source under the same license. Contributions welcome, open an issue first for bigger changes.
