package main

// Server-side data for the dashboard page.
//
// The page is one static build: it reads three objects, D (summary), HIST
// (traffic series) and PAY (payout history), and renders every theme from
// them. Rather than teach 200KB of rendering code to fetch, the server fills
// those three objects at request time from the same sources the JSON API
// uses, so the page keeps its exact approved markup and always has live
// numbers.
//
// Every derived figure is marked as derived in its own field name (pct, head,
// closeAt) so the page can label it; nothing here invents a value it cannot
// source, and an absent source renders as null rather than zero.

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"
)

/*
epochHeadFrom is where the open epoch has got to, from the first source that
can answer.

	The ladder is deliberate: a block read from the chain is a measurement, the
	served-bytes sample is a measurement a few minutes older, and an estimate
	from the previous epoch's end time is the last resort. When none of them
	applies the position is unknown, and the card says so instead of showing 0%.
*/
type epochHeadResult struct {
	Block  int64
	Source string
	Known  bool
}

func epochHeadFrom(sn snEpoch, liveBlock, sampleBlock int64, epochs []epochView, now time.Time, blockSeconds int64) epochHeadResult {
	inWindow := func(b int64) bool { return b >= sn.StartBlock && b <= sn.Finalize }
	if inWindow(liveBlock) {
		return epochHeadResult{Block: liveBlock, Source: "the live chain quote", Known: true}
	}
	if inWindow(sampleBlock) {
		return epochHeadResult{Block: sampleBlock, Source: "the served-bytes block sample", Known: true}
	}
	if blockSeconds > 0 {
		for _, e := range epochs {
			if !epochSettled(e, sn.Epoch-1, now) {
				continue
			}
			elapsed := now.Sub(time.UnixMilli(e.EndMillis))
			if elapsed < 0 {
				elapsed = 0
			}
			return epochHeadResult{
				Block:  sn.StartBlock + int64(elapsed.Seconds())/blockSeconds,
				Source: "the previous epoch's end time", Known: true,
			}
		}
	}
	return epochHeadResult{}
}

/*
epochSettled reports whether one epoch row is finished: it has ended, its end
time is not in the future, and the coordinator served a root for it. An end time
alone is not settlement, and a row without a root is exactly the late-finalize
case the card has to name.
*/
func epochSettled(e epochView, want int64, now time.Time) bool {
	return e.Epoch == want && e.EndMillis > 0 && e.Alpha != nil &&
		!time.UnixMilli(e.EndMillis).After(now)
}

/*
epochNote explains a late finalize or an unknown position in the card's own

	words rather than as a silent zero. It only says the previous epoch has not
	settled when the history was actually read: an unavailable history states
	nothing about finalization.
*/
func epochNote(sn snEpoch, epochs []epochView, head epochHeadResult, now time.Time) string {
	if !head.Known {
		return "Window position unknown: no recent chain block and no settled epoch to anchor an estimate. It fills in on the next block read."
	}
	if len(epochs) == 0 {
		return ""
	}
	for _, e := range epochs {
		if epochSettled(e, sn.Epoch-1, now) {
			return ""
		}
	}
	return "The previous epoch has not settled yet (its root has not been posted), so the position is read from " + head.Source + "."
}

/*
servedBlockSeconds measures the chain's block time from the served-bytes
samples: two block numbers with their own timestamps. It falls back to the
configured constant when there are not two usable samples, and refuses a value
outside a plausible range rather than putting a wild close date on the card.
*/
func servedBlockSeconds(db *sql.DB, now time.Time) int64 {
	if db == nil {
		return blockSeconds
	}
	var bOld, tOld int64
	if err := db.QueryRow(`SELECT block_number, as_of_millis FROM block_samples
		WHERE as_of_millis >= ? ORDER BY as_of_millis ASC LIMIT 1`,
		now.Add(-24*time.Hour).UnixMilli()).Scan(&bOld, &tOld); err != nil {
		return blockSeconds
	}
	var bNew, tNew int64
	if err := db.QueryRow(`SELECT block_number, as_of_millis FROM block_samples
		ORDER BY as_of_millis DESC LIMIT 1`).Scan(&bNew, &tNew); err != nil {
		return blockSeconds
	}
	blocks, millis := bNew-bOld, tNew-tOld
	if blocks <= 0 || millis <= 0 {
		return blockSeconds
	}
	secs := float64(millis) / 1000 / float64(blocks)
	if secs < 6 || secs > 30 {
		return blockSeconds
	}
	return int64(math.Round(secs))
}

