package main

import (
	"compress/gzip"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// stageRecorder collects the lifecycle's stage lines for assertions.
type stageRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (s *stageRecorder) sink() *stageSink {
	add := func(line string) {
		s.mu.Lock()
		s.lines = append(s.lines, line)
		s.mu.Unlock()
	}
	return &stageSink{Line: add, Live: add, Done: add}
}

func (s *stageRecorder) has(want string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, line := range s.lines {
		if strings.Contains(line, want) {
			return true
		}
	}
	return false
}

func (s *stageRecorder) all() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return strings.Join(s.lines, " | ")
}

// proxyTo serves the request lifecycle in front of the real upstream proxy
// for backend, the way serveAPI wires them.
func proxyTo(t *testing.T, backend apiBackend, stages *stageRecorder) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(requestLifecycle(newUpstreamProxy(backend), nil, stages.sink()))
	t.Cleanup(srv.Close)
	return srv
}

func backendFor(t *testing.T, upstream *httptest.Server) apiBackend {
	t.Helper()
	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	return apiBackend{target: target, name: "test upstream"}
}

// readBody returns the response body as the client would use it: decoded when
// the response says it is gzip-coded. A corrupt stream fails the test.
func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	var reader io.Reader = resp.Body
	if resp.Header.Get("Content-Encoding") == "gzip" {
		zr, err := gzip.NewReader(resp.Body)
		if err != nil {
			t.Fatalf("response is not valid gzip: %v", err)
		}
		reader = zr
	}
	raw, err := io.ReadAll(reader)
	if err != nil {
		t.Fatalf("response stream is corrupt after %q: %v", raw, err)
	}
	return string(raw)
}

// postAcceptingGzip sends a chat request the way SDK clients do, announcing
// gzip support. Setting the header explicitly also stops Go's client from
// decoding on its own, so the test sees the bytes exactly as proxied.
func postAcceptingGzip(t *testing.T, base, body string) *http.Response {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "gzip")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { resp.Body.Close() })
	return resp
}

// An upstream that compresses when asked (most hosted endpoints, via their
// CDN) used to receive the client's own Accept-Encoding. The compressed body
// then passed through lunarproxy untouched, and the keep-alive watchdog wrote
// a plain-text SSE comment into the middle of the gzip stream.
func TestCompressedStreamSurvivesKeepAlive(t *testing.T) {
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = 80*time.Millisecond, 10*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher := w.(http.Flusher)
		var out io.Writer = w
		flush := flusher.Flush
		w.Header().Set("Content-Type", "text/event-stream")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			defer zw.Close()
			out, flush = zw, func() { _ = zw.Flush(); flusher.Flush() }
		}
		w.WriteHeader(http.StatusOK)
		emit := func(data string) {
			_, _ = io.WriteString(out, "data: "+data+"\n\n")
			flush()
		}
		emit(`{"choices":[{"delta":{"content":"chunk0"}}]}`)
		time.Sleep(400 * time.Millisecond) // several keep-alive windows of silence
		emit(`{"choices":[{"delta":{"content":"chunk1"}}]}`)
		emit("[DONE]")
	}))
	defer upstream.Close()

	stages := &stageRecorder{}
	srv := proxyTo(t, backendFor(t, upstream), stages)
	resp := postAcceptingGzip(t, srv.URL, `{"stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	text := readBody(t, resp)

	i0, ik, i1 := strings.Index(text, "chunk0"), strings.Index(text, ": keep-alive"), strings.Index(text, "chunk1")
	if i0 < 0 || i1 < 0 || !strings.Contains(text, "[DONE]") {
		t.Fatalf("stream incomplete: %q", text)
	}
	if !(i0 < ik && ik < i1) {
		t.Fatalf("keep-alive should sit between the chunks: %q", text)
	}
	if !stages.has("Received response: [12 chars]") {
		t.Errorf("response meter did not read the stream: %s", stages.all())
	}
}

func TestCompressedJSONIsMetered(t *testing.T) {
	const reply = `{"choices":[{"message":{"role":"assistant","content":"twelve chars"}}]}`
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.Header.Get("Accept-Encoding"), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			zw := gzip.NewWriter(w)
			defer zw.Close()
			_, _ = io.WriteString(zw, reply)
			return
		}
		_, _ = io.WriteString(w, reply)
	}))
	defer upstream.Close()

	stages := &stageRecorder{}
	srv := proxyTo(t, backendFor(t, upstream), stages)
	resp := postAcceptingGzip(t, srv.URL, `{"messages":[{"role":"user","content":"hi"}]}`)
	if got := readBody(t, resp); got != reply {
		t.Fatalf("body = %q, want %q", got, reply)
	}
	if !stages.has("Received response: [12 chars]") {
		t.Errorf("response meter did not read the body: %s", stages.all())
	}
}
