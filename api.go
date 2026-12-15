package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"
)

// serveAPI runs lunarproxy's OpenAI-compatible API: everything under /v1 is
// reverse-proxied to the zkapi daemon (streaming preserved); /healthz reports
// component state. The models cache is owned by the caller (cmdStart warms it
// from process start); serveAPI only registers its route. It returns a stop
// function that shuts the listener down.
type apiBackend struct {
	target      *url.URL
	transport   http.RoundTripper
	upstreamKey string
	name        string
	healthAddr  string
	// direct marks a remote OpenAI-compatible endpoint rather than the local
	// zkapi daemon. Nothing sits between lunarproxy and the remote party, so
	// lunarproxy itself enforces what may cross (see boundary.go).
	direct bool
}

// newUpstreamProxy builds the handler that carries /v1 to the backend: the
// reverse proxy, behind the identity scrub when the backend is direct.
func newUpstreamProxy(backend apiBackend) http.Handler {
	target := backend.target
	proxy := &httputil.ReverseProxy{
		Transport: backend.transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(target)
			// The zkapi daemon accepts only requests whose Host matches its
			// listen address (its local-connection check); direct endpoints
			// get their own host.
			pr.Out.Host = target.Host
			// Content coding is the transport's business, not the client's.
			// With the client's Accept-Encoding forwarded, an upstream that
			// honours it sends a compressed body straight through this
			// process: the response meter cannot read it, the rewrite
			// annotation cannot be added, and an SSE keep-alive comment
			// written into the middle of a gzip stream corrupts it for the
			// client. Without the header the transport negotiates gzip on its
			// own and hands back decoded bytes.
			pr.Out.Header.Del("Accept-Encoding")
			if backend.direct {
				pr.Out.Header = directRequestHeader(pr.Out.Header)
			}
			if backend.upstreamKey != "" {
				pr.Out.Header.Set("Authorization", "Bearer "+backend.upstreamKey)
			}
		},
		FlushInterval: -1, // stream SSE chunks immediately
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, perr error) {
			upstreamError(w, backend.name, perr.Error())
		},
	}
	if backend.direct {
		return scrubDirectBody(proxy)
	}
	return proxy
}

func serveAPI(listen string, backend apiBackend, apiKey string, mc *modelCache, rewriter requestRewriter) (func(), error) {
	server := &http.Server{
		Addr:              listen,
		Handler:           apiHandler(backend, apiKey, mc, rewriter),
		ReadHeaderTimeout: 15 * time.Second,
	}
	listener, err := net.Listen("tcp", listen)
	if err != nil {
		return nil, fmt.Errorf("listen on %s: %w", listen, err)
	}
	go func() { _ = server.Serve(listener) }()
	return func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
	}, nil
}

// apiHandler is the API's route table, separate from the listener so tests
// can serve it directly.
func apiHandler(backend apiBackend, apiKey string, mc *modelCache, rewriter requestRewriter) http.Handler {
	rp := newUpstreamProxy(backend)
	// guard keeps web pages out when a request needs no key and lunarproxy
	// pays for it (see frontdoor.go); otherwise it is the identity.
	guard := func(next http.Handler) http.Handler { return next }
	if spendsForCaller(backend, apiKey) {
		guard = browserGuard
	}
	mux := http.NewServeMux()
	// /v1/models is served stale-while-revalidate from the caller's cache:
	// the daemon's own list fetch runs through the transport tunnel and can
	// take tens of seconds — too slow, and too fragile, to sit in front of a
	// client's first call. Everything else under /v1 is proxied.
	//
	// The cache fetches with lunarproxy's own credential. When there is none
	// — a direct endpoint reached with each caller's own key — its fetch
	// would go out with no key at all, and against an endpoint that requires
	// one every caller would get the 401. Those requests are proxied like any
	// other, with the caller's key.
	models := mc.handler(rp)
	if backend.direct && backend.upstreamKey == "" {
		models = rp
	}
	mux.Handle("/v1/models", guard(withAuth(models, apiKey)))
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		state := map[string]any{
			"lunarproxy": "ok",
		}
		if backend.healthAddr == "" {
			state["zkapi"] = "direct"
		} else {
			state["zkapi"] = boolState(tcpReachable(backend.healthAddr))
		}
		if cfg, _, cerr := loadConfig(); cerr == nil && cfg.Transport == "shadenet" {
			state["transport"] = map[string]any{"kind": "shadenet", "reachable": tcpReachable(cfg.ShadenetAddr)}
		} else if cerr == nil && cfg.Transport == "tor" {
			state["transport"] = map[string]any{"kind": "tor", "reachable": tcpReachable(cfg.TorAddr)}
		} else if cerr == nil {
			state["transport"] = map[string]any{"kind": cfg.Transport}
		}
		_ = json.NewEncoder(w).Encode(state)
	})
	mux.Handle("/v1/", guard(withAuth(requestLifecycle(rp, rewriter, stdoutSink(), mc), apiKey)))
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "not found; the API is under /v1"})
	})
	return mux
}

