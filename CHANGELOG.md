# Changelog

All notable changes. Format loosely follows Keep a Changelog.

## Unreleased

## v0.0.41 - 2027-01-02

### Added

- New graphs on the served bytes panel: daily bars against a typical day, one bucket per week with the amount and epoch, a labelled speed pulse, a race between this week and earlier weeks, one small clock per day, and lifetime tree rings with a climb chart.
- A New / Classic switch keeps the earlier view of each replaced graph. The choice is saved in the browser.

### Changed

- The transfer rate ALL view and the other interval views reach back up to one year instead of 15 days. Readings older than 15 days are thinned to one per half hour.
- The daily history row and calendar use larger text.
- A span of more than 36 hours between readings is spread across its days in the new daily bars and marked as an estimate.

## v0.0.40 - 2026-12-28

### Added

- The Webhook page has a switch that tags `@here` on new and completed payout alerts (`GET`/`POST /api/webhook-payout-here`, `WEBHOOK_PAYOUT_HERE`). It is off by default and saved in `~/.urwebdash/webhook_payout_here`. Discord reads a mention from the message text, so payout alerts put the tag in content with `allowed_mentions` allowing everyone. Traffic spike alerts and every other message carry an empty `allowed_mentions` parse list and cannot ping. The Send test alert button and `urwebdash testwebhook` follow the switch.
- The Webhook page shows a notice when no webhook is saved. It says that alerts are off and no Discord notifications are sent. The notice hides while a webhook is saved, and when the saved state cannot be read.

### Fixed

- The weekly rollover tail is filled from the closed epoch's figure. Filled hours are marked estimated in every view, and the closed epoch's exact total is shown as a bounded average.
- A gap of up to 24 hours between served readings is filled as estimates and marked in every view. A gap longer than three poll windows no longer sends a traffic spike alert.
- The week comparison takes the longer estimate for each hour, so two estimates for the same hour are not added. The lookahead includes the next epoch's closing row for older saved rows.
- The Per day arrows stay in place when Latest appears, so a second click no longer jumps back to the newest week.
- An epoch whose finalize block equals its commit deadline is accepted. Before, every poll with that epoch was rejected. A poll with unusable epoch geometry keeps the saved history and served samples.
- The phase durations on the Bittensor epoch card come from the epoch data. The card says when finalize and the commit deadline land together.
- The Bittensor bar no longer overflows the page at 100 percent. The pulse at the bar's edge is clipped, and the root status pills wrap.

## v0.0.39 - 2026-12-26

### Added

- Data Stats shows recent days with a 7-day total, and a Daily history calendar for earlier months (`GET /api/served/days`).
- Sign in with a long-lived URnetwork account API key from https://ur.io/app/account/api-keys instead of an auth code. `urwebdash setup` accepts a pasted key or `URNETWORK_API_KEY`, and the Docker entrypoint saves `URNETWORK_API_KEY` owner-only to the dashboard's own `API_KEY_PATH` file. The key is sent only as the bearer token and never logged or put in a URL; the network name and account user id are read from `/network/user`. Auth code sign-in is unchanged.
- Reliability history is keyed by the account user id from `/network/user`, so a JWT and an API key for the same account, or a rotated key, share one history; rows saved under an older key fingerprint are moved to the user id.
- An API key is documented as full account control that never expires and is not stopped by a password reset. `uninstall.sh` offers to delete the dashboard's saved key file and tells the user to remove the key at ur.io either way. `urwebdash setup --install-services` starts the units for a key-only install.
- `URNETWORK_API_KEY_FILE` reads the API key from a mounted secret file (Docker secrets, Compose secrets, systemd credentials). The binary and Docker entrypoint validate its shape, trim trailing whitespace and use it in place: the key is never copied into the data folder, exported or logged. When it is the selected source, a set but missing, unreadable or wrong file is a clear error with no fallback; a higher-priority credential wins without reading it (the Docker entrypoint warns). `setup --install-services` writes the three secret-file path variables into the units and `uninstall.sh` never deletes the user's secret files.
- Password sign-in from two secret files: `USER_AUTH_FILE` (account email or phone) and `PASSWORD_FILE` (password), both or neither. The dashboard posts them once to `POST /auth/login-with-password`, saves only the returned session token (`~/.urwebdash/password_session_token`, mode 0600), never the password or user name, and signs in again only when the token is refused or near expiry, with backoff. A password is the most sensitive credential because it works on the website; an API key is the better choice.
- README, release notes and the new sign-in documentation cover the API key, username and password, and unchanged auth code methods: what each needs, exact installer, binary and Docker secret-file steps, how to check it worked, how to switch or remove it, the order when several are set, and common errors.

### Fixed

- Password sign-in follows a network rename by its stable user and network ids. Removing `password_signin.json` after the wait ends now lets a running process retry.
- `urwebdash setup --install-services` checks the credential the units will actually select before restarting them, and an explicit password pair or key file replaces the credential source preserved from old units.
- `uninstall.sh` compares file identity, protects supplied secret files named in installed units, and runs on Bash 3.2.
- `example.env` points API key setups at a read-only secret file instead of a literal key placeholder in `.env`.