/*
recentServedBlock is the newest block the coordinator's served-bytes sample

	reported, when that sample is recent enough to stand in for the head
*/
func recentServedBlock(db *sql.DB, now time.Time) int64 {
	if db == nil {
		return 0
	}
	var block, asOf int64
	if err := db.QueryRow(`SELECT block_number, as_of_millis FROM block_samples
		ORDER BY as_of_millis DESC LIMIT 1`).Scan(&block, &asOf); err != nil {
		return 0
	}
	if asOf <= 0 || now.Sub(time.UnixMilli(asOf)) > 30*time.Minute {
		return 0
	}
	return block
}

type dashEpoch struct {
	Known           bool    `json:"known"` // false when no epoch row exists
	N               int64   `json:"n"`
	NextEpoch       int64   `json:"nextEpoch"`
	Phase           string  `json:"phase"`
	StartBlock      int64   `json:"startBlock"`
	EarningEndBlock int64   `json:"earningEndBlock"`
	CommitBlock     int64   `json:"commitBlock"`
	FinalizeBlock   int64   `json:"finalizeBlock"`
	TBlocks         int64   `json:"tBlocks"`
	BlockSeconds    int64   `json:"blockSeconds"`
	Head            int64   `json:"head"` // estimated, see dashHead
	ElapsedBlocks   int64   `json:"elapsedBlocks"`
	LeftBlocks      int64   `json:"leftBlocks"`
	Pct             float64 `json:"pct"`
	CloseAt         string  `json:"closeAt"`
	CommitIn        string  `json:"commitIn"`
	FinalizeIn      string  `json:"finalizeIn"`
	EpochLengthDays float64 `json:"epochLengthDays"`
	/* false when no recent block pins the head: the card shows an unknown
	   position rather than 0% with a close date nobody can stand behind */
	HeadKnown bool `json:"headKnown"`
	/* why the position is unknown, or why the previous epoch is late; it names
	   the source the head was read from when that matters */
	Note string `json:"note,omitempty"`
}

type dashPoints struct {
	Total            float64 `json:"total"`
	EpochsWithPoints int     `json:"epochsWithPoints"`
	EpochsFinalized  int     `json:"epochsFinalized"`
	BestEpoch        int64   `json:"bestEpoch"`
	BestPoints       float64 `json:"bestPoints"`
}

type dashEpochRow struct {
	Epoch       int64    `json:"epoch"`
	Points      float64  `json:"points"`
	ShareBps    int64    `json:"shareBps"`
	Alpha       *float64 `json:"alpha"`
	Settlement  string   `json:"settlement"`
	ServedBytes *int64   `json:"servedBytes"`
	StartMillis int64    `json:"startMillis"`
	EndMillis   int64    `json:"endMillis"`
	/* alpha price from the newest closed candle when the alpha first
	   appeared; null for epochs with no stored price */
	ReportedPriceUsd       *float64 `json:"reportedPriceUsd"`
	ReportedPriceCandleMs  *int64   `json:"reportedPriceCandleMs"`
	ReportedPriceFetchedMs *int64   `json:"reportedPriceFetchedMs"`
}

type dashWallet struct {
	Coldkey      string  `json:"coldkey"`
	Payout       string  `json:"payout"`
	Scope        string  `json:"scope"`
	FromEpoch    int64   `json:"fromEpoch"`
	ThroughEpoch int64   `json:"throughEpoch"`
	TaoFree      float64 `json:"taoFree"`
	BalanceKnown bool    `json:"balanceKnown"`
	AlphaStake   float64 `json:"alphaStake"`
	AlphaKnown   bool    `json:"alphaKnown"`
	Netuid       int64   `json:"netuid"`
}

