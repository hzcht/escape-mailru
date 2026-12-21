package exporter

import (
	"context"
	"errors"
	"testing"
	"time"

	"mexporter/internal/journal"
	"mexporter/internal/layout"
	"mexporter/internal/mailapi"
)

func TestAdaptiveLimiterHalvesOnRateLimit(t *testing.T) {
	l := newAdaptiveLimiter(8)
	for _, want := range []int{4, 2, 1} {
		got, changed := l.onRateLimit()
		if !changed || got != want {
			t.Fatalf("onRateLimit = (%d, %t), want (%d, true)", got, changed, want)
		}
	}
	if got, changed := l.onRateLimit(); changed || got != 1 {
		t.Fatalf("onRateLimit at floor = (%d, %t), want (1, false)", got, changed)
	}
}

func TestAdaptiveLimiterRecoversToMax(t *testing.T) {
	l := newAdaptiveLimiter(4)
	l.onRateLimit() // 2
	l.onRateLimit() // 1
	for i := 0; i < limiterRecoverySuccesses-1; i++ {
		if _, changed := l.onSuccess(); changed {
			t.Fatalf("limit raised after %d successes", i+1)
		}
	}
	for want := 2; want <= 4; want++ {
		got, changed := l.onSuccess()
		if !changed || got != want {
			t.Fatalf("onSuccess = (%d, %t), want (%d, true)", got, changed, want)
		}
		for i := 0; i < limiterRecoverySuccesses-1; i++ {
			l.onSuccess()
		}
	}
	if got, changed := l.onSuccess(); changed || got != 4 {
		t.Fatalf("onSuccess above max = (%d, %t), want (4, false)", got, changed)
	}
}

func TestAdaptiveLimiterAcquireBlocks(t *testing.T) {
	l := newAdaptiveLimiter(1)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() { got <- l.acquire(context.Background()) }()
	select {
	case err := <-got:
		t.Fatalf("acquired a second slot while full (err=%v)", err)
	case <-time.After(20 * time.Millisecond):
	}
	l.release()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("waiter was not woken after release")
	}
	l.release()
}

func TestAdaptiveLimiterAcquireHonorsContext(t *testing.T) {
	l := newAdaptiveLimiter(1)
	if err := l.acquire(context.Background()); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := l.acquire(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
}

func TestRateLimitReducesDownloadConcurrency(t *testing.T) {
	account := t.TempDir()
	j, err := journal.Open(account, "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = j.Close() }()
	f := twoMessages()
	f.downloadErr["m1"] = &mailapi.RateLimitError{RetryAfter: time.Millisecond}
	s := New(f, j, Options{AccountDir: account, Workers: 4, PageSize: 2, Delay: 0})
	sum, err := s.Run(context.Background(), []*layout.Node{node("0", "Inbox", 2)})
	if err != nil {
		t.Fatal(err)
	}
	if sum.Failed != 1 || sum.Downloaded != 1 {
		t.Fatalf("summary = %+v", sum)
	}
	s.limiter.mu.Lock()
	limit := s.limiter.limit
	s.limiter.mu.Unlock()
	if limit >= 4 {
		t.Fatalf("limiter limit = %d, want < 4 after a rate limit", limit)
	}
}
