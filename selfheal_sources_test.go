package main

import (
	"context"
	"net/http"
	"testing"
	"time"
)

func TestRetryHintIsCapped(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	for _, v := range []string{"99999999999999", now.AddDate(5, 0, 0).UTC().Format(http.TimeFormat)} {
		if d, ok := retryAfterValue(v, now); !ok || d != maxRetryHint {
			t.Errorf("%s: %s %v", v, d, ok)
		}
	}
	if _, d, _ := jsonRateLimit([]byte(`{"code":429,"retry_after":1e300}`)); d != maxRetryHint {
		t.Errorf("body hint: %s", d)
	}
}

// An endpoint that once reported a block far ahead must not freeze the price.
func TestPoolRecoversFromABlockFarAhead(t *testing.T) {
	const real = 9_000_000
	h := newPoolHarness(t, "A", "B")
	h.warm(t)
	a, b := h.net.last(h.eps[0].URL), h.net.last(h.eps[1].URL)
	setFakeBlock(a, real*2, testHash(1))
	setFakeBlock(b, real*2, testHash(1))
	if _, err := h.pool.quote(context.Background()); err != nil {
		t.Fatal(err)
	}
	setFakeBlock(a, real, testHash(2))
	setFakeBlock(b, real, testHash(2))
	if q, err := h.pool.quote(context.Background()); err != nil || !q.Held {
		t.Fatalf("a lower block must be held at first: %+v %v", q, err)
	}
	h.clk.add(rpcHeldMax)
	if q, err := h.pool.quote(context.Background()); err != nil || q.Held || q.Block != real {
		t.Fatalf("still frozen: %+v %v", q, err)
	}
}
