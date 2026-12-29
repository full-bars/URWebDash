# v0.0.41

This release redraws the served bytes graphs and keeps a longer history.

### Dashboard

- The daily graph shows each day against a typical day.
- The weekly graph shows one bucket per week, with its dates, amount and epoch.
- The speed graph names the usual, fastest, slowest and latest readings.
- A race graph compares this week with earlier weeks. The traffic records sit beside it and cover all saved history.
- The day-and-hour view shows one clock per day.
- Click **Classic** on a graph to see the earlier view. The browser saves your choice.
- The daily history row and calendar use larger text.

### History

- The interval views reach back up to one year. Before, the limit was 15 days.
- Readings older than 15 days are thinned to one per half hour.
- A span of more than 36 hours between readings is spread across its days and marked as an estimate.

### Upgrade notes

- No settings or data changes are needed.

# v0.0.40

This release adds a payout `@here` switch for Discord and a notice when no webhook is saved. It also fixes traffic gap fill, the epoch card and a layout overflow.

### Webhook

- **Payout @here (new).** Open the Webhook page and tick the payout `@here` box to tag `@here` on new and completed payout alerts. It is off by default. The Send test alert button follows the switch.
- Traffic spike alerts never tag `@here`.
- If no webhook is saved, the Webhook page now says that alerts are off.

### Dashboard

- Missing traffic hours are filled as estimates for gaps up to 24 hours. Estimated hours are marked in every view.
- A gap longer than three poll windows no longer sends a traffic spike alert.
- The weekly rollover tail uses the closed epoch's total. Its hours are marked as estimates.
- The Per day arrows no longer move when Latest appears.
- An epoch whose finalize block equals its commit deadline now shows on the Bittensor card. Before, the poll was rejected.
- The Bittensor bar no longer makes the page overflow at 100 percent.

### Upgrade notes

- No settings or data changes are needed.
- To tag `@here` on payout alerts, tick the box on the Webhook page, or set `WEBHOOK_PAYOUT_HERE=1`. The box is off until you tick it.

# v0.0.39

This release adds daily history and two new ways to sign in to URWebDash:

- An account API key.
- Your account email or phone, with your password.

Auth code sign-in does not change.

> [!IMPORTANT]
> **Protect your API key. It gives full access to your account.**
> You cannot limit this key to read only. Agent keys do not work here.
> A person with the key can change your payout wallet, add sign-in methods or delete your account.
> The key does not expire. A password reset does not stop it.
>
> - Make a separate key for this dashboard only.
> - Keep the key in a file that only you can read. Do not put it in commands, `.env` files or chats.
> - If the key leaks, revoke it at once at https://ur.io/app/account/api-keys. Then check and secure your payout wallet and sign-in methods.
>
> I'd like to see limited keys that work here, and plan to raise it.

### Sign-in

#### API key (new)

1. Create a key at https://ur.io/app/account/api-keys.
2. Run `urwebdash setup`.
3. Paste the key when setup asks for an auth code or API key.

As an alternative, set `URNETWORK_API_KEY_FILE` to a read-only Docker or systemd secret file.

- A pasted key is saved to `~/.urwebdash/api_key` (Docker: `/data/.urwebdash/api_key`). Only you can read the file.
- A secret file is read where it is. The dashboard does not copy it.
- The dashboard does not print the key or put it in a URL.

#### Username and password (new)

- Set `USER_AUTH_FILE` to a file that contains your account email or phone.
- Set `PASSWORD_FILE` to a file that contains your password.

The dashboard signs in once and saves only the session token. The token is in `~/.urwebdash/password_session_token` (Docker: `/data/.urwebdash/password_session_token`). You cannot put the password in an environment variable.

#### Auth code (no change)

1. Get a one-time code at https://ur.io.
2. Run the installer or `urwebdash setup`.
3. Paste the code.

The session token is saved to `~/.urnetwork/jwt` (`JWT_PATH`; Docker: `/data/jwt`).

#### Which sign-in wins

If you set more than one, the dashboard uses the first one in this list:

1. `URNETWORK_API_KEY`
2. `URNETWORK_API_KEY_FILE`
3. `USER_AUTH_FILE` with `PASSWORD_FILE`
4. The saved key file
5. The saved token file

`URNETWORK_AUTH_CODE` is used only by setup or Docker, when nothing higher is set.

#### Secret files

- Only the selected source has to load. A higher source wins, and the dashboard does not read the lower files. Docker warns when `URNETWORK_API_KEY` wins over `URNETWORK_API_KEY_FILE`.
- A missing or wrong file for the selected source is an error. The dashboard does not try a different sign-in.
- `USER_AUTH_FILE` or `PASSWORD_FILE` set alone is always an error, even with an API key set.
- `setup --install-services` also reads both password files when they are set. Before you run it, unset the variables that you do not use. `sudo -E` keeps them.
- Keep secret files outside the repository and the Docker build context. Plain Compose does not encrypt them.