### Changed

- The poller no longer fetches or records the old paid and unpaid transfer counters; saved history is kept.

## v0.0.38 - 2026-12-22

### Fixed

- A canceled payment no longer counts as pending money, and shows as Canceled.
- An unknown payment amount shows a dash, not $0.00.
- The legacy payout network comes from the completed payments. It shows mixed or unknown when it cannot name one.
- Payout alerts are sent by the poller as payments change. Each alert is tried up to five times.
- The alert settings have one threshold box. The switches that did nothing are gone.
- Choosing a message style only previews it. Use this style applies it.
- A stalled read no longer stops the dashboard refresh.
- A failed payout read says so, keeps the last figures and is retried sooner.
- A block count of zero replaces the old value.
- Manual start stops both processes when either one exits, and reports a failure.
- Installed services run the binary that installed them.
- The installer removes its temporary files.
- The startup message shows the real port.
- Only the poller writes the alert history, so the dashboard cannot erase or replay an alert.
- The first payment of a new account is announced.
- Installed services are enabled at boot, and a reinstall restarts them.
- A canceled payment sends no alert.
- An unknown amount is not shown as part of a total.
- A payout read that is still in progress does not count as current.
- A missing chain shows a dash, not SOL.
- The Webhook page says when `WEBHOOK_STYLE` overrides the saved style.
- The first start after an update does not announce old payouts again.
- A renewed session token is used without a restart when it is for the same account. A token for another account still needs a restart.
- The Docker container starts the poller again when it stops.
- A failed served-bytes or epoch poll is tried again after 1, 2, 4, 8 and then every 15 minutes, not at the next full interval.
- An error in one background job no longer ends the whole process.
- The page opens within 10 seconds when the upstream services hang, and a hung wallet read holds it for at most 3 seconds.
- The live price recovers when an RPC endpoint reported a block far ahead of the chain.
- A source that asks for a very long wait is asked again after at most 6 hours.
- A full disk or a power loss no longer empties the token, webhook and alert files. A damaged root alert file is set aside as `.bad`.

### Changed

- CI runs the shell scripts and installer tests under dash.

## v0.0.37 - 2026-12-22

### Added

- Add a `poolFunding` block to `GET /api/rootwatch`. It holds the head block of the poll, the read time in Unix milliseconds, and for each of the newest 16 funded epochs of the pool the cumulative funding and the amount added, as decimal rao strings. The chain read comes from `fundedThrough` and `pools` on the settlement vault v2.

### Changed

- The Pool column shows the chain total, the difference of `fundedThrough` between an epoch and the one before. `pool_notices.json` now adds the breakdown only: the confirmed assignment, the Scheduled line, notes and the locked deposit.
- When the chain total and the notice total differ by more than 0.02 alpha, the cell keeps the chain total and its tooltip gives the difference.
- A chain read older than 10 minutes shows its age in the Pool cell. Unknown values still show a dash.

### Fixed (review)

- Every pool funding read of a poll names the same block, and a total lower than an earlier one is never used as a baseline. A lagging fallback node could show a running total as one epoch's funding.
- Epoch 10's notice now records the capture and the confirmed assignment, so it no longer reads as a payment still to come.
- Pool funding reads stop after 15 seconds, so they cannot hold back a root alert, and a figure already read survives a failed read.
- With the logs unavailable, an epoch whose emission was deferred is not alerted as a missed root.

## v0.0.36 - 2026-12-19

### Added

- Add a Leaderboard page with Protocol, Points and Data tabs, laid out like the mobile app and in its colors. Protocol has a standing card (position, projected, margin to the Top 200 line, trend, a labelled 90-day rank chart, prefix counts), then ranked rows with the Top 200 line. Points shows points, blocks and streak rankings. Data lists public earners by data served, in GB and TB. Private names stay on the server and the dashboard token never reaches the browser.
- Add a Head tier status card to the Protocol tab: top-200 standing, estimated rank and score, the score of the last network inside, measurability and its reason, eligibility, binding and UID, and the settlement epoch. Hide balances masks the rank and score.
- Show a `UID <n>` badge after the network name in the hero and the Data Statistics header. The badge shows only when the server reports the network as bound and in the head tier. A UID of 0 shows as `UID 0`. Hide balances does not mask it.
- Add `GET /api/leaderboard/protocol`, `/protocol/me`, `/head`, `/points` and `/data`. They relay the coordinator's answers, cache them for five minutes and drop private fields.
- Show combined pending SN25 alpha on Data Stats and Payout Report when the amount is positive, with its value in the selected currency when a price is available. Hide unreadable data and data more than 30 minutes old; Hide balances masks the amounts.
- Add a Pool column to the Payout Report. It shows the pool-wide funds added to each epoch, from `pool_notices.json`. Hide balances does not mask it, and unknown figures show a dash. An addition that is announced but not confirmed shows as `Scheduled`, and a locked operator deposit is explained in the tooltip only.

### Changed