// upstreamError writes the proxy's standard 502 JSON shape.
func upstreamError(w http.ResponseWriter, upstream, detail string) {
	// Tell the lifecycle wrapper this is our own error, not a response from
	// the daemon, so it is never counted as model output.
	if marker, ok := w.(interface{ MarkLocalError() }); ok {
		marker.MarkLocalError()
	}
	if upstream == "" {
		upstream = "zkapi daemon"
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{
			"message": "the " + upstream + " is unreachable: " + detail,
			"type":    "lunarproxy_upstream_unavailable",
		},
	})
}

const (
	// modelCacheTTL is how old the cached /v1/models body may get before a
	// background refresh is kicked. Model lists change rarely.
	modelCacheTTL = 10 * time.Minute
	// modelFetchTimeout bounds one fetch of the model list through the tunnel.
	modelFetchTimeout = 5 * time.Minute
	// modelMaxBytes caps a cached body; the real list is tens of KB.
	modelMaxBytes = 16 << 20
	// modelColdRetry is how long a failed or stale refresh waits before
	// trying again while the cache is empty or past its TTL (the daemon's
	// companion may still be starting; without this every client punches the
	// daemon itself).
	modelColdRetry = time.Minute
)

// activePosts counts in-flight inference/other POST requests. A background
// model-list refresh must not compete with them for ShadeNet's small
// per-session stream budget.
var activePosts int32

func modelRefreshAllowed() bool { return atomic.LoadInt32(&activePosts) == 0 }

// modelsCachePath is where the persisted /v1/models snapshot lives: next to
// lunarproxy's config file.
func modelsCachePath() string {
	return filepath.Join(filepath.Dir(defaultConfigPath()), "models-cache.json")
}

// modelCache serves /v1/models stale-while-revalidate: clients get the last
// good body immediately, a background refresh keeps it current, and the very
// first call — before any cache exists — fetches synchronously from the
// daemon so the first client still gets the real list. A failed refresh never
// evicts the cached body: a stale list beats a 502, and the next kick tries
// again (including while the daemon restarts).
type modelCache struct {
	zkURL        string       // upstream base URL, e.g. http://127.0.0.1:8787
	path         string       // persisted snapshot location ("" disables persistence)
	client       *http.Client // optional transport for direct mode
	apiKey       string       // optional upstream bearer key for direct mode
	upstreamName string       // human-readable upstream for errors

	mu        sync.Mutex
	body      []byte
	ctype     string
	fetchedAt time.Time
	fetching  int32 // atomic: at most one in-flight fetch at a time

	cancelMu    sync.Mutex
	cancelFetch context.CancelFunc // background refresh only
}

// handler returns the /v1/models endpoint; anything that is not a plain list
// read falls through to fallback (the generic reverse proxy).
func (mc *modelCache) handler(fallback http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			fallback.ServeHTTP(w, r)
			return
		}
		mc.mu.Lock()
		body, ctype, at := mc.body, mc.ctype, mc.fetchedAt
		mc.mu.Unlock()
		if body == nil {
			// Cold cache: fetch synchronously so this client still gets the
			// real answer — a non-200 passes through verbatim (the daemon's
			// own error body beats a rewritten one), a 200 is cached.
			say("Models request: cache cold; fetching the list from the daemon")
			f, err := mc.fetch(r.Context())
			if err != nil {
				if verbose {
					fmt.Println("lunarproxy: /v1/models cold fetch failed:", err)
				}
				upstreamError(w, mc.upstreamName, err.Error())
				return
			}
			if f.status != http.StatusOK {
				w.Header().Set("Content-Type", f.ctype)
				w.WriteHeader(f.status)
				_, _ = w.Write(f.body)
				return
			}
			body, ctype = f.body, f.ctype
			mc.mu.Lock()
			mc.body, mc.ctype, mc.fetchedAt = body, ctype, time.Now()
			mc.mu.Unlock()
			mc.persist(body)
		} else {
			// Every models read is a request too — report it, so a client
			// retry that turns out to be a model-list fetch is visible.
			age := "unknown (persisted snapshot)"
			if !at.IsZero() {
				age = time.Since(at).Round(time.Second).String()
			}
			if time.Since(at) >= modelCacheTTL {
				mc.kick()
				say("Models request: served from cache (age " + age + "; refresh kicked)")
			} else {
				say("Models request: served from cache (age " + age + ")")
			}
		}
		w.Header().Set("Content-Type", ctype)
		_, _ = w.Write(body)
	})
}

// cancelBackground aborts an in-flight background model-list refresh so it
// stops holding a ShadeNet tunnel while a chat request needs the session's
// stream slots. A later kick retries the refresh.
func (mc *modelCache) cancelBackground() {
	mc.cancelMu.Lock()
	defer mc.cancelMu.Unlock()
	if mc.cancelFetch != nil {
		mc.cancelFetch()
	}
}