type dashAlpha struct {
	Unclaimed        *float64 `json:"unclaimed"`
	ThisEpoch        string   `json:"thisEpoch"`
	FirstPayingEpoch int64    `json:"firstPayingEpoch"`
}

type dashTraffic struct {
	PaidBytes   int64   `json:"paidBytes"`
	UnpaidBytes int64   `json:"unpaidBytes"`
	PaidTb      float64 `json:"paidTb"`
	UnpaidTb    float64 `json:"unpaidTb"`
}

type dashLegacy struct {
	Usdc    float64 `json:"usdc"`
	Count   int     `json:"count"`
	Last    string  `json:"last"`
	Network string  `json:"network"`
}

type dashBrand struct {
	Bg        string `json:"bg"`
	Fg        string `json:"fg"`
	Primary   string `json:"primary"`
	Secondary string `json:"secondary"`
	Tertiary  string `json:"tertiary"`
	Green     string `json:"green"`
	Muted     string `json:"muted"`
	Faint     string `json:"faint"`
}

type dashPrice struct {
	AlphaUSD  float64  `json:"alphaUsd"`
	TaoUSD    float64  `json:"taoUsd"`
	Change24h *float64 `json:"change24h"`
	MarketCap *float64 `json:"marketCapUsd"`
	FDV       *float64 `json:"fdvUsd"`
	Pool      string   `json:"pool"`
	Source    string   `json:"source"`
	/* where market cap, FDV and the 24h change came from when the quote did
	   not report them */
	SupplySource string `json:"supplySource,omitempty"`
	ChangeSource string `json:"changeSource,omitempty"`
	FetchedAt    string `json:"fetchedAt"`
	/* bittensor-rpc or geckoterminal, and for RPC the endpoint, block and TAO price */
	SourceFamily   string  `json:"sourceFamily,omitempty"`
	SourceEndpoint string  `json:"sourceEndpoint,omitempty"`
	Block          int64   `json:"block,omitempty"`
	AlphaTAO       float64 `json:"alphaTao,omitempty"`
	TaoUSDSource   string  `json:"taoUsdSource,omitempty"`
	Fallback       string  `json:"fallback,omitempty"`
	/* the warm RPC pool: active and standby endpoints, or the single one */
	PoolState string `json:"poolState,omitempty"`
}

type dashData struct {
	AsOf        string             `json:"asOf"`
	Epoch       dashEpoch          `json:"epoch"`
	Points      dashPoints         `json:"points"`
	Epochs      []dashEpochRow     `json:"epochs"`
	Wallet      dashWallet         `json:"wallet"`
	Alpha       dashAlpha          `json:"alpha"`
	Traffic     dashTraffic        `json:"traffic"`
	Legacy      dashLegacy         `json:"legacy"`
	Brand       dashBrand          `json:"brand"`
	NetworkName string             `json:"networkName"`
	Price       dashPrice          `json:"price"`
	FX          map[string]float64 `json:"fx"`
	FXSymbols   map[string]string  `json:"fxSymbols"`
	Served      servedPayload      `json:"served"`
	PoolNotices poolNotices        `json:"poolNotices"`
}

type dashSample struct {
	T      string `json:"t"`
	Paid   int64  `json:"paid"`
	Unpaid int64  `json:"unpaid"`
}

type dashRecent struct {
	T       string `json:"t"`
	Paid    int64  `json:"paid"`
	Unpaid  int64  `json:"unpaid"`
	Fetched string `json:"fetched"`
}

type dashHist struct {
	Series    []dashSample `json:"series"`
	Recent    []dashRecent `json:"recent"`
	RowsTotal int          `json:"rows_total"`
	Range     []string     `json:"range"`
}

type dashPay struct {
	Amount    *float64 `json:"amount"`
	Type      string   `json:"type"`
	Chain     string   `json:"chain"`
	Completed bool     `json:"completed"`
	Canceled  bool     `json:"canceled"`
	Create    string   `json:"create"`
	Pay       string   `json:"pay"`
	Tx        string   `json:"tx"`
	Bytes     int64    `json:"bytes"`
	Points    float64  `json:"points"`
}