- Show the combined pending alpha in yellow in the Alpha cell of the finalizing epoch's row in the Payout Report. The relay reports one amount for all unpaid epochs, so the row's tooltip says it is not split by epoch. Hide balances masks it, and it is hidden when unknown, zero or older than 30 minutes. Exports leave it out.
- Keep a row in the Payout Report for an epoch that the root watch tracks but the coordinator's epoch list omits (for example an epoch that missed its root and is paid with a later root). Its served traffic shows the last running figure the server sent during that epoch (when the dashboard stored one); points, share and alpha show a dash until the coordinator reports them. Its status reads "awaiting payout", and a note under the table says which later root it rides on.
- The Payout Report table fits the page width: headers and the Root column wrap and cell padding is tighter, so the sideways scrollbar no longer shows on a normal desktop window. A very narrow window still scrolls.
- Show the Hebrew aleph (א) as the SN25 alpha symbol.
- Move Legacy Payouts to the end of the sidebar.

## v0.0.35 - 2026-12-16

### Changed

- The Served bytes table shows the length of each row and GB per hour. Rows longer than 90 minutes are marked and left out of the small graphs.
- Menu "new" badges hide themselves after 14 days.

## v0.0.34 - 2026-12-15

### Added

- SN25 payout root watcher (`GET /api/rootwatch`): polls the Bittensor EVM settlement vault v2 every 60 seconds across `ROOTWATCH_RPC` endpoints, decides epoch states (`committed`, `covered`, `window_open`, `missed`, `not_closed`, `unknown`) from vault `eth_call` state reads (`rootCount`, `roots`, `pending`, `lastFundedEpoch`), and uses best-effort `eth_getLogs` only for block detail.
- Top-of-page rootwatch alert banner (red on missed root, amber when fewer than 300 blocks remain in an open window, grey on chain read failure, hidden when committed or covered) and per-epoch root status rows in Bittensor Stats and Payout Report.
- Payout Report `Root` column showing per-epoch root status pills (with a red left edge on missed rows and empty cells for unlisted epochs) plus `root_status` and `root_due_block` appended to Payout Report CSV and JSON exports.
- Discord rootwatch alerts (warning under 100 blocks left, `MISSED` after the commit window closes, `RECOVERED` when a covering root appears) persisted in `rootwatch_notified.json` so restarts do not repeat alerts.
- Mainnet Notices and Outages pages. Each shows the original page (ur.xyz/mainnet and ur.io/outages) in a sandboxed frame, served by the dashboard and cached for 30 minutes. An old copy is marked when a refresh fails.
- Network reliability graph on the Data Stats page, matching the URnetwork manager: reliability weight on the left axis, weighted and total clients on the right axis, the same colors, show and hide boxes and the mean in the header.
- Reliability history graph below it. The poller saves every real 15 minute bucket to SQLite, keyed by user and bucket number, and keeps 90 days. A later fetch of the same bucket replaces the earlier one. Excused buckets are not saved as values. Ranges of 15, 30, 60 and 90 days fold buckets into groups with the lowest and highest value kept, so short spikes stay visible. Missing buckets show as gaps, never zero.
- `GET /api/reliability?days=` serves both graphs from the local database. The token stays on the server.
- The page says when the saved data is old (over one hour) and shows the last fetch error. A failed or empty fetch keeps the saved data and does not stop other polling.

## v0.0.33 - 2026-12-01

### Added

- Chain backfill: a startup pass fills the five minute slots a restart skipped, using the pool price at a past block multiplied by the TAO/USD rate stored for that slot. Slots without a stored rate are left empty, and a backfilled row never overwrites a sampled one.
- The 24 hour change card is filled from the pool document, attributed to that source.

### Changed

- The epoch position comes from a ladder (live block, served-bytes sample, a settled previous epoch) and is reported as unknown when none applies; every theme honours it and no bar renders progress for an unmeasured window.
- An epoch counts as settled only once its root has landed, and the card names a late finalize.
- The close date measures the block time from served-bytes samples instead of assuming twelve seconds.

## v0.0.32 - 2026-12-01

### Fixed

- The epoch card showed 0.0 percent of the window spent with the whole window left. The head was estimated from the previous epoch's end time, and the coordinator lists an epoch only after it settles, so with no row for epoch 7 the anchor fell back to now. The head is the block the live quote reads now, with the estimate kept as the fallback and a five minute age limit.
- Market cap and FDV were missing because the chain quote carries no supply figures. They are refreshed from the keyless pool document every ten minutes and merged on every read, so a stale figure is not shown.

## v0.0.31 - 2026-12-01

### Added

- Chain-sampled candles: the live quote, already read from the pool every few seconds, now feeds the archive. Each sample extends the open 5 minute candle (provisional until the interval closes) and closed rows roll up into 1 hour, 4 hour and 1 day candles, so price history no longer depends on a keyed source.
- The chart draws a provisional candle hollow and dashed, with a legend entry, and buckets sampled below 90 percent coverage are marked provisional too.
- A cached quote served after a failed refresh is skipped instead of being stored as a fresh sample.

## v0.0.30 - 2026-12-01

### Fixed

