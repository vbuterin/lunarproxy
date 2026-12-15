package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestWaitInferenceReadyWaitsForGate(t *testing.T) {
	var ready atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-ZKAPI-Ready", strconv.FormatBool(ready.Load()))
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	go func() {
		time.Sleep(100 * time.Millisecond)
		ready.Store(true)
	}()
	child := &supervisedChild{doneCh: make(chan struct{})}
	start := time.Now()
	if err := waitInferenceReady(child, strings.TrimPrefix(srv.URL, "http://")); err != nil {
		t.Fatal(err)
	}
	if time.Since(start) < 50*time.Millisecond {
		t.Fatal("returned before the gate opened")
	}
}

func TestWaitInferenceReadyAcceptsUngatedDaemon(t *testing.T) {
	// A daemon without the gate header is an older build; preserve the
	// previous port-open readiness behavior.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	child := &supervisedChild{doneCh: make(chan struct{})}
	if err := waitInferenceReady(child, strings.TrimPrefix(srv.URL, "http://")); err != nil {
		t.Fatal(err)
	}
}

func TestTransientStartupFailure(t *testing.T) {
	if !transientStartupFailure(errors.New("zkapi exited: could not verify Sepolia access; check the server connection and retry")) {
		t.Fatal("transport failure was not retryable")
	}
	if transientStartupFailure(errors.New("configuration is missing; run config --setup")) {
		t.Fatal("configuration error was treated as transient")
	}
	if transientStartupFailure(nil) {
		t.Fatal("nil error was transient")
	}
}

func TestRestartBudgetCountsLaunchFailures(t *testing.T) {
	var st supervisedState
	now := time.Now()
	for i, seconds := range []int{1, 2, 4, 8, 16, 30, 30, 30} {
		if !st.scheduleRestart(now) || st.restarts != i+1 || st.nextRestart.Sub(now) != time.Duration(seconds)*time.Second {
			t.Fatalf("attempt %d scheduled at %v, restarts %d", i+1, st.nextRestart.Sub(now), st.restarts)
		}
		now = st.nextRestart
	}
	if st.scheduleRestart(now) {
		t.Fatal("scheduled a ninth attempt")
	}
}