// kick starts at most one background refresh; failures keep the current body.
func (mc *modelCache) kick() {
	if !atomic.CompareAndSwapInt32(&mc.fetching, 0, 1) {
		return
	}
	go func() {
		defer atomic.StoreInt32(&mc.fetching, 0)
		if !modelRefreshAllowed() {
			// Try again after the current inference finishes; a stale model
			// list is harmless, a starved chat request is not.
			time.AfterFunc(modelColdRetry, mc.kick)
			return
		}
		ctx, cancel := context.WithCancel(context.Background())
		mc.cancelMu.Lock()
		mc.cancelFetch = cancel
		mc.cancelMu.Unlock()
		if !modelRefreshAllowed() {
			mc.cancelMu.Lock()
			mc.cancelFetch = nil
			mc.cancelMu.Unlock()
			cancel()
			time.AfterFunc(modelColdRetry, mc.kick)
			return
		}
		f, err := mc.fetch(ctx)
		mc.cancelMu.Lock()
		mc.cancelFetch = nil
		mc.cancelMu.Unlock()
		cancel()
		if err != nil {
			if verbose {
				fmt.Println("lunarproxy: /v1/models refresh failed:", err)
			}
		} else if f.status != http.StatusOK {
			if verbose {
				fmt.Printf("lunarproxy: /v1/models refresh got HTTP %d\n", f.status)
			}
		} else {
			mc.mu.Lock()
			mc.body, mc.ctype, mc.fetchedAt = f.body, f.ctype, time.Now()
			mc.mu.Unlock()
			mc.persist(f.body)
		}
		// Keep trying while the cache is empty or its body has outlived the
		// TTL: the daemon (and its companion) may still be starting, and one
		// local GET per 30s is cheaper than every client punching a
		// not-yet-ready daemon — and cheaper than leaving a stale persisted
		// snapshot unrefreshed. A fresh, warm cache stops the loop; the TTL
		// kick on the next GET covers it from then on.
		mc.mu.Lock()
		stale := mc.body == nil || time.Since(mc.fetchedAt) >= modelCacheTTL
		mc.mu.Unlock()
		if stale {
			time.AfterFunc(modelColdRetry, mc.kick)
		}
	}()
}

// modelsFetch is one answer from the daemon: a non-200 is an answer, not an
// error — the cold path passes its status and body through verbatim.
type modelsFetch struct {
	status int
	ctype  string
	body   []byte
}

// fetch reads the daemon's model list, bounded by ctx and modelFetchTimeout.
func (mc *modelCache) fetch(ctx context.Context) (modelsFetch, error) {
	ctx, cancel := context.WithTimeout(ctx, modelFetchTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, mc.zkURL+"/v1/models", nil)
	if err != nil {
		return modelsFetch{}, err
	}
	if mc.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+mc.apiKey)
	}
	client := mc.client
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return modelsFetch{}, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, modelMaxBytes))
	if err != nil {
		return modelsFetch{}, err
	}
	ctype := resp.Header.Get("Content-Type")
	if ctype == "" {
		ctype = "application/json"
	}
	return modelsFetch{status: resp.StatusCode, ctype: ctype, body: body}, nil
}

// persist writes the cache body to disk atomically, so a lunarproxy restart
// still serves the last known list immediately while the daemon warms up.
func (mc *modelCache) persist(body []byte) {
	if mc.path == "" {
		return
	}
	tmp := mc.path + ".tmp"
	if err := os.WriteFile(tmp, body, 0o600); err != nil {
		if verbose {
			fmt.Println("lunarproxy: /v1/models cache write failed:", err)
		}
		return
	}
	if err := os.Rename(tmp, mc.path); err != nil && verbose {
		fmt.Println("lunarproxy: /v1/models cache rename failed:", err)
	}
}

// loadPersisted seeds the cache from disk; a missing or empty file simply
// means a cold start. fetchedAt stays zero, so the first serve kicks a
// background refresh of the persisted snapshot.
func (mc *modelCache) loadPersisted() {
	if mc.path == "" {
		return
	}
	body, err := os.ReadFile(mc.path)
	if err != nil || len(body) == 0 {
		return
	}
	mc.mu.Lock()
	mc.body, mc.ctype, mc.fetchedAt = body, "application/json", time.Time{}
	mc.mu.Unlock()
}

func withAuth(next http.Handler, apiKey string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if apiKey != "" {
			token := r.Header.Get("Authorization")
			const prefix = "Bearer "
			if token == "" || token[:len(prefix)] != prefix || token[len(prefix):] != apiKey {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid or missing API key"})
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func boolState(ok bool) string {
	if ok {
		return "reachable"
	}
	return "down"
}