#### Password safety

A password gives full account access, also on the https://ur.io website. Use an API key if you can. If the password leaks, change it at ur.io.

#### Services and uninstall

- `urwebdash setup --install-services` writes only the secret file paths into the services. It checks the sign-in before it restarts them.
- Do not keep these files in `/tmp` or `/var/tmp`. The services cannot see those folders.
- `uninstall.sh` asks before it deletes the saved key and session token. It never deletes your secret files.
- After you uninstall, revoke the key or end the session at ur.io.

### Using it with Docker

#### API key with Docker Compose

1. Make a folder and an empty key file:

```
umask 077
mkdir -p ~/urwebdash && cd ~/urwebdash
touch urnet_key && chmod 600 urnet_key
```

2. Open the file. Paste your API key and save:

```
nano urnet_key
```

3. Give the container access to the file:

```
sudo chown 1000:1000 urnet_key && sudo chmod 400 urnet_key
```

4. In the same folder, create `docker-compose.yml`:

```yaml
services:
  urwebdash:
    image: ghcr.io/full-bars/urwebdash
    restart: unless-stopped
    ports:
      - "127.0.0.1:3001:3001"
    volumes:
      - ./data:/data
    secrets:
      - urnet_key
    environment:
      - URNETWORK_API_KEY_FILE=/run/secrets/urnet_key

secrets:
  urnet_key:
    file: ./urnet_key
```

5. Start the dashboard:

```
docker compose up -d
```

To change the key later, run `sudo nano urnet_key`. Then run `docker compose restart`.

#### API key with docker run

1. Do steps 1 to 3 above.
2. Start the dashboard:

```
cd ~/urwebdash
docker run -d --name urwebdash --restart unless-stopped \
  -p 127.0.0.1:3001:3001 \
  -v "$PWD/data:/data" \
  -v "$PWD/urnet_key:/run/secrets/urnet_key:ro" \
  -e URNETWORK_API_KEY_FILE=/run/secrets/urnet_key \
  ghcr.io/full-bars/urwebdash
```

#### Username and password with Docker Compose

1. Make a folder and two empty files:

```
umask 077
mkdir -p ~/urwebdash && cd ~/urwebdash
touch urnet_user urnet_password && chmod 600 urnet_user urnet_password
```

2. Type your email or phone in the first file. Type your password in the second file:

```
nano urnet_user
nano urnet_password
```

3. Give the container access to the files:

```
sudo chown 1000:1000 urnet_user urnet_password && sudo chmod 400 urnet_user urnet_password
```

4. Create the `docker-compose.yml` file from the API key steps.
5. In that file, replace the `secrets` and `environment` parts with these:

```yaml
    secrets:
      - urnet_user
      - urnet_password
    environment:
      - USER_AUTH_FILE=/run/secrets/urnet_user
      - PASSWORD_FILE=/run/secrets/urnet_password

secrets:
  urnet_user:
    file: ./urnet_user
  urnet_password:
    file: ./urnet_password
```

6. Start the dashboard:

```
docker compose up -d
```

To change your email or password later, run `sudo nano urnet_user` or `sudo nano urnet_password`. Then run `docker compose restart`.

### Dashboard

- **Daily history (new).** The Data Stats page shows recent days and a 7-day total. A Daily history calendar shows older days.
- The dashboard no longer gets the old paid and unpaid counters. They stopped changing when USDC payouts ended. Your saved history stays.

### Upgrade notes

- If you use an auth code or JWT, you do not have to change anything.
- To change to an API key or password sign-in, follow the README. A saved API key or a password pair wins over an auth code token.
- To go back to the auth code token, clear the higher-priority sources, including the saved dashboard key file, and restart; keep the token file.
- A container or data folder with a saved API key holds a permanent account key. Keep backups and the folder private.
- `docker inspect` shows `URNETWORK_API_KEY` until you remove it and make the container again. Use `URNETWORK_API_KEY_FILE` instead.

# v0.0.38

This release fixes payout figures, alerts, page refresh and setup problems that a code review found.

- A canceled payment shows as Canceled and no longer counts as pending money. An unknown amount shows a dash, not $0.00.
- Payout alerts are now sent on their own. Each alert is tried up to five times. The first payment of a new account is announced.
- The Webhook page has one threshold box. Choosing a message style only previews it until you press "Use this style".
- A stalled or failed read no longer freezes the dashboard or passes old payout figures as current.
- A manual start stops both processes when one of them exits.
- Installed services start at boot and run the binary that installed them. A reinstall restarts them. The installer removes its temporary files.
- The dashboard recovers from more failures on its own. It picks up a renewed session token, retries failed polls sooner, restarts a stopped poller in Docker, and opens within 10 seconds when the upstream services hang.

