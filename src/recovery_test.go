package main

import (
	"context"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-faster/errors"
)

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
	h.progress(1, time.Hour)
	check("/healthz", 503, "not ready")
	h.progress(2, 0)
	check("/healthz", 503, "not ready")
	h.history(1)
	h.history(2)
	check("/healthz", 200, "ok")
	check("/metrics", 200, "reactor_healthy 1\nreactor_lag_seconds 3600")
	h.chats[1] = chatProgress{at: time.Now(), history: time.Now().Add(-progressTimeout)}
	check("/healthz", 503, "not ready")
	if _, _, err := h.status(time.Now()); err == nil {
		t.Fatal("stalled monitor not fatal")
	}
	if err := h.serve(t.Context(), "0.0.0.0:0"); err == nil {
		t.Fatal("accepted non-loopback listener")
	}
}
