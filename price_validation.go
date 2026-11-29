package main

// Cross-source checks for one interval.
//
// The checks read only the rows already stored in the archive. They never
// ask a source for anything, so validation adds no API call.
//
// For each interval start the rows of every source are compared:
//   - A row in a live interval is stale when it was fetched longer ago than the
//     interval TTL. A settled interval is closed, and its stored values cannot
//     change, so its rows are never marked stale.
//   - The median close of the valid rows (not stale, not carried, a finite
//     price above zero) is the reference. With three or more valid rows, a row
//     more than 5% from the median is an outlier. It stays stored and listed,
//     but it is not the served value.
//   - When no majority agrees (two rows more than 5% apart, or most rows off
//     the median), the interval is disputed. The higher-priority source is kept
//     and the readout says so.
//   - A row whose close is zero, negative or non-finite is never served as a
//     traded interval. When no valid row exists, the fallback can only be a
//     carried row that holds a usable price; an interval with nothing else is
//     not served, so the gap filler can replace it.
// Values are never averaged into a served row. The served row is one real row.

import (
	"math"
	"sort"
	"strings"
	"time"
)

/* a row this far from the median close (as a fraction) is an outlier */
const outlierLimit = 0.05

/* staleTTL is how old a fetch may be before a row in a live interval is stale */
var staleTTL = map[string]time.Duration{
	"5m": 10 * time.Minute,
	"1h": 2 * time.Hour,
	"4h": 8 * time.Hour,
	"1d": 48 * time.Hour,
}

/* the reasons a served row names when a higher source was passed over */
const (
	choiceStaleSkipped   = "higher source stale"
	choiceOutlierSkipped = "higher source is an outlier"
)

/* rowEndpoint returns the RPC endpoint label a source name carries, if any */
func rowEndpoint(source string) string {
	if source == taostatsRPCLabel {
		return taostatsRPCLabel
	}
	p := sourceBittensorRPC + " ("
	if strings.HasPrefix(source, p) && strings.HasSuffix(source, ")") {
		return source[len(p) : len(source)-1]
	}
	return ""
}

/*
isLive tells whether an interval is still inside its TTL. Only rows of a live

	interval can be stale. A zero clock or an unknown timeframe turns the
	staleness check off.
*/
func isLive(tf string, step int64, t int64, now time.Time) (time.Duration, bool) {
	ttl, ok := staleTTL[tf]
	if !ok || now.IsZero() || step <= 0 {
		return 0, false
	}
	return ttl, t+step > now.Add(-ttl).Unix()
}

func closeDev(a, ref float64) float64 { return math.Abs(a-ref) / ref }

func median(v []float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	n := len(s)
	if n%2 == 1 {
		return s[n/2]
	}
	return (s[n/2-1] + s[n/2]) / 2
}

