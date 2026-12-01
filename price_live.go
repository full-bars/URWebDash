package main

// The live tail: the first successful live quote and every subsequent quote
// whose decoded price differs from the last stored live point, kept in memory
// after the last stored candle so an open page shows real price moves between
// closed intervals. Polls that return an identical price (including after an
// endpoint failover) advance the heartbeat lastChecked timestamp without
// appending a duplicate point.
//
// A live point is never written to the candle archive. A candle is a closed
// interval with an open, high, low and close from one source, and a quote taken
// every 5 or 30 seconds is none of that. The tail lives in memory, holds the
// last liveTailMax points, and starts empty after a restart.

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	liveTailMax = 720
	/* the oldest quote that still counts as a sample of the open interval */
	liveSampleMaxAge    = 90 * time.Second
	liveWatchedInterval = 5 * time.Second
	liveWatchTimeout    = 15 * time.Second
)

type liveWatchState struct {
	mu   sync.Mutex
	last time.Time
}

func (s *liveWatchState) heartbeat(now time.Time) {
	s.mu.Lock()
	/* two handlers can sample time before either takes the lock: the older
	   stamp must not overwrite the newer one */
	if now.After(s.last) {
		s.last = now
	}
	s.mu.Unlock()
}

func (s *liveWatchState) interval(now time.Time) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.last.IsZero() && now.Sub(s.last) < liveWatchTimeout {
		return liveWatchedInterval
	}
	return rpcPollInterval
}

var liveWatch liveWatchState

type liveTailPoint struct {
	T            int64   `json:"t"`
	Close        float64 `json:"close"`
	Source       string  `json:"source"`
	Endpoint     string  `json:"endpoint,omitempty"`
	Block        int64   `json:"block,omitempty"`
	TaoUSDSource string  `json:"taoUsdSource,omitempty"`
	/* the pool state at the time: active and standby, or single endpoint */
	Pool string `json:"pool,omitempty"`
}

type liveTailStore struct {
	mu          sync.Mutex
	points      []liveTailPoint
	lastChecked int64
}

var liveTail = &liveTailStore{}

/*
add keeps the first successful quote and appends subsequent points only when
the decoded price differs from the last stored live point. Every valid quote
advances lastChecked so heartbeat polls stay visible without polluting the tail.
*/
func (s *liveTailStore) add(doc priceDoc, at time.Time) bool {
	if !(doc.AlphaUSD > 0) || !finite(doc.AlphaUSD) {
		return false
	}
	p := liveTailPoint{T: at.Unix(), Close: doc.AlphaUSD, Source: doc.Source, Endpoint: doc.SourceEndpoint, Block: doc.Block, TaoUSDSource: doc.TAOUSDSource, Pool: doc.PoolState}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.T > s.lastChecked {
		s.lastChecked = p.T
	}
	if n := len(s.points); n > 0 {
		last := s.points[n-1]
		/* a held quote is the last accepted block served again: a changed USD
		   close there is the FX rate moving, not a trade, so only the check
		   time above advances and the stored point keeps its price. The tail
		   cannot use the last plotted block to tell: the pool may hold a block
		   whose price matched the one before it, so that block never became a
		   point. An established tail therefore treats every held quote as a
		   heartbeat, and a genuine move still arrives on a non-held quote. */
		if doc.Held {
			return false
		}
		/* an unchanged close and an older quote never append */
		if last.Close == p.Close || last.T > p.T {
			return false
		}
		if last.T == p.T {
			/* a change inside the same second replaces the point, so the chart
			   does not show the old price while the cache already has the new */
			s.points[n-1] = p
			return true
		}
	}
	s.points = append(s.points, p)
	if len(s.points) > liveTailMax {
		s.points = append([]liveTailPoint(nil), s.points[len(s.points)-liveTailMax:]...)
	}
	return true
}

func (s *liveTailStore) since(t int64) []liveTailPoint {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []liveTailPoint{}
	for _, p := range s.points {
		if p.T >= t {
			out = append(out, p)
		}
	}
	return out
}

func (s *liveTailStore) snapshot() (pts []liveTailPoint, lastChecked, lastChanged int64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	pts = make([]liveTailPoint, len(s.points))
	copy(pts, s.points)
	lastChecked = s.lastChecked
	if n := len(s.points); n > 0 {
		lastChanged = s.points[n-1].T
	}
	return pts, lastChecked, lastChanged
}

func (s *liveTailStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = nil
	s.lastChecked = 0
}

/* handlePriceLive serves the retained in-memory tail and the pool state. It never starts a fetch */
func handlePriceLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	now := time.Now()
	if r.Method == http.MethodGet && r.URL.Query().Get("watch") == "1" {
		liveWatch.heartbeat(now)
	}
	pts, lastChecked, lastChanged := liveTail.snapshot()
	_ = json.NewEncoder(w).Encode(map[string]any{
		"points":          pts,
		"maxPoints":       liveTailMax,
		"intervalSeconds": int(liveWatch.interval(now) / time.Second),
		"pool":            rpcLivePool.status(),
		"lastCheckedAt":   lastChecked,
		"lastChangedAt":   lastChanged,
	})
}

/*
livePriceTick is one turn of the live poller: a real lookup on the active

	endpoint (through the price cache, so the page and the tail get it), then
	the standby's ping or its five-minute lookup.
*/
func livePriceTick() {
	doc, age, err := refreshPriceNow()
	if err != nil {
		fmt.Printf("[price] live refresh failed: %v\n", err)
	} else if serr := archiveLiveQuote(chainDB, time.Now(), doc, age); serr != nil {
		/* a chart row failing must not stop the live quote */
		fmt.Printf("[price] chain sample: %v\n", serr)
	}
	if len(rpcEndpoints) > 0 && !strings.EqualFold(strings.TrimSpace(os.Getenv("PRICE_RPC")), "off") {
		rpcLivePool.tendStandby()
	}
}

type livePollSchedule struct {
	last  time.Time
	watch *liveWatchState
}

func (s *livePollSchedule) due(now time.Time) bool {
	if now.Sub(s.last) < s.watch.interval(now) {
		return false
	}
	s.last = now
	return true
}

/* The shorter tick permits a visible Markets page to accelerate polling. */
func runLivePricePoll() {
	schedule := livePollSchedule{last: time.Now(), watch: &liveWatch}
	t := time.NewTicker(liveWatchedInterval)
	defer t.Stop()
	for now := range t.C {
		if schedule.due(now) {
			livePriceTick()
		}
	}
}
