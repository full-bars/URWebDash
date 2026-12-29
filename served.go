package main

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"time"
)

// Served bytes.
//
// GET /account/epochs reports the bytes the network served that the weekly
// operator-block points are shared by:
//
//	epochs[].served_byte_count   one figure per finalized epoch
//	current_epoch                the open epoch so far
//	current_block                the open Sunday-to-Sunday block so far
//
// The running figures follow live traffic only at the server's rollup cadence
// and sit two to three hours behind it. Each carries as_of_millis, the time the
// traffic is counted through. That makes every sample a point on the server's
// clock instead of ours, so the bytes between two distinct as-of times are a
// real interval with a known span. block_samples keeps one row per as-of time
// and the intervals are derived on read.
//
// Nothing here touches wallet_stats.

// servedEpochWire is current_epoch as the server sends it.
type servedEpochWire struct {
	Epoch           int64 `json:"epoch"`
	StartMillis     int64 `json:"start_millis"`
	EndMillis       int64 `json:"end_millis"`
	ServedByteCount int64 `json:"served_byte_count"`
	AsOfMillis      int64 `json:"as_of_millis"`
}

// servedBlockWire is current_block as the server sends it.
type servedBlockWire struct {
	BlockNumber     int64 `json:"block_number"`
	StartMillis     int64 `json:"start_millis"`
	EndMillis       int64 `json:"end_millis"`
	ServedByteCount int64 `json:"served_byte_count"`
	AsOfMillis      int64 `json:"as_of_millis"`
	Epoch           int64 `json:"epoch"`
}

// servedSample is one stored reading of the open block (and, when the server
// sent it, the open epoch) at an as-of time.
type servedSample struct {
	AsOfMillis       int64  `json:"asOfMillis"`
	BlockNumber      int64  `json:"blockNumber"`
	BlockStartMillis int64  `json:"blockStartMillis"`
	BlockEndMillis   int64  `json:"blockEndMillis"`
	BlockEpoch       int64  `json:"blockEpoch"`
	BlockBytes       int64  `json:"blockBytes"`
	Epoch            *int64 `json:"epoch"`
	EpochBytes       *int64 `json:"epochBytes"`
	EpochStartMillis *int64 `json:"epochStartMillis"`
	EpochEndMillis   *int64 `json:"epochEndMillis"`
	// EpochAsOfMillis is current_epoch.as_of_millis, the time EpochBytes is
	// counted through. It can differ from AsOfMillis. Rows stored before it was
	// kept have none.
	EpochAsOfMillis *int64 `json:"epochAsOfMillis"`
}

// Interval kinds.
const (
	servedKindInterval   = "interval"   // bytes between two samples of one block
	servedKindRollover   = "rollover"   // the block changed, so the bytes in between are unknown
	servedKindCorrection = "correction" // the figure went backwards: the server revised it
)

// servedInterval is the traffic between two consecutive as-of times.
type servedInterval struct {
	FromMillis  int64   `json:"fromMillis"`
	ToMillis    int64   `json:"toMillis"`
	BlockNumber int64   `json:"blockNumber"`
	Kind        string  `json:"kind"`
	Bytes       *int64  `json:"bytes"`       // nil unless Kind is "interval"
	BytesPerSec float64 `json:"bytesPerSec"` // 0 unless Kind is "interval"
	// Estimated marks the filled rollover tail. The total bytes are exact,
	// taken from the closed epoch, and the split over time is an estimate.
	// The hourly views also spread a plain interval longer than the measured
	// poll window as an estimate, up to a day, when a later reading gives the
	// exact total on the other side.
	Estimated bool `json:"estimated,omitempty"`
}

func ensureServedSchema(db *sql.DB) error {
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS block_samples (
		as_of_millis INTEGER PRIMARY KEY,
		block_number INTEGER NOT NULL,
		block_start_millis INTEGER NOT NULL DEFAULT 0,
		block_end_millis INTEGER NOT NULL DEFAULT 0,
		block_epoch INTEGER NOT NULL DEFAULT 0,
		block_bytes INTEGER NOT NULL,
		epoch INTEGER,
		epoch_bytes INTEGER,
		fetched_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("served schema: %w", err)
	}
	if _, err := db.Exec(`CREATE TABLE IF NOT EXISTS served_anchor (
		id INTEGER PRIMARY KEY CHECK (id = 1),
		block_start_millis INTEGER NOT NULL,
		legacy_bytes INTEGER NOT NULL,
		method TEXT NOT NULL DEFAULT 'drop',
		computed_at TEXT NOT NULL
	)`); err != nil {
		return fmt.Errorf("served schema: %w", err)
	}
	if err := addColumnIfMissing(db, "served_anchor", "method", "TEXT NOT NULL DEFAULT 'drop'"); err != nil {
		return err
	}
	for _, c := range []string{"epoch_start_millis", "epoch_end_millis", "epoch_as_of_millis"} {
		if err := addColumnIfMissing(db, "block_samples", c, "INTEGER"); err != nil {
			return err
		}
	}
	return addColumnIfMissing(db, "epoch_stats", "served_bytes", "INTEGER")
}

// plausible rejects a reading no real server sends. A bad one must not become
// the baseline every later interval is measured from.
func (b servedBlockWire) plausible() error {
	switch {
	case b.AsOfMillis <= 0:
		return fmt.Errorf("current_block: no as_of_millis")
	case b.BlockNumber <= 0:
		return fmt.Errorf("current_block: no block_number")
	case b.StartMillis <= 0:
		/* a block with no window would key the partial week at 0 */
		return fmt.Errorf("current_block: no start_millis")
	case b.ServedByteCount < 0:
		return fmt.Errorf("current_block: negative served_byte_count %d", b.ServedByteCount)
	}
	return nil
}

