package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// countingUpstream counts the requests that reach it — each one is paid for.
func countingUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"object":"list","data":[]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

// apiFor builds the real route table in front of upstream.
func apiFor(t *testing.T, upstream *httptest.Server, direct bool, upstreamKey, apiKey string) http.Handler {
	t.Helper()
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "config.json"))
	backend := backendFor(t, upstream)
	backend.direct, backend.upstreamKey = direct, upstreamKey
	if !direct {
		backend.healthAddr = backend.target.Host
	}
	mc := &modelCache{zkURL: upstream.URL, apiKey: upstreamKey, upstreamName: backend.name}
	return apiHandler(backend, apiKey, mc, nil)
}

type knock struct {
	name    string
	method  string
	path    string
	host    string
	headers map[string]string
}

func (k knock) send(handler http.Handler) int {
	var body io.Reader
	if k.method == http.MethodPost {
		body = strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"hi"}]}`)
	}
	req := httptest.NewRequest(k.method, k.path, body)
	req.Host = k.host
	for key, value := range k.headers {
		req.Header.Set(key, value)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code
}

const chat, models = "/v1/chat/completions", "/v1/models"

// What a hostile page in the user's browser can send to 127.0.0.1.
var fromAPage = []knock{
	{"cross-site simple POST", http.MethodPost, chat, "127.0.0.1:8790",
		map[string]string{"Content-Type": "text/plain", "Origin": "https://evil.example", "Sec-Fetch-Site": "cross-site"}},
	{"cross-site POST without an Origin header", http.MethodPost, chat, "127.0.0.1:8790",
		map[string]string{"Content-Type": "text/plain", "Sec-Fetch-Site": "cross-site"}},
	{"same-site page on another localhost port", http.MethodPost, chat, "localhost:8790",
		map[string]string{"Content-Type": "text/plain", "Origin": "http://localhost:3000", "Sec-Fetch-Site": "same-site"}},
	{"DNS rebinding POST", http.MethodPost, chat, "evil.example:8790",
		map[string]string{"Content-Type": "application/json", "Origin": "http://evil.example:8790", "Sec-Fetch-Site": "same-origin"}},
	{"DNS rebinding GET", http.MethodGet, models, "evil.example:8790",
		map[string]string{"Sec-Fetch-Site": "same-origin"}},
	{"DNS rebinding GET, default port", http.MethodGet, models, "evil.example", nil},
}

// What command-line tools, SDKs and agent harnesses send.
var fromAClient = []knock{
	{"loopback IPv4", http.MethodPost, chat, "127.0.0.1:8790", map[string]string{"Content-Type": "application/json"}},
	{"localhost", http.MethodPost, chat, "localhost:8790", map[string]string{"Content-Type": "application/json"}},
	{"LOCALHOST, no port", http.MethodGet, models, "LOCALHOST", nil},
	{"loopback IPv6", http.MethodGet, models, "[::1]:8790", nil},
	{"LAN address", http.MethodGet, models, "192.168.1.5:8790", nil},
	{"link-local IPv6 with zone", http.MethodGet, models, "[fe80::1%en0]:8790", nil},
}

// Direct mode with a configured key and no API key: lunarproxy is the only
// thing between a web page and the key.
func TestBrowserGuardWhenLunarproxyPays(t *testing.T) {
	upstream, hits := countingUpstream(t)
	handler := apiFor(t, upstream, true, "sk-configured", "")
	for _, k := range fromAPage {
		if code := k.send(handler); code != http.StatusForbidden {
			t.Errorf("%s: status %d, want 403", k.name, code)
		}
	}
	if n := hits.Load(); n != 0 {
		t.Fatalf("%d page requests reached the endpoint with the configured key", n)
	}
	for _, k := range fromAClient {
		if code := k.send(handler); code != http.StatusOK {
			t.Errorf("%s: status %d, want 200", k.name, code)
		}
	}
	if hits.Load() == 0 {
		t.Fatal("no client request reached the upstream")
	}
}

// In zkapi mode the daemon refuses any request carrying an Origin header. It
// can only do that if lunarproxy passes the header on.
func TestDaemonSeesTheBrowserOrigin(t *testing.T) {
	upstream, last := recordingUpstream(t)
	handler := apiFor(t, upstream, false, "", "")
	for _, k := range fromAPage {
		if k.method != http.MethodPost {
			continue
		}
		k.send(handler)
		seen := last()
		if seen.header.Get("Origin") == "" && seen.header.Get("Sec-Fetch-Site") != "cross-site" {
			t.Errorf("%s: the daemon cannot tell it came from a page: %v", k.name, headerNames(seen.header))
		}
	}
}

// Everywhere else nothing changes. With an API key on lunarproxy's own API a
// page cannot authenticate, so the key is the gate. With the caller's own
// upstream key a page has nothing of the user's to spend. And in zkapi mode
// the daemon keeps its own gate (above): named hosts such as
// host.docker.internal keep working.
func TestBrowserGuardOnlyWhenLunarproxyPays(t *testing.T) {
	for _, mode := range []struct {
		name        string
		direct      bool
		upstreamKey string
		apiKey      string
	}{
		{"direct mode, configured key, API key set", true, "sk-configured", "front-door-key"},
		{"zkapi mode, API key set", false, "", "front-door-key"},
		{"zkapi mode, no API key", false, "", ""},
		{"direct mode, caller's own key", true, "", ""},
	} {
		t.Run(mode.name, func(t *testing.T) {
			upstream, _ := countingUpstream(t)
			handler := apiFor(t, upstream, mode.direct, mode.upstreamKey, mode.apiKey)
			for _, k := range append(append([]knock{}, fromAPage...), fromAClient...) {
				want := http.StatusOK
				if mode.apiKey != "" {
					want = http.StatusUnauthorized // no key presented: the key gate answers
				}
				if code := k.send(handler); code != want {
					t.Errorf("%s without a key: status %d, want %d", k.name, code, want)
				}
				if mode.apiKey == "" {
					continue
				}
				withKey := k
				withKey.headers = map[string]string{"Authorization": "Bearer " + mode.apiKey}
				for key, value := range k.headers {
					withKey.headers[key] = value
				}
				if code := withKey.send(handler); code != http.StatusOK {
					t.Errorf("%s with the key: status %d, want 200", k.name, code)
				}
			}
		})
	}
}

func TestLocalHostHeader(t *testing.T) {
	for host, want := range map[string]bool{
		"localhost":           true,
		"localhost:8790":      true,
		"LocalHost:8790":      true,
		"127.0.0.1":           true,
		"127.0.0.1:8790":      true,
		"[::1]":               true,
		"[::1]:8790":          true,
		"10.0.0.7:8790":       true,
		"":                    false,
		"evil.example":        false,
		"evil.example:8790":   false,
		"localhost.evil.test": false,
		"127.0.0.1.nip.io":    false,
		"127.0.0.1.evil.test": false,
		"localhost:8790:1":    false,
	} {
		if got := localHostHeader(host); got != want {
			t.Errorf("localHostHeader(%q) = %v, want %v", host, got, want)
		}
	}
}
