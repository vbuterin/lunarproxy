package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

// With a rewriter configured, a request the rewriter cannot process must be
// refused before it reaches the upstream: forwarding it would send the user's
// original wording and system prompt unrewritten.
func TestRequestLifecycleRefusesUnrewritableRequests(t *testing.T) {
	var mu sync.Mutex
	var forwarded []string
	upstream := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		forwarded = append(forwarded, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	})
	fake := &fakeRewriter{rewrite: func(body []byte) ([]byte, *rewriter.Notice, error) {
		return bytes.ReplaceAll(body, []byte("ORIGINAL"), []byte("rewritten")), nil, nil
	}}
	lines := &lineCapture{}
	srv := httptest.NewServer(requestLifecycle(upstream, fake, lineSink(lines.say)))
	defer srv.Close()

	do := func(method, path, body string, header http.Header) *http.Response {
		t.Helper()
		var reader io.Reader
		if body != "" {
			reader = strings.NewReader(body)
		}
		req, err := http.NewRequest(method, srv.URL+path, reader)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		for key, values := range header {
			req.Header[key] = values
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}

	var gzipped bytes.Buffer
	zw := gzip.NewWriter(&gzipped)
	_, _ = zw.Write([]byte(`{"model":"m","messages":[{"role":"user","content":"ORIGINAL"}]}`))
	_ = zw.Close()
	const unsupported, noMessages = "rewrite_unsupported_endpoint", "rewrite_no_messages"
	for _, tc := range []struct {
		method, path, body string
		header             http.Header
		code               string
	}{
		{http.MethodPost, "/v1/responses", `{"model":"m","instructions":"cwd=/home/alice","input":"ORIGINAL"}`, nil, unsupported},
		{http.MethodPost, "/v1/completions", `{"model":"m","prompt":"ORIGINAL"}`, nil, unsupported},
		{http.MethodPost, "/v1/zkapi/delegate", `{"task":"ORIGINAL","context":"cwd=/home/alice"}`, nil, unsupported},
		{http.MethodPut, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"ORIGINAL"}]}`, nil, unsupported},
		{http.MethodPost, "/v1/chat/completions", `{"model":"m","prompt":"ORIGINAL"}`, nil, noMessages},
		{http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"ORIGINAL"}]} x`, nil, noMessages},
		{http.MethodPost, "/v1/chat/completions", `{"messages":[{"role":"user","content":"ORIGINAL"}],"messages":null}`, nil, noMessages},
		{http.MethodPost, "/v1/chat/completions", gzipped.String(), http.Header{"Content-Encoding": {"gzip"}}, noMessages},
	} {
		resp := do(tc.method, tc.path, tc.body, tc.header)
		var payload struct {
			Error struct {
				Code string `json:"code"`
			} `json:"error"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&payload)
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest || payload.Error.Code != tc.code {
			t.Errorf("%s %s %q: status %d code %q, want 400 %s",
				tc.method, tc.path, tc.body, resp.StatusCode, payload.Error.Code, tc.code)
		}
	}
	mu.Lock()
	if len(forwarded) != 0 {
		t.Errorf("unrewritable requests reached the upstream: %q", forwarded)
	}
	mu.Unlock()
	if fake.calls != 0 {
		t.Errorf("rewriter called %d times for unrewritable requests", fake.calls)
	}
	want := `Rewrite refused: POST /v1/responses cannot be rewritten; it was not sent`
	if got := lines.snapshot(); len(got) == 0 || got[0] != want {
		t.Errorf("first refusal line = %q, want %q", got, want)
	}

	// Chat completions are rewritten, body-less requests pass, and the
	// explicit no-rewrite control header still opts out.
	cases := []struct {
		method, path, body string
		header             http.Header
		want               string
	}{
		{http.MethodPost, "/v1/chat/completions", `{"model":"m","messages":[{"role":"user","content":"ORIGINAL"}]}`, nil,
			`POST /v1/chat/completions {"model":"m","messages":[{"role":"user","content":"rewritten"}]}`},
		{http.MethodGet, "/v1/files", "", nil, "GET /v1/files "},
		{http.MethodPost, "/v1/responses/resp_1/cancel", "", nil, "POST /v1/responses/resp_1/cancel "},
		{http.MethodPost, "/v1/responses", `{"input":"ORIGINAL"}`, http.Header{"X-Lunarproxy-No-Rewrite": {"1"}},
			`POST /v1/responses {"input":"ORIGINAL"}`},
	}
	for _, tc := range cases {
		mu.Lock()
		forwarded = nil
		mu.Unlock()
		resp := do(tc.method, tc.path, tc.body, tc.header)
		io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		mu.Lock()
		got := forwarded
		mu.Unlock()
		if resp.StatusCode != http.StatusOK || len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s %s: status %d forwarded %q, want %q", tc.method, tc.path, resp.StatusCode, got, tc.want)
		}
	}
}

// POST /v1/models has its own route; it must still pass the rewriter guard.
func TestServeAPIModelsRouteKeepsRewriterGuard(t *testing.T) {
	var mu sync.Mutex
	var forwarded []string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		forwarded = append(forwarded, r.Method+" "+r.URL.Path+" "+string(body))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"object":"list","data":[]}`))
	}))
	defer upstream.Close()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	// serveAPI takes an address, so reserve a free port and retry if another
	// process takes it before serveAPI listens again.
	var addr string
	var stop func()
	for attempt := 0; attempt < 5 && stop == nil; attempt++ {
		ln, lerr := net.Listen("tcp", "127.0.0.1:0")
		if lerr != nil {
			t.Fatal(lerr)
		}
		addr = ln.Addr().String()
		ln.Close()
		stop, err = serveAPI(addr, apiBackend{target: target, name: "test upstream"}, "", &modelCache{zkURL: upstream.URL}, &fakeRewriter{})
	}
	if err != nil {
		t.Fatal(err)
	}
	defer stop()

	resp, err := http.Post("http://"+addr+"/v1/models", "application/json", strings.NewReader(`{"input":"ORIGINAL"}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("POST /v1/models status = %d, want 400", resp.StatusCode)
	}
	mu.Lock()
	if len(forwarded) != 0 {
		t.Errorf("POST /v1/models reached the upstream: %q", forwarded)
	}
	mu.Unlock()

	// Model-list reads still work.
	resp, err = http.Get("http://" + addr + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Errorf("GET /v1/models status = %d, want 200", resp.StatusCode)
	}
}