### Upgrade notes

- Payout alerts come from the poller (`urwebdash run`). If you run only the dashboard, you get no payout alerts.
- The first start of this version takes the current payouts as known. Only later payouts send an alert.

# v0.0.37

This release makes the Pool column show the full funding of each epoch. It reads the figure from the settlement vault, so it no longer depends on a hand-kept file.

- Epoch 10 shows 5,274.51 alpha. Version 0.0.36 showed only "Scheduled +4,442.89", because the captured 831.62 alpha was not in its file.
- A line "includes X" shows the part of the total that the operator added.
- All vault reads of one poll use the same block. A backup RPC node that is behind cannot change a figure.
- The funding reads stop after 15 seconds, so they cannot hold back a root alert.
- With the logs unavailable, an epoch with deferred emission is not reported as a missed root.

### Upgrade notes

- No settings or data changes are needed.

# v0.0.36

This release adds a Leaderboard page and a UID badge for head-tier networks. It also adds pending payout cards and keeps epochs that the coordinator does not list in the Payout Report.

- The Leaderboard page has three tabs: Protocol, Points and Data. It follows the mobile app's layout and colors. Each tab loads when you open it.
- Protocol shows your standing: position, projected, margin to the Top 200 line, trend and a 90-day rank chart. It lists networks by projected score with the Top 200 line between the last head seat and the next.
- A Head tier status card lists what the server reports about your network: top 200 or not, estimated rank and score, whether the validator can measure it, eligibility, binding and the settlement epoch.
- Points lists points, blocks and streak. A name appears only when the network opted in. Data lists public earners in GB and TB.
- A `UID <n>` badge shows after the network name when the server reports the network as bound and in the head tier. Hide balances masks your rank and score, not the badge. Private names never leave the server, and the dashboard token never reaches the browser.
- The Payout Report has a Pool column. It shows the pool-wide funds added to each epoch. Hide balances does not mask it. Unknown figures show a dash. An addition that is announced but not confirmed shows as Scheduled.
- Data Stats and Payout Report show the combined pending SN25 alpha while the amount is positive. The cards show its value in your selected currency when a price is available. Hide balances masks both amounts. The cards disappear if the data is unreadable or more than 30 minutes old.
- The Payout Report table now fits the page width. Headers and the Root column wrap, so the sideways scrollbar is gone on a normal desktop window.
- The SN25 alpha symbol is now the Hebrew aleph (א). Labels still say alpha.
- Legacy Payouts is now the last item in the sidebar.
- The finalizing epoch's row in the Payout Report shows the combined pending alpha in yellow. It covers all unpaid epochs and is not split by epoch.
- The Payout Report keeps a row for an epoch that the coordinator does not list on its own. This happens when an epoch misses its root and is paid with a later root. The row shows the traffic the server last reported for that epoch, dashes for points, share and alpha, and "awaiting payout", and a note under the table says which root pays it.

### Upgrade notes

- The pending cards and the Leaderboard use the existing URnetwork session. No separate setting is needed. A token that the coordinator does not accept as a network leaves the personal parts of the page empty. Follow the install or update instructions above for your installation.

# v0.0.35

This release makes the Served bytes table easier to read. Rows do not all cover the same length of time, and now you can see that.

### Served bytes

- Each row shows how long it covers and how many GB per hour it served, so rows of different lengths can be compared.
- A row longer than 90 minutes is dimmed and marked. Its numbers are an average over the whole window.
- The small graphs leave long rows out.

### Menu

- A "new" badge now hides itself 14 days after its page was added. The old badge on Bittensor Stats is gone.

### Upgrade notes

- No data migration is needed.

# v0.0.34

This release adds a warning for missed payout roots, your network reliability graphs, and two pages that show the URnetwork notices and outages.

### Missed payout roots

- The dashboard now watches for the SN25 payout root of each epoch. A banner turns amber when little time is left and red when a root is missed. Grey means the dashboard could not read the chain.
- The Payout Report has a new Root column, also in the CSV and JSON downloads.
- If you set a Discord webhook, you get a warning, a missed alert and a recovered alert.
- To use your own chain endpoints, set `ROOTWATCH_RPC`.

### Reliability

- The Data Stats page shows the reliability graph of the URnetwork manager: reliability weight, weighted clients and total clients.
- A second graph shows the history that your dashboard saved, up to 90 days. The history starts with the data of the latest window and grows from there. Missing data shows as a gap.

