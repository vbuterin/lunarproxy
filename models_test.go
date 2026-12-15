package main

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

// TestModelCacheServesStaleWhileRevalidate covers the /v1/models endpoint:
// a cold miss fetches from the daemon and caches, later calls are served from
// cache without touching the daemon, kick() refreshes in the background, a
// failing refresh keeps the stale body instead of evicting it, and non-GET
// requests fall through to the generic proxy.
func TestModelCacheServesStaleWhileRevalidate(t *testing.T) {
	var hits int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/models" && r.Method == http.MethodGet {
			atomic.AddInt32(&hits, 1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"data":[{"id":"m1"}]}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer stub.Close()

	fallbackHits := int32(0)
	fallback := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&fallbackHits, 1)
		w.WriteHeader(http.StatusTeapot)
	})
	mc := &modelCache{zkURL: stub.URL}
	served := httptest.NewServer(mc.handler(fallback))
	defer served.Close()

	get := func() *http.Response {
		t.Helper()
		resp, err := http.Get(served.URL + "/v1/models")
		if err != nil {
			t.Fatalf("GET /v1/models: %v", err)
		}
		return resp
	}

	// Cold miss: fetched from the daemon, body and content type preserved.
	resp := get()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("cold call: status %d", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
		t.Fatalf("cold call: content type %q", ct)
	}
	buf := make([]byte, 64)
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != `{"data":[{"id":"m1"}]}` {
		t.Fatalf("cold call: body %q", buf[:n])
	}
	resp.Body.Close()
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cold call: %d daemon fetches, want 1", got)
	}

	// Warm hits: served from cache, the daemon is not touched again.
	for range 3 {
		resp := get()
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("warm call: status %d", resp.StatusCode)
		}
	}
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("warm calls: %d daemon fetches, want 1 (cache not used)", got)
	}

	// A kick refreshes in the background.
	mc.kick()
	deadline := time.Now().Add(5 * time.Second)
	for atomic.LoadInt32(&hits) < 2 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if got := atomic.LoadInt32(&hits); got != 2 {
		t.Fatalf("kick: %d daemon fetches, want 2", got)
	}

	// A failing refresh keeps the stale body instead of evicting it.
	stub.Close()
	mc.kick()
	time.Sleep(300 * time.Millisecond) // give the doomed fetch time to fail
	resp = get()
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("stale serve: status %d, want the cached list", resp.StatusCode)
	}

	// Non-GET requests fall through to the generic proxy.
	req, _ := http.NewRequest(http.MethodPost, served.URL+"/v1/models", nil)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /v1/models: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusTeapot {
		t.Fatalf("POST fell through with status %d, want the fallback's 418", resp.StatusCode)
	}
	if atomic.LoadInt32(&fallbackHits) != 1 {
		t.Fatal("POST did not reach the fallback handler")
	}
}

// TestModelCachePersistsAcrossRestarts: a successful fetch is written to the
// snapshot path, and a fresh cache (simulating a lunarproxy restart) serves
// the persisted body immediately — even while the daemon is unreachable.
func TestModelCachePersistsAcrossRestarts(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "models-cache.json")
	const body = `{"data":[{"id":"persisted"}]}`

	var hits int32
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&hits, 1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	mc := &modelCache{zkURL: stub.URL, path: path}
	mc.loadPersisted() // nothing on disk yet
	served := httptest.NewServer(mc.handler(nil))
	resp, err := http.Get(served.URL + "/v1/models")
	if err != nil {
		t.Fatalf("cold call: %v", err)
	}
	resp.Body.Close()
	if got := atomic.LoadInt32(&hits); got != 1 {
		t.Fatalf("cold call: %d daemon fetches, want 1", got)
	}
	served.Close()

	// The snapshot must exist on disk.
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("snapshot not persisted: %v", err)
	}
	if string(onDisk) != body {
		t.Fatalf("snapshot content %q, want %q", onDisk, body)
	}

	// "Restart": a fresh cache over a dead daemon still serves the list.
	stub.Close()
	mc2 := &modelCache{zkURL: stub.URL, path: path}
	mc2.loadPersisted()
	served2 := httptest.NewServer(mc2.handler(nil))
	defer served2.Close()
	resp, err = http.Get(served2.URL + "/v1/models")
	if err != nil {
		t.Fatalf("restarted call: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restarted call: status %d", resp.StatusCode)
	}
	buf := make([]byte, len(body))
	n, _ := resp.Body.Read(buf)
	if string(buf[:n]) != body {
		t.Fatalf("restarted body %q, want %q", buf[:n], body)
	}
}