// storeServedSample records a reading. It reports whether the row is new, so
// only the writer that inserted it goes on to check it for a spike, the same
// rule wallet_stats follows when a manual refresh races the poller.
func storeServedSample(db *sql.DB, blk servedBlockWire, cur *servedEpochWire, now time.Time) (bool, error) {
	if err := blk.plausible(); err != nil {
		return false, err
	}
	var epoch, epochBytes, epochStart, epochEnd, epochAsOf interface{}
	if cur != nil && cur.ServedByteCount >= 0 && cur.Epoch > 0 {
		epoch, epochBytes = cur.Epoch, cur.ServedByteCount
		if cur.AsOfMillis > 0 {
			epochAsOf = cur.AsOfMillis
		}
		if cur.StartMillis > 0 && cur.EndMillis > cur.StartMillis {
			epochStart, epochEnd = cur.StartMillis, cur.EndMillis
		}
	}
	res, err := db.Exec(`INSERT INTO block_samples
		(as_of_millis, block_number, block_start_millis, block_end_millis, block_epoch,
		 block_bytes, epoch, epoch_bytes, epoch_start_millis, epoch_end_millis,
		 epoch_as_of_millis, fetched_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(as_of_millis) DO NOTHING`,
		blk.AsOfMillis, blk.BlockNumber, blk.StartMillis, blk.EndMillis, blk.Epoch,
		blk.ServedByteCount, epoch, epochBytes, epochStart, epochEnd, epochAsOf, now.UTC().Format(time.RFC3339))
	if err != nil {
		return false, fmt.Errorf("store block sample: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// storeEpochServed records the per-epoch served bytes of finalized epochs.
func storeEpochServed(e txExecer, acc epochAPIAccount) error {
	for _, x := range acc.Epochs {
		if x.ServedByteCount == nil || *x.ServedByteCount < 0 {
			continue
		}
		if _, err := e.Exec(`UPDATE epoch_stats SET served_bytes = ? WHERE epoch = ?`,
			*x.ServedByteCount, x.Epoch); err != nil {
			return fmt.Errorf("store epoch %d served bytes: %w", x.Epoch, err)
		}
	}
	return nil
}

// ingestServed stores everything the served-byte fields of one response carry.
// The epoch rows must already be stored, so their served figure has a row to
// land on. A server that predates the fields sends none and nothing happens.
func ingestServed(db *sql.DB, acc epochAPIAccount, now time.Time) error {
	if err := storeEpochServed(db, acc); err != nil {
		return err
	}
	return ingestServedBlock(db, acc, now)
}

// ingestServedBlock stores the block reading of one response and runs the spike
// check a new row gets. The epoch figures are not touched here: the epoch poll
// commits them with its history and geometry.
func ingestServedBlock(db *sql.DB, acc epochAPIAccount, now time.Time) error {
	if acc.CurrentBlock == nil {
		return nil
	}
	fresh, err := storeServedSample(db, *acc.CurrentBlock, acc.CurrentEpoch, now)
	if err != nil {
		return err
	}
	if fresh {
		fmt.Printf("[served] block %d: %d bytes counted through %s\n",
			acc.CurrentBlock.BlockNumber, acc.CurrentBlock.ServedByteCount,
			time.UnixMilli(acc.CurrentBlock.AsOfMillis).UTC().Format("2006-01-02 15:04"))
		checkServedSpike(db, acc.CurrentBlock.AsOfMillis, now)
	}
	return nil
}

func scanServedSamples(rows *sql.Rows) ([]servedSample, error) {
	defer rows.Close()
	var out []servedSample
	for rows.Next() {
		var s servedSample
		var epoch, epochBytes, epochStart, epochEnd, epochAsOf sql.NullInt64
		if err := rows.Scan(&s.AsOfMillis, &s.BlockNumber, &s.BlockStartMillis, &s.BlockEndMillis,
			&s.BlockEpoch, &s.BlockBytes, &epoch, &epochBytes, &epochStart, &epochEnd, &epochAsOf); err != nil {
			return nil, err
		}
		if epochStart.Valid {
			v := epochStart.Int64
			s.EpochStartMillis = &v
		}
		if epochEnd.Valid {
			v := epochEnd.Int64
			s.EpochEndMillis = &v
		}
		if epochAsOf.Valid {
			v := epochAsOf.Int64
			s.EpochAsOfMillis = &v
		}
		if epoch.Valid {
			v := epoch.Int64
			s.Epoch = &v
		}
		if epochBytes.Valid {
			v := epochBytes.Int64
			s.EpochBytes = &v
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

const servedSampleColumns = `as_of_millis, block_number, block_start_millis, block_end_millis,
	block_epoch, block_bytes, epoch, epoch_bytes, epoch_start_millis, epoch_end_millis,
	epoch_as_of_millis`

// readServedSamples returns the newest limit samples, oldest first.
func readServedSamples(db *sql.DB, limit int) ([]servedSample, error) {
	if limit <= 0 {
		limit = 1
	}
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM (
		SELECT * FROM block_samples ORDER BY as_of_millis DESC LIMIT ?) ORDER BY as_of_millis ASC`, limit)
	if err != nil {
		return nil, err
	}
	return scanServedSamples(rows)
}

// servedIntervals turns consecutive samples into intervals. Two samples of one
// block give the bytes served between their as-of times. A change of block
// leaves a gap unless the closed epoch reports the old week's tail afterwards,
// in which case the gap splits into measured intervals. A figure that went
// backwards is a revision by the server, so neither it nor an unmeasured gap
// is shown as traffic.
func servedIntervals(samples []servedSample) []servedInterval {
	out := make([]servedInterval, 0, len(samples))
	for i := 1; i < len(samples); i++ {
		prev, cur := samples[i-1], samples[i]
		if cur.BlockNumber != prev.BlockNumber {
			if filled, ok := servedRolloverFill(samples, i); ok {
				out = append(out, filled...)
				continue
			}
			out = append(out, servedInterval{
				FromMillis: prev.AsOfMillis, ToMillis: cur.AsOfMillis,
				BlockNumber: cur.BlockNumber, Kind: servedKindRollover,
			})
			continue
		}
		if cur.BlockBytes < prev.BlockBytes {
			out = append(out, servedInterval{
				FromMillis: prev.AsOfMillis, ToMillis: cur.AsOfMillis,
				BlockNumber: cur.BlockNumber, Kind: servedKindCorrection,
			})
			continue
		}
		out = append(out, servedMeasured(prev.AsOfMillis, cur.AsOfMillis, cur.BlockNumber, cur.BlockBytes-prev.BlockBytes))
	}
	return out
}

// servedMeasured builds a measured interval and its average rate.
func servedMeasured(from, to, block, bytes int64) servedInterval {
	iv := servedInterval{FromMillis: from, ToMillis: to, BlockNumber: block, Kind: servedKindInterval}
	b := bytes
	iv.Bytes = &b
	if span := time.Duration(to-from) * time.Millisecond; span > 0 {
		iv.BytesPerSec = float64(bytes) / span.Seconds()
	}
	return iv
}

// servedRolloverNewEpoch reports whether cur's block opens a later epoch than
// prev's. A block epoch that names its own epoch settles it. Rows stored
// before block_epoch was kept fall back to the closed epoch's end: the epoch
// must finish at or before the new block starts, or it spans both blocks and
// its figure can hold the new block's bytes too.
func servedRolloverNewEpoch(prev, cur servedSample) bool {
	if prev.Epoch == nil {
		return false
	}
	if cur.BlockEpoch > 0 {
		return cur.BlockEpoch != *prev.Epoch
	}
	return cur.BlockStartMillis > 0 && prev.EpochEndMillis != nil &&
		*prev.EpochEndMillis > 0 && *prev.EpochEndMillis <= cur.BlockStartMillis
}

// servedRolloverFill measures the tail that the block change at samples[i]
// left open, when the server's epoch figure proves it. Before the reset the
// old block's counter and the open epoch's counter agree, so the epoch figure
// counted through the reset minus the last block figure is the traffic from
// the last old-block reading to the new block start. The new block's own
// figure from its start to the first new-block reading follows as a second
// interval when that reading lands after the start. A block gap wider than
// one week, a block change that stays in the same epoch, a pair whose two
// counters did not agree, a new-block reading whose as-of sits before its
// block start, and a partial epoch figure stay unknown.
func servedRolloverFill(samples []servedSample, i int) ([]servedInterval, bool) {
	prev, cur := samples[i-1], samples[i]
	if cur.BlockNumber != prev.BlockNumber+1 ||
		cur.BlockStartMillis <= 0 || cur.BlockStartMillis <= prev.AsOfMillis ||
		cur.AsOfMillis < cur.BlockStartMillis || !servedRolloverNewEpoch(prev, cur) {
		return nil, false
	}
	if prev.EpochBytes == nil || *prev.EpochBytes != prev.BlockBytes {
		return nil, false
	}
	final, ok, _ := servedRolloverFinal(samples[i:], *prev.Epoch, cur.BlockStartMillis)
	if !ok || final < prev.BlockBytes {
		return nil, false
	}
	tail := servedMeasured(prev.AsOfMillis, cur.BlockStartMillis, prev.BlockNumber, final-prev.BlockBytes)
	tail.Estimated = true
	out := []servedInterval{tail}
	if cur.AsOfMillis > cur.BlockStartMillis {
		out = append(out, servedMeasured(cur.BlockStartMillis, cur.AsOfMillis, cur.BlockNumber, cur.BlockBytes))
	}
	return out, true
}

// servedRolloverSettleMillis is how far past a reset a reading without
// epoch_as_of_millis must sit before its figure is taken as final.
const servedRolloverSettleMillis = int64(4 * time.Hour / time.Millisecond)

// servedRolloverFinal finds the closed epoch's figure counted through the
// reset at blockStart. The first reading whose epoch as-of time reached the
// reset has it, and the closed epoch means no later reading can raise it.
// Rows stored before that time was kept have no as-of, so their highest
// figure at or after the reset stands in only once a later reading shows the
// epoch closed or the row sits at least the settle window past the reset. A
// figure whose as-of time sits before the reset is still partial and gives
// nothing, and a row without epoch_as_of_millis never overrides a row that
// carries an explicit partial as-of. The proven result reports whether the
// figure cannot grow with later readings, so a lookahead can skip its query.
func servedRolloverFinal(from []servedSample, epoch, blockStart int64) (final int64, ok, proven bool) {
	var highest, settledHighest int64
	hasHighest, hasSettled, sawPartial := false, false, false
	closed := false
	for _, s := range from {
		if s.Epoch == nil {
			continue
		}
		if *s.Epoch != epoch {
			closed = true
			break
		}
		if s.EpochBytes == nil {
			continue
		}
		if s.EpochAsOfMillis != nil {
			if *s.EpochAsOfMillis >= blockStart {
				return *s.EpochBytes, true, true
			}
			sawPartial = true
			continue
		}
		if s.AsOfMillis < blockStart {
			continue
		}
		if !hasHighest || *s.EpochBytes > highest {
			highest, hasHighest = *s.EpochBytes, true
		}
		if s.AsOfMillis >= blockStart+servedRolloverSettleMillis &&
			(!hasSettled || *s.EpochBytes > settledHighest) {
			settledHighest, hasSettled = *s.EpochBytes, true
		}
	}
	if sawPartial {
		return 0, false, false
	}
	if closed && hasHighest {
		return highest, true, true
	}
	if hasSettled {
		return settledHighest, true, false
	}
	return 0, false, false
}

// servedWindow is the traffic between an earlier sample and the newest one.
type servedWindow struct {
	Bytes      int64 `json:"bytes"`
	FromMillis int64 `json:"fromMillis"`
	ToMillis   int64 `json:"toMillis"`
}

// servedPayload is what the page and /api/served receive.
type servedPayload struct {
	Block     *servedSample    `json:"block"`     // newest sample, nil before the first
	Intervals []servedInterval `json:"intervals"` // newest last
	Samples   int              `json:"samples"`
	Last24h   *servedWindow    `json:"last24h"`  // nil until a sample from a day ago in the same block exists
	Total     *servedTotal     `json:"total"`    // everything the server has counted so far
	Weeks     []servedWeek     `json:"weeks"`    // one entry per week, oldest first
	Pending   *servedPending   `json:"pending"`  // the closed epoch that is not finalized yet, nil otherwise
	Unlisted  []servedPending  `json:"unlisted"` // older epochs the server sent bytes for that /account/epochs never listed, newest first
}

// servedPending is the epoch that has closed but that /account/epochs does not
// list yet, because it lists finalized epochs only. Its bytes are the last
// running figure the server sent for it, so they are provisional until the
// epoch finalizes and the real row replaces this one.
type servedPending struct {
	Epoch       int64 `json:"epoch"`
	Bytes       int64 `json:"bytes"`
	AsOfMillis  int64 `json:"asOfMillis"`
	StartMillis int64 `json:"startMillis"`
	EndMillis   int64 `json:"endMillis"`
}

// servedPendingEpoch finds the newest sample of an epoch older than the block
// the newest sample is in, and returns it when that epoch is not finalized.
// AsOfMillis is the epoch's own as-of time. Rows stored before that was kept
// fall back to the block's as-of time. A newest sample whose block carries no
// epoch falls back to the open epoch, and when the newest sample names no
// epoch at all the most recent earlier reading that does bounds the query: the
// open epoch's own row must never be selected as the one that is finalizing.
// The candidates are also limited to the payload's own as-of time, so a poll
// that writes a row for the open epoch while this reads cannot turn up as the
// epoch that is finalizing. Only when no reading ever named an epoch is the
// epoch filter dropped; the as-of bound always applies.
func servedPendingEpoch(db *sql.DB, newest servedSample) (*servedPending, error) {
	var p servedPending
	var start, end sql.NullInt64
	/* the payload's own epoch is the numbering the epoch rows use. The block
	   epoch can run one ahead of it (the live coordinator reports block epoch 9
	   while the open epoch's own figure is 8), and bounding by the block number
	   then selects the OPEN epoch as the one that is finalizing. Prefer the
	   sample's epoch and keep the block epoch only as the fallback. */
	bound := int64(0)
	if newest.Epoch != nil && *newest.Epoch > 0 {
		bound = *newest.Epoch
	} else {
		bound = newest.BlockEpoch
	}
	if bound <= 0 {
		/* the newest reading omits both epoch identifiers: use the most recent
		   reading at or before it that carries one */
		var prev sql.NullInt64
		err := db.QueryRow(`SELECT CASE WHEN epoch > 0 THEN epoch ELSE block_epoch END
			FROM block_samples
			WHERE as_of_millis <= ? AND (block_epoch > 0 OR epoch IS NOT NULL)
			ORDER BY as_of_millis DESC LIMIT 1`, newest.AsOfMillis).Scan(&prev)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		if prev.Valid {
			bound = prev.Int64
		}
	}
	query := `SELECT epoch, epoch_bytes, COALESCE(epoch_as_of_millis, as_of_millis),
		epoch_start_millis, epoch_end_millis
		FROM block_samples
		WHERE epoch IS NOT NULL AND epoch_bytes IS NOT NULL AND as_of_millis <= ?`
	args := []any{newest.AsOfMillis}
	if bound > 0 {
		query += ` AND epoch < ?`
		args = append(args, bound)
	}
	query += ` ORDER BY as_of_millis DESC LIMIT 1`
	err := db.QueryRow(query, args...).
		Scan(&p.Epoch, &p.Bytes, &p.AsOfMillis, &start, &end)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var done int
	if err := db.QueryRow(`SELECT count(*) FROM epoch_stats WHERE epoch = ? AND finalized = 1`, p.Epoch).Scan(&done); err != nil {
		return nil, err
	}
	if done > 0 {
		return nil, nil
	}
	p.StartMillis, p.EndMillis = start.Int64, end.Int64
	return &p, nil
}

// servedUnlistedEpochs returns the epochs before the pending one that the server
// sent running bytes for but that /account/epochs has not listed as finalized
// (for example an epoch that missed its root and is paid with a later one). Each
// carries the last running figure the server sent, so the bytes are provisional.
// It returns nothing without a pending epoch to bound it.
func servedUnlistedEpochs(db *sql.DB, newest servedSample, pending *servedPending) ([]servedPending, error) {
	out := []servedPending{}
	if pending == nil {
		return out, nil
	}
	rows, err := db.Query(`SELECT s.epoch, s.epoch_bytes, COALESCE(s.epoch_as_of_millis, s.as_of_millis),
		COALESCE(s.epoch_start_millis, 0), COALESCE(s.epoch_end_millis, 0)
		FROM block_samples s
		WHERE s.epoch IS NOT NULL AND s.epoch_bytes IS NOT NULL AND s.epoch < ? AND s.as_of_millis <= ?
		AND s.as_of_millis = (SELECT MAX(as_of_millis) FROM block_samples
			WHERE epoch = s.epoch AND epoch_bytes IS NOT NULL AND as_of_millis <= ?)
		AND NOT EXISTS (SELECT 1 FROM epoch_stats e WHERE e.epoch = s.epoch AND e.finalized = 1)
		ORDER BY s.epoch DESC LIMIT 12`, pending.Epoch, newest.AsOfMillis, newest.AsOfMillis)
	if err != nil {
		return out, err
	}
	defer rows.Close()
	for rows.Next() {
		var p servedPending
		if err := rows.Scan(&p.Epoch, &p.Bytes, &p.AsOfMillis, &p.StartMillis, &p.EndMillis); err != nil {
			return out, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// servedWeek is the bytes served in one Sunday-to-Sunday week.
type servedWeek struct {
	StartMillis int64 `json:"startMillis"`
	Bytes       int64 `json:"bytes"`
	Partial     bool  `json:"partial"` // the week is still running
}

func servedSunday(t time.Time) time.Time {
	d := t.UTC().Truncate(24 * time.Hour)
	return d.AddDate(0, 0, -int(d.Weekday()))
}

// legacyTotalAt reads the old paid plus unpaid counter at a moment. A reading
// much older than the moment (six hours, or two poll windows if that is longer)
// is a gap in the history and gives no figure, so a week next to a gap is left
// out instead of guessed.
func legacyTotalAt(db *sql.DB, at time.Time) (int64, bool) {
	var created string
	var total int64
	err := db.QueryRow(`SELECT created_at, paid_bytes + unpaid_bytes FROM wallet_stats
		WHERE created_at <= ? ORDER BY created_at DESC LIMIT 1`, at.UTC().Format(time.RFC3339)).Scan(&created, &total)
	if err != nil {
		return 0, false
	}
	when, perr := time.Parse(time.RFC3339, created)
	// the newest reading may be up to one poll window old, so allow two windows
	maxGap := 6 * time.Hour
	if g := 2 * statsInterval(); g > maxGap {
		maxGap = g
	}
	if perr != nil || at.Sub(when) > maxGap {
		return 0, false
	}
	return total, true
}

// servedWeeks lays one bar per week side by side. Weeks the old counter holds
// come from its growth between two Sundays. Later weeks come from the server:
// each finalized epoch is one week, the open epoch's finished week is the week
// before the current one, and the current week is partial.
func servedWeeks(db *sql.DB, newest servedSample) ([]servedWeek, error) {
	byStart := map[int64]servedWeek{}
	anchorPt, hasAnchor, err := servedAnchor(db)
	anchorStart := anchorPt.BlockStart
	if err != nil {
		return nil, err
	}
	var first string
	if err := db.QueryRow(`SELECT MIN(created_at) FROM wallet_stats`).Scan(&first); err == nil && first != "" {
		if t, perr := time.Parse(time.RFC3339, first); perr == nil {
			start := servedSunday(t)
			if start.Before(t.Add(-12 * time.Hour)) {
				start = start.AddDate(0, 0, 7)
			}
			limit := time.UnixMilli(newest.BlockStartMillis)
			if hasAnchor {
				limit = time.UnixMilli(anchorStart)
			}
			for b := start; b.Before(limit); b = b.AddDate(0, 0, 7) {
				from, ok1 := legacyTotalAt(db, b)
				to, ok2 := legacyTotalAt(db, b.AddDate(0, 0, 7))
				if ok1 && ok2 && to >= from {
					byStart[b.UnixMilli()] = servedWeek{StartMillis: b.UnixMilli(), Bytes: to - from}
				}
			}
		}
	}
	minEnd := int64(0)
	if hasAnchor {
		minEnd = anchorStart + int64(servedBlockLength/time.Millisecond)
	}
	openEpoch := int64(-1)
	if newest.Epoch != nil {
		openEpoch = *newest.Epoch
	}
	rows, err := db.Query(`SELECT end_millis, served_bytes FROM epoch_stats
		WHERE finalized = 1 AND served_bytes IS NOT NULL AND epoch <> ? AND end_millis >= ?`, openEpoch, minEnd)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var end, bytes int64
		if err := rows.Scan(&end, &bytes); err != nil {
			rows.Close()
			return nil, err
		}
		start := servedSunday(time.UnixMilli(end)).AddDate(0, 0, -7)
		byStart[start.UnixMilli()] = servedWeek{StartMillis: start.UnixMilli(), Bytes: bytes}
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	if newest.EpochBytes != nil && *newest.EpochBytes > 0 {
		start := newest.BlockStartMillis - int64(servedBlockLength/time.Millisecond)
		byStart[start] = servedWeek{StartMillis: start, Bytes: *newest.EpochBytes}
	}
	byStart[newest.BlockStartMillis] = servedWeek{StartMillis: newest.BlockStartMillis, Bytes: newest.BlockBytes, Partial: true}
	out := make([]servedWeek, 0, len(byStart))
	for _, w := range byStart {
		out = append(out, w)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].StartMillis < out[j].StartMillis })
	return out, nil
}

// servedTotal is the running total of everything served. The old paid plus
// unpaid counter and the server's weekly figures count the same bytes: for the
// weeks the two overlap they agree to within a fraction of a gigabyte. So the
// total is the old counter at a week boundary, plus every week the server has
// counted since. When the old counter never had its USDC cutover, the total is
// the server's figures alone.
type servedTotal struct {
	Bytes          int64  `json:"bytes"`
	LegacyBytes    int64  `json:"legacyBytes"`    // the old counter at AnchorMillis, 0 without one
	AnchorMillis   int64  `json:"anchorMillis"`   // the week start the old counter is read at
	CountedByEpoch int64  `json:"countedByEpoch"` // the server's weeks since then
	AnchorMethod   string `json:"anchorMethod"`   // "agree" when both counters matched for the week, else "drop"
}

const servedBlockLength = 7 * 24 * time.Hour

// servedAnchorPoint is where the old counter is joined to the server's weeks.
type servedAnchorPoint struct {
	BlockStart  int64  // a Sunday 00:00 UTC, in milliseconds
	LegacyBytes int64  // the old counter at that moment
	Method      string // "agree" or "drop"
}

const (
	anchorAgree = "agree"
	anchorDrop  = "drop"
)

// servedAnchor finds the week boundary the old counter is joined to, and keeps
// it. The old paid plus unpaid counter and the server's weekly figures count the
// same bytes, so the best join is the latest week where the two agree: the
// counter's growth across the week matches that week's served_byte_count. A
// week the old counter cannot be read for (a gap, or after its USDC cutover)
// never agrees, so the join falls back to an older agreeing week and the
// server's later weeks fill the rest. When no week agrees, the last Sunday
// before the old counter dropped by a tenth or more is used, and that is
// labelled as the weaker rule. With neither, there is no join.
func servedAnchor(db *sql.DB) (servedAnchorPoint, bool, error) {
	var p servedAnchorPoint
	err := db.QueryRow(`SELECT block_start_millis, legacy_bytes, method FROM served_anchor WHERE id = 1`).Scan(&p.BlockStart, &p.LegacyBytes, &p.Method)
	if err == nil && p.Method == anchorAgree {
		return p, true, nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return p, false, err
	}
	stored := err == nil
	if found, ok, err := anchorByAgreement(db); err != nil {
		return p, false, err
	} else if ok {
		return storeAnchor(db, found, true)
	}
	if stored {
		return p, true, nil
	}
	found, ok, err := anchorByDrop(db)
	if err != nil || !ok {
		return p, false, err
	}
	return storeAnchor(db, found, false)
}

func storeAnchor(db *sql.DB, p servedAnchorPoint, replace bool) (servedAnchorPoint, bool, error) {
	verb := "INSERT OR IGNORE"
	if replace {
		verb = "INSERT OR REPLACE"
	}
	_, err := db.Exec(verb+` INTO served_anchor (id, block_start_millis, legacy_bytes, method, computed_at)
		VALUES (1, ?, ?, ?, ?)`, p.BlockStart, p.LegacyBytes, p.Method, time.Now().UTC().Format(time.RFC3339))
	return p, err == nil, err
}

// anchorByAgreement compares, week by week, the old counter's growth with the
// server's figure for the same week, newest week first.
func anchorByAgreement(db *sql.DB) (servedAnchorPoint, bool, error) {
	rows, err := db.Query(`SELECT end_millis, served_bytes FROM epoch_stats
		WHERE finalized = 1 AND served_bytes IS NOT NULL ORDER BY end_millis DESC`)
	if err != nil {
		return servedAnchorPoint{}, false, err
	}
	type wk struct{ end, bytes int64 }
	var weeks []wk
	for rows.Next() {
		var w wk
		if err := rows.Scan(&w.end, &w.bytes); err != nil {
			rows.Close()
			return servedAnchorPoint{}, false, err
		}
		weeks = append(weeks, w)
	}
	if err := rows.Close(); err != nil {
		return servedAnchorPoint{}, false, err
	}
	for _, w := range weeks {
		if w.bytes < 100_000_000 {
			continue // a week with almost nothing in it proves nothing
		}
		blockEnd := servedSunday(time.UnixMilli(w.end))
		blockStart := blockEnd.AddDate(0, 0, -7)
		from, ok1 := legacyTotalAt(db, blockStart)
		to, ok2 := legacyTotalAt(db, blockEnd)
		if !ok1 || !ok2 {
			continue
		}
		diff := (to - from) - w.bytes
		if diff < 0 {
			diff = -diff
		}
		tolerance := w.bytes / 100 // one percent, with a floor for tiny weeks
		if tolerance < 50_000_000 {
			tolerance = 50_000_000
		}
		if diff <= tolerance {
			return servedAnchorPoint{BlockStart: blockEnd.UnixMilli(), LegacyBytes: to, Method: anchorAgree}, true, nil
		}
	}
	return servedAnchorPoint{}, false, nil
}

// anchorByDrop is the weaker rule: the last Sunday before the old counter fell
// by a tenth or more (and at least a gigabyte), which a lifetime total never
// does on its own. The size is relative so it fits a small account as well as a
// large one.
func anchorByDrop(db *sql.DB) (servedAnchorPoint, bool, error) {
	var lastGood string
	err := db.QueryRow(`SELECT prev_at FROM (
			SELECT created_at,
			       paid_bytes + unpaid_bytes AS total,
			       LAG(created_at) OVER (ORDER BY created_at) AS prev_at,
			       LAG(paid_bytes + unpaid_bytes) OVER (ORDER BY created_at) AS prev_total
			FROM wallet_stats)
		WHERE prev_total IS NOT NULL AND total * 10 <= prev_total * 9 AND prev_total - total >= 1000000000
		ORDER BY created_at DESC LIMIT 1`).Scan(&lastGood)
	if errors.Is(err, sql.ErrNoRows) {
		return servedAnchorPoint{}, false, nil
	}
	if err != nil {
		return servedAnchorPoint{}, false, err
	}
	t, perr := time.Parse(time.RFC3339, lastGood)
	if perr != nil {
		return servedAnchorPoint{}, false, perr
	}
	start := servedSunday(t)
	total, ok := legacyTotalAt(db, start)
	if !ok {
		return servedAnchorPoint{}, false, nil
	}
	return servedAnchorPoint{BlockStart: start.UnixMilli(), LegacyBytes: total, Method: anchorDrop}, true, nil
}

func servedTotalSoFar(db *sql.DB, newest servedSample) (*servedTotal, error) {
	anchorPt, hasAnchor, err := servedAnchor(db)
	anchorStart, legacy := anchorPt.BlockStart, anchorPt.LegacyBytes
	if err != nil {
		return nil, err
	}
	/* the open epoch is not a finalized row, but exclude it anyway so a row
	   stored late can never be added next to its own running figure */
	openEpoch := int64(-1)
	if newest.Epoch != nil {
		openEpoch = *newest.Epoch
	}
	/* a week the old counter already holds ends before the anchor plus one
	   week, so only epochs whose window ends later are added to it */
	minEnd := int64(0)
	if hasAnchor {
		minEnd = anchorStart + int64(servedBlockLength/time.Millisecond)
	}
	/* a week can arrive twice here: a response that carries the epoch
	   figures but no current_block leaves the newest sample on an older
	   week, and once that week finalizes its figure is added next to the
	   sample's partial bytes. Only add an epoch whose block ended at or
	   before the start of the newest sample's block. The check reads the
	   block boundary, not the epoch's own window: a finalized epoch normally
	   ends after the current block began, and that is fine. */
	rows, err := db.Query(`SELECT end_millis, served_bytes FROM epoch_stats
		WHERE finalized = 1 AND served_bytes IS NOT NULL AND epoch <> ? AND end_millis >= ?`,
		openEpoch, minEnd)
	if err != nil {
		return nil, err
	}
	var counted int64
	for rows.Next() {
		var end, bytes int64
		if err := rows.Scan(&end, &bytes); err != nil {
			rows.Close()
			return nil, err
		}
		if newest.BlockStartMillis > 0 &&
			servedSunday(time.UnixMilli(end)).UnixMilli() > newest.BlockStartMillis {
			continue
		}
		counted += bytes
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	// The anchor already holds completed blocks before it. The open epoch
	// lasts 7 days and has not ended, so it starts less than 7 days before the
	// current block. When that block starts after the anchor, the epoch starts
	// after the anchor too and its figure is not in the legacy total. When the
	// block starts at the anchor, the epoch began before it and the legacy total
	// already holds the epoch's bytes up to the anchor.
	if !hasAnchor || newest.BlockStartMillis <= 0 || newest.BlockStartMillis >= anchorStart {
		counted += newest.BlockBytes
	}
	if newest.EpochBytes != nil && (!hasAnchor || newest.BlockStartMillis <= 0 || newest.BlockStartMillis > anchorStart) {
		counted += *newest.EpochBytes
	}
	t := &servedTotal{Bytes: legacy + counted, CountedByEpoch: counted}
	if hasAnchor {
		t.LegacyBytes, t.AnchorMillis, t.AnchorMethod = legacy, anchorStart, anchorPt.Method
	}
	return t, nil
}

// servedLast24h measures the newest sample against the latest one at least 24
// hours before it. Both must be in the same block: a block change leaves bytes
// nobody measured, so it gives no figure.
func servedLast24h(db *sql.DB, newest servedSample) (*servedWindow, error) {
	cutoff := newest.AsOfMillis - int64(24*time.Hour/time.Millisecond)
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM block_samples
		WHERE as_of_millis <= ? ORDER BY as_of_millis DESC LIMIT 1`, cutoff)
	if err != nil {
		return nil, err
	}
	older, err := scanServedSamples(rows)
	if err != nil || len(older) == 0 {
		return nil, err
	}
	o := older[0]
	if o.BlockNumber != newest.BlockNumber || newest.BlockBytes < o.BlockBytes {
		return nil, nil
	}
	/* a baseline much older than a day would be shown as "last 24 hours" and
	   count several days. Allow a few poll windows of slack and no more. */
	slack := 3 * time.Hour
	if s := 3 * statsInterval(); s > slack {
		slack = s
	}
	if time.Duration(cutoff-o.AsOfMillis)*time.Millisecond > slack {
		return nil, nil
	}
	return &servedWindow{Bytes: newest.BlockBytes - o.BlockBytes, FromMillis: o.AsOfMillis, ToMillis: newest.AsOfMillis}, nil
}

// servedHistoryDays is how far back the page's intervals reach. It is a span
// of time, not a count, so a shorter STATS_INTERVAL does not shorten it. The
// cap only bounds the payload for a very short interval.
const (
	servedHistoryDays = 365
	// samples older than servedRawDays are thinned to one per half hour, so a
	// short STATS_INTERVAL still covers the whole year within the cap
	servedRawDays    = 15
	servedSamplesCap = 20000
)

// readServedSamplesSince returns the samples of the last days before the newest
// one, oldest first, at most limit of them (the newest ones when over).
func readServedSamplesSince(db *sql.DB, days, limit int) ([]servedSample, error) {
	var newest int64
	if err := db.QueryRow(`SELECT COALESCE(MAX(as_of_millis), 0) FROM block_samples`).Scan(&newest); err != nil {
		return nil, err
	}
	day := int64(24 * time.Hour / time.Millisecond)
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM (
		SELECT * FROM block_samples
		WHERE as_of_millis >= ?
		AND (as_of_millis >= ? OR as_of_millis IN (
			SELECT MIN(as_of_millis) FROM block_samples
			GROUP BY block_number, as_of_millis / ?))
		ORDER BY as_of_millis DESC LIMIT ?) ORDER BY as_of_millis ASC`,
		newest-int64(days)*day, newest-servedRawDays*day, int64(30*time.Minute/time.Millisecond), limit)
	if err != nil {
		return nil, err
	}
	return scanServedSamples(rows)
}

func buildServedPayload(db *sql.DB) (servedPayload, error) {
	p := servedPayload{Intervals: []servedInterval{}, Weeks: []servedWeek{}}
	samples, err := readServedSamplesSince(db, servedHistoryDays, servedSamplesCap)
	if err != nil {
		return p, err
	}
	p.Samples = len(samples)
	if len(samples) > 0 {
		last := samples[len(samples)-1]
		p.Block = &last
		if w, err := servedLast24h(db, last); err != nil {
			return p, err
		} else {
			p.Last24h = w
		}
		if t, err := servedTotalSoFar(db, last); err != nil {
			return p, err
		} else {
			p.Total = t
		}
		if w, err := servedWeeks(db, last); err != nil {
			return p, err
		} else {
			p.Weeks = w
		}
		if pe, err := servedPendingEpoch(db, last); err != nil {
			return p, err
		} else {
			p.Pending = pe
		}
		if u, err := servedUnlistedEpochs(db, last, p.Pending); err != nil {
			return p, err
		} else {
			p.Unlisted = u
		}
	}
	p.Intervals = servedIntervals(samples)
	return p, nil
}

func handleServed(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p, err := buildServedPayload(db)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(p)
	}
}

// servedDaysPayload is what /api/served/days returns for one local month's
// range: the measured intervals that touch the range, so the calendar groups
// days with the same helper as the cards, and the bounds that tell a day with
// no reading from one that was never asked for.
type servedDaysPayload struct {
	Intervals  []servedInterval `json:"intervals"`
	FirstAsOf  int64            `json:"firstAsOf"`  // earliest reading ever stored, 0 when none
	LatestAsOf int64            `json:"latestAsOf"` // newest reading stored, 0 when none
	ArchiveEnd int64            `json:"archiveEnd"` // where the old counter archive ends, 0 when none
}

const (
	// a calendar month in any zone is at most 31 days plus a DST shift; the
	// span bound keeps one request to a month with slack and no more
	servedDaysMaxSpan    = 35 * 24 * time.Hour
	servedDaysSamplesCap = 20000
)

var (
	errServedDaysRange   = errors.New("start and end must be unix milliseconds spanning at most 35 days")
	errServedDaysTooMany = errors.New("range holds too many samples")
)

// readServedDaysSamples returns the readings one range needs: the last reading
// at or before start, every reading in (start, end], and the first reading
// after end. The two boundary readings expose the interval that crosses each
// edge of the range, so a day at the edge keeps its clipped coverage and a
// carry across local midnight is still visible. The next reading's interval
// ends after end, so it never lands bytes inside the range.
func readServedDaysSamples(db *sql.DB, start, end int64) ([]servedSample, error) {
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM block_samples
		WHERE as_of_millis = COALESCE((SELECT MAX(as_of_millis) FROM block_samples WHERE as_of_millis <= ?), -1)
		   OR as_of_millis = COALESCE((SELECT MIN(as_of_millis) FROM block_samples WHERE as_of_millis > ?), -1)
		   OR (as_of_millis > ? AND as_of_millis <= ?)
		ORDER BY as_of_millis ASC LIMIT ?`,
		start, end, start, end, servedDaysSamplesCap+1)
	if err != nil {
		return nil, err
	}
	samples, err := scanServedSamples(rows)
	if err != nil {
		return nil, err
	}
	if len(samples) > servedDaysSamplesCap {
		return nil, errServedDaysTooMany
	}
	return samples, nil
}

// servedDaysLookaheadCap bounds the extra readings pulled past the range.
const servedDaysLookaheadCap = 24

// servedDaysLookahead appends the readings after the range that a rollover at
// its edge needs to resolve. A range that ends at a block reset returns only
// the first reading after the reset, which can hold a partial epoch figure, so
// the final figure that lands a poll later would be out of reach. Only a
// trailing block change whose two counters agreed is looked at. The readings
// are not filtered by epoch: a legacy row without epoch_as_of_millis is proven
// final by the next epoch's first reading, and the fill stops there.
func servedDaysLookahead(db *sql.DB, samples []servedSample) ([]servedSample, error) {
	if len(samples) < 2 {
		return samples, nil
	}
	change := -1
	for i := len(samples) - 1; i > 0; i-- {
		if samples[i].BlockNumber != samples[i-1].BlockNumber {
			change = i
			break
		}
	}
	if change < 0 {
		return samples, nil
	}
	prev, cur := samples[change-1], samples[change]
	if cur.BlockNumber != prev.BlockNumber+1 ||
		cur.BlockStartMillis <= 0 || cur.BlockStartMillis <= prev.AsOfMillis ||
		cur.AsOfMillis < cur.BlockStartMillis || !servedRolloverNewEpoch(prev, cur) ||
		prev.EpochBytes == nil || *prev.EpochBytes != prev.BlockBytes {
		return samples, nil
	}
	if _, ok, proven := servedRolloverFinal(samples[change:], *prev.Epoch, cur.BlockStartMillis); ok && proven {
		return samples, nil
	}
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM block_samples
		WHERE as_of_millis > ?
		ORDER BY as_of_millis ASC LIMIT ?`,
		samples[len(samples)-1].AsOfMillis, servedDaysLookaheadCap)
	if err != nil {
		return samples, err
	}
	extra, err := scanServedSamples(rows)
	if err != nil {
		return samples, err
	}
	return append(samples, extra...), nil
}

// buildServedDaysPayload answers one /api/served/days request. The bounds are
// checked before any query: a range longer than a calendar month, reversed or
// with no start is refused.
func buildServedDaysPayload(db *sql.DB, startMillis, endMillis int64) (servedDaysPayload, error) {
	p := servedDaysPayload{Intervals: []servedInterval{}}
	if startMillis <= 0 || endMillis <= startMillis ||
		endMillis-startMillis > int64(servedDaysMaxSpan/time.Millisecond) {
		return p, errServedDaysRange
	}
	samples, err := readServedDaysSamples(db, startMillis, endMillis)
	if err != nil {
		return p, err
	}
	samples, err = servedDaysLookahead(db, samples)
	if err != nil {
		return p, err
	}
	if err := db.QueryRow(`SELECT COALESCE(MIN(as_of_millis), 0), COALESCE(MAX(as_of_millis), 0)
		FROM block_samples`).Scan(&p.FirstAsOf, &p.LatestAsOf); err != nil {
		return p, err
	}
	/* readings pulled past the end only resolve a rollover at the edge, so
	   their own intervals stay out of the answer */
	for _, iv := range servedIntervals(samples) {
		if iv.FromMillis <= endMillis {
			p.Intervals = append(p.Intervals, iv)
		}
	}
	if s := archiveEnd(db); s != "" {
		if t, perr := time.Parse(time.RFC3339, s); perr == nil {
			p.ArchiveEnd = t.UnixMilli()
		}
	}
	return p, nil
}

// handleServedDays serves one local month of daily history beside
// /api/served, on the same dashboard boundary and with no upstream call.
func handleServedDays(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		start, errStart := strconv.ParseInt(q.Get("start"), 10, 64)
		end, errEnd := strconv.ParseInt(q.Get("end"), 10, 64)
		if errStart != nil || errEnd != nil {
			http.Error(w, errServedDaysRange.Error(), http.StatusBadRequest)
			return
		}
		p, err := buildServedDaysPayload(db, start, end)
		if errors.Is(err, errServedDaysRange) || errors.Is(err, errServedDaysTooMany) {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(p)
	}
}

// servedSpikeWindow is the span the alert threshold is quoted for: one poll
// window, which is STATS_INTERVAL. An interval of another length, such as two
// windows after a missed poll, is compared at its one-window equivalent.
func servedSpikeWindow() time.Duration { return statsInterval() }

// windowWords says the poll window in words for the page, such as "hour" or
// "15 minutes".
func windowWords(d time.Duration) string {
	switch {
	case d == time.Hour:
		return "hour"
	case d%time.Hour == 0:
		return fmt.Sprintf("%d hours", int(d/time.Hour))
	case d%time.Minute == 0:
		return fmt.Sprintf("%d minutes", int(d/time.Minute))
	}
	return d.String()
}

// checkServedSpike alerts when the traffic between the sample at asOf and the
// one before it, scaled to one poll window, passes the spike threshold. It
// is delayed by the server's rollup, and the message says so.
func checkServedSpike(db *sql.DB, asOf int64, now time.Time) {
	rows, err := db.Query(`SELECT `+servedSampleColumns+` FROM block_samples
		WHERE as_of_millis <= ? ORDER BY as_of_millis DESC LIMIT 2`, asOf)
	if err != nil {
		return
	}
	pair, err := scanServedSamples(rows)
	if err != nil || len(pair) < 2 {
		return
	}
	/* a block change is never a live poll window, so a filled rollover tail
	   cannot be a spike */
	if pair[0].BlockNumber != pair[1].BlockNumber {
		return
	}
	iv := servedIntervals([]servedSample{pair[1], pair[0]})
	if len(iv) != 1 || iv[0].Kind != servedKindInterval || iv[0].Bytes == nil {
		return
	}
	span := time.Duration(iv[0].ToMillis-iv[0].FromMillis) * time.Millisecond
	/* only a live poll window can be a spike. A gap past three poll windows
	   is a backfill lump the hourly views spread as an estimate, so it never
	   alerts; at the default hourly cadence that is anything over three
	   hours, the longest interval those views count as measured. The guard
	   has to scale with the poll window: a longer STATS_INTERVAL puts
	   consecutive samples further apart, so a fixed ceiling would skip every
	   live interval at once. */
	if span <= 0 || span > 3*statsInterval() {
		return
	}
	scaled := float64(*iv[0].Bytes) * float64(servedSpikeWindow()) / float64(span)
	if scaled <= float64(spikeThreshold()) {
		return
	}
	body := formatServedSpikeAlert(webhookStyle(), span, *iv[0].Bytes, pair[0].BlockBytes,
		time.UnixMilli(iv[0].ToMillis).UTC(), now)
	sendDiscordNotificationJSON(body)
}

// formatServedSpikeAlert writes the alert in the chosen style. The time is the
// as-of time, since that is when the server counted the traffic, shown in the
// zone the page reported.
func formatServedSpikeAlert(style string, span time.Duration, deltaBytes, blockBytes int64, asOf, now time.Time) string {
	return formatSpikeAlert(style, span, float64(deltaBytes)/1e9, float64(blockBytes)/1e9, asOf)
}

// pollServed fetches the served-byte figures on their own. It asks for two
// epochs only, since the running figures do not depend on the limit.
func pollServed(db *sql.DB, token string) error {
	epochPollMu.Lock()
	defer epochPollMu.Unlock()
	acc, err := fetchAccountEpochs(token, 2)
	if err != nil {
		return err
	}
	if acc.CurrentBlock == nil && len(acc.Epochs) > 0 && acc.Epochs[0].ServedByteCount == nil {
		return errors.New("/account/epochs carries no served-byte figures yet")
	}
	return ingestServed(db, acc, time.Now())
}

// alertSample is what the Webhook tab's examples are filled with: the newest
// measured interval, so an example looks like the alert you would get.
type alertSample struct {
	OK      bool    `json:"ok"`
	DeltaGB float64 `json:"deltaGB"`
	TotalGB float64 `json:"totalGB"`
	Span    string  `json:"span"`
	Clock   string  `json:"clock"`
	Unix    int64   `json:"unix"`
	ISO     string  `json:"iso"`
	// Bodies is the alert exactly as it would be sent, for every style. With no
	// samples yet it carries example figures.
	Bodies map[string]string `json:"bodies"`
}

var alertStyles = []string{"box-table", "ascii-table", "plain-lines", "embed", "quote", "story", "bullets", "local-clock", "hero-card", "ansi"}

func withBodies(a alertSample, at time.Time) alertSample {
	span := parseSpanLabel(a.Span)
	a.Bodies = map[string]string{}
	for _, st := range alertStyles {
		a.Bodies[st] = formatSpikeAlert(st, span, a.DeltaGB, a.TotalGB, at)
	}
	return a
}

func buildAlertSample(db *sql.DB) (alertSample, error) {
	samples, err := readServedSamples(db, 8)
	if err != nil {
		return alertSample{}, err
	}
	ivs := servedIntervals(samples)
	for i := len(ivs) - 1; i >= 0; i-- {
		iv := ivs[i]
		if iv.Kind != servedKindInterval || iv.Bytes == nil {
			continue
		}
		at := time.UnixMilli(iv.ToMillis)
		var total int64
		matched := false
		for _, s := range samples {
			if s.AsOfMillis == iv.ToMillis && s.BlockNumber == iv.BlockNumber {
				total, matched = s.BlockBytes, true
			}
		}
		/* an interval filled from the closed epoch has no block reading of
		   its own and can never fire as an alert, so it is not the example */
		if !matched {
			continue
		}
		return withBodies(alertSample{
			OK: true, DeltaGB: float64(*iv.Bytes) / 1e9, TotalGB: float64(total) / 1e9,
			Span:  spanLabel(time.Duration(iv.ToMillis-iv.FromMillis) * time.Millisecond),
			Clock: alertClock(at), Unix: at.Unix(), ISO: at.UTC().Format("2006-01-02T15:04:05.000Z"),
		}, at), nil
	}
	now := time.Now()
	// No measured interval yet: example figures over the real poll window
	return withBodies(alertSample{DeltaGB: 1.45, TotalGB: 742.29, Span: spanLabel(statsInterval()), Clock: alertClock(now), Unix: now.Unix(),
		ISO: now.UTC().Format("2006-01-02T15:04:05.000Z")}, now), nil
}

func handleAlertSample(db *sql.DB) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		a, err := buildAlertSample(db)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a)
	}
}
