package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-faster/errors"
)

const progressTimeout = 5 * time.Minute

type chatProgress struct {
	at, history time.Time
	lag         time.Duration
}

type health struct {
	mu             sync.Mutex
	started        time.Time
	commandReady   bool
	requireHistory bool
	chats          map[int64]chatProgress
}

func (h *health) commandStarted() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commandReady = true
}

func (h *health) history(chat int64) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.chats[chat]
	p.history = time.Now()
	h.chats[chat] = p
}

func (h *health) progress(chat int64, lag time.Duration) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.chats[chat]
	p.at, p.lag = time.Now(), lag
	h.chats[chat] = p
}

func (h *health) status(now time.Time) (bool, time.Duration, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ready := h.commandReady
	var lag time.Duration
	for id, p := range h.chats {
		if h.requireHistory && p.history.Before(p.at) {
			p.at = p.history
		}
		if p.at.IsZero() {
			ready = false
			continue
		}
		lag = max(lag, p.lag)
		if now.Sub(p.at) > progressTimeout {
			return false, lag, errors.Errorf("chat %d has not completed a pass since %s", id, p.at)
		}
	}
	if !ready && now.Sub(h.started) > progressTimeout {
		return false, lag, errors.New("Telegram clients did not become ready")
	}
	return ready, lag, nil
}

func (h *health) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ready, lag, _ := h.status(time.Now())
	switch r.URL.Path {
	case "/healthz":
		if !ready {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		_, _ = fmt.Fprintln(w, "ok")
	case "/metrics":
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		value := 0
		if ready {
			value = 1
		}
		_, _ = fmt.Fprintf(w, "reactor_healthy %d\nreactor_lag_seconds %.0f\n", value, lag.Seconds())
	default:
		http.NotFound(w, r)
	}
}

func (h *health) serve(ctx context.Context, addr string) error {
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !net.ParseIP(host).IsLoopback() {
		return errors.New("REACTOR_HEALTH_ADDR must be a loopback IP and port")
	}
	s := &http.Server{Addr: addr, Handler: h, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 5 * time.Second}
	stop := context.AfterFunc(ctx, func() { _ = s.Close() })
	defer stop()
	err = s.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return ctx.Err()
	}
	return err
}

func (h *health) watch(ctx context.Context) error {
	ticker := time.NewTicker(10 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case now := <-ticker.C:
			if _, _, err := h.status(now); err != nil {
				return err
			}
		}
	}
}
