package main

// run and serve share one SQLite database and start together: the TAO schema
// migration must survive both services seeing the same missing column or
// marker. Each service opens its own handle, as it does in the app.

import (
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
)

/*
oldTaoPriceCandles is the pre-migration layout: no endpoint, kind, carried or

	granularity column.
*/
const oldTaoPriceCandles = `CREATE TABLE tao_price_candles (
	timeframe TEXT NOT NULL, ts INTEGER NOT NULL, source TEXT NOT NULL DEFAULT 'coingecko',
	open REAL NOT NULL, high REAL NOT NULL, low REAL NOT NULL, close REAL NOT NULL,
	fetched_at INTEGER NOT NULL, PRIMARY KEY (timeframe, ts, source))`

// A failed ALTER is harmless only when the column is there now; with the column
// still missing the migration must report the real failure.
func TestTaoColumnAfterAlterFailed(t *testing.T) {
	db, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "tao.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	if _, err := db.Exec(oldTaoPriceCandles); err != nil {
		t.Fatal(err)
	}
	dup := errors.New("duplicate column name: endpoint")
	if err := taoColumnAfterAlterFailed(db, "tao_price_candles", "endpoint", dup); err == nil {
		t.Fatal("a missing column was treated as migrated")
	}
	if _, err := db.Exec(`ALTER TABLE tao_price_candles ADD COLUMN endpoint TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatal(err)
	}
	if err := taoColumnAfterAlterFailed(db, "tao_price_candles", "endpoint", dup); err != nil {
		t.Fatalf("a column the other service added was an error: %v", err)
	}
}

// Both services can see the same missing columns and race to add them; neither
// start may abort on the loser's duplicate-column ALTER or the migration marker.
func TestEnsureTaoPriceSchemaToleratesConcurrentStart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tao.db")
	open := func() *sql.DB {
		db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { db.Close() })
		return db
	}
	first := open()
	if _, err := first.Exec(oldTaoPriceCandles); err != nil {
		t.Fatal(err)
	}
	dbs := []*sql.DB{first, open(), open(), open()}
	start := make(chan struct{})
	errs := make(chan error, len(dbs))
	var wg sync.WaitGroup
	for _, db := range dbs {
		wg.Add(1)
		go func(db *sql.DB) {
			defer wg.Done()
			<-start
			errs <- ensureTaoPriceSchema(db)
		}(db)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Errorf("concurrent schema start: %v", err)
		}
	}
	for _, col := range []string{"endpoint", "kind", "carried", "granularity", "fetched_ns"} {
		if has, err := tableHasColumn(first, "tao_price_candles", col); err != nil || !has {
			t.Errorf("column %s: present=%v err=%v", col, has, err)
		}
	}
}

// seedOldLayoutOHLC stores one row in the pre-migration CoinGecko OHLC layout
// the cleanup is meant to remove.
func seedOldLayoutOHLC(t *testing.T, db *sql.DB) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO tao_price_candles
		(timeframe, ts, source, endpoint, kind, open, high, low, close, fetched_at, carried, granularity)
		VALUES ('4d', 345600, 'coingecko', '', 'OHLC candle', 1, 1, 1, 1, 0, 0, 345600)`); err != nil {
		t.Fatal(err)
	}
}

func countCoinGeckoOHLC(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRow(`SELECT count(*) FROM tao_price_candles WHERE source = 'coingecko' AND kind = 'OHLC candle'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// The delete and the migration marker are one transaction. A marker write that
// fails must leave the rows in place, and once the marker is written no later
// run may delete rows written by the new layout.
func TestTaoCleanupDeleteAndMarkerAreOneTransaction(t *testing.T) {
	db := taoTestDB(t)
	/* put the database back before the migration */
	if _, err := db.Exec(`DELETE FROM tao_schema_migrations`); err != nil {
		t.Fatal(err)
	}
	seedOldLayoutOHLC(t, db)
	if _, err := db.Exec(`CREATE TRIGGER block_marker BEFORE INSERT ON tao_schema_migrations
		BEGIN SELECT RAISE(ABORT, 'marker blocked'); END`); err != nil {
		t.Fatal(err)
	}
	if err := cleanupCoinGeckoOHLCSlots(db); err == nil {
		t.Fatal("a blocked marker write was reported as applied")
	}
	if n := countCoinGeckoOHLC(t, db); n != 1 {
		t.Fatalf("the delete was not rolled back with the marker: %d rows left", n)
	}
	if _, err := db.Exec(`DROP TRIGGER block_marker`); err != nil {
		t.Fatal(err)
	}
	if err := cleanupCoinGeckoOHLCSlots(db); err != nil {
		t.Fatalf("cleanup: %v", err)
	}
	if n := countCoinGeckoOHLC(t, db); n != 0 {
		t.Fatalf("the old layout was not removed: %d rows left", n)
	}
	/* a row written after the migration belongs to the new layout */
	seedOldLayoutOHLC(t, db)
	if err := cleanupCoinGeckoOHLCSlots(db); err != nil {
		t.Fatalf("second cleanup: %v", err)
	}
	if n := countCoinGeckoOHLC(t, db); n != 1 {
		t.Fatalf("a post-migration row was deleted by the cleanup: %d rows left", n)
	}
}
