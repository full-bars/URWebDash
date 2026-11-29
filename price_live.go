package main

// The live tail: every good live quote, kept as a point after the last stored
// candle so an open page shows the price move between closed intervals.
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
	liveTailMax         = 720
	liveWatchedInterval = 5 * time.Second
	liveWatchTimeout    = 15 * time.Second
)

type liveWatchState struct {
	mu   sync.Mutex
	last time.Time
}

func (s *liveWatchState) heartbeat(now time.Time) {
	s.mu.Lock()
	s.last = now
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
	mu     sync.Mutex
	points []liveTailPoint
}

var liveTail = &liveTailStore{}

/* add keeps one point per quote: a quote served again from the cache is not a new point */
func (s *liveTailStore) add(doc priceDoc, at time.Time) {
	if !(doc.AlphaUSD > 0) || !finite(doc.AlphaUSD) {
		return
	}
	p := liveTailPoint{T: at.Unix(), Close: doc.AlphaUSD, Source: doc.Source, Endpoint: doc.SourceEndpoint, Block: doc.Block, TaoUSDSource: doc.TAOUSDSource, Pool: doc.PoolState}
	s.mu.Lock()
	defer s.mu.Unlock()
	if n := len(s.points); n > 0 && s.points[n-1].T >= p.T {
		return
	}
	s.points = append(s.points, p)
	if len(s.points) > liveTailMax {
		s.points = append([]liveTailPoint(nil), s.points[len(s.points)-liveTailMax:]...)
	}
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

func (s *liveTailStore) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.points = nil
}

/* handlePriceLive serves the retained in-memory tail and the pool state. It never starts a fetch */
func handlePriceLive(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	now := time.Now()
	if r.Method == http.MethodGet && r.URL.Query().Get("watch") == "1" {
		liveWatch.heartbeat(now)
	}
	_ = json.NewEncoder(w).Encode(map[string]any{
		"points":          liveTail.since(0),
		"maxPoints":       liveTailMax,
		"intervalSeconds": int(liveWatch.interval(now) / time.Second),
		"pool":            rpcLivePool.status(),
	})
}

/*
livePriceTick is one turn of the live poller: a real lookup on the active

	endpoint (through the price cache, so the page and the tail get it), then
	the standby's ping or its five-minute lookup.
*/
func livePriceTick() {
	if _, _, err := refreshPriceNow(); err != nil {
		fmt.Printf("[price] live refresh failed: %v\n", err)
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