const blockSeconds = 12

// buildDashData assembles the page's three objects. Any source that fails
// leaves its section empty rather than failing the page: a dashboard that
// renders with a gap is more useful than one that 500s.
func buildDashData(db *sql.DB, token string) (dashData, dashHist, []dashPay) {
	d := dashData{
		Brand: dashBrand{
			Bg: "#101010", Fg: "#F8F8F8", Primary: "#638BFC", Secondary: "#D6E6F4",
			Tertiary: "#ED8FFF", Green: "#87FB67", Muted: "#989898", Faint: "#5A5A5A",
		},
		FXSymbols:   map[string]string{"USD": "$", "EUR": "€", "GBP": "£", "JPY": "JP¥", "CNY": "CN¥", "MXN": "Mex$"},
		FX:          map[string]float64{"USD": 1},
		PoolNotices: loadPoolNotices(),
	}
	d.NetworkName = networkName(token)
	d.Epochs = []dashEpochRow{}
	d.Served = servedPayload{Intervals: []servedInterval{}, Weeks: []servedWeek{}}
	if db != nil {
		if sp, err := buildServedPayload(db); err == nil {
			d.Served = sp
		}
	}
	h := dashHist{Series: []dashSample{}, Recent: []dashRecent{}}
	pays := []dashPay{}

	/* traffic: newest sample plus the series the charts draw */
	if db != nil {
		cut := archiveEnd(db)
		rows, err := db.Query("SELECT paid_bytes, unpaid_bytes, created_at, updated_at FROM wallet_stats WHERE (? = '' OR created_at <= ?) ORDER BY created_at ASC", cut, cut)
		if err == nil {
			var samples []dashRecent
			for rows.Next() {
				var paid, unpaid int64
				var created, updated string
				if err := rows.Scan(&paid, &unpaid, &created, &updated); err != nil {
					continue
				}
				samples = append(samples, dashRecent{T: created, Paid: paid, Unpaid: unpaid, Fetched: updated})
			}
			rows.Close()
			if n := len(samples); n > 0 {
				last := samples[n-1]
				d.AsOf = last.T
				d.Traffic = dashTraffic{
					PaidBytes: last.Paid, UnpaidBytes: last.Unpaid,
					/* two decimals: the theme templates print these directly into
					   "N TB", so the payload carries the display value */
					PaidTb:   round2(float64(last.Paid) / 1e12),
					UnpaidTb: round2(float64(last.Unpaid) / 1e12),
				}
				h.RowsTotal = n
				h.Range = []string{samples[0].T, last.T}
				/* the long series is downsampled to one sample per 2-hour bucket so
				   the page stays light. Bucket by time, not by clock minute: the
				   poll interval is configurable, and a 1h interval puts every
				   sample on minute 0, which a minute-based filter would drop */
				lastBucket := int64(-1)
				for i, s := range samples {
					keep := i == n-1
					if ts, err := time.Parse(time.RFC3339, s.T); err == nil {
						if b := ts.Unix() / 7200; b != lastBucket {
							keep = true
							lastBucket = b
						}
					}
					if keep {
						h.Series = append(h.Series, dashSample{T: s.T, Paid: s.Paid, Unpaid: s.Unpaid})
					}
				}
				start := n - 30
				if start < 0 {
					start = 0
				}
				for i := n - 1; i >= start; i-- {
					h.Recent = append(h.Recent, samples[i])
				}
			}
		}
	}

	/* epochs */
	var (
		epochs []epochView
		sn     snEpoch
		snAt   time.Time
	)
	if db != nil {
		if v, err := readEpochs(db, 200); err == nil {
			epochs = v
		}
		if v, at, err := readSNEpoch(db); err == nil {
			sn, snAt = v, at
		}
	}
	var total, best float64
	withPoints, finalized := 0, 0
	for _, e := range epochs {
		total += e.Points
		if e.Points > best {
			best, d.Points.BestEpoch = e.Points, e.Epoch
		}
		if e.Points > 0 {
			withPoints++
			if d.Alpha.FirstPayingEpoch == 0 || e.Epoch < d.Alpha.FirstPayingEpoch {
				d.Alpha.FirstPayingEpoch = e.Epoch
			}
		}
		if e.Finalized == 1 {
			finalized++
		}
		d.Epochs = append(d.Epochs, dashEpochRow{
			Epoch: e.Epoch, Points: e.Points, ShareBps: e.ShareBps,
			Alpha: e.Alpha, Settlement: e.Settlement, ServedBytes: e.ServedBytes,
			StartMillis: e.StartMillis, EndMillis: e.EndMillis,
			ReportedPriceUsd:       e.ReportedPriceUsd,
			ReportedPriceCandleMs:  e.ReportedPriceCandleMs,
			ReportedPriceFetchedMs: e.ReportedPriceFetchedMs,
		})
	}
	d.Points = dashPoints{
		Total: total, EpochsWithPoints: withPoints,
		EpochsFinalized: finalized, BestEpoch: d.Points.BestEpoch, BestPoints: best,
	}
	if len(epochs) > 0 {
		d.Wallet.FromEpoch = epochs[len(epochs)-1].Epoch
		d.Wallet.ThroughEpoch = epochs[0].Epoch
	}

	/* epoch geometry, with the head estimated because the coordinator does not
	   report one: epoch N+1 starts where N ended, and the epoch length is known */
	if sn.Epoch > 0 {
		if len(epochs) > 0 && epochs[0].Epoch > sn.Epoch {
			/* the history moved past the stored geometry when a poll's
			   geometry fetch was rejected: do not present the older epoch
			   as open or derive its phase, head and close time from it */
			d.Epoch = dashEpoch{
				Known:     true,
				N:         epochs[0].Epoch,
				NextEpoch: epochs[0].Epoch + 1,
				Phase:     "unknown",
				HeadKnown: false,
				Note:      "Epoch geometry is stale: the stored history is ahead of the live geometry, so the position and close time are unknown until the next geometry fetch succeeds.",
			}
			d.Alpha.ThisEpoch = "unknown"
		} else {
			end := sn.EarningEnd
			if end == 0 {
				end = sn.earningEndBlock()
			}
			/* a block read from the chain is a measurement, the served-bytes sample
			   is an older one, and an estimate from the previous epoch's end is the
			   last resort; with none of them the position is unknown */
			liveBlock := int64(0)
			if doc, age, ok := peekPrice(); ok && age <= 5*time.Minute {
				liveBlock = doc.Block
			}
			now := time.Now()
			blockSecs := servedBlockSeconds(db, now)
			headResult := epochHeadFrom(sn, liveBlock, recentServedBlock(db, now), epochs, now, blockSecs)
			head := headResult.Block
			left := end - head
			if left < 0 {
				left = 0
			}
			phase := "earning"
			switch {
			case head >= sn.Finalize:
				phase = "finalized"
			case head >= sn.CommitBlock:
				phase = "committing"
			case head >= end:
				phase = "root posting"
			}
			d.Epoch = dashEpoch{
				Known: true,
				N:     sn.Epoch, NextEpoch: sn.Epoch + 1, Phase: phase,
				StartBlock: sn.StartBlock, EarningEndBlock: end,
				CommitBlock: sn.CommitBlock, FinalizeBlock: sn.Finalize,
				TBlocks: sn.TEpochBlock, BlockSeconds: blockSecs,
				HeadKnown: headResult.Known,
				Note:      epochNote(sn, epochs, headResult, time.Now()),
				Head:      head, ElapsedBlocks: head - sn.StartBlock, LeftBlocks: left,
				Pct:             percent(head-sn.StartBlock, sn.TEpochBlock),
				EpochLengthDays: float64(sn.TEpochBlock*blockSecs) / 86400,
			}
			if headResult.Known {
				d.Epoch.CloseAt = now.Add(time.Duration(left) * time.Duration(blockSecs) * time.Second).UTC().Format("Mon 02 Jan 15:04 MST")
				d.Epoch.CommitIn = humanBlocksAt(sn.CommitBlock-head, blockSecs)
				d.Epoch.FinalizeIn = humanBlocksAt(sn.Finalize-head, blockSecs)
			}
			_ = snAt
			d.Alpha.ThisEpoch = "pending finalize"
			if phase == "finalized" {
				d.Alpha.ThisEpoch = "finalized"
			}
		}
	}

	/* price: read the cache only. A cold cache leaves the section empty rather
	   than making the request wait on two upstreams */
	if doc, _, ok := peekPrice(); ok {
		d.Price = dashPrice{
			AlphaUSD: doc.AlphaUSD, TaoUSD: doc.TAOUSD, Change24h: doc.Change24h,
			MarketCap: doc.MarketCap, FDV: doc.FDV, Pool: doc.Pool,
			Source: doc.Source, FetchedAt: doc.FetchedAt,
			SourceFamily: doc.SourceFamily, SourceEndpoint: doc.SourceEndpoint, Block: doc.Block,
			SupplySource: doc.SupplySource, ChangeSource: doc.ChangeSource,
			AlphaTAO: doc.AlphaTAO, TaoUSDSource: doc.TAOUSDSource, Fallback: doc.Fallback,
			PoolState: doc.PoolState,
		}
		for cur, rate := range doc.FX {
			d.FX[cur] = rate
		}
	}

	/* legacy USDC archive and the wallet the payouts name */
	var usdcTotal float64
	var legacyCount int
	var lastPay string
	/* the refresh handler replaces this slice under payoutCacheMu, and this
	   runs on the request goroutine: copy the header under the lock */
	payoutCacheMu.RLock()
	payouts := make([]payoutRecord, len(payoutCache))
	copy(payouts, payoutCache)
	payoutCacheMu.RUnlock()
	paidChains := map[string]bool{}
	for _, p := range payouts {
		chain := p.Blockchain
		typ := p.TokenType
		if typ == "" {
			typ = "USDC"
		}
		pays = append(pays, dashPay{
			Amount: p.knownAmount(), Type: typ, Chain: chain, Completed: p.Completed, Canceled: p.Canceled,
			Create: p.CreateTime, Pay: p.PaymentTime, Tx: p.TxHash,
			Bytes: p.PayoutByteCount, Points: p.PointsEarned,
		})
		if p.Completed && !p.Canceled {
			paidChains[p.Blockchain] = true
			// an unknown amount is neither summed nor counted
			if !p.AmountUnknown {
				usdcTotal += p.TokenAmount
				legacyCount++
			}
			if p.PaymentTime > lastPay {
				lastPay = p.PaymentTime
			}
		}
		if d.Wallet.Payout == "" && p.WalletAddress != "" {
			d.Wallet.Payout = p.WalletAddress
		}
	}
	if lastPay != "" {
		if ts, err := time.Parse(time.RFC3339, lastPay); err == nil {
			lastPay = ts.UTC().Format("2006-01-02")
		}
	}
	d.Wallet = walletLookups.get(token, walletLookupWait, lookupWallet).withStored(d.Wallet)
	d.Legacy = dashLegacy{Usdc: usdcTotal, Count: legacyCount, Last: lastPay, Network: legacyNetwork(paidChains)}
	return d, h, pays
}

