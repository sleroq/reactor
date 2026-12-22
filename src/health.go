package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"sync"
	"time"

	"github.com/go-faster/errors"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
)

const progressTimeout = 5 * time.Minute

type chatProgress struct {
	at, history                   time.Time
	ratingLimited, historyLimited time.Time
	stats                         db.WorkStats
}

type health struct {
	mu                 sync.Mutex
	classifierBackfill monitor.BackfillProgress
	started            time.Time
	commandReady       bool
	requireHistory     bool
	chats              map[int64]chatProgress
}

func newHealth(options Options) *health {
	state := &health{started: time.Now(), chats: make(map[int64]chatProgress), requireHistory: options.Env.Recover}
	for _, source := range options.ChatsToMonitor {
		state.chats[source.ChannelID] = chatProgress{}
	}
	return state
}

func (h *health) commandStarted() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.commandReady = true
}

func limitedSince(previous, now time.Time, limited bool) time.Time {
	if !limited {
		return time.Time{}
	}
	if previous.IsZero() {
		return now
	}
	return previous
}

func (h *health) history(chat int64, limited bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.chats[chat]
	p.history = time.Now()
	p.historyLimited = limitedSince(p.historyLimited, p.history, limited)
	h.chats[chat] = p
}

func (h *health) progress(chat int64, stats db.WorkStats, limited bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	p := h.chats[chat]
	if !h.requireHistory {
		stats.PendingIDs = 0
	}
	p.at, p.stats = time.Now(), stats
	p.ratingLimited = limitedSince(p.ratingLimited, p.at, limited)
	h.chats[chat] = p
}

func (h *health) backfill(p monitor.BackfillProgress) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.classifierBackfill = p
}

type metrics struct {
	backfill                                                     monitor.BackfillProgress
	liveLag, historyAge, historyStalled, pendingIDs, rateLimited int64
}

func (m *metrics) observe(now time.Time, p chatProgress) {
	s := p.stats
	if s.LiveDue != 0 {
		m.liveLag = max(m.liveLag, now.Unix()-s.LiveDue)
	}
	if s.PendingIDs > 0 {
		m.pendingIDs += s.PendingIDs
		m.historyAge = max(m.historyAge, now.Unix()-s.HistoryStarted)
		m.historyStalled = max(m.historyStalled, now.Unix()-max(s.HistoryStarted, s.HistoryAdvanced))
	}
	for _, since := range []time.Time{p.ratingLimited, p.historyLimited} {
		if !since.IsZero() {
			m.rateLimited = max(m.rateLimited, now.Unix()-since.Unix())
		}
	}
}

func (h *health) status(now time.Time) (bool, metrics, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	ready := h.commandReady
	stats := metrics{backfill: h.classifierBackfill}
	for id, p := range h.chats {
		stats.observe(now, p)
		if h.requireHistory && p.history.Before(p.at) {
			p.at = p.history
		}
		if p.at.IsZero() {
			ready = false
			continue
		}
		if now.Sub(p.at) > progressTimeout {
			return false, stats, errors.Errorf("chat %d has not completed a pass since %s", id, p.at)
		}
	}
	if !ready && now.Sub(h.started) > progressTimeout {
		return false, stats, errors.New("Telegram clients did not become ready")
	}
	return ready, stats, nil
}

func (h *health) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ready, stats, _ := h.status(time.Now())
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
		_, _ = fmt.Fprintf(w, `reactor_healthy %d
reactor_lag_seconds %d
reactor_live_lag_seconds %d
reactor_history_age_seconds %d
reactor_history_stalled_seconds %d
reactor_history_pending_ids %d
reactor_rate_limited_seconds %d
reactor_classifier_backfill_scored %d
reactor_classifier_backfill_remaining %d
reactor_classifier_backfill_rate_per_minute %g
reactor_classifier_backfill_eta_seconds %d
`, value, stats.liveLag, stats.liveLag, stats.historyAge, stats.historyStalled, stats.pendingIDs, stats.rateLimited,
			stats.backfill.Scored, stats.backfill.Remaining, stats.backfill.RatePerMin, stats.backfill.ETASeconds)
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
