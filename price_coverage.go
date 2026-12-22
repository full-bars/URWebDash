package main

// Coverage-first price filling.
//
// The archive knows which interval starts it holds. A start with no stored row
// is a gap. Only a gap leads to a request, and only for the missing window:
// a start that any source already holds is never asked for again. When every
// expected start is stored, a run makes no request at all.
//
// For each gap the sources are tried in priority order: bittensor.ai, then
// Taostats, then GeckoTerminal. A source with no key, a stored block or a
// Retry-After wait is skipped, and so is a source that already answered "no
// row" for that start. Each source gets at most one attempt per start in one
// run, and a "no row" answer is stored, so a restart does not ask again.

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
)

/* the interval starts the archive should hold, per timeframe (the Markets ranges) */
var coverageSlots = map[string]int{"5m": 288, "1h": 168, "4h": 540, "1d": 365}

/*
timeframes in fill order: the live ranges first, so the view the page opens

	is served before the coarse backfill spends the rest of the allowance
*/
var coverageOrder = []string{"5m", "1h", "4h", "1d"}

/*
coverageGrace keeps the newest closed intervals out of the gap list for a

	while. The GeckoTerminal quote warmer stores them within minutes, so a
	keyed source is not asked for an interval that is about to arrive anyway.
*/
const coverageGrace = 30 * time.Minute

/* the shortest time between two fill runs started by page loads */
const gapFillMinInterval = 15 * time.Minute

func ensureCoverageSchema(db *sql.DB) error {
	for _, stmt := range []string{
		`CREATE TABLE IF NOT EXISTS price_coverage (
			source TEXT NOT NULL,
			timeframe TEXT NOT NULL,
			first_ts INTEGER NOT NULL DEFAULT 0,
			last_ts INTEGER NOT NULL DEFAULT 0,
			rows INTEGER NOT NULL DEFAULT 0,
			last_success INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT '',
			last_error_at INTEGER NOT NULL DEFAULT 0,
			PRIMARY KEY (source, timeframe)
		)`,
		/* a source was asked for this interval start and had no row for it */
		`CREATE TABLE IF NOT EXISTS price_slot_checks (
			timeframe TEXT NOT NULL,
			ts INTEGER NOT NULL,
			source TEXT NOT NULL,
			checked_at INTEGER NOT NULL,
			PRIMARY KEY (timeframe, ts, source)
		)`,
		/* a source returned a row for this interval start that the archive
		   refused: the start stays askable, but the source is asked for it
		   only after the starts it has never rejected */
		`CREATE TABLE IF NOT EXISTS price_slot_rejections (
			timeframe TEXT NOT NULL,
			ts INTEGER NOT NULL,
			source TEXT NOT NULL,
			rejected_at INTEGER NOT NULL,
			PRIMARY KEY (timeframe, ts, source)
		)`,
	} {
		if _, err := db.Exec(stmt); err != nil {
			return fmt.Errorf("price coverage schema: %w", err)
		}
	}
	return nil
}

/* coverageRow is what the archive holds from one source for one timeframe */
type coverageRow struct {
	Source      string `json:"source"`
	Timeframe   string `json:"timeframe"`
	FirstTs     int64  `json:"firstTs"`
	LastTs      int64  `json:"lastTs"`
	Rows        int    `json:"rows"`
	LastSuccess int64  `json:"lastSuccess"`
	LastError   string `json:"lastError,omitempty"`
	LastErrorAt int64  `json:"lastErrorAt,omitempty"`
	/* rows of this source the cross-source checks label stale or outlier */
	StaleRows   int `json:"staleRows"`
	OutlierRows int `json:"outlierRows"`
	/* intervals where the sources disagree with no majority (all sources) */
	DisputedSlots int `json:"disputedSlots"`
}

/* coverageWithChecks adds the validation counts to the coverage rows */
func coverageWithChecks(rows []coverageRow, v validationSummary) []coverageRow {
	for i := range rows {
		s := v.BySource[rows[i].Source]
		rows[i].StaleRows, rows[i].OutlierRows, rows[i].DisputedSlots = s.Stale, s.Outliers, len(v.Disputed)
	}
	return rows
}