// lookupWallet reads the wallet figures: the coldkey from the account API, then
// its free TAO and its SN25 position from the chain.
func lookupWallet(token string) dashWallet {
	var w dashWallet
	w.Scope = "network"
	if rec, err := fetchSNWallet(token); err == nil && rec != nil {
		w.Coldkey = rec.ColdkeySS58
		if rec.ConsentScope != "" {
			w.Scope = rec.ConsentScope
		}
		if rec.FromEpoch > 0 {
			w.FromEpoch = rec.FromEpoch
		}
		if rec.ThroughEpoch > 0 {
			w.ThroughEpoch = rec.ThroughEpoch
		}
	} else if err != nil {
		fmt.Printf("[wallet] sn/wallet failed: %v\n", err)
	}
	if bal := fetchBalances(w.Coldkey); bal.Known {
		w.TaoFree = bal.TaoFree
		w.BalanceKnown = true
	}
	/* the SN25 position is the number that matters on this subnet, so it is read
	   independently of the free TAO: either can fail without hiding the other */
	if a, ok := fetchAlphaStake(w.Coldkey); ok {
		w.AlphaStake = a
		w.AlphaKnown = true
		w.Netuid = snNetuid
	}
	return w
}

// withStored fills what the lookup does not carry from the stored figures.
func (w dashWallet) withStored(stored dashWallet) dashWallet {
	w.Payout = stored.Payout
	if w.FromEpoch == 0 {
		w.FromEpoch = stored.FromEpoch
	}
	if w.ThroughEpoch == 0 {
		w.ThroughEpoch = stored.ThroughEpoch
	}
	return w
}