- The 5 minute Markets view was nearly empty. bittensor.ai refuses a window that does not end on the hour, so every 5 minute gap was refused and only GeckoTerminal's traded slots were stored. Gaps are asked as the hour around them now.
- The daily allowance was four requests per source for every timeframe together, so the coarse backfill could spend it before the live ranges were asked. The allowance is per source now (bittensor.ai 48, Taostats 12) and the live ranges fill first.

## v0.0.29 - 2026-11-30

### Fixed

- The Payout Report showed the running epoch as finalizing. The coordinator numbers the block epoch one ahead of the epoch a served figure belongs to, and the finalizing row was bounded by the block number, so the open epoch was selected. The row now follows the sample's own epoch.

## v0.0.28 - 2026-11-30

### Added

- A Payout Report page lists each epoch with its points, share, served bytes, alpha and settlement, newest first. The closed epoch shows as finalizing until it settles. A dash means the server has not reported a value. The table downloads as CSV or JSON.
- The dashboard now stores every completed alpha price interval it fetches, so the price history grows for as long as it runs. The Payout Report page shows a long-term price chart from this archive, with a CSV download. The history starts when the dashboard first stored an interval.
- A Markets page shows SN25 alpha from the stored price intervals: the last quote, the 24h change, the 24h high and low, a large chart of the price at each interval end with 1h, 24h, 7d, 30d and all-time ranges, and the pool volume on the same time axis. Gaps in the stored data stay visible. The TAO/USD chart shows stored history for its ranges, and names the sources it tried when none returned data. Live quotes and the held quote appear only in the 1H view. The selected range downloads as CSV.
- The Payout Report page now shows the alpha price when an epoch's amount first appeared, and the value of that amount at this price, in the table, CSV and JSON. The price is the close of the newest completed stored interval at that moment, across the 5-minute, hourly and daily archives, not the exact on-chain payout price. No price is stored when that close is more than two hours old. Epochs that appear while the dashboard is running get a price; epochs from before its first poll do not.
- The Markets page has a Trade mix panel. It shows buys and sells for each rolling pool window, from 5 minutes to 24 hours, with the buy share, unique traders and reported USD volume. The counts are transactions. The windows overlap and do not add up. A snapshot is stored about once a minute, and a chart of the stored snapshots appears once two exist.
- The "This week vs. last week" card has a third view, "Cumulative pace". It draws the running total of this week and of the same measured hours last week on an axis of matched hours. Hours missing from either week break both lines and add nothing.
- The price archive now stores bittensor.ai and Taostats intervals next to the GeckoTerminal ones, with the source on every row. Each interval comes from one source, in this order: bittensor.ai, Taostats, GeckoTerminal. An interval with no trade in a higher source is filled from the next source that traded. The Markets and Payout Report charts name the source of each interval and the state of each source in the readout and CSV. Markets has a 90-day range in 4-hour intervals. Intervals that no source holds stay gaps.
- Both keyed price sources are optional, and each install uses its own `BITTENSOR_AI_API_KEY` and `TAOSTATS_API_KEY`. The SN25 archive path asks a source at most four times a day and within its published per-minute limit; the TAO/USD history path has no daily cap, and its Taostats calls share the same per-minute counter. A 429 `Retry-After` is honoured. A refused key or a Cloudflare 1010 block marks the source unavailable until `BITTENSOR_AI_REFRESH=1` or `TAOSTATS_REFRESH=1`.

- The live SN25 quote comes from the chain first (`bittensor-rpc`), over two warm WebSockets to distinct RPC endpoints. Lookups alternate every 30 seconds or every 5 seconds while Markets is visible. A failed or rate-limited endpoint hands over to the other at once, with GeckoTerminal as fallback. The Markets chart shows quotes as a live tail, and the readout and CSV name the endpoint.
- Markets has selectable Close, Price Range, Move Tape and Live Quotes views with exact, source-labelled readouts.
- Stored price rows are now checked against each other. A stale row or a row more than 5% from the median is kept but not shown, and sources more than 5% apart with no majority mark the interval disputed in the readout and CSV.

### Changed

- Price sources are asked only for a stored gap, and only for the missing window. With full coverage the dashboard makes no request. Taostats now reads SN25 pool history, and every chart tip names the source and state of the interval.

### Fixed

- Taostats now gets at most 5 requests a minute from each install. When the minute budget is spent, the gap goes to the next source with no wait or retry.
- Every chart now names what it shows, its axes and its legend on the chart itself. Hovering or focusing a bar, interval, cell or wedge shows its exact value, and the bar charts move between bars with the arrow keys. A shaded period with no stored interval reads "No data for this period". Volume is labelled as reported pool volume, not liquidity. The Markets price axis labels are no longer cut off.
- The finalized-epochs table now shows the alpha paid per epoch when the server reports it. The dashboard read the wrong field name before, so the amount was always empty.

## v0.0.27 - 2026-11-28

### Added

- The finalized-epochs table shows the epoch that has closed but not settled yet as a finalizing row. It carries the latest served-byte figure, marked as provisional and counted through a stated time, and is replaced by the finalized row when settlement lands.
- The week comparison can be drawn as daily bars. A control switches between served bytes per local day and the difference against the same hours last week; days where this week served less are shown in the pink accent.

### Changed

