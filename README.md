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

- Served bytes from the server's per-epoch figures, which arrive about hourly and two to three hours behind live traffic: total served, this week, the open epoch, last 24 hours, a weekly chart and a transfer rate chart, with byte counts auto-scaled between GB and TB. The old paid and unpaid counters stopped moving when USDC payouts ended and stay as an archive
- Traffic patterns from sampled served-byte intervals: a local-hour clock, day-and-hour heatmap, matched week comparison, and records. Gaps and intervals longer than three hours are excluded, and bytes are spread evenly across each measured interval. Comparisons use up to 15 days of history (subject to the sample cap).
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

1. Prompts for an auth code or a long-lived API key ([API keys](https://ur.io/app/account/api-keys)), but only if no credential is already configured or saved.
2. Optionally asks for a Discord webhook URL and a traffic spike threshold. You can also add or change the webhook later in the dashboard under 🔔 Webhook.
3. Auto-starts the poller and dashboard, and adds `~/.local/bin` to your PATH in your shell rc. If either one exits, the other is stopped too.

When it finishes it starts the dashboard and prints the URL. The first poll happens immediately, so charts populate right away. The dashboard binds loopback only; for remote access see [Hosting options](#hosting-options).

### Ways to sign in

The dashboard signs in to URnetwork with one of three credentials. The API key and username and password methods are new. Auth code sign-in is unchanged.

| Method | What you need | Where to get it |
|---|---|---|
| API key (new) | A `urn_...` account API key, not an agent key | https://ur.io/app/account/api-keys |
| Username and password (new) | Your account email or phone and password, in two secret files | Your https://ur.io account |
| Auth code (unchanged) | A one-time auth code | https://ur.io |

When several are set, the dashboard uses the first one in this order:

1. `URNETWORK_API_KEY` (environment value)
2. `URNETWORK_API_KEY_FILE` (a file holding the API key)
3. `USER_AUTH_FILE` with `PASSWORD_FILE` (password sign-in)
4. the dashboard-owned saved key file (`API_KEY_PATH`)
5. the credential file (`JWT_PATH`, default the provider's JWT)

A password file variable set alone is always an error, even when an API key is set. `URNETWORK_AUTH_CODE` is used only by `urwebdash setup` and the Docker entrypoint, and only when none of the credentials above is set (in Docker, when there is also no saved token or `/host-jwt`). The running dashboard does not read `URNETWORK_AUTH_CODE`.

Check any method: the dashboard opens at http://127.0.0.1:3001 and shows your network name; `curl -s http://127.0.0.1:3001/api/network` returns it as `{"network_name":"..."}`. Setup and container logs also name the credential in use (see each method below).

### Signing in with an API key

An API key is a long-lived `urn_...` credential from [https://ur.io/app/account/api-keys](https://ur.io/app/account/api-keys) (56 characters: `urn_` followed by 52 letters or digits). Create a separate key for this dashboard. Agent keys (keys with limits) do not work here.

The key is saved owner-only to its own credential file (`~/.urwebdash/api_key`, mode 0600; `API_KEY_PATH` overrides), separate from a provider JWT in `JWT_PATH`, and sent only in the `Authorization: Bearer` header; it is never printed or put in a URL. The dashboard uses it for the same coordinator calls as a JWT, reads the network name and account user id from `/network/user`, and keeps working when the old session expires. Reliability history is keyed by that user id, so switching between a JWT and an API key, or rotating a key, keeps the saved history; rows saved under an older key fingerprint are moved to the user id. Auth code and JWT sign-in are unchanged. If `URNETWORK_API_KEY` is set at runtime it wins over the file. Revoking the key at ur.io ends this install's access.

**Script install.** Run the installer and paste the key at `auth code or API key (blank to skip):`; the input is hidden and the key is saved to `~/.urwebdash/api_key` (mode 0600):

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

To use a secret file and skip the prompt instead:

```bash
export URNETWORK_API_KEY_FILE=/etc/urwebdash/urnet_key
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

**Manual binary.** With a release archive or a local build (`./urwebdash`; if it is on your PATH, `urwebdash`), run `./urwebdash setup` and paste the key at the same prompt, or save it yourself owner-only and then run setup:

```bash
mkdir -p -m 700 ~/.urwebdash
touch ~/.urwebdash/api_key && chmod 600 ~/.urwebdash/api_key
$EDITOR ~/.urwebdash/api_key    # paste the key, save, quit
./urwebdash setup
```

With a secret file, set `URNETWORK_API_KEY_FILE` as above and run `./urwebdash setup`; for systemd services pass the file path to `setup --install-services` (see [System services](#system-services)). You can also set `URNETWORK_API_KEY` in the environment of `urwebdash setup` (without `--install-services`) or `docker`; it is validated and saved to the key file. Do not commit it or leave it in shell history.

**Docker.** Prefer a read-only secret file; the complete Compose and `docker run` examples are in [Docker](#docker). Put the key in a host file outside the project, make it readable by the container user, and point `URNETWORK_API_KEY_FILE` at `/run/secrets/urnet_key`:

```bash
sudo mkdir -p /etc/urwebdash
sudo touch /etc/urwebdash/urnet_key && sudo chmod 600 /etc/urwebdash/urnet_key
sudo nano /etc/urwebdash/urnet_key   # paste the key, save, quit
sudo chown 1000:1000 /etc/urwebdash/urnet_key && sudo chmod 0400 /etc/urwebdash/urnet_key
```

Mount that host file at `/run/secrets/urnet_key` read-only and set `URNETWORK_API_KEY_FILE=/run/secrets/urnet_key`. Avoid `URNETWORK_API_KEY` in the command line or `.env`: `docker inspect` exposes it until you remove the variable and re-create the container, and a backup of the data folder then holds a permanent key. If a container does start with `URNETWORK_API_KEY`, the entrypoint saves it to `/data/.urwebdash/api_key` (mode 0600), so the variable can be removed afterwards.

**Check it worked.** Setup prints `[setup] API key saved to <path>` (pasted or environment key) or `[setup] API key found in <path> (URNETWORK_API_KEY_FILE)`. The saved file is mode 0600 (`ls -l ~/.urwebdash/api_key`). Docker logs show `[entrypoint] using API key from /run/secrets/urnet_key` or `[entrypoint] API key saved to /data/.urwebdash/api_key`. The dashboard then opens and shows your network name.

**Switch or remove.** `urwebdash setup` keeps an existing key file and does not prompt again. To replace a key, first find where the current one comes from. If `URNETWORK_API_KEY` is set (environment, `.env`, Compose file or container), it wins over every key file, and the Docker entrypoint writes it over the saved key file at each start: put the new key there and re-create the container (outside Docker, restart both processes), or remove the variable before editing a file. Otherwise, if `URNETWORK_API_KEY_FILE` is set, edit the file it names; if not, write the new key into the saved key file. Then restart both processes. Before revoking the old key, check that no setting or file still holds it. Deleting the key file and running `urwebdash setup` again is not a reliable replacement: when a JWT token file already exists, setup skips the prompt. To go back to an auth code or JWT, delete the key file (`~/.urwebdash/api_key`, or `API_KEY_PATH`; in Docker `/data/.urwebdash/api_key`), remove `URNETWORK_API_KEY`, `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` and `PASSWORD_FILE` from the environment, unit or container, and restart. Keep the JWT token file (`JWT_PATH`, Docker `/data/jwt`): it is the credential the fallback uses. While the key file exists, `URNETWORK_AUTH_CODE` is ignored (in Docker a new code is not used at all), and a saved key wins over an existing JWT file. Revoke any key you stop using at https://ur.io/app/account/api-keys.

An API key gives full control of your URnetwork account, not only read access. It never expires, and a password reset does not stop it. Anyone who gets it can change your payout wallet, create more keys and sign-in methods, or delete the account. Create a separate key for this dashboard. If it leaks, remove it at ur.io, reset your password, and check your API keys, sign-in methods and payout wallet. Agent keys (keys with limits) do not work here.

While `URNETWORK_API_KEY` is set, it is visible in `docker inspect` (and to anyone who can read the process environment) until you remove the variable and re-create the container. A backup of the data folder now holds a permanent key, so keep backups private. Point `JWT_PATH` at an API key file only if no provider uses that file; the default `~/.urnetwork/jwt` is the provider's own session token.

Instead of putting the value in the environment, point `URNETWORK_API_KEY_FILE` at a file holding the key (for example a Docker secret at `/run/secrets/urnet_key`; see [Signing in from secret files](#signing-in-from-secret-files)). The key is read straight from that file and is never copied into the data folder, exported or logged.

**Common errors.**

| Message | Fix |
|---|---|
| `URNETWORK_API_KEY is not a valid API key (expected urn_ followed by 52 letters or digits)` (Docker: `[entrypoint] URNETWORK_API_KEY is not a valid API key`) | The value is not a full account key. Copy the whole `urn_...` key; no quotes or spaces. |
| `URNETWORK_API_KEY_FILE: read <path>: no such file or directory` (Docker: `[entrypoint] URNETWORK_API_KEY_FILE <path> is not a readable file.`) | The path is wrong or the user or container cannot read the file. Fix the path or permissions (the container user is uid/gid 1000 or `PUID`/`PGID`) and restart. |
| `URNETWORK_API_KEY_FILE: <path> does not hold a valid API key` (Docker: `API key in URNETWORK_API_KEY_FILE <path> is not a valid API key`) | The file holds something other than one `urn_...` key (a placeholder, extra text or an agent key). Put only the key in it. |
| `API key in <path> is not valid (expected urn_ followed by 52 letters or digits)` | The saved key file is damaged or wrong. Replace its contents with a valid key and restart. |
| `[entrypoint] URNETWORK_API_KEY wins over URNETWORK_API_KEY_FILE; <path> is ignored` | Both are set. Remove `URNETWORK_API_KEY` to use the file. |
| API errors after a while, or HTTP 401 or 403 | The key was revoked or disabled, or is an agent key. Check it still lists at https://ur.io/app/account/api-keys, create a new key, replace it and restart. |

### Signing in with username and password

Password sign-in uses two secret files: `USER_AUTH_FILE` holds your URnetwork account email or phone, and `PASSWORD_FILE` holds your account password. Set both or neither; one alone is a clear error. There is no plain password environment variable. Get the account details from your https://ur.io account. Use an API key instead when you can: a password is the most sensitive credential because it gives full account access and works on the https://ur.io website. Keep both files owner-only, and change your password at https://ur.io if either leaks.

**Script install.** Create the two files owner-only, outside the repository and Docker build context, then run the installer with both paths set:

```bash
umask 077
mkdir -p ~/.config/urwebdash-secrets
touch ~/.config/urwebdash-secrets/urnet_user && chmod 600 ~/.config/urwebdash-secrets/urnet_user
printf '%s\n' 'you@example.com' > ~/.config/urwebdash-secrets/urnet_user
touch ~/.config/urwebdash-secrets/urnet_password && chmod 600 ~/.config/urwebdash-secrets/urnet_password
$EDITOR ~/.config/urwebdash-secrets/urnet_password   # type the password, save, quit
export USER_AUTH_FILE="$HOME/.config/urwebdash-secrets/urnet_user"
export PASSWORD_FILE="$HOME/.config/urwebdash-secrets/urnet_password"
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

The user auth file is trimmed. In the password file one final newline (`\n` or `\r\n`) is removed and every other byte is kept, so leading or trailing spaces and tabs are part of the password.

**Manual binary.** Use the same two files and environment, then run `./urwebdash setup` (or `urwebdash setup` if the binary is on your PATH):

```bash
export USER_AUTH_FILE="$HOME/.config/urwebdash-secrets/urnet_user"
export PASSWORD_FILE="$HOME/.config/urwebdash-secrets/urnet_password"
./urwebdash setup
```

For systemd services, pass both paths: `sudo -E USER_AUTH_FILE="$HOME/.config/urwebdash-secrets/urnet_user" PASSWORD_FILE="$HOME/.config/urwebdash-secrets/urnet_password" ~/.local/bin/urwebdash setup --install-services` (or pass them without `-E`: `sudo USER_AUTH_FILE=... PASSWORD_FILE=... ...`). The units get only the paths, and the service user must be able to read the files.

**Docker.** Use the complete Compose file or `docker run` example in [Docker](#docker) with `USER_AUTH_FILE=/run/secrets/urnet_user` and `PASSWORD_FILE=/run/secrets/urnet_password`. Prepare the two host files outside the project:

```bash
sudo mkdir -p /etc/urwebdash
sudo touch /etc/urwebdash/urnet_user && sudo chmod 600 /etc/urwebdash/urnet_user
sudo touch /etc/urwebdash/urnet_password && sudo chmod 600 /etc/urwebdash/urnet_password
sudo nano /etc/urwebdash/urnet_user      # type the account email or phone, save, quit
sudo nano /etc/urwebdash/urnet_password  # type the password, save, quit
sudo chown 1000:1000 /etc/urwebdash/urnet_user /etc/urwebdash/urnet_password
sudo chmod 0400 /etc/urwebdash/urnet_user /etc/urwebdash/urnet_password
```

Mount them read-only at `/run/secrets/urnet_user` and `/run/secrets/urnet_password` (the Compose example uses `file:` secrets; plain Compose does not encrypt them). The dashboard signs in once and saves only the session token at `/data/.urwebdash/password_session_token` (mode 0600).

**Check it worked.** Setup prints `[setup] password sign-in configured from <user file> (USER_AUTH_FILE) and <password file> (PASSWORD_FILE)`. Docker logs show `[entrypoint] using password sign-in from USER_AUTH_FILE and PASSWORD_FILE`. On the first start the dashboard signs in and saves only the session token to `~/.urwebdash/password_session_token` (mode 0600; Docker `/data/.urwebdash/password_session_token`); `ls -l` shows `-rw-------`. It never stores the password or user name. The dashboard then opens and shows your network name. If the sign-in fails, the process prints `FATAL: <reason>` and exits; see the errors below.

**Switch or remove.** Remove `USER_AUTH_FILE` and `PASSWORD_FILE` from the environment, systemd unit or container (both together), delete the saved session files `~/.urwebdash/password_session_token` and `~/.urwebdash/password_session_account` (Docker `/data/.urwebdash/...`), and restart. To clear a failed-sign-in wait or rejection, delete `~/.urwebdash/password_signin.json`. Modifying either secret file also allows a fresh try and invalidates the saved token. Deleting the token file does not end the session at ur.io: sign out sessions or change the password there. Delete your two secret files yourself; uninstall never removes them. To switch to an API key, set it as above and remove the password variables.

**Common errors.**

| Message | Fix |
|---|---|
| `USER_AUTH_FILE and PASSWORD_FILE must both be set, or neither` (Docker: `[entrypoint] ...` same text) | Set both variables or remove both. One alone is always an error, even with an API key set. |
| `USER_AUTH_FILE: read <path>: no such file or directory` or `USER_AUTH_FILE: <path> is empty` (same for `PASSWORD_FILE`; Docker: `[entrypoint] USER_AUTH_FILE <path> is not a readable non-empty file.`) | Fix the path, permissions or empty file. The service user or container user must be able to read both files. |
| `sign-in refused: invalid user or password` or `sign-in refused: invalid user auth` | Wrong account email or phone, or wrong password. Fix the secret files and restart. Sign-in is not retried while the secret files are unchanged; change a file or remove `~/.urwebdash/password_signin.json` after fixing the account. |
| `sign-in requires a verification code for this account; verify the address, then retry, or use an API key instead` | Verify the email or phone at https://ur.io, then remove `~/.urwebdash/password_signin.json` or change a secret file and restart. |
| `sign-in refused: the account is at its session limit (Account → Sessions); sign out old sessions, or use an API key` | Sign out old sessions in Account → Sessions at https://ur.io, then retry. |
| `sign-in rate limited; retry in N minutes` or `password sign-in is waiting ... before the next attempt after a failed sign-in` | Wait for the saved wait to end, or fix the cause and remove `~/.urwebdash/password_signin.json`; restart to retry at once. |
| `sign-in failed: HTTP <n>` or `sign-in request failed: ...` | The coordinator could not be reached or returned an error; retry later. |

### Signing in with an auth code (unchanged)

Auth code sign-in is unchanged: the same one-time code from https://ur.io, the same exchange on first start and the same saved session token. The other two methods are additions; when one of them is set, it wins over a saved auth-code token.

**Script install.** Run the installer and paste the code at `auth code or API key (blank to skip):`; the input is hidden. Setup exchanges the code once and saves the session token to `~/.urnetwork/jwt` (mode 0600; `JWT_PATH` overrides):

```bash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/install.sh | bash
```

`urwebdash setup` also accepts `URNETWORK_AUTH_CODE` in its environment. Paste at the prompt when you can, so the code does not stay in shell history.

**Manual binary.** Run `./urwebdash setup` (or `urwebdash setup` if the binary is on your PATH) and paste the code at the prompt:

```bash
./urwebdash setup
```

For systemd services, run `./urwebdash setup` first, then `sudo ~/.local/bin/urwebdash setup --install-services` (use the full path; sudo does not see `~/.local/bin`). The services use the service user's `~/.urnetwork/jwt`; `--install-services` does not write `JWT_PATH` into the units.

**Docker.** Pass the code once; it is exchanged on first start and saved to `/data/jwt`, then removable from the container settings:

```bash
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -e URNETWORK_AUTH_CODE='AUTH_CODE_HERE' \
  ghcr.io/full-bars/urwebdash
```

Replace `AUTH_CODE_HERE` with a real code from https://ur.io (keep the single quotes). With Compose, set `URNETWORK_AUTH_CODE` in `.env`. Instead of a code, you can mount `~/.urnetwork/jwt:/host-jwt:ro`; it is copied into `/data/jwt` once and the host copy is never written.

**Check it worked.** Setup prints `[setup] session token saved to <path>`. If the token file already exists, setup prints `[setup] token found at <path>` and skips the prompt. Docker logs show `[entrypoint] exchanging URNETWORK_AUTH_CODE for a session token...` then `[entrypoint] session token saved to /data/jwt` (or `[entrypoint] using existing JWT at /data/jwt`). The token file is mode 0600. The dashboard then opens and shows your network name.

**Switch or remove.** A saved API key or the password secret files win over a saved auth-code token. To switch to one of them, set it as described above and restart. To use a new auth code when a token already exists, remove the token file first (Docker: `docker exec urwebdash rm -f /data/jwt`, then recreate the container with the new code); for a binary install delete the file at `JWT_PATH`. The default `JWT_PATH` is the provider's own `~/.urnetwork/jwt`; deleting it removes the provider's session too, so point `JWT_PATH` at a dashboard-only file before using a separate auth-code token. To stop using an auth-code sign-in, remove `URNETWORK_AUTH_CODE` from the container or `.env` and delete the saved token file.

**Common errors.**

| Message | Fix |
|---|---|
| `URNETWORK_AUTH_CODE contains unexpected characters` (Docker) | The code has characters other than letters, digits, `.`, `_`, `=`, `+` or `-`. Copy it again from https://ur.io. |
| `auth code rejected` or `auth code <server message>` (Docker: `[entrypoint] auth code rejected by the API`) | The code expired or was already used. Get a new code at https://ur.io and start again. |
| `code-login request failed: ...` (Docker: `[entrypoint] auth code exchange failed`) | The coordinator could not be reached; check the network and retry. |
| A new code is ignored; setup prints `[setup] token found at <path>` or Docker prints `[entrypoint] using existing JWT at /data/jwt` | A saved token already exists. Remove it first (see Switch or remove), then start with the new code. |
| `read jwt: open <path>: no such file or directory` | No token at `~/.urnetwork/jwt`. Run the installer or setup with an auth code, or copy a token from your provider machine. |
| API errors after a while | The session token expired or was rotated. Get a fresh auth code or token and restart, or switch to an API key. |


### Signing in from secret files

Docker Swarm secrets, Compose `secrets:`, Kubernetes secret mounts and systemd credentials keep the credential in a file. Point the dashboard at the files instead of putting values in the environment:

```bash
export URNETWORK_API_KEY_FILE=/run/secrets/urnet_key
```

The order when several are set is in [Ways to sign in](#ways-to-sign-in).

When it is the selected source, a set secret-file variable is never ignored: a missing, unreadable or wrong file is a clear error, with no fallback to another credential. Only the selected source has to load; a higher-priority credential wins and lower-priority files are not read (in Docker the entrypoint warns when `URNETWORK_API_KEY` wins over `URNETWORK_API_KEY_FILE`). The password pair check always applies: `USER_AUTH_FILE` or `PASSWORD_FILE` set alone is an error even when an API key is set. `setup --install-services` is stricter: its check also reads `USER_AUTH_FILE` and `PASSWORD_FILE` when they are set, even if an API key wins, so unset any credential variable you are not using before you run it (`sudo -E` passes them along). Keep the secret files outside the repository and Docker build context; `.gitignore` and `.dockerignore` also exclude the documented names `urnet_key`, `urnet_user` and `urnet_password` as a safety net. Surrounding whitespace in the API key and user auth files is trimmed and the API key shape is checked. The password file is different: one final line ending (`\n` or `\r\n`) is removed and every other byte is kept, so leading or trailing spaces and tabs are part of the password. The API key read from `URNETWORK_API_KEY_FILE` is used in place: it is never copied into the data folder, exported into the environment of any process, or logged. `urwebdash setup` reports the file and does not prompt or copy it, `setup --install-services` writes the three file-path variables into the units (paths only) and the service user must be able to read the files, and `uninstall` never deletes the secret files you provided.

Password sign-in uses two files: `USER_AUTH_FILE` holds the account email or phone, and `PASSWORD_FILE` holds the password. Set both or neither; one alone is a clear error. The dashboard signs in once through `POST /auth/login-with-password`, stores only the returned session token owner-only at `~/.urwebdash/password_session_token` (mode 0600; Docker `/data/.urwebdash/password_session_token`), never the password or user name, and never writes it to `JWT_PATH` or `API_KEY_PATH`. The token lives 30 days; the dashboard signs in again only when the token is refused or near expiry, with backoff, never in a loop, and a saved token is bound to a digest of the two secret files so changing the account invalidates it. The failure wait is saved in `~/.urwebdash/password_signin.json` so restarts honor it. There is no plain password environment variable. If the account still needs verification (a code is sent to the email or phone) or the credentials are rejected, the sign-in fails with a clear error and is not retried while the secret files stay unchanged, so restarts do not send more codes or risk locking the account; after verifying the address, remove `~/.urwebdash/password_signin.json` to allow another try (or update a secret file); a running process honors that removal once the current wait ends, and restarting both services retries at once. An account at its active session limit fails with the server's session message.

A password is the most sensitive of the three credentials: it gives full account access and works on the https://ur.io website, so anyone with it can change the payout wallet, create keys and sign-in methods, or delete the account. An API key is the better choice: it can be revoked on its own at https://ur.io/app/account/api-keys without changing the password. Use a password file only when an API key is not an option, keep the files owner-only, and change the password at https://ur.io if one leaks.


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

One container runs everything: polling in the background, dashboard in the foreground.

```bash
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -e URNETWORK_AUTH_CODE='AUTH_CODE_HERE' \
  ghcr.io/full-bars/urwebdash
```

Replace `AUTH_CODE_HERE` with a real code from https://ur.io (keep the single quotes). Auth code sign-in is unchanged: the code is exchanged once on first start, then removable from the container config. Check `docker logs urwebdash`; it names the credential in use (for example `[entrypoint] session token saved to /data/jwt`, `[entrypoint] using API key from /run/secrets/urnet_key`, or `[entrypoint] using password sign-in from USER_AUTH_FILE and PASSWORD_FILE`), and the dashboard opens at http://127.0.0.1:3001.

For a long-lived account API key, prefer the read-only key-file example below with `URNETWORK_API_KEY_FILE`: the key stays in a host file, never in the command line or `.env`, and is never copied into the data volume. If a container does start with `URNETWORK_API_KEY` in its environment (for example from `urwebdash setup`), the entrypoint saves it owner-only to `/data/.urwebdash/api_key` (mode 0600), so the env var can be removed afterwards. While the variable is set it is visible in `docker inspect` until it is removed and the container is re-created; a backup of the data volume now holds a permanent key. The saved key wins over later auth codes or a host JWT: delete `/data/.urwebdash/api_key` to go back to `URNETWORK_AUTH_CODE` or `/host-jwt`, and revoke any key you no longer use at https://ur.io/app/account/api-keys. An API key gives full account control, never expires, and is not stopped by a password reset; see [Signing in with an API key](#signing-in-with-an-api-key).

The Discord webhook can be set in `.env` (`DISCORD_WEBHOOK_URL`) or configured later in the dashboard's 🔔 Webhook section — the URL is saved to `/data/.urwebdash/discord_webhook` and persists in the volume across container recreation. If both are set, the env var wins.

For Compose instead of plain `docker run`:

```bash
mkdir urwebdash && cd urwebdash
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/example.env -o .env
curl -fsSL https://raw.githubusercontent.com/full-bars/URWebDash/master/docker-compose.yml -o docker-compose.yml
$EDITOR .env   # every line optional and commented
docker compose up -d
```

Auth options in Compose (pick one):

1. Use a read-only key file with `URNETWORK_API_KEY_FILE` (recommended for Docker secrets; see the example below). The key is used in place and never copied into the data volume.
2. Set `URNETWORK_AUTH_CODE` in `.env`.
3. Uncomment the `~/.urnetwork/jwt:/host-jwt:ro` mount. The file is copied into the volume once; the host copy is never written.
4. Use the password secret files below.

Avoid `URNETWORK_API_KEY` on the command line or in `.env`: a shell history or file then holds a permanent account key. If a container already saved a key, delete `/data/.urwebdash/api_key` to switch to another option.

With plain Compose (not Swarm) a `file:` secret is only a mounted host file at `/run/secrets/...` that is **not encrypted**: anyone who can read the host file or inspect the container mount can read the key. Only Swarm encrypts secrets: its control plane stores them encrypted and delivers them to tasks over TLS. Compose ignores `uid`, `gid` and `mode` for file secrets, so the container user must be able to read the file: the image runs as uid/gid 1000 (or `PUID`/`PGID`), so `chown 1000:1000 urnet_key && chmod 0400 urnet_key`, or set `PUID`/`PGID` to the file owner. Keep the file outside the project directory. An unreadable file stops the container with a clear error.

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
    file: /etc/urwebdash/urnet_key   # outside the project; chown 1000:1000; not encrypted with plain Compose
```

With plain `docker run`, bind-mount the key file read-only (also an unencrypted mounted host file; only Swarm encrypts secrets). Forward the variable by name so its value is not repeated in the command line:

```bash
chown 1000:1000 /path/on/host/urnet_key && chmod 0400 /path/on/host/urnet_key
export URNETWORK_API_KEY_FILE=/run/secrets/urnet_key
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -v /path/on/host/urnet_key:/run/secrets/urnet_key:ro \
  -e URNETWORK_API_KEY_FILE \
  ghcr.io/full-bars/urwebdash
```

Password sign-in in Docker uses two more secret files, set together or not at all: `USER_AUTH_FILE` (the account email or phone) and `PASSWORD_FILE` (the password). The dashboard signs in and saves only the session token at `/data/.urwebdash/password_session_token` (mode 0600). A password is the most sensitive credential because it gives full account access and works on the website; an API key is the better choice.

To use password sign-in in Compose instead, replace the whole service and top-level secret sections of the preceding example with this complete file:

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

With plain `docker run`, bind-mount both files read-only and forward their variables by name:

```bash
export USER_AUTH_FILE=/run/secrets/urnet_user
export PASSWORD_FILE=/run/secrets/urnet_password
docker run -d --name urwebdash \
  -p 127.0.0.1:3001:3001 \
  -v urwebdash-data:/data \
  -v /path/on/host/urnet_user:/run/secrets/urnet_user:ro \
  -v /path/on/host/urnet_password:/run/secrets/urnet_password:ro \
  -e USER_AUTH_FILE \
  -e PASSWORD_FILE \
  ghcr.io/full-bars/urwebdash
```

Dashboard data lives in the `urwebdash-data` volume (or `./data` with Compose); back it up together with `.env`, neither alone is complete. Secret files named by `URNETWORK_API_KEY_FILE`, `USER_AUTH_FILE` or `PASSWORD_FILE` live outside the volume: back them up securely too, or provide replacement credential files before restoring the container.

Port binding controls exposure (`0.0.0.0` inside the container is normal):

| Mapping | Reachable from |
|---|---|
| `127.0.0.1:3001:3001` *(default)* | this machine only |
| `192.168.0.100:3001:3001` | devices on your LAN only |
| `100.x.y.z:3001:3001` | your tailnet only |
| `3001:3001` | all interfaces, public too if the host has a public IP or port-forward |

Docker uninstall: `docker rm -f urwebdash`, add `-v urwebdash-data` to also drop the data.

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
| `URWEBDASH_HOME` | `~/.urwebdash` | Directory for dashboard-owned state: webhook URL, spike threshold, webhook style, timezone and the payout dedup store. `STATS_DB` overrides the database path inside it |
| `STATS_DB` | `~/.urwebdash/wallet_stats.db` | SQLite database path |
| `DISCORD_WEBHOOK_URL` | *(unset)* | Webhook for alerts, or `~/.urwebdash/discord_webhook` file (Docker: `/data/.urwebdash/discord_webhook`). Get one: Server Settings -> Integrations -> Webhooks. Also configurable in the dashboard under 🔔 Webhook; the env var wins if both are set |
| `SPIKE_THRESHOLD` | `1GB` | Traffic delta per poll window (`STATS_INTERVAL`, one hour by default) that triggers an alert. An interval of another length is scaled to one window before it is compared. Accepts `500M`, `0.5G`, `1.5GB`, plain bytes |
| `WEBHOOK_STYLE` | `embed` | Webhook notification layout (`embed`, `hero-card`, `ascii-table`, `plain-lines`, `bullets`, `local-clock`, `story`, `quote`, `ansi`, `box-table`). Saved choice in `~/.urwebdash/webhook_style` wins only when this is unset |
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
| Served per week | One bar per week for the whole history. Weeks before the switch come from the old counter and later weeks from the server |
| Transfer rate | Bytes per second for each measured interval |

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
| `GET /api/served` | Newest sample, up to 15 days of intervals (subject to a 5,000-sample cap), the total, the weekly series, the closed epoch that is not finalized yet (`pending`) and older epochs the coordinator never listed (`unlisted`, last running figure each) |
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
