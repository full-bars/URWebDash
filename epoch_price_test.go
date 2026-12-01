package main

import (
	"database/sql"
	"strings"
	"testing"
	"time"
)

var priceNow = time.Unix(1_700_100_000, 0)

func priceEpoch(epoch int64, alphaRao *int64) epochRow {
	return epochRow{Epoch: epoch, Points: 2, ShareBps: 10, AlphaRao: alphaRao,
		Settlement: "v2", StartMillis: 1, EndMillis: 2}
}

func rao(v int64) *int64 { return &v }

/* seedCandle stores a closed row of geckoterminal, fetched when its interval ended */
func seedCandle(t *testing.T, db *sql.DB, tf string, ts int64, close float64) {
	t.Helper()
	seedCandleAt(t, db, tf, ts, close, ts+candleSteps[tf])
}

/* seedCandleAt is seedCandle with an explicit fetch time */
func seedCandleAt(t *testing.T, db *sql.DB, tf string, ts int64, close float64, fetchedAt int64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, open, high, low, close, volume, fetched_at)
		VALUES (?, ?, 1, 1, 1, ?, 1, ?)`, tf, ts, close, fetchedAt); err != nil {
		t.Fatal(err)
	}
}

func priceEvents(t *testing.T, db *sql.DB) []reportedPrice {
	t.Helper()
	rows, err := db.Query(`SELECT close, timeframe, candle_ts, fetched_at FROM epoch_reported_price ORDER BY epoch`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []reportedPrice
	for rows.Next() {
		var p reportedPrice
		if err := rows.Scan(&p.Close, &p.Timeframe, &p.CandleTs, &p.FetchedAt); err != nil {
			t.Fatal(err)
		}
		out = append(out, p)
	}
	return out
}

func mustStore(t *testing.T, db *sql.DB, now time.Time, rows ...epochRow) {
	t.Helper()
	if err := storeEpochs(db, rows, now); err != nil {
		t.Fatal(err)
	}
}

// The poll that first carries an epoch's alpha stores one price, and later
// polls, refreshes and newer candles do not touch it.
func TestReportedPrice_FirstAlphaStoresOnce(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	/* the newest 1h candle is still open, so the one before it is used */
	seedCandle(t, db, "1h", now-2*3600, 0.40)
	seedCandle(t, db, "1h", now-3600, 0.45)
	seedCandle(t, db, "1h", now-60, 9.99)
	seedCandle(t, db, "5m", now-600, 7.77)

	mustStore(t, db, priceNow, priceEpoch(5, nil))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("no alpha yet, want no price: %+v", got)
	}
	mustStore(t, db, priceNow, priceEpoch(5, rao(2_000_000_000)))
	want := reportedPrice{Close: 0.45, Timeframe: "1h", CandleTs: now - 3600, FetchedAt: now}
	if got := priceEvents(t, db); len(got) != 1 || got[0] != want {
		t.Fatalf("want one event %+v, got %+v", want, got)
	}

	/* a later candle and repeated ingests leave the first observation alone */
	seedCandle(t, db, "1h", now, 5.00)
	later := priceNow.Add(3 * time.Hour)
	mustStore(t, db, later, priceEpoch(5, rao(2_000_000_000)))
	mustStore(t, db, later, priceEpoch(5, nil))
	mustStore(t, db, later, priceEpoch(5, rao(2_000_000_000)))
	if got := priceEvents(t, db); len(got) != 1 || got[0] != want {
		t.Fatalf("repeat ingest changed the price: %+v", got)
	}

	eps, err := readEpochs(db, 10)
	if err != nil || len(eps) != 1 {
		t.Fatalf("readEpochs: %v %+v", err, eps)
	}
	e := eps[0]
	if e.ReportedPriceUsd == nil || *e.ReportedPriceUsd != 0.45 ||
		*e.ReportedPriceCandleMs != (now-3600)*1000 || *e.ReportedPriceFetchedMs != now*1000 {
		t.Fatalf("epoch view price: %+v", e)
	}
	d, _, _ := buildDashData(db, "")
	if len(d.Epochs) != 1 || d.Epochs[0].ReportedPriceUsd == nil || *d.Epochs[0].ReportedPriceUsd != 0.45 {
		t.Fatalf("dashboard row: %+v", d.Epochs)
	}
}

// With no five-minute candle the hourly one is used, then the daily one.
func TestReportedPrice_TimeframeFallback(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandle(t, db, "1d", now-90000, 0.30) /* closed an hour before the 5m close */
	seedCandle(t, db, "5m", now-900, 0.35)
	mustStore(t, db, priceNow, priceEpoch(1, nil), priceEpoch(2, nil))
	mustStore(t, db, priceNow, priceEpoch(1, rao(1)))
	if _, err := db.Exec(`DELETE FROM price_candles WHERE timeframe = '5m'`); err != nil {
		t.Fatal(err)
	}
	mustStore(t, db, priceNow, priceEpoch(2, rao(1)))
	got := priceEvents(t, db)
	if len(got) != 2 || got[0].Timeframe != "5m" || got[0].Close != 0.35 ||
		got[1].Timeframe != "1d" || got[1].Close != 0.30 {
		t.Fatalf("fallback order: %+v", got)
	}
}

// The stored price is the newest closed candle across the timeframes, not the
// first timeframe that has one, and a close more than two hours old is not
// stored at all.
func TestReportedPrice_NewestAcrossTimeframes(t *testing.T) {
	now := priceNow.Unix()
	for _, tc := range []struct {
		name string
		seed func(t *testing.T, db *sql.DB)
		want *reportedPrice
	}{
		{
			name: "5m newer than 1h",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1h", now-7200, 0.40)
				seedCandle(t, db, "5m", now-300, 0.35)
			},
			want: &reportedPrice{Close: 0.35, Timeframe: "5m", CandleTs: now - 300, FetchedAt: now},
		},
		{
			name: "1h newer than 5m",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1h", now-3600, 0.45)
				seedCandle(t, db, "5m", now-600, 0.40)
			},
			want: &reportedPrice{Close: 0.45, Timeframe: "1h", CandleTs: now - 3600, FetchedAt: now},
		},
		{
			name: "tie prefers the coarser hour",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1h", now-3600, 0.45)
				seedCandle(t, db, "5m", now-300, 0.35)
			},
			want: &reportedPrice{Close: 0.45, Timeframe: "1h", CandleTs: now - 3600, FetchedAt: now},
		},
		{
			name: "tie prefers the coarser day",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1d", now-86400, 0.30)
				seedCandle(t, db, "1h", now-3600, 0.45)
			},
			want: &reportedPrice{Close: 0.30, Timeframe: "1d", CandleTs: now - 86400, FetchedAt: now},
		},
		{
			name: "a fresh daily close is used alone",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1d", now-90000, 0.30)
			},
			want: &reportedPrice{Close: 0.30, Timeframe: "1d", CandleTs: now - 90000, FetchedAt: now - 3600},
		},
		{
			name: "a close older than the age bound is not stored",
			seed: func(t *testing.T, db *sql.DB) {
				seedCandle(t, db, "1d", now-3*86400, 0.30)
				seedCandle(t, db, "1h", now-4*3600, 0.40)
			},
			want: nil,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := servedTestDB(t)
			tc.seed(t, db)
			mustStore(t, db, priceNow, priceEpoch(1, nil))
			mustStore(t, db, priceNow, priceEpoch(1, rao(1)))
			got := priceEvents(t, db)
			if tc.want == nil {
				if len(got) != 0 {
					t.Fatalf("want no price, got %+v", got)
				}
				return
			}
			if len(got) != 1 || got[0] != *tc.want {
				t.Fatalf("want one event %+v, got %+v", *tc.want, got)
			}
		})
	}
}

// A candle the warmer stored after this epoch's clock is not used: a stored
// epoch price is never revisited, so a fetch that lands while the epoch
// transaction waits for the write lock must not decide it.
func TestReportedPrice_IgnoresCandleFetchedAfterNow(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandleAt(t, db, "1h", now-3600, 0.45, now+5)
	seedCandleAt(t, db, "1h", now-7200, 0.40, now-3600)
	mustStore(t, db, priceNow, priceEpoch(9, nil))
	mustStore(t, db, priceNow, priceEpoch(9, rao(1)))
	got := priceEvents(t, db)
	want := reportedPrice{Close: 0.40, Timeframe: "1h", CandleTs: now - 7200, FetchedAt: now - 3600}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("want %+v, got %+v", want, got)
	}
}

// A zero close is not a price, so the newest usable closed candle is used.
func TestReportedPrice_IgnoresZeroClose(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandle(t, db, "1h", now-3600, 0)
	seedCandle(t, db, "1h", now-7200, 0.40)
	mustStore(t, db, priceNow, priceEpoch(10, nil))
	mustStore(t, db, priceNow, priceEpoch(10, rao(1)))
	got := priceEvents(t, db)
	if len(got) != 1 || got[0].Close != 0.40 || got[0].CandleTs != now-7200 {
		t.Fatalf("want the older usable candle, got %+v", got)
	}
}

// No candle means no price, and the epoch is still stored.
func TestReportedPrice_NoCandleLeavesNull(t *testing.T) {
	db := servedTestDB(t)
	/* an open candle only: not closed, so not a price. It is fetched now, so
	   the close-time check is the only reason the lookup skips it */
	seedCandleAt(t, db, "1h", priceNow.Unix()-60, 1.0, priceNow.Unix())
	mustStore(t, db, priceNow, priceEpoch(3, nil))
	mustStore(t, db, priceNow, priceEpoch(3, rao(5)))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("want no price, got %+v", got)
	}
	eps, err := readEpochs(db, 10)
	if err != nil || len(eps) != 1 || eps[0].Alpha == nil {
		t.Fatalf("epoch not stored: %v %+v", err, eps)
	}
	if eps[0].ReportedPriceUsd != nil || eps[0].ReportedPriceCandleMs != nil || eps[0].ReportedPriceFetchedMs != nil {
		t.Fatalf("want null price, got %+v", eps[0])
	}
	/* a candle that arrives later does not fill the price in after the fact */
	seedCandle(t, db, "1h", priceNow.Unix()-7200, 0.5)
	mustStore(t, db, priceNow, priceEpoch(3, rao(5)))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("late candle made a price: %+v", got)
	}
}

// A first ingest into an empty table carries epochs from before this dashboard
// watched them, so none of them gets a price.
func TestReportedPrice_NoBackfill(t *testing.T) {
	db := servedTestDB(t)
	seedCandle(t, db, "1h", priceNow.Unix()-3600, 0.5)
	mustStore(t, db, priceNow, priceEpoch(7, rao(100)), priceEpoch(8, rao(200)))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("first ingest into an empty table stored a price: %+v", got)
	}
	d, _, _ := buildDashData(db, "")
	for _, e := range d.Epochs {
		if e.ReportedPriceUsd != nil || e.ReportedPriceCandleMs != nil || e.ReportedPriceFetchedMs != nil {
			t.Fatalf("epoch %d got a price: %+v", e.Epoch, e)
		}
	}
}

// A first-seen newer epoch is a transition once the dashboard is watching, and
// an epoch older than the stored maximum is history even when first seen now.
func TestReportedPrice_WatchedNewEpoch(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandle(t, db, "1h", now-3600, 0.5)
	mustStore(t, db, priceNow, priceEpoch(7, rao(100)), priceEpoch(8, rao(200)))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("first ingest into an empty table stored a price: %+v", got)
	}

	later := priceNow.Add(time.Hour)
	mustStore(t, db, later, priceEpoch(9, rao(300)))
	got := priceEvents(t, db)
	want := reportedPrice{Close: 0.5, Timeframe: "1h", CandleTs: now - 3600, FetchedAt: now}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("watched new epoch: want %+v, got %+v", want, got)
	}

	/* an epoch number below the stored maximum is not a transition, and a
	   repeat of an epoch whose alpha was already reported is not one either */
	mustStore(t, db, later, priceEpoch(6, rao(50)), priceEpoch(8, rao(200)))
	if got := priceEvents(t, db); len(got) != 1 {
		t.Fatalf("an older first-seen epoch stored a price: %+v", got)
	}
}

// The page says what the price is and is not.
func TestIndexHTML_ReportedPriceNote(t *testing.T) {
	section := sliceBetween(t, indexHTML, `<div id="section-payouts" class="section">`, `<div id="section-webhook" class="section">`)
	for _, want := range []string{
		"<th class=\"text-right\">Price when reported</th>",
		"<th class=\"text-right\">Value when reported</th>",
		"Price is the alpha price at the end of the newest completed interval when the amount first appeared, not the exact on-chain payout price. Older epochs have no stored price, and neither has an epoch first seen when the newest stored interval ended more than two hours earlier.",
	} {
		if strings.Count(section, want) != 1 {
			t.Errorf("payout section: want exactly one %q", want)
		}
	}
	if strings.Contains(strings.ToLower(section), "payout price<") {
		t.Error("the stored price must not be called a payout price")
	}
}

// A four-hour candle is a reported-price candidate like the other sizes: it was
// missing from the list, so a 4h interval could never be the price. A tie on
// close time still prefers the coarser interval.
func TestReportedPrice_CoarseFourHourTies(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandle(t, db, "1h", now-3600, 0.45)
	seedCandle(t, db, "4h", now-4*3600, 0.44)
	mustStore(t, db, priceNow, priceEpoch(11, nil))
	mustStore(t, db, priceNow, priceEpoch(11, rao(1)))
	got := priceEvents(t, db)
	want := reportedPrice{Close: 0.44, Timeframe: "4h", CandleTs: now - 4*3600, FetchedAt: now}
	if len(got) != 1 || got[0] != want {
		t.Fatalf("want %+v, got %+v", want, got)
	}
}

// The interval's cross-source check decides the price. A top-priority row more
// than 5% off the other sources is an outlier, so the epoch records the row the
// archive serves, with that row's own fetch time.
func TestReportedPrice_UsesTheServedRowNotTheTopSource(t *testing.T) {
	db := servedTestDB(t)
	at := time.Unix(hourTs(10), 0)
	for _, row := range []struct {
		source string
		close  float64
		fetch  int64
	}{
		{sourceBittensorAI, 1.50, at.Unix()},
		{sourceTaostats, 0.80, at.Unix() - 30},
		{sourceGecko, 0.81, at.Unix() - 60},
	} {
		if _, err := db.Exec(`INSERT INTO price_candles
			(timeframe, ts, source, open, high, low, close, volume, fetched_at)
			VALUES ('1h', ?, ?, 1, 1, 1, ?, 1, ?)`,
			hourTs(9), row.source, row.close, row.fetch); err != nil {
			t.Fatalf("seed %s: %v", row.source, err)
		}
	}
	p, ok := newestClosedCandle(db, at)
	if !ok {
		t.Fatal("no price chosen")
	}
	want := reportedPrice{Close: 0.80, Timeframe: "1h", CandleTs: hourTs(9), FetchedAt: at.Unix() - 30}
	if p != want {
		t.Fatalf("chose %+v, want the served taostats row %+v", p, want)
	}
}