// walletLookupWait bounds how long a page read waits for the wallet figures.
// The lookups go one after another with 20-second timeouts, so a hung upstream
// would otherwise hold every page past the browser's own deadline.
const walletLookupWait = 3 * time.Second

// walletLookupState runs one lookup at a time, shared by every reader. A reader
// that stops waiting gets the last figures, and the lookup goes on for the next.
type walletLookupState struct {
	mu     sync.Mutex
	flight chan struct{}
	token  string
	last   dashWallet
}

var walletLookups walletLookupState

func (s *walletLookupState) get(token string, wait time.Duration, lookup func(string) dashWallet) dashWallet {
	s.mu.Lock()
	if s.token != token {
		s.token, s.last = token, dashWallet{Scope: "network"}
	}
	done := s.flight
	if done == nil {
		done = make(chan struct{})
		s.flight = done
		go func() {
			defer func() {
				s.mu.Lock()
				s.flight = nil
				s.mu.Unlock()
				close(done)
			}()
			defer logPanic("wallet lookup")
			w := lookup(token)
			s.mu.Lock()
			if s.token == token {
				s.last = w
			}
			s.mu.Unlock()
		}()
	}
	s.mu.Unlock()
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-done:
	case <-t.C:
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.token != token {
		return dashWallet{Scope: "network"}
	}
	return s.last
}

