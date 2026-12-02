package capture

import (
	"context"
	"sync"
	"time"

	"mexporter/internal/cdp"
)

type targetWatcher struct {
	browser *cdp.Browser
	auth    *capturedAuth
	stopCh  chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	seen    map[string]bool
	conns   []*cdp.Conn
	closed  bool
}

func startTargetWatcher(browser *cdp.Browser, primaryWS string, auth *capturedAuth) *targetWatcher {
	w := &targetWatcher{
		browser: browser,
		auth:    auth,
		stopCh:  make(chan struct{}),
		done:    make(chan struct{}),
		seen:    map[string]bool{primaryWS: true},
	}
	go w.loop()
	return w
}

func (w *targetWatcher) loop() {
	defer close(w.done)
	ticker := time.NewTicker(750 * time.Millisecond)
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
	conn, err := cdp.Dial(dctx, target.WebSocketDebuggerURL)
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

// devtoolsCookie mirrors a Chrome cookie as returned by DevTools.