### Mainnet Notices and Outages

- Two new pages show ur.xyz/mainnet and ur.io/outages as they look on the web.
- The pages run in a sandbox and cannot read your dashboard.
- When a site is not reachable, the dashboard shows the last copy and says that it is old.

### Upgrade notes

- The first use of each new page needs a connection to the original site. The dashboard server makes that request.

# v0.0.33

This release makes the epoch position honest when the chain cannot be read, brings the 24 hour change back, and fills the five minute history a restart leaves behind.

### Bittensor stats

- The open epoch's position comes from a ladder of measurements: the live chain block, then the served-bytes block sample, then the end time of a previous epoch that actually settled. When none of them is available the card says the position is unknown and draws no progress, instead of showing 0 percent with a close date a week out.
- An epoch only counts as settled once its root has landed. A row that has an end time and no root is exactly the late-finalize case, so it anchors nothing and the card names it ("the previous epoch has not settled yet, its root has not been posted").
- Every theme honours the unknown state now, not just the URnetwork card: the legacy, console, editorial, orbit and timeline renderers print a dash, their bars stay at zero width, and the progress head light is hidden rather than parked at the start.
- The close date uses a block time measured from two served-bytes samples instead of a fixed twelve seconds, so it stops drifting as the chain's block time moves.

### Markets

- The 24 hour change is back. The chain reports a price and no supply, so the figure comes from the keyless pool document, which is already fetched every ten minutes for market cap and FDV. The card names that source rather than crediting the chain.
- A restart or an upgrade leaves a hole in the chain-sampled series. A startup pass now fills it from the chain's own past state: the pool price at a past block multiplied by the TAO/USD rate stored for that slot, both real observations. A slot with no stored TAO rate is left empty rather than filled at today's rate, and a backfilled row never overwrites a sampled one.

### Charts

- The compare readout put the cross-panel line into one narrow cell, so a long value wrapped into a tall block. It takes the whole row now.
- The strip under the live chart is labelled where it is read: it marks each recorded quote and has no scale.

### Upgrade notes

- The first start after the update fills up to 288 five-minute slots (24 hours) in the background, one chain read every 250 ms, and re-checks every ten minutes after that. It stops after three consecutive failures, which is what a pruned endpoint looks like.
- Market cap, FDV and the 24 hour change each keep their own timestamp and their own source, so one figure going stale never drags another with it.

# v0.0.32

This release fixes the epoch card showing 0 percent with the whole window left, and brings back the market cap that vanished when the chain quote became the primary price source.

### Bittensor stats

- The open epoch's head is now the block the live quote already reads. It was estimated from the previous epoch's end time, and the coordinator does not list an epoch until it settles, so with no row for epoch 7 the anchor fell back to now: 0.0 percent spent, the whole window left, and a close date a week out. With the live block the card reads the real position in the window. A quote older than five minutes is not used, and the estimate stays as the fallback.
- Market cap and FDV come back. The runtime API behind the quote reports a price and nothing about supply, so both figures disappeared. They are read from the keyless pool document every ten minutes and merged into the quote on every read, so a figure whose own refresh stopped disappears when it goes stale instead of sitting there forever.

### Upgrade notes

- No data migration. Both figures and the epoch head correct themselves on the next poll after the update.

# v0.0.31

This release makes the price history independent of API keys. The dashboard reads the SN25 pool price from the chain every few seconds for the live quote, and those reads are stored as candles now.

### Markets

- Each chain sample extends the open 5 minute candle: the open stays the first observation, the wick widens with every sample, the close follows the newest one. The row is marked provisional while its interval is open, and settled once the next interval starts.
- Closed 5 minute rows roll up into 1 hour, 4 hour and 1 day candles. A bucket whose samples cover less than 90 percent of its length is stored provisional rather than passed off as settled.
- A provisional candle is drawn hollow and dashed, with its own legend entry, so a bar that can still move never looks final.
- A quote served from the cache after a failed refresh is not stored: its age decides whether it is a sample of the interval that is open now.

### Known limitation

- The chain reports a price, not a traded amount, so these rows carry no volume. The volume lane still shows only what a candle source reported.

### Upgrade notes

- The archive gains a provisional column; existing rows default to settled and no data is rewritten.
- With `PRICE_RPC=off` nothing is sampled and the archive stays provider-only.

# v0.0.30

This release fills the 5 minute view. The keyed source that carries every interval can be asked for it now, and the request allowance no longer runs out before the live ranges are served.

### Markets