/* refreshCoverage recounts the stored rows of one source and timeframe */
func refreshCoverage(db *sql.DB, source, tf string) error {
	_, err := db.Exec(`INSERT INTO price_coverage (source, timeframe, first_ts, last_ts, rows)
		SELECT ?, ?, coalesce(min(ts), 0), coalesce(max(ts), 0), count(*) FROM price_candles WHERE timeframe = ? AND source = ?
		ON CONFLICT(source, timeframe) DO UPDATE SET first_ts = excluded.first_ts, last_ts = excluded.last_ts, rows = excluded.rows`,
		source, tf, tf, source)
	return err
}

func noteCoverageSuccess(db *sql.DB, source, tf string, at time.Time) {
	_ = refreshCoverage(db, source, tf)
	_, _ = db.Exec(`UPDATE price_coverage SET last_success = ? WHERE source = ? AND timeframe = ?`, at.Unix(), source, tf)
}

func noteCoverageError(db *sql.DB, source, tf, detail string, at time.Time) {
	_ = refreshCoverage(db, source, tf)
	_, _ = db.Exec(`UPDATE price_coverage SET last_error = ?, last_error_at = ? WHERE source = ? AND timeframe = ?`,
		detail, at.Unix(), source, tf)
}

/* readCoverage lists the coverage rows of one timeframe in source priority order */
func readCoverage(db *sql.DB, tf string) []coverageRow {
	out := []coverageRow{}
	if db == nil {
		return out
	}
	rows, err := db.Query(`SELECT source, timeframe, first_ts, last_ts, rows, last_success, last_error, last_error_at
		FROM price_coverage WHERE timeframe = ?`, tf)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var c coverageRow
		if rows.Scan(&c.Source, &c.Timeframe, &c.FirstTs, &c.LastTs, &c.Rows, &c.LastSuccess, &c.LastError, &c.LastErrorAt) == nil {
			out = append(out, c)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return priorityOf(out[i].Source) < priorityOf(out[j].Source) })
	return out
}

func priorityOf(source string) int {
	if r, ok := sourcePriority[source]; ok {
		return r
	}
	return len(sourcePriority)
}

/*
coverageWindow returns the first and last expected interval start of one

	timeframe. The last one is the newest interval that closed at least
	coverageGrace ago.
*/
func coverageWindow(tf string, now time.Time) (first, last int64, ok bool) {
	step, n := candleSteps[tf], coverageSlots[tf]
	if step <= 0 || n <= 0 {
		return 0, 0, false
	}
	settled := now.Add(-coverageGrace).Unix()
	last = (settled/step)*step - step
	first = last - int64(n-1)*step
	return first, last, true
}

/*
gapRun is a run of missing interval starts that the same sources were

	already asked for. From and To are the first and the last missing start.
*/
type gapRun struct {
	From    int64    `json:"from"`
	To      int64    `json:"to"`
	End     int64    `json:"end"` /* To plus one interval: the run ends here */
	Slots   int      `json:"slots"`
	Checked []string `json:"checked"`
}