- Bittensor theme traffic cards show the latest reported total served bytes instead of the legacy paid counter, which stopped moving when USDC payouts ended. The server reports this figure a few hours late.

### Fixed

- The week comparison starts at the server week, so no hour is lost at the week boundary in local timezones. Totals are labelled as matched figures, equal weeks read "even", and the boundary is named in browser-local time.
- The 12h clock choice now applies to all traffic graphs.
- A failed dashboard refresh shows a notice and keeps the last loaded data. "Last 24 hours" shows the start and end of its window, and the price strip shows when the cached quote was fetched.
- Failed webhook posts in logs and `urwebdash testwebhook` no longer print the webhook URL. Settlement cells show only the payout model, and setup reports a failed webhook or threshold save.

### Removed

- Removed the Hero and Streaks dropdowns. The hero uses the band layout and bright streaks.

## v0.0.26 - 2026-11-17

### Added

- Traffic patterns in Data Stats: a local-hour clock, a day-and-hour heatmap, a comparison of matched periods in this week and last week, and records from available history. Missing intervals remain visible as gaps. Intervals longer than three hours are excluded from these views, and traffic is apportioned evenly within each interval.
- `urwebdash update` verifies and installs binary releases, with a check-only mode and rollback if system services fail to start.
- A dismissible badge links to a newer URWebDash release when one is available. It never installs updates.
- The update badge opens a dialog with commands for binary, Docker run and Docker Compose installs.

### Changed

- The served interval history returned to the page and `/api/served` now spans up to 15 days (subject to the existing 5,000-sample cap) to support week comparisons.
- The Bittensor hero shows longer packet trails and scales its visual activity smoothly with recent served traffic. The band is taller on desktop and fits phone screens. The Streaks selector offers Soft and Bright styles, with Bright as the default.

### Fixed

- Dashboard data now refreshes in open tabs, and refresh errors are reported once per failure streak.
- Traffic heatmap dates and complete-day records handle local daylight-saving transitions at midnight.
- Hero particle spawn rates remain consistent across display refresh rates.
- Update instructions wrap on phones, and the selected tab and keyboard focus are easier to distinguish.

## v0.0.25 - 2026-11-15

### Added

- Sparklines in the Rate column of the interval table. Each row shows the rates of the last 12 intervals ending at that row, in block glyphs (`▁▂▃▄▅▆▇█`), on one scale shared by every strip in the table. Rollover and revised rows have none.
- A Clock selector in the top bar next to Theme: Auto, 12h or 24h. The choice is saved in the browser and applies to every time on the page. Auto keeps the format each display used before. Discord alerts are unchanged.

### Changed

- On screens under 600px wide the sidebar becomes a row of tabs across the top and the content uses the full width. The tab row swipes sideways without a scrollbar, and the Webhook page no longer scrolls sideways at 320 to 375px.

## v0.0.24 - 2026-11-15

### Added

- Served bytes from `/account/epochs`. The server stopped counting unpaid bytes when USDC provider payouts ended, so `unpaid_bytes_provided` is 0. It now reports `served_byte_count` per finalized epoch and the running `current_epoch` and `current_block`, about two to three hours behind live traffic, each with the time it is counted through. The dashboard stores one sample per as-of time in a new `block_samples` table and derives each interval from them. `GET /api/served` returns the data.
- Data Stats now shows figures that keep counting in place of the paid and unpaid boxes and charts: Total served (the old counter at a week boundary plus every week the server has counted since, which agree where they overlap), Served this week, Open epoch, Last 24 hours, per-day totals, a Served per week chart over the whole history and a transfer rate chart. The same panel appears on the Bittensor Stats tab.
- Times follow the browser's timezone. The page reports it to the server (`/api/timezone`), which writes Discord alerts in it.
- The Webhook tab's examples and the test message use the latest real interval (`/api/alert-sample`).
- The traffic spike alert runs on the served-byte intervals, scaled to one poll window (`STATS_INTERVAL`), in all nine styles. It skips block changes, server revisions and gaps over six hours.
- Every epoch shows its date range, in the browser's timezone. The weekly bars say which epoch each week counts toward.
- The Webhook tab's table-style previews are drawn from the alert text the server really builds, so their columns line up.

### Changed

- The join between the old counter and the server's weeks uses the latest week where the two agree. A drop of a tenth or more of the old counter is only the fallback.
- The archive of stored poll windows ends one row after the transition, so the rows of zeros after it no longer bury it. The rows stay in the database.
- The page header says "Counted through" with the server's as-of time. It no longer shows the time of the last archive row.
- The default `STATS_INTERVAL` is now `1h` (was `15m`), because the server reports served bytes about hourly. An explicit `STATS_INTERVAL` still wins. Existing quarter-hour rows stay, and `urwebdash cleanup` treats the 15 minute grid as valid history next to the configured one.
- The alert wording says "week so far" and "counted through" in place of "unpaid total" and a fixed UTC time.

### Removed