- bittensor.ai refuses any window that does not end on the hour, so a 5 minute gap asked as itself was refused every time and the view fell back to GeckoTerminal, which only reports the slots that traded. The request is padded to the hour around the gap and the answer is cut back to the window that was asked for.
- Each source has its own daily allowance, sized for every timeframe: bittensor.ai 48 requests a day and Taostats 12, both well under their published ceilings. The live ranges fill before the coarse backfill, so the daily and 4 hour windows can no longer spend the allowance the 5 minute view needs.
- A row stamped a fraction off the interval grid inside the last interval is kept for validation instead of vanishing in the cut, so a malformed answer is reported rather than recorded as a missing interval.

### Payout report

- The finalizing row is the closed epoch that is waiting to settle. It no longer shows the running epoch, which happened because the coordinator numbers the block epoch one ahead of the epoch its served figure belongs to.

### Upgrade notes

- No data migration is needed. Missing intervals fill on the next poll or page load.
- Both keyed price sources stay optional, and the allowances apply only when a key is installed.

# v0.0.29

This release fixes the Payout Report showing the running epoch as finalizing.

### Payout report

- The finalizing row is the closed epoch that is waiting to settle. The coordinator numbers the block epoch one ahead of the epoch its served figure belongs to, and the row was chosen by the block number, so the running epoch appeared as finalizing: epoch 8 (Nov 27 to Dec 4) instead of epoch 7 (Nov 20 to Nov 27). The row now follows the epoch the figure belongs to.

### Upgrade notes

- No data migration is needed. The row corrects itself on the next poll after the update.

# v0.0.28

This release rebuilds the Markets area around selectable views and graph styles, adds TAO/USD history and a Sources page, and makes the stored price archive respect its provider limits.

### Markets

- **Four views.** Close draws the price at each interval's end, Price Range draws the reported high and low, Move Tape gives each interval a tile with its move, close and volume, and Live Quotes follows the current quote. The range control, readout and CSV export work the same in every view.
- **Four styles.** Terminal draws candles with a volume lane and a price profile, Heatmap colors each interval by its open-to-close move, Pulse holds each recorded live quote flat until the next change, and Compare shows SN25 alpha and TAO/USD on a shared time axis with a price scale each. A style changes the drawing only: source labels, the hover and keyboard readout, and the real-data rules stay the same.
- **Source on every point.** Each interval, gap and quote names the source that answered it, and each gap names the sources already checked. Gaps stay visible and are not clickable.
- **Trade mix.** The panel counts buys and sells for each rolling pool window, from 5 minutes to 24 hours, with the buy share, unique traders and reported USD volume. A snapshot is stored about once a minute and drawn once two exist.

### TAO/USD

- The TAO/USD chart reads stored history for the same ranges as SN25, with the source named on every point and CSV export of the selected range.
- **Held quote.** When no fresh quote arrives, the last one is drawn as a held overlay with its age and the time it was read. The live tail and the overlay appear only in Live Quotes on the 1H window; wider ranges show stored history or an explicit empty state.
- Provisional CoinGecko closes are refreshed until they finalize, and an older observation never replaces a corrected close.

### Sources

- A Sources page lists the configured RPC endpoints and REST providers with the status and latency of their real requests: healthy, cooling down, rate limited, unavailable, or not checked yet. It reads stored state only and sends no probe request when the page opens.

### Price archive

- Gaps are filled per source and timeframe, and each source is asked only for the window it is missing.
- Each install counts its own requests and stays inside the published per-minute and daily limits. A spent limit hands the gap to the next source without a wait.
- A refused key keeps its block through later unrelated failures, and lifts with `BITTENSOR_AI_REFRESH=1` or `TAOSTATS_REFRESH=1`.
- A fill reports every local write failure it hit, not only the last one, and a refresh failure no longer hides an earlier gap write failure.

### Payout report

- Each epoch shows its reported alpha, and the value of that amount at the price recorded when the amount first appeared, with CSV and JSON export. A row is labelled finalized only when it is, and pending rows are bounded by the open epoch.

### Week comparison

- **Cumulative pace.** A third view draws the running total for this week and for the same matched hours last week. Hours missing from either week break both lines and add nothing.

### Upgrade notes

- No data migration is needed. Stored history is kept and the new figures appear on the next poll.
- Both keyed price sources remain optional and existing keys keep working. The TAO/USD history shares the Taostats per-minute counter with SN25.

# v0.0.27

This release keeps the Bittensor traffic figures current, shows the closed epoch before it settles, and reworks the week comparison.

### Bittensor traffic

