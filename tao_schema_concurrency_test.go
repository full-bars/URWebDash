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
	if err := taoColumnAfterAlterFailed(db, "endpoint", dup); err == nil {
		t.Fatal("a missing column was treated as migrated")
	}
	if _, err := db.Exec(`ALTER TABLE tao_price_candles ADD COLUMN endpoint TEXT NOT NULL DEFAULT ''`); err != nil {
		t.Fatal(err)
	}
	if err := taoColumnAfterAlterFailed(db, "endpoint", dup); err != nil {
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
	for _, col := range []string{"endpoint", "kind", "carried", "granularity"} {
		if has, err := tableHasColumn(first, "tao_price_candles", col); err != nil || !has {
			t.Errorf("column %s: present=%v err=%v", col, has, err)
		}
	}
}