/*
validateSlot labels the rows of one interval and picks the served one. It

	returns the labelled rows (same order as given), the index of the served row,
	and false when no row may be served (no valid row and no usable carried one).
*/
func validateSlot(group []priceCandle, tf string, now time.Time) ([]priceCandle, int, bool) {
	rows := append([]priceCandle(nil), group...)
	step := candleSteps[tf]
	valid := []int{}
	for i := range rows {
		rows[i].Endpoint = rowEndpoint(rows[i].Source)
		if ttl, live := isLive(tf, step, rows[i].T, now); live && now.Unix()-rows[i].FetchedAt > int64(ttl/time.Second) {
			rows[i].Stale = true
			continue
		}
		c := rows[i].Close
		if !rows[i].Carried && c > 0 && !math.IsInf(c, 0) && !math.IsNaN(c) {
			valid = append(valid, i)
		}
	}

	disputed := false
	switch {
	case len(valid) == 2:
		a, b := rows[valid[0]].Close, rows[valid[1]].Close
		disputed = closeDev(a, (a+b)/2) > outlierLimit/2
	case len(valid) >= 3:
		closes := make([]float64, len(valid))
		for k, i := range valid {
			closes[k] = rows[i].Close
		}
		med := median(closes)
		agree := 0
		for _, i := range valid {
			if closeDev(rows[i].Close, med) > outlierLimit {
				rows[i].Outlier = true
			} else {
				agree++
			}
		}
		if agree*2 <= len(valid) {
			/* no majority defines the norm, so no row is called an outlier */
			disputed = true
			for _, i := range valid {
				rows[i].Outlier = false
			}
		}
	}

	/* served row: the best-ranked valid row that is not an outlier, else the
	   best-ranked carried row with a usable price. A traded row whose close is
	   zero or non-finite is never served as a traded interval. */
	chosen := -1
	for _, i := range valid {
		if !rows[i].Outlier && (chosen < 0 || sourceRank(rows[i]) < sourceRank(rows[chosen])) {
			chosen = i
		}
	}
	if chosen < 0 {
		for i := range rows {
			if rows[i].Stale || !rows[i].Carried || rows[i].Close <= 0 || !finite(rows[i].Close) {
				continue
			}
			if chosen < 0 || sourceRank(rows[i]) < sourceRank(rows[chosen]) {
				chosen = i
			}
		}
	}
	for i := range rows {
		rows[i].Disputed = disputed
	}
	if chosen < 0 {
		return rows, -1, false
	}

	best := &rows[chosen]
	best.Compared = len(valid)
	if best.Carried || best.Outlier {
		best.Agreed = 0
	} else {
		best.Agreed = 1
		for _, i := range valid {
			if i == chosen || rows[i].Outlier {
				continue
			}
			if disputed {
				/* pairwise: within the limit of the served close */
				if closeDev(rows[i].Close, (rows[i].Close+best.Close)/2) <= outlierLimit/2 {
					best.Agreed++
				}
			} else {
				best.Agreed++
			}
		}
	}

	if len(rows) == 1 {
		best.Choice = choiceOnly
		return rows, chosen, true
	}
	/* the reason is the one of the best-priority source that was passed over */
	passed := -1
	for i := range rows {
		if i == chosen || rows[i].Source == best.Source {
			continue
		}
		best.AlsoStored = append(best.AlsoStored, rows[i].Source)
		switch {
		case rows[i].Stale:
			best.Excluded = append(best.Excluded, rows[i].Source+" (stale)")
		case rows[i].Outlier:
			best.Excluded = append(best.Excluded, rows[i].Source+" (outlier)")
		}
		if priorityOf(rows[i].Source) < priorityOf(best.Source) && (passed < 0 || priorityOf(rows[i].Source) < priorityOf(rows[passed].Source)) {
			passed = i
		}
	}
	switch {
	case passed < 0:
		best.Choice = choicePriority
	case rows[passed].Stale:
		best.Choice = choiceStaleSkipped
	case rows[passed].Outlier:
		best.Choice = choiceOutlierSkipped
	case rows[passed].Carried && !best.Carried:
		best.Choice = choiceTraded
	default:
		best.Choice = choicePriority
	}
	return rows, chosen, true
}

/* sourceValidation counts the labelled rows of one source in one timeframe */
type sourceValidation struct {
	Stale    int `json:"stale"`
	Outliers int `json:"outliers"`
}

/* validationSummary is the archive-wide result of the checks for one timeframe */
type validationSummary struct {
	StaleTTLSeconds int64 `json:"staleTtlSeconds"`
	OutlierLimitPct int   `json:"outlierLimitPct"`
	Stale           int   `json:"stale"`
	Outliers        int   `json:"outliers"`
	/* interval starts where the sources disagree with no majority */
	Disputed []int64                     `json:"disputed"`
	BySource map[string]sourceValidation `json:"bySource"`
}

/*
validateRows runs the checks on rows sorted by time. It returns every row

	labelled, one served row per interval, and the summary.
*/
func validateRows(rows []priceCandle, tf string, now time.Time) ([]priceCandle, []priceCandle, validationSummary) {
	all := make([]priceCandle, 0, len(rows))
	merged := []priceCandle{}
	sum := validationSummary{
		StaleTTLSeconds: int64(staleTTL[tf] / time.Second),
		OutlierLimitPct: int(outlierLimit * 100),
		Disputed:        []int64{},
		BySource:        map[string]sourceValidation{},
	}
	for i := 0; i < len(rows); {
		j := i
		for j < len(rows) && rows[j].T == rows[i].T {
			j++
		}
		labelled, chosen, ok := validateSlot(rows[i:j], tf, now)
		for _, c := range labelled {
			if c.Stale || c.Outlier {
				v := sum.BySource[c.Source]
				if c.Stale {
					v.Stale++
					sum.Stale++
				}
				if c.Outlier {
					v.Outliers++
					sum.Outliers++
				}
				sum.BySource[c.Source] = v
			}
			row := c
			row.AlsoStored, row.Excluded, row.Choice, row.Agreed, row.Compared = nil, nil, "", 0, 0
			all = append(all, row)
		}
		if len(labelled) > 0 && labelled[0].Disputed {
			sum.Disputed = append(sum.Disputed, rows[i].T)
		}
		if ok {
			merged = append(merged, labelled[chosen])
		}
		i = j
	}
	return all, merged, sum
}
