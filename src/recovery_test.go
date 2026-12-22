package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/go-faster/errors"
	"github.com/sleroq/reactor/src/db"
	"github.com/sleroq/reactor/src/monitor"
)

func TestBackfillMetrics(t *testing.T) {
	h := newHealth(Options{})
	h.backfill(monitor.BackfillProgress{Scored: 101, Remaining: 25, RatePerMin: 12.5, ETASeconds: 120})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
	for _, want := range []string{"scored 101", "remaining 25", "rate_per_minute 12.5", "eta_seconds 120"} {
		if !strings.Contains(w.Body.String(), "reactor_classifier_backfill_"+want+"\n") {
			t.Fatalf("missing %q: %s", want, w.Body)
		}
	}
}

func TestLiveRecoveryStartsAfterInitializationAndJoins(t *testing.T) {
	started := make(chan struct{})
	finished := make(chan struct{})
	liveErr := errors.New("live updates stopped")
	recover := func(ctx context.Context) error { close(started); <-ctx.Done(); close(finished); return ctx.Err() }
	run := func(ctx context.Context, onStart func(context.Context)) error {
		select {
		case <-started:
			t.Error("history started before updates")
		default:
		}
		onStart(ctx)
		<-started
		return liveErr
	}
	if err := runLiveRecovery(t.Context(), recover, run); !errors.Is(err, liveErr) {
		t.Fatalf("got %v, want live error", err)
	}
	select {
	case <-finished:
	default:
		t.Fatal("returned before historical recovery finished")
	}
}

func TestMonitorFailureStopsUpdates(t *testing.T) {
	failure := errors.New("persistent failure")
	err := runLiveRecovery(t.Context(), func(context.Context) error { return failure }, func(ctx context.Context, start func(context.Context)) error {
		start(ctx)
		<-ctx.Done()
		return ctx.Err()
	})
	if !errors.Is(err, failure) {
		t.Fatalf("lost monitor error: %v", err)
	}
}

func TestLagAndThrottleMetrics(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h := health{started: time.Now(), requireHistory: true, chats: map[int64]chatProgress{1: {}, 2: {}}}
		h.commandStarted()
		now := time.Now().Unix()
		s := db.WorkStats{HistoryStarted: now - 72000, HistoryAdvanced: now, PendingIDs: 100}
		for range 21 {
			h.history(1, false)
			h.history(2, false)
			h.progress(1, s, true)
			h.progress(2, db.WorkStats{}, false)
			time.Sleep(time.Minute)
		}
		ready, got, err := h.status(time.Now())
		if !ready || err != nil || got.liveLag != 0 || got.historyAge != 73260 || got.historyStalled != 1260 || got.rateLimited != 1260 {
			t.Fatalf("long cooldown during recovery: ready=%v metrics=%+v err=%v", ready, got, err)
		}
		s.HistoryAdvanced = time.Now().Unix()
		s.LiveDue = now - 600
		h.progress(1, s, false)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", "/metrics", nil))
		for _, want := range []string{"reactor_live_lag_seconds 1860", "reactor_history_pending_ids 100", "reactor_history_stalled_seconds 0", "reactor_rate_limited_seconds 0"} {
			if !strings.Contains(w.Body.String(), want+"\n") {
				t.Fatalf("missing %q: %s", want, w.Body)
			}
		}
	})
}

func TestHealthRequiresProgressNotTraffic(t *testing.T) {
	h := health{started: time.Now(), requireHistory: true, chats: map[int64]chatProgress{1: {}, 2: {}}}
	h.commandStarted()
	check := func(path string, status int, contains string) {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != status || !strings.Contains(w.Body.String(), contains) {
			t.Fatalf("%s: %d %q", path, w.Code, w.Body.String())
		}
	}
	h.progress(1, db.WorkStats{LiveDue: time.Now().Add(-time.Hour).Unix()}, false)
	check("/healthz", 503, "not ready")
	h.progress(2, db.WorkStats{}, false)
	check("/healthz", 503, "not ready")
	h.history(1, false)
	h.history(2, false)
	check("/healthz", 200, "ok")
	check("/metrics", 200, "reactor_healthy 1\nreactor_lag_seconds ")
	h.chats[1] = chatProgress{at: time.Now(), history: time.Now().Add(-progressTimeout)}
	check("/healthz", 503, "not ready")
	if _, _, err := h.status(time.Now()); err == nil {
		t.Fatal("stalled monitor not fatal")
	}
	if err := h.serve(t.Context(), "0.0.0.0:0"); err == nil {
		t.Fatal("accepted non-loopback listener")
	}
}