- The Paid, Unpaid, Total Volume and 24h Change boxes, the seven daily change cards and the Paid, Unpaid and Transfer Rate charts, which read counters that stopped moving. The Chart.js script is no longer loaded. The stored rows stay in an archive section. The functions that drove them are removed too: the chart code, the daily-card and 24h flash code, the unpaid growth flash and the live row insert.
- The spike check on the paid plus unpaid counters, run by the poller and by the manual refresh. Those counters no longer carry traffic, so it could not see a burst, and the served-byte alert replaces it.

### Fixed

- The spike alert skipped every interval when `STATS_INTERVAL` was longer than six hours. The skip ceiling is now the larger of six hours and three poll windows.
- Total served could count a week twice: once from a stale sample and again from the finished epoch, or once from the sample and again inside the old counter at the join point. Both are excluded now.

### Upgrade notes

- **Poll interval.** `STATS_INTERVAL` now defaults to `1h`. To keep the old cadence, set `STATS_INTERVAL=15m`. Stored rows are kept either way.
- **Spike threshold.** `SPIKE_THRESHOLD` (and the threshold saved from the Webhook tab) now means GB per poll window, and the window is `STATS_INTERVAL`. A value you chose for 15-minute windows is four times too small for hourly ones. Multiply it by 4, or set `STATS_INTERVAL=15m`.
- **Server version.** The served-byte figures need a server that reports `served_byte_count`, `current_epoch` and `current_block` on `/account/epochs`. Against an older server the page says there are no samples yet.
- **Database.** New tables and columns are added on start and nothing is removed, so the previous version still runs on an upgraded database.
- **Offline.** The page no longer loads Chart.js from a CDN.

## v0.0.23 - 2026-11-12

### Fixed

- Removed the unused "unclaimed alpha" card from the legacy payouts page. It never had data behind it and only caused confusion; the Bittensor page keeps its own alpha card.
- Renamed the payouts section to "Legacy Payouts" so it is clear at a glance that these are the archived USDC-on-Solana payments, not current earnings.

## v0.0.22 - 2026-11-12

### Fixed

- Removed remaining hardcoded dashboard snapshot values; cards now reflect live data.
- The payout table shows the points earned for each payment.
- The epoch history in every theme shows each epoch's alpha once it is reported.
- The payout total subtitle counts completed payments, matching the Completed card.

## v0.0.21 - 2026-11-08

### Added

- Real-time live block progression in the frontend: on each 12-second chain block interval, the active theme card (Blocks Done, remaining blocks, and epoch percentage) advances live without requiring a manual page refresh.
- Real-time dashboard poller endpoint `GET /api/dash-data` returning up-to-the-second epoch geometry, wallet balances (free TAO and Alpha stake), all-time points, alpha status, prices, and traffic metrics. The frontend polls every 15 seconds to sync open tabs automatically.
- Configurable webhook notification layouts: support for 10 delivery formats (defaulting to iOS-safe Discord rich embed `embed`, `hero-card`, `ascii-table`, `plain-lines`, `bullets`, `local-clock`, `story`, `quote`, `ansi`, and `box-table`). Layouts are persisted via `GET/POST /api/webhook-style` to `~/.urwebdash/webhook_style` or `WEBHOOK_STYLE` env var.
- Dynamic price trend percentage calculation: range buttons (`1H`, `24H`, `7D`, `30D`) on the Bittensor price chart dynamically compute and update the change percentage badge to reflect the active chart window.
- Mexican Peso currency option (`MXN`, `Mex$` symbol) in the currency conversion dropdown backed by live CoinGecko FX rate resolution.

### Fixed

- Removed hardcoded `34,534 rows · 2026-10-02 → 2026-11-01` summary header, replacing it with dynamic counts, date ranges, and live polling timestamps.
- Auto-scaling byte units (GB/TB): traffic cards, chart axes, tooltips, and labels now scale between GB and TB instead of hardcoding TB, so small amounts no longer render as `0.00 TB`.
- Hardcoded epoch sub-header: replaced static `Epoch 4 · 31.7%` header in the Bittensor section with dynamic epoch number and completion percentage.
- Manual refresh button synchronization: clicking the Refresh button now syncs epoch data, dashboard data, and traffic statistics in a single unified refresh.

## v0.0.20 - 2026-11-02

### Added

- Bittensor (SN25) epoch earnings data path. A new `epoch_stats` table keyed by epoch number, never by time: an epoch that is still open reports partial points, so the row is overwritten until it closes, which is the opposite of the time-keyed traffic table. A single `sn_epoch_state` row carries the live epoch geometry, and the end of the earning window is derived from `t_epoch_blocks` because the coordinator reports the commit deadline but not that boundary. Epoch data refreshes hourly rather than on the 15-minute traffic cadence. New endpoints `GET /api/epochs` and `GET /api/refresh-epochs`. `wallet_stats` is untouched, so the existing poll grid, cleanup and merge paths are unchanged.
- Ten themes over one data model. Each theme has its own palette, chart style and motion, chosen from a picker. The default stays Legacy and renders unchanged when no theme is chosen.
- TAO free balance read from `System.Account` on finney. The storage key is built in-process (twox128 + blake2_128), so there is no chain client dependency.
- SN25 alpha position read from the AlphaV2 share pool. The runtime removed `Stake`, `StakeInfo` and `StakeInfoV2`, so a position is shares. Alpha is shares × pool alpha / pool shares, using `TotalHotkeyAlpha` and `TotalHotkeySharesV2`. Share values are a decimal fixed point with a variable exponent.
- Balances show a converted value in the selected currency. The selector offers USD, EUR, GBP, JPY and CNY. A missing exchange rate falls back to USD, shown with its own symbol.
- A Balances button masks the figures. The choice is remembered across reloads.
- The data stats page refreshes itself every minute. The 24h box and today's box flare with their delta when the figure climbs, and a new 15 minute row slides into the history table. Today is a UTC calendar day.