/*
findGaps reads the stored interval starts of one timeframe and returns the

	missing ones in the expected window, oldest first. A stored row with a
	usable close (finite and above zero) counts as coverage, a carried one too:
	the source said that interval had no trade, which is an answer, so it is
	not asked again. Carried rows are still never drawn or served as a traded
	interval. A start whose only rows hold no usable price (zero, negative or
	non-finite) stays missing, so the filler can replace them.
*/
func findGaps(db *sql.DB, tf string, now time.Time) ([]gapRun, error) {
	first, last, ok := coverageWindow(tf, now)
	if !ok {
		return nil, fmt.Errorf("unknown timeframe %q", tf)
	}
	step := candleSteps[tf]
	have := map[int64]bool{}
	/* the coverage rule is the archive's candle rule: a row the read path
	   drops (a non-finite high, say) is not coverage, or the chart would have
	   no candle and the filler would never ask for a replacement */
	rows, err := db.Query(`SELECT ts, open, high, low, close FROM price_candles WHERE timeframe = ? AND ts >= ? AND ts <= ?`, tf, first, last)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var c priceCandle
		if err := rows.Scan(&c.T, &c.Open, &c.High, &c.Low, &c.Close); err != nil {
			rows.Close()
			return nil, err
		}
		if storableCandle(c) {
			have[c.T] = true
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	checked := map[int64][]string{}
	crows, err := db.Query(`SELECT ts, source FROM price_slot_checks WHERE timeframe = ? AND ts >= ? AND ts <= ?`, tf, first, last)
	if err != nil {
		return nil, err
	}
	for crows.Next() {
		var ts int64
		var src string
		if err := crows.Scan(&ts, &src); err != nil {
			crows.Close()
			return nil, err
		}
		checked[ts] = append(checked[ts], src)
	}
	crows.Close()
	if err := crows.Err(); err != nil {
		return nil, err
	}
	var out []gapRun
	for ts := first; ts <= last; ts += step {
		if have[ts] {
			continue
		}
		cs := append([]string(nil), checked[ts]...)
		sort.Slice(cs, func(i, j int) bool { return priorityOf(cs[i]) < priorityOf(cs[j]) })
		if n := len(out); n > 0 && out[n-1].To == ts-step && strings.Join(out[n-1].Checked, ",") == strings.Join(cs, ",") {
			out[n-1].To, out[n-1].End = ts, ts+step
			out[n-1].Slots++
			continue
		}
		if cs == nil {
			cs = []string{}
		}
		out = append(out, gapRun{From: ts, To: ts, End: ts + step, Slots: 1, Checked: cs})
	}
	return out, nil
}

/* fillWindow is one narrow request: the interval starts from From to To, both included */
type fillWindow struct {
	TF       string
	Step     int64
	From, To int64
}

func (w fillWindow) slots() int { return int((w.To-w.From)/w.Step) + 1 }

/* slotRejections returns, per start, when this source last had a row refused */
func slotRejections(db *sql.DB, source, tf string, from, to int64) map[int64]int64 {
	out := map[int64]int64{}
	if db == nil {
		return out
	}
	rows, err := db.Query(`SELECT ts, rejected_at FROM price_slot_rejections
		WHERE source = ? AND timeframe = ? AND ts >= ? AND ts <= ?`, source, tf, from, to)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var ts, at int64
		if rows.Scan(&ts, &at) == nil {
			out[ts] = at
		}
	}
	return out
}

/*
noteSlotRejections records the starts this source returned a row for that the

	archive refused. The start stays missing, so the source may be asked again,
	but only after the starts it has never rejected: a source with a small daily
	allowance must not spend it retrying the same rows.
*/
func noteSlotRejections(db *sql.DB, source, tf string, starts []int64, at time.Time) {
	if db == nil || len(starts) == 0 {
		return
	}
	for _, ts := range starts {
		_, _ = db.Exec(`INSERT INTO price_slot_rejections (timeframe, ts, source, rejected_at) VALUES (?, ?, ?, ?)
			ON CONFLICT(timeframe, ts, source) DO UPDATE SET rejected_at = excluded.rejected_at`,
			tf, ts, source, at.Unix())
	}
	/* only the retry order of the current window matters */
	_, _ = db.Exec(`DELETE FROM price_slot_rejections WHERE rejected_at < ?`, at.Add(-30*24*time.Hour).Unix())
}

/* gapBounds returns the first and the last start of a list of gaps */
func gapBounds(gaps []gapRun) (from, to int64) {
	if len(gaps) == 0 {
		return 0, 0
	}
	from, to = gaps[0].From, gaps[0].To
	for _, g := range gaps[1:] {
		if g.From < from {
			from = g.From
		}
		if g.To > to {
			to = g.To
		}
	}
	return from, to
}

/*
windowRetryKey is when this source last had a row refused for a start of one

	request window: 0 when the window holds a start the source never rejected,
	otherwise its oldest rejection. A start a source rejected is still askable,
	but it must not spend the source's small daily allowance ahead of a start
	the source has not answered for yet.
*/
func windowRetryKey(rej map[int64]int64, from, to, step int64) int64 {
	var oldest int64
	for ts := from; ts <= to; ts += step {
		at, seen := rej[ts]
		if !seen {
			return 0 /* a start this source never rejected */
		}
		if oldest == 0 || at < oldest {
			oldest = at
		}
	}
	return oldest
}

/* errGateClosed means a request was not sent: no budget, a block, or a Retry-After wait */
var errGateClosed = errors.New("source gate closed")

/* errWindowRefilled means the window's starts were stored by another fill after the plan was ranked */
var errWindowRefilled = errors.New("window refilled before the request")

/* the most times one source's plan is rebuilt from live gaps in one run */
const gapRerankPasses = 3

