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

func seedCandle(t *testing.T, db *sql.DB, tf string, ts int64, close float64) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO price_candles (timeframe, ts, open, high, low, close, volume, fetched_at)
		VALUES (?, ?, 1, 1, 1, ?, 1, ?)`, tf, ts, close, ts+candleSteps[tf]+60); err != nil {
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
	want := reportedPrice{Close: 0.45, Timeframe: "1h", CandleTs: now - 3600, FetchedAt: now + 60}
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
		*e.ReportedPriceCandleMs != (now-3600)*1000 || *e.ReportedPriceFetchedMs != (now+60)*1000 {
		t.Fatalf("epoch view price: %+v", e)
	}
	d, _, _ := buildDashData(db, "")
	if len(d.Epochs) != 1 || d.Epochs[0].ReportedPriceUsd == nil || *d.Epochs[0].ReportedPriceUsd != 0.45 {
		t.Fatalf("dashboard row: %+v", d.Epochs)
	}
}

// With no hourly candle the 5 minute one is used, then the daily one.
func TestReportedPrice_TimeframeFallback(t *testing.T) {
	db := servedTestDB(t)
	now := priceNow.Unix()
	seedCandle(t, db, "1d", now-2*86400, 0.30)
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

// No candle means no price, and the epoch is still stored.
func TestReportedPrice_NoCandleLeavesNull(t *testing.T) {
	db := servedTestDB(t)
	/* an open candle only: not closed, so not a price */
	seedCandle(t, db, "1h", priceNow.Unix()-60, 1.0)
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

// Epochs whose alpha was already there, stored before this feature or first
// seen with alpha set, get no price.
func TestReportedPrice_NoBackfill(t *testing.T) {
	db := servedTestDB(t)
	seedCandle(t, db, "1h", priceNow.Unix()-7200, 0.5)
	if _, err := db.Exec(`INSERT INTO epoch_stats (epoch, points, share_bps, alpha_rao, settlement, start_millis, end_millis, finalized, updated_at)
		VALUES (7, 1, 1, 100, 'v2', 1, 2, 1, 'x')`); err != nil {
		t.Fatal(err)
	}
	mustStore(t, db, priceNow, priceEpoch(7, rao(100)), priceEpoch(8, rao(200)))
	if got := priceEvents(t, db); len(got) != 0 {
		t.Fatalf("backfilled a price: %+v", got)
	}
	d, _, _ := buildDashData(db, "")
	for _, e := range d.Epochs {
		if e.ReportedPriceUsd != nil || e.ReportedPriceCandleMs != nil || e.ReportedPriceFetchedMs != nil {
			t.Fatalf("epoch %d got a price: %+v", e.Epoch, e)
		}
	}
}

// The page says what the price is and is not.
func TestIndexHTML_ReportedPriceNote(t *testing.T) {
	section := sliceBetween(t, indexHTML, `<div id="section-payouts" class="section">`, `<div id="section-webhook" class="section">`)
	for _, want := range []string{
		"<th class=\"text-right\">Price when reported</th>",
		"<th class=\"text-right\">Value when reported</th>",
		"Price is the alpha price at the end of the newest completed interval when the amount first appeared, not the exact on-chain payout price. Older epochs have no stored price.",
	} {
		if strings.Count(section, want) != 1 {
			t.Errorf("payout section: want exactly one %q", want)
		}
	}
	if strings.Contains(strings.ToLower(section), "payout price<") {
		t.Error("the stored price must not be called a payout price")
	}
}