### Changed

- The weekly strip runs newest first, with today leading.

### Fixed

- The wallet panel showed the legacy USDC payout wallet as the Bittensor coldkey. The panel now reads the coldkey from `GET /sn/wallet`. The payout wallet is a Solana address, not a Bittensor one.
- ss58 addresses are checksum-verified before use. A mistyped coldkey now fails instead of decoding to another account and reading a zero balance.

## v0.0.19 - 2026-10-12

### Fixed

- Poller could lose a whole sample window to a short stats-API flap. A window's fetch was a fixed three-attempt burst (~20s); flaps longer than that abandoned the window even though the endpoint typically recovered minutes later, and the October backend incidents cost dozens of samples that way. A window's fetch now retries with 5s/15s/45s backoff (60s cap) until window end minus the fetch timeout, so only an API that stays down for the full 15 minutes costs the sample.
- A manual refresh racing the poller can no longer double-write or drop a window: both writers insert conflict-aware, the spike check runs exactly once per window, and either writer ending a poll gap reports the recovery.

### Added

- Poll-gap notices: one `Poll gap started` message (window, attempts, last error) when polling starts failing and one `Polling recovered` message (windows skipped, gap span, resume time) when it resumes - a dropped window is visible in Discord instead of silent. A repeat failure of the same window counts once.

## v0.0.18 - 2026-10-11

### Fixed

- Traffic spike alerts no longer miss bursts in windows where a payment settles. The delta was computed on unpaid bytes alone; when a settlement moved bytes from unpaid to paid mid-window, unpaid went backwards and the backwards-counter guard silently skipped a genuine burst (e.g. 2026-10-11 14:45 UTC: unpaid -34.76 GB, paid +42.41 GB, real traffic +7.65 GB, no alert). The delta is now computed on paid+unpaid, which is monotonic across settlements. The backwards guard remains for genuine API corrections and now logs when it skips.
- Spike alerts after a dropped poll window are no longer swallowed. The gap guard skipped any check whose previous row was more than one interval old, so during a stats-API outage every real burst that followed a missed window was silenced (five missed alerts on 2026-10-11). The alert now fires with the actual span labeled (e.g. `30m Delta`), and only skips when the previous row is over 6h old (true backfill/import lump).

## v0.0.17 - 2026-10-06

### Fixed

- Poller could stop recording samples entirely after a reboot. The loop only stored a row when the wall-clock minute was exactly a quarter hour, so a tick that landed a moment before the boundary (a clock adjustment right after boot is enough) was dropped silently — and because the ticker kept the same off-phase, every later poll was dropped too while the process stayed up and healthy. Samples are now keyed on the interval window instead of the wall-clock minute, each sample is stamped at its window boundary, and the boundary is recomputed every iteration (with a catch-up poll if a fetch spans a boundary) so the poller self-heals instead of stalling until it is restarted.
- `cleanupDB` and manual `/api/refresh` now use the same interval-window model as the poller, so neither drops a valid sample nor duplicates a window.

## v0.0.16 - 2026-09-26

### Fixed

- Auto-salvage of lost dashboard history after the v0.0.14 state-dir move. That release relocated the stats database from `/data/wallet_stats.db` to `/data/.urwebdash/wallet_stats.db` in Docker (and `~/.urnetwork` → `~/.urwebdash` natively) but never moved the actual database file, so upgraded installs that had polled for a while kept reading a fresh empty DB at the new path and their history appeared "gone" (the file was still at the old path, untouched). On startup the dashboard now finds legacy DBs in the old locations and merges their rows into the live DB (deduplicated on the unique `created_at`, so it is a true union), preserving any fresh rows the upgraded poller already wrote. Idempotent via a sentinel so it only runs once; provider files are never touched. A completed merge is logged as `[config] recovered N stats rows`.

### Changed

- Traffic spike detection now orders the "previous row" lookup by `created_at` rather than `id`, so backfilled historical rows can't be mistaken for the most recent poll window.

## v0.0.15 - 2026-09-26

### Fixed

- Dashboard content now fills the available window width on wide/ultrawide displays. The main column was capped at 1280px, which left a large empty gutter on the right at 1440px and wider. The webhook panel cap was raised from 720px to 900px.

## v0.0.14 - 2026-09-25

### Changed

- Dashboard state moved to a dedicated `~/.urwebdash` directory (webhook, spike threshold, payout store, sqlite db) — no longer written into the provider's `~/.urnetwork`. The provider JWT is still read read-only from `~/.urnetwork/jwt`.
- First run of v0.0.14 auto-migrates existing dashboard files out of `~/.urnetwork` into `~/.urwebdash` (provider files are never touched).
- Docker: dashboard state now under `/data/.urwebdash` (was `/data/.urnetwork`), persisted in the same volume.
- New `URWEBDASH_HOME` env var overrides the state directory.