/*
missingInWindow returns the starts of w the archive still lacks, using the

	same coverage rule as findGaps: any stored row with a usable close is an
	answer, a carried one too. It is re-read after a spacing wait and just
	before a request, because the history warmer or the TAO path may have
	stored part of the window in the meantime.
*/
func missingInWindow(db *sql.DB, w fillWindow) (map[int64]bool, error) {
	have := map[int64]bool{}
	/* same rule as findGaps, including the archive's candle validity: a row
	   the read path drops is not coverage */
	rows, err := db.Query(`SELECT ts, open, high, low, close FROM price_candles WHERE timeframe = ? AND ts >= ? AND ts <= ?`,
		w.TF, w.From, w.To)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var c priceCandle
		if err := rows.Scan(&c.T, &c.Open, &c.High, &c.Low, &c.Close); err != nil {
			return nil, err
		}
		if storableCandle(c) {
			have[c.T] = true
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	missing := map[int64]bool{}
	for ts := w.From; ts <= w.To; ts += w.Step {
		if !have[ts] {
			missing[ts] = true
		}
	}
	return missing, nil
}

/*
gapSource is one source the filler may ask. fetch gets one window and an ask

	function that must be called (and must return nil) before every HTTP
	request, so each request is gated and logged on its own.
*/
type gapSource struct {
	name       string
	needsKey   bool
	key        string
	refresh    bool
	timeframes map[string]bool
	/* the most interval starts one request may cover */
	maxSlots int
	/* a smaller request for a timeframe whose rows also need a follow-up read,
	   so one window's requests still fit the source's published budget */
	slotsByTF map[string]int
	fetch     func(w fillWindow, ask func() error) (fillResult, error)
}

/* maxSlotsFor is the most starts one request of this source may ask for in tf */
func (s gapSource) maxSlotsFor(tf string) int {
	if n := s.slotsByTF[tf]; n > 0 && n < s.maxSlots {
		return n
	}
	return s.maxSlots
}

/* fillResult is what one source returned for one window */
type fillResult struct {
	Candles []priceCandle
	/* starts the source holds but whose row can still change: not stored, and
	   not recorded as "no row" either */
	Pending []int64
	/* starts the source returned a final, closed row for, but whose values the
	   archive will not store: not a "no row" answer either, so the start stays
	   askable and a later run can retry it */
	Rejected []int64
}

/*
askedSlot is one interval start a request was sent for in this run. A daily
candle and an hourly candle can start at the same timestamp, so the start
alone does not say what was asked: the source and the timeframe do.
*/
type askedSlot struct {
	source string
	tf     string
	ts     int64
}

/* gapFillRun is the outcome of one run, for logs and tests */
type gapFillRun struct {
	Requests int
	Stored   map[string]int
	/* per source: why it was skipped for the rest of the run */
	Disabled map[string]string
	/* the starts a request was sent for in this run, by source and timeframe,
	   so a plan rebuilt after another fill changes a window does not ask them
	   again. The timeframe is part of the key: a daily request must not
	   suppress the hourly candle that shares its midnight. */
	Asked map[askedSlot]bool
}

/* askedStarts is the set of starts this run sent a request for */
func (r *gapFillRun) askedStarts() map[askedSlot]bool {
	if r.Asked == nil {
		r.Asked = map[askedSlot]bool{}
	}
	return r.Asked
}

/*
runGapFill fills the gaps of every timeframe once. It reads local coverage and

	makes no request for a start any source already stored. Each missing start is
	asked from each source at most once in a run: a source with no row for it is
	recorded and the next source is tried. A source that hits a block, a 429 or
	its budget is skipped for the rest of the run, and the run falls through to
	the next source without a retry.

	The sources are asked one at a time, and each source's plan is read from the
	live gaps and ranked across all of its timeframes before it spends anything:
	the request windows holding a start it has never rejected come first, then
	the ones it rejected longest ago, and a coarse timeframe breaks a tie between
	two windows of the same priority. A start a source rejected stays askable,
	but it cannot spend the source's small daily allowance ahead of a start the
	source has not answered for yet, whatever timeframe that start belongs to.
*/
func runGapFill(db *sql.DB, sources []gapSource, now func() time.Time, sleep func(time.Duration)) (gapFillRun, error) {
	run := gapFillRun{Stored: map[string]int{}, Disabled: map[string]string{}}
	if db == nil {
		return run, nil
	}
	var errs []error
	for _, s := range sources {
		if s.needsKey && strings.TrimSpace(s.key) == "" {
			run.Disabled[s.name] = stateNoKey
		}
	}
	for _, s := range sources {
		if _, off := run.Disabled[s.name]; off {
			continue
		}
		if err := fillSourceGaps(db, s, now, sleep, &run); err != nil {
			errs = append(errs, err)
		}
	}
	return run, errors.Join(errs...)
}

/* gapWork is one request window of one source's plan, ranked across its timeframes */
type gapWork struct {
	tf   string
	tfAt int        /* coarse-first position of the timeframe */
	from int64      /* the window's first start */
	key  int64      /* 0 when the window holds a start the source never rejected */
	gap  gapRun     /* the live gap this window was cut from */
	win  fillWindow /* the request window: at most the source's cap of starts */
}

/*
rankSourceWindows ranks one source's work across all of its timeframes. Each

	gap is cut into the windows one request may cover before the retry priority
	is taken, so the priority belongs to the window that will be asked: a gap
	whose first window holds only rejected starts cannot outrank an untried
	window behind it. A window holding a start the source has never rejected
	comes first, then the windows it rejected longest ago, whatever the
	timeframe; coarse-first breaks a tie between two windows of the same
	priority. A start the source already sent a request for in this timeframe in
	this run is not work again, even when another fill changed the window it
	belongs to: the remaining allowance must reach the windows this run has not
	tried yet. The timeframe belongs to that key, so a daily request leaves the
	hourly candle that starts at the same midnight askable.
*/
func rankSourceWindows(db *sql.DB, s gapSource, gaps map[string][]gapRun, asked map[askedSlot]bool) []gapWork {
	var work []gapWork
	for i, tf := range coverageOrder {
		if !s.timeframes[tf] {
			continue
		}
		step := candleSteps[tf]
		if step <= 0 {
			continue
		}
		from, to := gapBounds(gaps[tf])
		rej := slotRejections(db, s.name, tf, from, to)
		for _, g := range gaps[tf] {
			starts := make(map[int64]bool)
			for ts := g.From; ts <= g.To; ts += step {
				if asked[askedSlot{source: s.name, tf: tf, ts: ts}] {
					continue /* a request for it was already sent in this run */
				}
				starts[ts] = true
			}
			for _, win := range splitWindows(tf, starts, s.maxSlotsFor(tf)) {
				work = append(work, gapWork{
					tf: tf, tfAt: i, from: win.From,
					key: windowRetryKey(rej, win.From, win.To, step),
					gap: g, win: win,
				})
			}
		}
	}
	sort.SliceStable(work, func(i, j int) bool {
		a, b := work[i], work[j]
		if a.key != b.key {
			return a.key < b.key
		}
		if a.tfAt != b.tfAt {
			return a.tfAt < b.tfAt
		}
		return a.from < b.from
	})
	return work
}

/*
liveGaps reads the gaps of every timeframe one source fills. The plan is built

	from these, not from a scan taken before an earlier source ran: the windows
	another fill already stored are not work, and a gap that lost its untried
	starts must not keep their retry priority.
*/
func liveGaps(db *sql.DB, s gapSource, now time.Time) (map[string][]gapRun, []error) {
	gaps := map[string][]gapRun{}
	var errs []error
	for _, tf := range coverageOrder {
		if !s.timeframes[tf] {
			continue
		}
		g, err := findGaps(db, tf, now)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		gaps[tf] = g
	}
	return gaps, errs
}

/*
fillSourceGaps spends one source's allowance in the ranked order. When another

	fill changes a window after the plan was ranked, the plan is rebuilt from
	live gaps and reranked before another request is reserved, so a window that
	lost its untried starts cannot spend the allowance on the starts this source
	already rejected. The starts a request was already sent for in this run are
	left out of the rebuilt plan: they are missing because the source is still
	reading them, and asking again would spend the rest of the allowance on the
	same request instead of the windows this run has not tried.
*/
func fillSourceGaps(db *sql.DB, s gapSource, now func() time.Time, sleep func(time.Duration), run *gapFillRun) error {
	var errs []error
	asked := run.askedStarts()
	for pass := 0; pass < gapRerankPasses; pass++ {
		gaps, gerrs := liveGaps(db, s, now())
		errs = append(errs, gerrs...)
		rerank := false
		for _, w := range rankSourceWindows(db, s, gaps, asked) {
			if _, off := run.Disabled[s.name]; off {
				return errors.Join(errs...)
			}
			if containsStr(w.gap.Checked, s.name) {
				continue
			}
			if _, err := fillOne(db, s, w.win, now, sleep, run); err != nil {
				if errors.Is(err, errWindowRefilled) {
					/* another fill changed this window: rank what is left
					   again before a request is reserved for it */
					rerank = true
					break
				}
				errs = append(errs, err)
			}
		}
		if !rerank {
			break
		}
	}
	return errors.Join(errs...)
}

func containsStr(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

/* splitWindows cuts the missing starts into contiguous windows of at most max starts */
func splitWindows(tf string, missing map[int64]bool, max int) []fillWindow {
	step := candleSteps[tf]
	ts := make([]int64, 0, len(missing))
	for t := range missing {
		ts = append(ts, t)
	}
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	var out []fillWindow
	for _, t := range ts {
		if n := len(out); n > 0 && out[n-1].To == t-step && (max <= 0 || out[n-1].slots() < max) {
			out[n-1].To = t
			continue
		}
		out = append(out, fillWindow{TF: tf, Step: step, From: t, To: t})
	}
	return out
}

/*
fillOne asks one source for one window and stores what it returns inside

	that window. It returns the starts the archive holds afterwards: a start
	whose row the store refused, or whose candle was still open, is not one.
	Starts it had no row for are recorded as checked, but only when the request
	succeeded; a start it returned a row for is never recorded as a "no row"
	answer, and neither is a start of an answer that holds a row the interval
	grid cannot place.

	The window is rechecked after the spacing wait and just before the request:
	another fill (the history warmer or the TAO path) may have stored some of
	its starts while this run waited, and a request for them would spend the
	source's budget on rows the archive already holds. When that happens nothing
	is asked: errWindowRefilled tells the caller to rebuild its plan from the
	live gaps and rerank the work left. A request that is sent marks the window's
	starts in run.Asked, so a rebuilt plan does not spend the allowance on them
	again in this run; a window refused before a request is not marked.
*/
func fillOne(db *sql.DB, s gapSource, w fillWindow, now func() time.Time, sleep func(time.Duration), run *gapFillRun) (map[int64]bool, error) {
	live, err := missingInWindow(db, w)
	if err != nil {
		return nil, err
	}
	if len(live) < w.slots() {
		/* part or all of the window was stored after the plan was ranked */
		return nil, errWindowRefilled
	}
	ask := func() error {
		/* the spacing sleep stays outside the lock, so a slow run does not
		   hold the shared Taostats budget against the TAO/USD fills */
		if run.Requests > 0 {
			sleep(gapFillSpacing)
		}
		/* the wait is long enough for another fill to store these starts:
		   the budget must not be spent on a window the archive now holds */
		if live, err := missingInWindow(db, w); err != nil {
			return err
		} else if len(live) < w.slots() {
			return errWindowRefilled
		}
		/* the gate reads the shared Taostats minute budget, so the check and
		   the record must be one step with the TAO/USD path's reservation */
		taoBudgetMu.Lock()
		defer taoBudgetMu.Unlock()
		if allowed, why := sourceGate(db, s.name, s.refresh, now()); !allowed {
			run.Disabled[s.name] = why
			return errGateClosed
		}
		if err := recordSourceRequest(db, s.name, now()); err != nil {
			run.Disabled[s.name] = "request log not writable"
			return errGateClosed
		}
		run.Requests++
		/* the request is sent: its starts are asked for in this run, so a
		   plan rebuilt after another fill changes this window must not
		   spend the allowance on them again. The timeframe is part of the
		   key: the daily candle at this midnight is a different ask */
		asked := run.askedStarts()
		for ts := w.From; ts <= w.To; ts += w.Step {
			asked[askedSlot{source: s.name, tf: w.TF, ts: ts}] = true
		}
		return nil
	}
	res, err := s.fetch(w, ask)
	if errors.Is(err, errWindowRefilled) {
		/* nothing was sent: the caller reranks what is left */
		return nil, errWindowRefilled
	}
	if errors.Is(err, errGateClosed) {
		return nil, nil
	}
	if err == nil {
		/* a row inside the requested window that cannot be assigned to one of
		   its starts is a malformed answer: it leaves no start recorded as
		   "no row", and it takes the same path as a malformed parse */
		err = offGridRow(s.name, w, res)
	}
	if err != nil {
		stop, stateErr := noteSourceFailure(db, s.name, err, now())
		if stop {
			run.Disabled[s.name] = err.Error()
		}
		if stateErr != nil {
			/* the block could not be stored: the run stops and the
			   write failure is reported apart from a recorded block,
			   while the gate keeps the source closed */
			run.Disabled[s.name] = "source state not writable"
			noteCoverageError(db, s.name, w.TF, err.Error(), now())
			return nil, errors.Join(err, fmt.Errorf("%s state: %w", s.name, stateErr))
		}
		noteCoverageError(db, s.name, w.TF, err.Error(), now())
		return nil, err
	}
	in := make([]priceCandle, 0, len(res.Candles))
	returned := map[int64]bool{}
	for _, c := range res.Candles {
		if c.T < w.From || c.T > w.To || returned[c.T] {
			continue
		}
		c.Source = s.name
		returned[c.T] = true
		if !storableCandle(c) {
			/* the source returned this interval but the archive refuses the
			   row: it is neither coverage nor an explicit "no row", so the
			   start stays missing and another source may fill it */
			continue
		}
		in = append(in, c)
	}
	/* the store keeps a row this source already has, so only the rows it
	   really wrote count as stored; the rest are coverage the cache already held */
	added, err := storeSourceCandles(db, s.name, w.TF, w.Step, in, now())
	if err != nil {
		return nil, fmt.Errorf("%s %s store: %w", s.name, w.TF, err)
	}
	run.Stored[s.name+" "+w.TF] += added
	/* confirmed coverage: the starts the archive holds now. A returned row
	   the store skipped (still open, say) is not one, and the caller must
	   keep that start missing instead of treating it as filled. */
	live, cerr := missingInWindow(db, w)
	if cerr != nil {
		return nil, fmt.Errorf("%s %s coverage recheck: %w", s.name, w.TF, cerr)
	}
	got := map[int64]bool{}
	for ts := w.From; ts <= w.To; ts += w.Step {
		if !live[ts] {
			got[ts] = true
		}
	}
	at := now().Unix()
	pending := map[int64]bool{}
	for _, ts := range res.Pending {
		pending[ts] = true
	}
	rejected := map[int64]bool{}
	for _, ts := range res.Rejected {
		rejected[ts] = true
	}
	var rejectedStarts []int64
	for ts := w.From; ts <= w.To; ts += w.Step {
		/* a returned row is not a "no row" answer, even when the archive
		   refused it: it must stay askable, not be recorded as checked.
		   A row the source sent with unusable values is the same: the
		   source may correct it, so a later run must be able to ask */
		if !got[ts] && !pending[ts] && !returned[ts] && !rejected[ts] {
			_, _ = db.Exec(`INSERT OR IGNORE INTO price_slot_checks (timeframe, ts, source, checked_at) VALUES (?, ?, ?, ?)`,
				w.TF, ts, s.name, at)
		}
		if rejected[ts] {
			rejectedStarts = append(rejectedStarts, ts)
		}
	}
	/* the start stays askable, but this source is asked for it only after
	   the starts it has never rejected: a small daily allowance must not
	   be spent retrying the same rows ahead of a new gap */
	noteSlotRejections(db, s.name, w.TF, rejectedStarts, now())
	/* a stored success supersedes a state write that is still pending in this
	   install database; a failed one must leave the pending block in force,
	   and another install database's block is not this write's to clear */
	if err := setSourceState(db, sourceState{Source: s.name, State: stateOK, UpdatedAt: at}); err == nil {
		clearPendingSourceStateFor(db, s.name, at)
	}
	noteCoverageSuccess(db, s.name, w.TF, now())
	return got, nil
}

/* time between two requests of one run */
var gapFillSpacing = 7 * time.Second

/*
offGridRow names a row of an answer that sits inside the requested interval but

	cannot be assigned to one of its starts, or nil when every row fits. Candles,
	pending starts and rejected starts all say the source answered for an
	interval, so such an answer is malformed, not empty: recording its starts as
	"no row" would skip the source for good even after it corrects the
	timestamp. The request covers the whole last interval, so its end is w.To
	plus one step: a row a second past the last start is still inside it, while
	a row at or past that end is outside the request and ignored. The caller
	takes the failed-request path and stores nothing.
*/
func offGridRow(source string, w fillWindow, res fillResult) error {
	starts := make([]int64, 0, len(res.Candles)+len(res.Pending)+len(res.Rejected))
	for _, c := range res.Candles {
		starts = append(starts, c.T)
	}
	starts = append(starts, res.Pending...)
	starts = append(starts, res.Rejected...)
	for _, ts := range starts {
		if ts < w.From || ts >= w.To+w.Step {
			continue /* outside the requested interval: not an answer for a start of it */
		}
		if (ts-w.From)%w.Step == 0 {
			continue
		}
		return fmt.Errorf("%s %s: row at %d is off the %ds interval grid of the window from %d",
			source, w.TF, ts, w.Step, w.From)
	}
	return nil
}

/*
priceGapSources builds the source list in priority order from this install's

	own environment. A keyed source with no key stays in the list so the run
	can name it, but it is never asked.
*/
func priceGapSources(client *http.Client, getenv func(string) string, now func() time.Time) []gapSource {
	bKey := strings.TrimSpace(getenv("BITTENSOR_AI_API_KEY"))
	tKey := strings.TrimSpace(getenv("TAOSTATS_API_KEY"))
	return []gapSource{
		{
			name: sourceBittensorAI, needsKey: true, key: bKey, refresh: getenv("BITTENSOR_AI_REFRESH") == "1",
			timeframes: map[string]bool{"5m": true, "1h": true, "4h": true, "1d": true}, maxSlots: bittensorAIMaxSlots,
			fetch: func(w fillWindow, ask func() error) (fillResult, error) {
				return fetchBittensorAIWindow(client, bKey, w, ask, now())
			},
		},
		{
			name: sourceTaostats, needsKey: true, key: tKey, refresh: getenv("TAOSTATS_REFRESH") == "1",
			timeframes: map[string]bool{"1h": true, "1d": true}, maxSlots: taostatsLimit,
			/* every pool sample is priced with a TAO/USD point, so the window is
			   split small enough that its rate pages fit one minute's budget */
			slotsByTF: taostatsWindowSlots,
			fetch: func(w fillWindow, ask func() error) (fillResult, error) {
				return fetchTaostatsWindow(client, tKey, w, ask, now())
			},
		},
		{
			/* GeckoTerminal has no key and no refresh flag, so a stored block does
			   not stop it for good: it stays limited by Retry-After and the budget */
			name: sourceGecko, refresh: true,
			timeframes: map[string]bool{"5m": true, "1h": true, "4h": true, "1d": true}, maxSlots: geckoMaxSlots,
			fetch: func(w fillWindow, ask func() error) (fillResult, error) {
				return fetchGeckoWindow(client, w, ask, now())
			},
		},
	}
}

/*
gapFiller runs the fill at startup and when a page asks for the archive. It

	never runs twice at once, and page loads start it at most once per
	gapFillMinInterval. The page never waits for it.
*/
type gapFiller struct {
	mu      sync.Mutex
	running bool
	last    time.Time
	run     func()
}

func newGapFiller(db *sql.DB, getenv func(string) string) *gapFiller {
	client := &http.Client{Timeout: 20 * time.Second}
	return &gapFiller{run: func() {
		run, err := runGapFill(db, priceGapSources(client, getenv, time.Now), time.Now, time.Sleep)
		logGapFill(run, err)
	}}
}

/* kick starts one run in the background unless one runs or ran recently */
func (f *gapFiller) kick(now time.Time, force bool) bool {
	if f == nil {
		return false
	}
	f.mu.Lock()
	if f.running || (!force && now.Sub(f.last) < gapFillMinInterval) {
		f.mu.Unlock()
		return false
	}
	f.running, f.last = true, now
	f.mu.Unlock()
	go func() {
		defer func() { f.mu.Lock(); f.running = false; f.mu.Unlock() }()
		defer logPanic("price gap fill")
		f.run()
	}()
	return true
}

/* logGapFill writes one line per run that asked something, and nothing otherwise */
func logGapFill(run gapFillRun, err error) {
	if run.Requests == 0 && err == nil {
		return
	}
	msg := fmt.Sprintf("[price] gap fill: %d requests, stored %v", run.Requests, run.Stored)
	if len(run.Disabled) > 0 {
		msg += fmt.Sprintf(", skipped %v", run.Disabled)
	}
	if err != nil {
		msg += ", error: " + err.Error()
	}
	log.Print(msg)
}
