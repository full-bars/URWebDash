package main

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// fetchEpochsFrom serves body as /account/epochs and returns the decoded rows.
func fetchEpochsFrom(t *testing.T, body string) []epochRow {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	old := coordBaseURL
	coordBaseURL = srv.URL
	t.Cleanup(func() { coordBaseURL = old })
	rows, err := fetchEpochs("tok", 1)
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	return rows
}

// storedRao reads alpha_rao back as an integer, so the check is exact.
func storedRao(t *testing.T, db *sql.DB, epoch int64) sql.NullInt64 {
	t.Helper()
	var v sql.NullInt64
	if err := db.QueryRow(`SELECT alpha_rao FROM epoch_stats WHERE epoch=?`, epoch).Scan(&v); err != nil {
		t.Fatalf("query epoch %d: %v", epoch, err)
	}
	return v
}

func TestAmountRaoStringIsStoredAndShownAsAlpha(t *testing.T) {
	rows := fetchEpochsFrom(t, `{"epochs":[{"epoch":9,"points":1,"amount_rao":"700"}]}`)
	db := testDB(t)
	if err := storeEpochs(db, rows, time.Now()); err != nil {
		t.Fatalf("store: %v", err)
	}
	if got := storedRao(t, db, 9); !got.Valid || got.Int64 != 700 {
		t.Fatalf("stored rao = %+v, want 700", got)
	}
	views, err := readEpochs(db, 5)
	if err != nil {
		t.Fatalf("read: %v", err)
	}
	if views[0].Alpha == nil || *views[0].Alpha != 700/raoPerAlpha {
		t.Fatalf("alpha = %v, want %v", views[0].Alpha, 700/raoPerAlpha)
	}
}

// 2^53+1 is the first integer float64 cannot hold, so an exact result shows
// the value never went through float64.
func TestAmountRaoLargeValueIsExact(t *testing.T) {
	rows := fetchEpochsFrom(t, `{"epochs":[{"epoch":9,"amount_rao":"9007199254740993"}]}`)
	if rows[0].AlphaRao == nil || *rows[0].AlphaRao != 9007199254740993 {
		t.Fatalf("rao = %v, want 9007199254740993", rows[0].AlphaRao)
	}
	db := testDB(t)
	if err := storeEpochs(db, rows, time.Now()); err != nil {
		t.Fatalf("store: %v", err)
	}
	if got := storedRao(t, db, 9); got.Int64 != 9007199254740993 {
		t.Fatalf("stored rao = %d, want 9007199254740993", got.Int64)
	}
}

func TestAmountRaoMissingStaysNull(t *testing.T) {
	for _, body := range []string{
		`{"epochs":[{"epoch":9,"points":1}]}`,
		`{"epochs":[{"epoch":9,"points":1,"amount_rao":null}]}`,
	} {
		rows := fetchEpochsFrom(t, body)
		if rows[0].AlphaRao != nil {
			t.Fatalf("%s: rao = %d, want nil", body, *rows[0].AlphaRao)
		}
		db := testDB(t)
		if err := storeEpochs(db, rows, time.Now()); err != nil {
			t.Fatalf("store: %v", err)
		}
		if got := storedRao(t, db, 9); got.Valid {
			t.Fatalf("%s: stored rao = %d, want NULL", body, got.Int64)
		}
	}
}

func TestLegacyAlphaRaoStillRead(t *testing.T) {
	rows := fetchEpochsFrom(t, `{"epochs":[{"epoch":9,"alpha_rao":1234500000}]}`)
	if rows[0].AlphaRao == nil || *rows[0].AlphaRao != 1234500000 {
		t.Fatalf("rao = %v, want 1234500000", rows[0].AlphaRao)
	}
}

func TestAmountRaoWinsOverLegacy(t *testing.T) {
	rows := fetchEpochsFrom(t, `{"epochs":[{"epoch":9,"amount_rao":"700","alpha_rao":5}]}`)
	if rows[0].AlphaRao == nil || *rows[0].AlphaRao != 700 {
		t.Fatalf("rao = %v, want 700", rows[0].AlphaRao)
	}
}

// A bad value leaves only its own row unknown. The rest of the document and
// the other rows still decode.
func TestAmountRaoInvalidLeavesAlphaUnknown(t *testing.T) {
	for _, bad := range []string{
		`"9223372036854775808"`, // int64 max + 1
		`"-1"`,
		`"7e2"`,
		`"1.5"`,
		`"abc"`,
		`""`,
		`true`,
	} {
		rows := fetchEpochsFrom(t, `{"epochs":[{"epoch":9,"amount_rao":`+bad+`},{"epoch":8,"amount_rao":"700"}]}`)
		if len(rows) != 2 {
			t.Fatalf("%s: got %d rows, want 2", bad, len(rows))
		}
		if rows[0].AlphaRao != nil {
			t.Errorf("%s: rao = %d, want nil", bad, *rows[0].AlphaRao)
		}
		if rows[1].AlphaRao == nil || *rows[1].AlphaRao != 700 {
			t.Errorf("%s: neighbour row lost its rao: %v", bad, rows[1].AlphaRao)
		}
		db := testDB(t)
		if err := storeEpochs(db, rows, time.Now()); err != nil {
			t.Fatalf("%s: store: %v", bad, err)
		}
		if got := storedRao(t, db, 9); got.Valid {
			t.Errorf("%s: stored rao = %d, want NULL", bad, got.Int64)
		}
	}
}