## v0.0.13 - 2026-09-25

### Added

- Dashboard traffic-spike threshold editor: set the spike alert threshold in GB from the Webhook section (decimal stepper, default 1.0). Saves to `~/.urnetwork/spike_threshold` (0600) and takes effect immediately; a `SPIKE_THRESHOLD` env var still wins until removed.

## v0.0.12 - 2026-09-25

### Added

- Dashboard webhook management: new "🔔 Webhook" section where you can view the configured state (URL shown masked), paste a Discord webhook URL, save it, send a test notification, or clear it. Saves to `~/.urnetwork/discord_webhook` (Docker: `/data/.urnetwork/discord_webhook`, persisted in the volume) and takes effect immediately — no restart.
- API endpoints backing the section: `GET`/`POST /api/webhook` (responses mask the secret token) and `POST /api/webhook-test` (returns Discord's actual response or success; tests the URL in the input box before saving).
- Installer auto-removes the legacy `stats_tracker` binary on upgrade.

### Changed

- `DISCORD_WEBHOOK_URL` env var still takes precedence over the URL saved from the dashboard; the UI shows a warning so the overlap is visible.
- Notification posting refactored around a shared synchronous helper (no behavior change to the poller or `urwebdash testwebhook`).
- Webhook `POST` endpoints require `Content-Type: application/json` and reject foreign `Origin` headers (CSRF protection); failed test sends report a generic error instead of echoing the webhook URL/token.

### Docs

- README: generic LAN IP example in the Docker section.

## v0.0.11 - 2026-08-23

### Changed

- First-run UX: dashboard polls immediately at startup (charts populate without waiting for the next quarter-hour), clearer startup banner, no foreground/background confusion.
- README restructured — "System services" promoted to its own section; immediate-first-poll and uninstall guidance added.

### Internal

- Removed stray `.hermes-tmp` files.

## v0.0.10 - 2026-08-23

### Added

- `setup` auto-configures the shell PATH (bash/zsh/fish aware, idempotent) and auto-starts the poller + dashboard when it finishes.

### Changed

- Sudo hints print the absolute resolved binary path (`secure_path` never includes `~/.local/bin`).

## v0.0.9 - 2026-08-23

### Added

- `uninstall.sh` — stops/disables services, removes the binary, and asks before deleting data.

### Changed

- Interactive setup prompts via `/dev/tty` so `curl | bash` stays interactive.

## v0.0.8 - 2026-08-23

### Added

- Env-provided webhook/spike settings persist to the data volume: `DISCORD_WEBHOOK_URL` and `SPIKE_THRESHOLD` set via `-e` are written to `~/.urnetwork/*` on startup so they survive container recreation.

## v0.0.7 - 2026-08-23

### Security

- Dashboard binds to `127.0.0.1` by default. Previous builds listened on all interfaces, exposing wallet data to anyone scanning the host. Set `HOST` to override.

### Added

- One-shot installer (`install.sh`): downloads the binary, sets up a session token (prompts for an auth code only if none exists, exchanged via the bringyour.com code-login API), and installs systemd services when run as root.
- Docker support: multi-arch image (amd64/arm64), compose stack with poller + dashboard services, and JWT bootstrap via `URNETWORK_AUTH_CODE`. Container starts as root only to fix bind-mount ownership, then drops to an unprivileged user (`PUID`/`PGID`, default 1000).
- Configurable traffic-spike threshold: `SPIKE_THRESHOLD` accepts human sizes (`500M`, `0.5G`, `1.5GB`) via env var or `~/.urnetwork/spike_threshold`.
- Installer sets up Discord webhook alerts interactively (skipped when non-interactive).
- Release workflow publishes binaries and multi-arch container images with Go build caching.

### Changed

- Docker image default command is now the dashboard (`serve`); the poller is explicit (`urwebdash run`).

### Fixed

- Traffic-spike gap guard compares unsigned values to prevent int64 wraparound firing spurious alerts.
- Entrypoint no longer forks recursively when parsing the auth-code response.
- Auth code never appears in process arguments during exchange.

## v0.0.6

Maintenance release. CI hardening: least-privilege workflow permissions, release-parity build checks, cross-compile smoke tests, Docker layer caching.

## v0.0.5

Maintenance release.

## v0.0.4 - see [release](https://github.com/full-bars/URWebDash/releases/tag/v0.0.4)

- Last 7 days usage strip; estimated pending payouts; dynamic network name from JWT
- Payout notifications survive restarts (persisted dedup store)
- Payout "Last Updated" timestamp fixed on lazy refresh path

## v0.0.3 - see [release](https://github.com/full-bars/URWebDash/releases/tag/v0.0.3)

- Rate chart downsampling fix; auto-refresh no longer flashes charts
- Sidebar renamed to "URnetwork Fleet Data & Payouts"
- Removed "Clear History" button

## v0.0.2 - initial public release