// round2 keeps a display figure at two decimals so a template that prints it
// directly cannot show sixteen.
func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func percent(part, whole int64) float64 {
	if whole <= 0 {
		return 0
	}
	p := float64(part) / float64(whole) * 100
	if p < 0 {
		return 0
	}
	if p > 100 {
		return 100
	}
	return p
}

func humanBlocks(blocks int64) string { return humanBlocksAt(blocks, blockSeconds) }

/* humanBlocksAt renders a block countdown at the chain's measured block time */
func humanBlocksAt(blocks, seconds int64) string {
	if blocks <= 0 {
		return "0m"
	}
	if seconds <= 0 {
		seconds = blockSeconds
	}
	s := blocks * seconds
	d, h, m := s/86400, (s%86400)/3600, (s%3600)/60
	switch {
	case d > 0:
		return fmt.Sprintf("%dd %dh", d, h)
	case h > 0:
		return fmt.Sprintf("%dh %dm", h, m)
	default:
		return fmt.Sprintf("%dm", m)
	}
}

// renderIndex serves the page with its three data objects filled in. The markup
// is the approved build, untouched; only the placeholders are replaced.
func renderIndex(db *sql.DB, token string) []byte {
	d, h, p := buildDashData(db, token)
	enc := func(v interface{}) string {
		b, err := json.Marshal(v)
		if err != nil {
			return "null"
		}
		/* keep a stray "</script>" in any string from closing the block early */
		return strings.ReplaceAll(string(b), "</", "<\\/")
	}
	/* one pass, so a placeholder that appears inside the data cannot be
	   substituted again by a later step */
	out := strings.NewReplacer(
		"__D__", enc(d),
		"__HIST__", enc(h),
		"__PAY__", enc(p),
	).Replace(indexHTML)
	return []byte(out)
}

// legacyNetwork names the chain of the completed legacy payments. It does not
// guess: more than one is mixed, and none or a blank name is unknown.
func legacyNetwork(chains map[string]bool) string {
	if len(chains) > 1 {
		return "mixed"
	}
	for c := range chains {
		if c != "" {
			return c
		}
	}
	return "unknown"
}