// TestModelCachePassesDaemonErrorsThrough: on a cold cache the daemon's own
// non-200 status and JSON body reach the client verbatim, nothing is cached,
// and a later 200 populates the cache normally.
func TestModelCachePassesDaemonErrorsThrough(t *testing.T) {
	var hits int32
	const errBody = `{"error":{"message":"wallet companion is not reachable"}}`
	stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if atomic.AddInt32(&hits, 1) <= 2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadGateway)
			_, _ = w.Write([]byte(errBody))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"data":[]}`))
	}))
	defer stub.Close()

	mc := &modelCache{zkURL: stub.URL}
	served := httptest.NewServer(mc.handler(nil))
	defer served.Close()

	for i := 0; i < 2; i++ {
		resp, err := http.Get(served.URL + "/v1/models")
		if err != nil {
			t.Fatalf("call %d: %v", i, err)
		}
		buf := make([]byte, len(errBody))
		n, _ := resp.Body.Read(buf)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadGateway {
			t.Fatalf("call %d: status %d, want 502 from the daemon", i, resp.StatusCode)
		}
		if string(buf[:n]) != errBody {
			t.Fatalf("call %d: body %q, want the daemon's verbatim %q", i, buf[:n], errBody)
		}
	}

	// The daemon recovered: the client now gets the real list, cached.
	resp, err := http.Get(served.URL + "/v1/models")
	if err != nil {
		t.Fatalf("recovered call: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("recovered call: status %d", resp.StatusCode)
	}
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Fatalf("%d daemon fetches, want 3 (errors must not be cached)", got)
	}
	resp, err = http.Get(served.URL + "/v1/models")
	if err != nil {
		t.Fatalf("final call: %v", err)
	}
	resp.Body.Close()
	if got := atomic.LoadInt32(&hits); got != 3 {
		t.Fatalf("%d daemon fetches, want 3 (cache not used after recovery)", got)
	}
}

func TestModelRefreshDefersToActivePosts(t *testing.T) {
	atomic.StoreInt32(&activePosts, 1)
	defer atomic.StoreInt32(&activePosts, 0)
	if modelRefreshAllowed() {
		t.Fatal("refresh allowed while a POST is active")
	}
	atomic.StoreInt32(&activePosts, 0)
	if !modelRefreshAllowed() {
		t.Fatal("refresh blocked with no active POST")
	}
}

func TestModelCacheCancelBackground(t *testing.T) {
	mc := &modelCache{}
	ctx, cancel := context.WithCancel(context.Background())
	mc.cancelFetch = cancel
	mc.cancelBackground()
	select {
	case <-ctx.Done():
	case <-time.After(time.Second):
		t.Fatal("background refresh was not canceled")
	}
}

func TestModelCacheSizeBoundary(t *testing.T) {
	for _, tc := range []struct {
		name   string
		size   int
		status int
		cache  bool
	}{
		{"at limit", modelMaxBytes, http.StatusOK, true},
		{"over limit", modelMaxBytes + 1, http.StatusOK, false},
		{"large error", modelMaxBytes + 2, http.StatusServiceUnavailable, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload := append(bytes.Repeat([]byte(" "), tc.size-2), '{', '}')
			stub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write(payload)
			}))
			defer stub.Close()
			mc := &modelCache{zkURL: stub.URL, path: filepath.Join(t.TempDir(), "models.json")}
			reply := httptest.NewRecorder()
			mc.handler(nil).ServeHTTP(reply, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
			if reply.Code != tc.status || !bytes.Equal(reply.Body.Bytes(), payload) {
				t.Errorf("received status %d, %d bytes; want %d, %d bytes", reply.Code, reply.Body.Len(), tc.status, len(payload))
			}
			onDisk, err := os.ReadFile(mc.path)
			if tc.cache {
				if err != nil || !bytes.Equal(mc.body, payload) || !bytes.Equal(onDisk, payload) {
					t.Fatal("complete list missing from cache")
				}
			} else if mc.body != nil || !os.IsNotExist(err) {
				t.Error("uncacheable response entered the cache")
			}
		})
	}
}