- **Traffic card.** The Bittensor page now shows the latest reported total served bytes. The server reports this figure a few hours late. The old paid counter stopped moving when USDC payouts ended, so it no longer represents current traffic. The legacy archive stays under Legacy Payouts.
- **Finalizing epoch.** The finalized-epochs table includes a row for the epoch that has closed but not settled yet. It shows the last served-byte figure the server reported, with the time it was counted through and a note that it is provisional. The finalized row replaces it automatically.

### Week comparison

- **Daily pace bars.** The comparison draws paired bars per local weekday. Switch between served bytes and the difference against the same hours last week. Days where this week served less use the pink accent.
- **Server-week anchor.** The comparison starts at the server week, so no hour is lost at the week boundary in local timezones. Totals are labelled as matched figures, equal weeks read "even", and the boundary is named in browser-local time.

### Interface fixes

- The 12h clock choice now applies to all traffic graphs.
- A failed refresh shows a notice and keeps the last loaded data. "Last 24 hours" names its start and end, and the price strip shows when the cached quote was fetched.
- The Hero and Streaks dropdowns are gone. The hero uses the band layout and bright streaks.
- Failed webhook posts no longer print the webhook URL, epoch tables show the settlement model without a guessed status, and setup reports a failed save of the webhook or threshold.

### Upgrade notes

- No data migration is needed. Existing history is kept; new epoch and comparison figures appear on the next poll.

# v0.0.26

This release adds traffic pattern views, a traffic-scaled Bittensor hero, and an easier way to find and install dashboard updates.

### Traffic patterns

- **Traffic clock and heatmap.** Explore served traffic by local hour and by day and hour. Gaps stay visible; the views exclude intervals longer than three hours and spread each interval's bytes evenly across its duration.
- **Comparisons and records.** Compare matched periods from this week and last week, and see the fastest interval, busiest fully measured day, and best completed week. Views use up to 15 days of sampled intervals, subject to the 5,000-sample cap.

### Dashboard and updates

- **Bittensor hero.** Traffic-scaled streaks animate the hero. This release offered Soft and Bright styles; the style control was removed after v0.0.26. Reduced-motion preferences show a static frame.
- **Update notice.** A dismissible badge opens install-specific update instructions. It never installs an update by itself. Set `UPDATE_CHECK=off` to disable automatic release checks; on supported binary installs, `urwebdash update --check` still checks when run explicitly; Docker installs show container instructions instead.
- **Binary updates.** On supported binary installs, `urwebdash update --check` checks for a release; `urwebdash update` downloads the matching binary and verifies it against the release's `SHA256SUMS`. System service installs restart both services and attempt rollback if they fail to start. If sudo requires a password, run `sudo -v` before updating. Containers must pull and recreate the image instead.
- **Refresh fix.** Open dashboard tabs now replace their data on refresh, and report refresh errors once per failure streak.

### Upgrade notes

- Versions before this update command was introduced can be upgraded using the installer above. A release without `SHA256SUMS` also requires the installer.
- Checksums detect a damaged download; they do not protect against a compromised release. For a terminal-session install, stop the running process and run `urwebdash setup` after updating. See the README for Docker and Compose update instructions.

# v0.0.25

This release adds a small trend graph beside each rate, a clock format choice, and a phone layout.

### Features

- **Rate sparklines.** Each interval row shows a strip of block glyphs for the last 12 intervals ending at that row. All strips share one scale, so a high rate and a low rate look different.
- **Clock selector.** A Clock control in the top bar switches every time on the page between Auto, 12h and 24h. Auto keeps the format the page used before. The choice is saved in the browser. Discord alerts are unchanged.
- **Phone layout.** Under 600px wide the sidebar becomes a row of tabs and the content fills the screen. The Webhook page no longer scrolls sideways on phones from 320 to 375px wide.

# v0.0.24

The server stopped counting unpaid bytes when USDC provider payouts ended, so the paid and unpaid boxes no longer moved. This release shows the bytes the server now reports per epoch.

### Features

- **Served bytes.** Data Stats shows Total served, Served this week, Open epoch and Last 24 hours, with a Served per week chart over the whole history. The data comes from `/account/epochs` and `GET /api/served` returns it. The Bittensor Stats tab has the same panel.
- **Timezone.** Times follow the browser's timezone, and Discord alerts use it too.
- **Spike alert on served bytes.** It runs on the served-byte intervals, scaled to one poll window, in all nine styles. It skips block changes, server revisions and gaps longer than three poll windows.
- **Epoch dates.** Every epoch shows its date range.
- **Webhook tab.** The examples and the test message use the latest real interval, and the table-style previews use the alert text the server builds.

### Changed

- `STATS_INTERVAL` now defaults to `1h` (was `15m`), because the server reports served bytes about hourly. An explicit value still wins. Stored rows stay.
- The join between the old counter and the server's weeks uses the latest week where the two agree. A drop of a tenth of the old counter is the fallback.
- The page header says "Counted through" with the server's as-of time.

