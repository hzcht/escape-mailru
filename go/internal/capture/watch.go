package capture

import (
	"context"
	"sync"
	"time"

	"mexporter/internal/cdp"
)

type targetLister interface {
	PageTargets(ctx context.Context) ([]cdp.PageTarget, error)
}

type targetWatcher struct {
	browser  targetLister
	dial     func(context.Context, string) (devtoolsConn, error)
	interval time.Duration
	auth     *capturedAuth
	stopCh   chan struct{}
	done     chan struct{}
	mu       sync.Mutex
	seen     map[string]bool
	conns    []devtoolsConn
	closed   bool
}

func startTargetWatcher(browser *cdp.Browser, primaryWS string, auth *capturedAuth) *targetWatcher {
	dial := func(ctx context.Context, wsURL string) (devtoolsConn, error) {
		return cdp.Dial(ctx, wsURL)
	}
	return newTargetWatcher(browser, primaryWS, auth, dial, 750*time.Millisecond)
}

func newTargetWatcher(browser targetLister, primaryWS string, auth *capturedAuth, dial func(context.Context, string) (devtoolsConn, error), interval time.Duration) *targetWatcher {
	if interval <= 0 {
		interval = 750 * time.Millisecond
	}
	w := &targetWatcher{
		browser:  browser,
		dial:     dial,
		interval: interval,
		auth:     auth,
		stopCh:   make(chan struct{}),
		done:     make(chan struct{}),
		seen:     map[string]bool{primaryWS: true},
	}
	go w.loop()
	return w
}

func (w *targetWatcher) loop() {
	defer close(w.done)
	ticker := time.NewTicker(w.interval)
	defer ticker.Stop()
	for {
		select {
		case <-w.stopCh:
			return
		case <-ticker.C:
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		targets, err := w.browser.PageTargets(ctx)
		cancel()
		if err != nil {
			continue
		}
		for _, target := range targets {
			w.attach(target)
		}
	}
}

func (w *targetWatcher) attach(target cdp.PageTarget) {
	w.mu.Lock()
	if w.closed || w.seen[target.WebSocketDebuggerURL] {
		w.mu.Unlock()
		return
	}
	w.seen[target.WebSocketDebuggerURL] = true
	w.mu.Unlock()

	dctx, dcancel := context.WithTimeout(context.Background(), 5*time.Second)
	conn, err := w.dial(dctx, target.WebSocketDebuggerURL)
	dcancel()
	if err != nil {
		return
	}
	conn.SetEventHandler(w.auth.handle)
	ectx, ecancel := context.WithTimeout(context.Background(), enableTimeout)
	err = conn.Call(ectx, "Network.enable", nil, nil)
	ecancel()
	if err != nil {
		_ = conn.Close()
		return
	}
	w.auth.logf("capture: watching another browser tab")
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		_ = conn.Close()
		return
	}
	w.conns = append(w.conns, conn)
	w.mu.Unlock()
}

func (w *targetWatcher) stop() {
	close(w.stopCh)
	select {
	case <-w.done:
	case <-time.After(3 * time.Second):
	}
	w.mu.Lock()
	w.closed = true
	conns := w.conns
	w.conns = nil
	w.mu.Unlock()
	for _, conn := range conns {
		_ = conn.Close()
	}
}