### Removed

- The Paid, Unpaid, Total Volume and 24h Change boxes, the daily change cards and the Paid, Unpaid and Transfer Rate charts. The stored rows stay in an archive section. The page no longer loads Chart.js from a CDN.
- The spike check on the paid plus unpaid counters. The served-byte alert replaces it.

### Fixed

- The spike alert no longer skips every interval when `STATS_INTERVAL` is longer than six hours.
- Total served no longer counts a week twice when a stale sample sits next to a finished epoch or next to the join point.

### Upgrade notes

- `SPIKE_THRESHOLD` now means GB per poll window. A value chosen for 15-minute windows is four times too small for hourly ones. Multiply it by 4, or set `STATS_INTERVAL=15m`.
- The served-byte figures need a server that reports `served_byte_count`, `current_epoch` and `current_block`. Against an older server the page says there are no samples yet.
- New tables and columns are added on start and nothing is removed, so the previous version still runs on an upgraded database.

# v0.0.23

### Fixed

- **Removed unused unclaimed-alpha card:** The legacy payouts page no longer shows a placeholder that never had data behind it; the Bittensor page keeps its own alpha card.
- **Renamed payouts section:** Now labelled "Legacy Payouts" so it is clear these are the archived USDC-on-Solana payments, not current earnings.

# v0.0.22

### Fixed

- **Removed remaining hardcoded dashboard snapshot values:** Cards now reflect live data.
- **Payout points:** The payout table shows the points earned for each payment.
- **Epoch alpha:** The epoch history in every theme shows each epoch's alpha once it is reported.
- **Payout total subtitle:** The payment count matches the Completed card.

# v0.0.21

### Features

- **Live block progression and dynamic theme updates:** Block progression (blocks done, remaining blocks, and epoch percentage) advances live on every 12-second chain block interval without requiring page refreshes.
- **Real-time dashboard poller (`/api/dash-data`):** Added a lightweight JSON endpoint returning live epoch progress, wallet balances, all-time points, alpha status, and traffic metrics. The frontend polls every 15 seconds to sync open tabs automatically.
- **Configurable webhook alert layouts:** Webhook format styles selected in the UI are now persisted to `~/.urwebdash/webhook_style` via `GET/POST /api/webhook-style`. Both live traffic spike alerts and sample test notifications format and deliver in the chosen layout.
- **Dynamic price trend percentage:** The percentage change badge on the Bittensor price chart recalculates dynamically based on the active timeframe (1H, 24H, 7D, 30D) rather than remaining fixed to the 24-hour quote.
- **Mexican Peso currency support (`MXN`):** Added `MXN` (`Mex$`) to the currency conversion dropdown, backed by live CoinGecko FX rate resolution.

### Fixed

- **Removed hardcoded data points snapshot:** Replaced the hardcoded data points and date range summary header with dynamic row counts, date ranges, and live polling timestamps.
- **Auto-scaling byte units (GB/TB):** Traffic cards, chart axes, tooltips, and labels now scale between GB and TB instead of hardcoding TB, so small amounts no longer show as `0.00 TB`.
- **Dynamic epoch subtitle:** Replaced the static header in the Bittensor section with live epoch and completion values.
- **Synchronized manual refresh:** The manual Refresh button now triggers coordinator epoch polling and dashboard sync alongside traffic stats.

# v0.0.20

### Features

- **Bittensor (SN25) section.** A fourth tab showing the live epoch and its block windows, the epoch history with a points-by-epoch chart, and the alpha price in five currencies.
- **Alpha price with conversion.** The coordinator carries no price, so the quote comes from the GeckoTerminal subnet pool for netuid 25, the same keyless feed ur.xyz resolves against. Conversion (USD, EUR, GBP, JPY, CNY) comes from CoinGecko's TAO quotes. Cached for a minute; a failed refresh keeps the last good quote and says how old it is instead of pretending it is fresh.
- **Epoch earnings recorded.** A new `epoch_stats` table keyed by epoch number, so an open epoch's partial points stay correctable, and one `sn_epoch_state` row for the live geometry. Hourly refresh; two endpoints, `GET /api/epochs` and `POST /api/refresh-epochs`.

### Fixed

- Alpha was rendered 1e9 times too large: the coordinator reports it in rao and it was treated as whole tokens. Scaling now happens once, at the storage boundary.
- A closed epoch could have its points overwritten by a later partial response. Closed epochs are now marked and frozen, including existing rows on upgrade.
- A failed price refresh reported a stale quote as fresh, because the cache reset its timestamp on failure. It now keeps two clocks and reports the true age of the quote and of the exchange rates separately.
- The price and epoch fetches held their locks across network calls, so a slow upstream queued every reader behind it, and a cold start against a dead upstream retried on every request.
- The settlement label ignored the coordinator's own version and could carry an arbitrary string into the page's HTML. Only `v1` or `v2` leaves the server now.
- The page froze its countdowns at load, hard-coded the epoch phase, and showed missing market data as confident zeros.
- A poll failure left no trace, so an empty page claimed it had never polled.

### Internal

- 107 tests before this release; the epoch and price paths add their own, including the rao conversion, the finalized freeze, a failed refresh keeping the real quote age, and the optional conversion path.

# v0.0.4

### Features

- **Last 7 Days Usage Strip** - Added a per-day usage card strip under the summary cards, computed client-side from existing byte-change deltas. Buckets use local calendar-day arithmetic so they stay aligned to midnight across DST transitions.
- **Estimated Pending Payouts** - Pending payments now show an estimated dollar amount instead of an em dash. The API already returns the gross booked amount for pending payments, so the estimate fills in the unknown wallet fee using the median gap between booked and settled amounts across the 10 most recent settled payments. Adds an "Estimated Pending" stat card; Total Earned now renders to 4 decimals to match.
- **Dynamic Network Name** - The sidebar network label is now decoded from the JWT via a new `/api/network` endpoint instead of showing a hardcoded placeholder.

### Fixes

- **Payout Notifications Survive Restarts** - Notification dedup state was tracked only in memory, so restarting the process re-announced every historical payout as new. The baseline is now persisted to `~/.urnetwork/payout_notified.json` (atomic writes, keyed by payment ID) and seeded silently on cold start. Also hardened against bad cold-start baselines — a transient empty fetch or empty store file no longer poisons the dedup state — and removed an unreachable dead branch left over from the completion-flip logic.
- **Payout "Last Updated" Timestamp** - The lazy cache-refresh path now populates `last_update` (previously only the explicit refresh path did), fixing a stuck "Last updated: —" on the Payout Statistics page.

### Internal

- **Weekly Strip Hardening** - Clamped negative deltas to 0, guarded against a missing wallet-entries global, and skip malformed timestamps in the new usage strip.
- **gofmt Cleanliness** - Restored formatting on `main.go` (whitespace/alignment only, no behavior change).

# v0.0.3

### UI

- **Sidebar Title** – "URnetwork Client Manager" → "URnetwork Fleet Data & Payouts"

### Fixes

- **1H Rate Chart** - Fixed downsampling bug where index-based sampling skipped 9/10 entries (~150min spacing), causing only 1 bar to appear. Rate data now uses all entries for accurate deltas.
- **Chart Glitch on Auto-Refresh** - Rate chart was destroying and recreating itself every 30 seconds, causing a visible flash. Now updates data in-place.
- **44h Change on Payout Page** - No longer goes negative on the payout tab.
- **Removed "Clear History"** - Removed the "Clear History" button and its API handler to prevent accidental data loss.

### Internal

- **CI Improvements** - Added `-race` detection, `gofmt` formatting check, and a wallet-stats response validation test

# v0.0.2

### Features

- **Payout Points per Payment** - Two columns in the payout table: total points earned and reliability points per payment
- **Discord Webhook Notifications** - Automatic alerts when a new payment arrives or a pending payment completes
- **Version + Uptime in Sidebar** - Footer shows build version and service uptime

### Fixes

- **24h Change on Wallet Stats** - Now displays actual data volume change over the last 24 hours
- **Format String Bug** - Fixed format string issue in payout display

### Internal

- **Resilient Polling** - Retries API fetch with backoff on missed poll windows
- **Database Cleanup** - Removed `.db` files from git tracking
- **Test Suite** - 22 tests covering API fetch, JWT, payout cache, import, and refresh handlers
- **CI Pipeline** - `go vet` and `go test` on every PR/push to master

# v0.0.1

- **Fix:** Auto-refresh no longer resets transfer rate time window (uses `rateWindow` instead of hardcoded `'1h'`)
- **Perf (backend):** Payout cache uses double-check RLock — HTTP fetch no longer blocks readers for 15s
- **Perf (backend):** Shared `http.Client` and cached JWT token
- **Perf (backend):** DB connection pool tuning (max open/idle/conn lifetime)
- **Perf (frontend):** Paid/unpaid charts use `Chart.update()` instead of destroy+create
- **Perf (frontend):** Payouts lazy-loaded only when payout tab is active
- **Accuracy:** Rate data computed from raw entries (2K cap) instead of downsampled chartSlice
