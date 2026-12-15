package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

func TestPreviewOf(t *testing.T) {
	cases := []struct{ in, want string }{
		{"PONG", "PONG"},
		{"Tell me about dogs", "Tell me about dogs"},
		{"line one\nline two", "line one line two"},
		{"hello 世界", "hello 世界"},
		{"   ", "[empty]"},
		{strings.Repeat("a", 100), strings.Repeat("a", 28) + " .... [100 chars]"},
	}
	for _, c := range cases {
		if got := previewOf(c.in); got != c.want {
			t.Errorf("previewOf(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestExtractPromptPreview(t *testing.T) {
	chat := []byte(`{"model":"m","messages":[{"role":"system","content":"s"},{"role":"user","content":"Tell me about dogs"}]}`)
	if got := extractPromptPreview(chat); got != "Tell me about dogs" {
		t.Errorf("chat preview = %q", got)
	}
	twoUsers := []byte(`{"messages":[{"role":"user","content":"first"},{"role":"assistant","content":"a"},{"role":"user","content":"second"}]}`)
	if got := extractPromptPreview(twoUsers); got != "second" {
		t.Errorf("last user message should win, got %q", got)
	}
	parts := []byte(`{"messages":[{"role":"user","content":[{"type":"text","text":"part one "},{"type":"image_url"},{"type":"text","text":"part two"}]}]}`)
	if got := extractPromptPreview(parts); got != "part one part two" {
		t.Errorf("content parts = %q", got)
	}
	if got := extractPromptPreview([]byte(`{"prompt":"Say hi"}`)); got != "Say hi" {
		t.Errorf("completion prompt = %q", got)
	}
	if got := extractPromptPreview([]byte("not json")); got != "" {
		t.Errorf("garbage should yield no preview, got %q", got)
	}
	tool := []byte(`{"messages":[{"role":"user","content":"translate"},{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"lookup","arguments":"{}"}}]},{"role":"tool","tool_call_id":"call_1","content":"sunny"}]}`)
	if got := extractPromptPreview(tool); got != "[tool result] sunny" {
		t.Errorf("tool continuation preview = %q", got)
	}
}

// lineCapture collects stage lines from handler goroutines.
type lineCapture struct {
	mu    sync.Mutex
	lines []string
}

func (c *lineCapture) say(line string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = append(c.lines, line)
}

func (c *lineCapture) snapshot() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (c *lineCapture) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.lines = nil
}

// fakeRewriter leaves the body unchanged and is used to exercise the
// lifecycle's rewrite stage without a real rewriter.
type fakeRewriter struct {
	notice  *rewriter.Notice
	err     error
	mode    string
	calls   int
	rewrite func([]byte) ([]byte, *rewriter.Notice, error)
}

func (f *fakeRewriter) Rewrite(_ context.Context, body []byte) ([]byte, *rewriter.Notice, error) {
	f.calls++
	if f.rewrite != nil {
		return f.rewrite(body)
	}
	return body, f.notice, f.err
}
func (f *fakeRewriter) NoticeMode() string {
	if f.mode == "" {
		return "reasoning"
	}
	return f.mode
}
func (f *fakeRewriter) Close() error { return nil }

func TestRequestLifecycleStages(t *testing.T) {
	old := stillWaitingAfter
	stillWaitingAfter = 20 * time.Millisecond
	defer func() { stillWaitingAfter = old }()

	var sawBody bool
	var bodyMutex sync.Mutex
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		bodyMutex.Lock()
		sawBody = bytes.Contains(body, []byte("Tell me about dogs"))
		bodyMutex.Unlock()
		time.Sleep(150 * time.Millisecond) // long enough for ticks at 20ms
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}}

	caps := &lineCapture{}
	srv := httptest.NewServer(requestLifecycle(rp, nil, lineSink(caps.say)))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(respBody) != `{"ok":true}` {
		t.Fatalf("proxy passthrough broken: %d %s", resp.StatusCode, respBody)
	}
	bodyMutex.Lock()
	if !sawBody {
		t.Error("upstream did not receive the tee'd body")
	}
	bodyMutex.Unlock()

	lines := caps.snapshot()
	if len(lines) < 3 {
		t.Fatalf("expected stage lines, got %q", lines)
	}
	wantFirst := `Request received: "Tell me about dogs". Sending to remote model`
	if lines[0] != wantFirst {
		t.Errorf("first line = %q, want %q", lines[0], wantFirst)
	}
	if lines[len(lines)-1] != "Received response: [0 chars]" {
		t.Errorf("last line = %q, want %q", lines[len(lines)-1], "Received response: [0 chars]")
	}
	sawWaiting := false
	for _, l := range lines {
		if strings.HasPrefix(l, "Still waiting...") {
			sawWaiting = true
		}
	}
	if !sawWaiting {
		t.Errorf("no 'Still waiting...' tick during a slow request: %q", lines)
	}

	// A rewriter configured changes the destination wording.
	caps.reset()
	rwSrv := httptest.NewServer(requestLifecycle(rp, &fakeRewriter{}, lineSink(caps.say)))
	defer rwSrv.Close()
	resp2, err := http.Post(rwSrv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	io.Copy(io.Discard, resp2.Body)
	resp2.Body.Close()
	if got := caps.snapshot()[0]; got != `Request received: "Tell me about dogs". Sending to rewrite` {
		t.Errorf("rewriter destination line = %q", got)
	}

	// Non-POST requests are not reported.
	caps.reset()
	getResp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatal(err)
	}
	getResp.Body.Close()
	if lines := caps.snapshot(); len(lines) != 0 {
		t.Errorf("GET should not be reported, got %q", lines)
	}
}

// meterCapture records the live response-counter line and its final value.
type meterCapture struct {
	mu   sync.Mutex
	live []string
	done []string
}

func (c *meterCapture) sink() *stageSink {
	return &stageSink{
		Line: func(string) {},
		Live: func(s string) { c.mu.Lock(); c.live = append(c.live, s); c.mu.Unlock() },
		Done: func(s string) { c.mu.Lock(); c.done = append(c.done, s); c.mu.Unlock() },
	}
}

func (c *meterCapture) snapshot() (live, done []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.live...), append([]string(nil), c.done...)
}

func (c *meterCapture) sinkLines(line func(string)) *stageSink {
	s := c.sink()
	s.Line = line
	return s
}

func TestRequestLifecycleLocalErrorIsNotAModelResponse(t *testing.T) {
	caps := &meterCapture{}
	lines := &lineCapture{}
	// Simulate the reverse proxy's ErrorHandler: lunarproxy itself answers
	// because the daemon is unreachable.
	srv := httptest.NewServer(requestLifecycle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstreamError(w, "zkapi daemon", "dial failed")
	}), nil, caps.sinkLines(lines.say)))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("status = %d, want 502", resp.StatusCode)
	}
	live, done := caps.snapshot()
	if len(live) != 0 || len(done) != 0 {
		t.Errorf("local error was reported as a model response: live=%q done=%q", live, done)
	}
	got := lines.snapshot()
	if len(got) != 2 || got[1] != "No response: the zkapi daemon is unavailable" {
		t.Errorf("stage lines = %q", got)
	}
}

func TestResponseMeterSkipsPreludeAndCountsAnswer(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}

	// The daemon's immediate preview: reasoning content plus the
	// lunarproxy_rewrite marker. It must not start the response counter.
	// The legacy zkapi_rewrite name is still recognized.
	prelude := "data: " + `{"choices":[{"delta":{"reasoning_content":"[lunarproxy prompt rewrite — NOT target-model thinking]\n\"Provide information about dogs.\"\n[end prompt rewrite]"}}],"lunarproxy_rewrite":{"source":"x","message_index":0,"texts":["Provide information about dogs."]}}` + "\n\n"
	legacy := "data: " + `{"choices":[{"delta":{"reasoning_content":"[zkapi prompt rewrite — NOT target-model thinking]\n\"Provide information about dogs.\"\n[end prompt rewrite]"}}],"zkapi_rewrite":{"source":"x","message_index":0,"texts":["Provide information about dogs."]}}` + "\n\n"
	m.Observe([]byte(prelude), true)
	m.Observe([]byte(legacy), true)
	// Target-model reasoning is real server output and counts.
	m.Observe([]byte("data: "+`{"choices":[{"delta":{"reasoning_content":"thinking about dogs"}}]}`+"\n\n"), true)
	if live, _ := caps.snapshot(); len(live) != 1 || live[0] != "Received response: [19 chars]" {
		t.Fatalf("prelude started the response or reasoning was not counted: %q", live)
	}

	// Real answer text, split across writes and an SSE event boundary.
	m.Observe([]byte("data: "+`{"choices":[{"delta":{"content":"Hel"}}]}`+"\n\n"), true)
	// A keep-alive comment is invisible, and a JSON event may be split across
	// arbitrary write boundaries.
	m.Observe([]byte(": keep-alive\n\n"+"data: "+`{"choices":[{"delta":{"content":"`), true)
	m.Observe([]byte(`lo"}}]}`+"\n\n"), true)
	m.Observe([]byte("data: [DONE]\n\n"), true)
	m.Finish()

	live, done := caps.snapshot()
	want := []string{"Received response: [19 chars]", "Received response: [22 chars]", "Received response: [24 chars]"}
	if len(live) != len(want) {
		t.Fatalf("live lines = %q, want %q", live, want)
	}
	for i := range want {
		if live[i] != want[i] {
			t.Errorf("live[%d] = %q, want %q", i, live[i], want[i])
		}
	}
	if len(done) != 1 || done[0] != "Received response: [24 chars]" {
		t.Errorf("final line = %q", done)
	}
}

func TestResponseMeterCountsToolCalls(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}
	m.Observe([]byte("data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","type":"function","function":{"name":"tool","arguments":"abc"}}]}}]}`+"\n\n"), true)
	m.Observe([]byte("data: "+`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"def"}}]}}]}`+"\n\n"), true)
	m.Finish()
	live, done := caps.snapshot()
	want := []string{"Received response: [7 chars]", "Received response: [10 chars]"}
	if len(live) != len(want) {
		t.Fatalf("live = %q, want %q", live, want)
	}
	for i := range want {
		if live[i] != want[i] {
			t.Errorf("live[%d] = %q, want %q", i, live[i], want[i])
		}
	}
	if len(done) != 1 || done[0] != "Received response: [10 chars]" {
		t.Errorf("final = %q", done)
	}
}

func TestResponseMeterSniffsSSEWithoutContentType(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}
	m.Observe([]byte("data: "+`{"choices":[{"delta":{"content":"hi"}}]}`+"\n\n"), false)
	m.Finish()
	live, done := caps.snapshot()
	if len(live) != 1 || live[0] != "Received response: [2 chars]" || len(done) != 1 {
		t.Fatalf("SSE sniff: live=%q done=%q", live, done)
	}
}

// informationalWriter models a final response after a 1xx: unlike
// httptest.ResponseRecorder it does not treat 103 as the final status.
type informationalWriter struct {
	header http.Header
	code   int
}

func (w *informationalWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *informationalWriter) Write(p []byte) (int, error) { return len(p), nil }
func (w *informationalWriter) WriteHeader(code int)        { w.code = code }

func TestResponseMeterSSEAfterInformationalHeader(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}
	w := &firstWriteWriter{ResponseWriter: &informationalWriter{}, meter: m}
	w.WriteHeader(103)
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(200)
	_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"ok"}}]}` + "\n\n"))
	m.Finish()
	live, _ := caps.snapshot()
	if len(live) != 1 || live[0] != "Received response: [2 chars]" {
		t.Fatalf("1xx header: live=%q", live)
	}
}

func TestResponseMeterNonStreamingJSON(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}
	// Split the body mid-JSON: the stage starts when real bytes arrive and
	// the count becomes exact once the payload parses.
	m.Observe([]byte(`{"choices":[{"message":{"content":"hel`), false)
	m.Observe([]byte(`lo world"}}]}`), false)
	m.Finish()
	live, done := caps.snapshot()
	if len(live) < 2 || live[0] != "Received response: [0 chars]" {
		t.Fatalf("live lines = %q", live)
	}
	if live[len(live)-1] != "Received response: [11 chars]" {
		t.Errorf("final live line = %q", live[len(live)-1])
	}
	if len(done) != 1 || done[0] != "Received response: [11 chars]" {
		t.Errorf("final line = %q", done)
	}

	// An error body is still a server response; its message is counted.
	caps = &meterCapture{}
	m = &responseMeter{sink: caps.sink()}
	m.Observe([]byte(`{"error":{"message":"policy unavailable"}}`), false)
	m.Finish()
	live, _ = caps.snapshot()
	if len(live) == 0 || live[len(live)-1] != "Received response: [18 chars]" {
		t.Errorf("error response lines = %q", live)
	}
}

func TestRequestLifecycleCounterAndImmediateForward(t *testing.T) {
	caps := &meterCapture{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream has no flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		// The local rewrite prelude arrives immediately and must not count.
		_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"reasoning_content":"rewrite notice"}}],"zkapi_rewrite":{"texts":["rewritten"]}}` + "\n\n"))
		flusher.Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"Hi"}}]}` + "\n\n"))
		flusher.Flush()
		time.Sleep(150 * time.Millisecond)
		_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":" there"}}]}` + "\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, &fakeRewriter{}, caps.sink()))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()

	// Read the prelude first, then the real chunks. If the proxy buffered the
	// response, both content chunks would arrive together at the end instead
	// of ~150ms apart.
	br := bufio.NewReader(resp.Body)
	var arrivals []time.Duration
	start := time.Now()
	for {
		line, rerr := br.ReadString('\n')
		if strings.HasPrefix(line, "data:") && !strings.Contains(line, "rewrite") {
			arrivals = append(arrivals, time.Since(start))
		}
		if rerr != nil {
			break
		}
	}
	if len(arrivals) != 2 {
		t.Fatalf("content chunks = %d, want 2", len(arrivals))
	}
	if span := arrivals[1] - arrivals[0]; span < 80*time.Millisecond {
		t.Errorf("content chunks arrived together (%v); response was buffered", span)
	}
	live, done := caps.snapshot()
	if len(live) != 2 || live[0] != "Received response: [2 chars]" || live[1] != "Received response: [8 chars]" {
		t.Errorf("live counter = %q", live)
	}
	if len(done) != 1 || done[0] != "Received response: [8 chars]" {
		t.Errorf("final counter = %q", done)
	}
}

func TestRewriterEndpoint(t *testing.T) {
	cases := []struct{ in, want string }{
		{"http://127.0.0.1:8012", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/v1", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/v1/chat/completions", "http://127.0.0.1:8012/v1/chat/completions"},
		{"http://127.0.0.1:8012/api/v1/", "http://127.0.0.1:8012/api/v1/chat/completions"},
	}
	for _, c := range cases {
		if got := rewriterEndpoint(c.in); got != c.want {
			t.Errorf("rewriterEndpoint(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestRewriterProxyLogsAndForwards(t *testing.T) {
	// The stub stands in for a local model server: it serves the /v1 endpoint
	// and answers with the rewriter's {"texts":[...]} contract.
	var gotPath, gotAuth string
	var gotBody []byte
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Server", "stub")
		w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"{\"texts\":[\"Provide information about dogs.\"]}"}, "finish_reason":"stop"}]}`))
	}))
	defer real.Close()

	// Every configured-URL shape must land on the same real endpoint: the
	// daemon resolves the passthrough address (no path) to /v1/chat/completions
	// and posts there, and the passthrough forwards to the endpoint resolved
	// from the configured URL — never a doubled /v1/v1 path.
	for _, raw := range []string{real.URL, real.URL + "/v1", real.URL + "/v1/chat/completions"} {
		caps := &lineCapture{}
		rpw, err := newRewriterProxy(raw, caps.say)
		if err != nil {
			t.Fatal(err)
		}
		req, _ := http.NewRequest(http.MethodPost, "http://"+rpw.Addr()+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"dogs"}]}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer tok")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		respBody, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || !strings.Contains(string(respBody), "Provide information about dogs.") {
			t.Fatalf("%s: response not forwarded verbatim: %d %s", raw, resp.StatusCode, respBody)
		}
		if resp.Header.Get("X-Server") != "stub" {
			t.Errorf("%s: ordinary response headers not forwarded", raw)
		}
		if gotPath != "/v1/chat/completions" {
			t.Errorf("%s: forwarded path = %q, want /v1/chat/completions (no doubled /v1)", raw, gotPath)
		}
		if gotAuth != "Bearer tok" {
			t.Errorf("%s: authorization not forwarded: %q", raw, gotAuth)
		}
		if !bytes.Contains(gotBody, []byte(`"content":"dogs"`)) {
			t.Errorf("%s: body not forwarded: %s", raw, gotBody)
		}
		want := `Rewrote: "Provide information about dogs.". Sending to remote model`
		if lines := caps.snapshot(); len(lines) != 1 || lines[0] != want {
			t.Errorf("%s: stage lines = %q, want [%q]", raw, caps.snapshot(), want)
		}
		rpw.Close()
	}

	// A failing rewriter is reported and its status passed through.
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	defer fail.Close()
	caps2 := &lineCapture{}
	rpw2, err := newRewriterProxy(fail.URL, caps2.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw2.Close()
	resp2, err := http.Post("http://"+rpw2.Addr()+"/v1/chat/completions", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != 500 {
		t.Errorf("error status not passed through: %d", resp2.StatusCode)
	}
	if lines := caps2.snapshot(); len(lines) != 1 || lines[0] != "Rewrite call failed: HTTP 500" {
		t.Errorf("failure lines = %q", caps2.snapshot())
	}
}

func TestRequestLifecyclePreservesStreaming(t *testing.T) {
	// The daemon streams SSE chunks one apart in time; the client must see
	// each chunk as it arrives. A wrapper that hides http.Flusher from the
	// reverse proxy's ResponseController would batch them until completion.
	old := stillWaitingAfter
	stillWaitingAfter = time.Hour // no ticks during this short test
	defer func() { stillWaitingAfter = old }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream has no flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		for _, chunk := range []string{"data: chunk0\n\n", "data: chunk1\n\n", "data: chunk2\n\n"} {
			_, _ = w.Write([]byte(chunk))
			flusher.Flush()
			time.Sleep(60 * time.Millisecond)
		}
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, nil, lineSink(func(string) {})))
	defer srv.Close()

	// POST, not GET: the lifecycle wrapper (and its flushing) only guards
	// POST bodies — a GET would bypass the very path under test.
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Errorf("content type = %q, want text/event-stream", ct)
	}
	br := bufio.NewReader(resp.Body)
	var arrivals []time.Duration
	start := time.Now()
	for len(arrivals) < 4 {
		line, rerr := br.ReadString('\n')
		if rerr != nil {
			break
		}
		if strings.HasPrefix(line, "data:") {
			arrivals = append(arrivals, time.Since(start))
		}
	}
	if len(arrivals) != 4 {
		t.Fatalf("got %d data lines, want 4", len(arrivals))
	}
	// The stream takes ~180ms; buffered delivery would collapse all four
	// chunks into a few milliseconds at the end.
	if span := arrivals[3] - arrivals[0]; span < 100*time.Millisecond {
		t.Errorf("SSE arrived buffered: all chunks within %v (stream spans ~180ms)", span)
	}
}

// panicAfterWriter counts writes and can outlive the handler that used it.
type panicAfterWriter struct {
	mu     sync.Mutex
	header http.Header
	writes int
}

func (w *panicAfterWriter) Header() http.Header { return w.header }
func (w *panicAfterWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	w.writes++
	w.mu.Unlock()
	return len(p), nil
}
func (w *panicAfterWriter) WriteHeader(int) {}
func (w *panicAfterWriter) Flush()          {}
func (w *panicAfterWriter) count() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.writes
}

func TestRequestLifecycleStopsKeepAliveOnPanic(t *testing.T) {
	// The reverse proxy aborts a failed copy with panic(ErrAbortHandler).
	// The keep-alive watchdog must be stopped and joined during unwinding,
	// never left writing to a response after the handler has returned.
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = time.Millisecond, 2*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	fw := &panicAfterWriter{header: make(http.Header)}
	h := requestLifecycle(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: prelude\n\n"))
		panic(http.ErrAbortHandler)
	}), nil, lineSink(func(string) {}))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	func() {
		defer func() { _ = recover() }()
		h.ServeHTTP(fw, req)
	}()

	time.Sleep(20 * time.Millisecond)
	before := fw.count()
	time.Sleep(20 * time.Millisecond)
	if after := fw.count(); after != before {
		t.Fatalf("watchdog wrote after the handler returned: %d -> %d", before, after)
	}
}

func TestRequestLifecycleSSEKeepAlive(t *testing.T) {
	// A silent stretch inside an SSE stream must not reach the client as
	// silence: the watchdog injects comment lines (invisible to SSE parsers)
	// between the real chunks.
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = 80*time.Millisecond, 10*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		flusher, ok := w.(http.Flusher)
		if !ok {
			t.Error("upstream has no flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: chunk0\n\n"))
		flusher.Flush()
		time.Sleep(400 * time.Millisecond) // several keep-alive windows of silence
		_, _ = w.Write([]byte("data: chunk1\n\n"))
		flusher.Flush()
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
		flusher.Flush()
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, nil, lineSink(func(string) {})))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	text := string(body)
	i0 := strings.Index(text, "chunk0")
	ik := strings.Index(text, ": keep-alive")
	i1 := strings.Index(text, "chunk1")
	if i0 < 0 || i1 < 0 {
		t.Fatalf("chunks missing from %q", text)
	}
	if ik < 0 {
		t.Fatalf("no keep-alive comment during the silent gap: %q", text)
	}
	if !(i0 < ik && ik < i1) {
		t.Errorf("keep-alive should sit between the chunks: %q", text)
	}
}

func TestRequestLifecycleNoKeepAliveForJSON(t *testing.T) {
	// Injection is for event streams only: a JSON body must arrive exactly
	// as the daemon sent it, however long the silence before it.
	oldA, oldC := sseKeepAliveAfter, sseKeepAliveCheck
	sseKeepAliveAfter, sseKeepAliveCheck = 30*time.Millisecond, 10*time.Millisecond
	defer func() { sseKeepAliveAfter, sseKeepAliveCheck = oldA, oldC }()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()

	target, err := url.Parse(upstream.URL)
	if err != nil {
		t.Fatal(err)
	}
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, nil, lineSink(func(string) {})))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"messages":[{"role":"user","content":"hi"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if string(body) != `{"ok":true}` {
		t.Errorf("non-SSE response altered: %q", body)
	}
}

func TestRewriterProxyDoesNotCacheInvalidResponse(t *testing.T) {
	var calls atomic.Int32
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"content":"not the contract"}}]}`))
	}))
	defer real.Close()

	caps := &lineCapture{}
	rpw, err := newRewriterProxy(real.URL, caps.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw.Close()
	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, "http://"+rpw.Addr()+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"dogs"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if calls.Load() != 2 {
		t.Fatalf("invalid response was cached: calls=%d", calls.Load())
	}
	lines := caps.snapshot()
	if len(lines) != 2 || !strings.Contains(lines[0], "invalid response") {
		t.Fatalf("log lines = %q", lines)
	}
}

func newFakeRewriterServer(t *testing.T, texts []string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		content, _ := json.Marshal(map[string]any{"texts": texts})
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"finish_reason": "stop",
				"message":       map[string]any{"role": "assistant", "content": string(content)},
			}},
		})
	}))
}

func TestRequestLifecycleRewritesAndEmitsPrelude(t *testing.T) {
	rewriterSrv := newFakeRewriterServer(t, []string{"Provide information about dogs."})
	defer rewriterSrv.Close()
	caps := &meterCapture{}
	lines := &lineCapture{}
	st, err := newRewriterState(&Config{RewriterURL: rewriterSrv.URL, RewriterModel: "fake", RewriterStrategy: strategySimple}, lines.say)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var daemonBody []byte
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		daemonBody, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(200)
		_, _ = w.Write([]byte("data: " + `{"choices":[{"delta":{"content":"Hello"}}]}` + "\n\n"))
		_, _ = w.Write([]byte("data: [DONE]\n\n"))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, st, caps.sinkLines(lines.say)))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	text := string(body)
	if !strings.Contains(text, "[lunarproxy prompt rewrite") || !strings.Contains(text, `"lunarproxy_rewrite"`) {
		t.Errorf("missing rewrite prelude: %q", text)
	}
	if !strings.Contains(text, `"content":"Hello"`) {
		t.Errorf("missing model response: %q", text)
	}
	if !bytes.Contains(daemonBody, []byte(`"content":"Provide information about dogs."`)) || bytes.Contains(daemonBody, []byte(`"content":"Tell me about dogs"`)) {
		t.Errorf("daemon did not receive rewritten body: %s", daemonBody)
	}
	if got := lines.snapshot(); len(got) < 2 || !strings.HasPrefix(got[1], "Rewrote: ") {
		t.Errorf("stage lines = %q", got)
	}
}

func TestRequestLifecycleAnnotatesNonStreaming(t *testing.T) {
	rewriterSrv := newFakeRewriterServer(t, []string{"Provide information about dogs."})
	defer rewriterSrv.Close()
	st, err := newRewriterState(&Config{RewriterURL: rewriterSrv.URL, RewriterModel: "fake", RewriterStrategy: strategySimple})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","content":"Hi"}}]}`))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}, FlushInterval: -1}
	srv := httptest.NewServer(requestLifecycle(rp, st, &stageSink{Line: func(string) {}, Live: func(string) {}, Done: func(string) {}}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"m","messages":[{"role":"user","content":"Tell me about dogs"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	var payload map[string]json.RawMessage
	if json.Unmarshal(body, &payload) != nil {
		t.Fatalf("invalid JSON: %s", body)
	}
	if _, ok := payload["lunarproxy_rewrite"]; !ok {
		t.Errorf("missing rewrite metadata: %s", body)
	}
	if !bytes.Contains(body, []byte(`"content":"Hi"`)) {
		t.Errorf("missing original response: %s", body)
	}
}

func TestRequestLifecycleSkipsNonChatRewrite(t *testing.T) {
	fake := &fakeRewriter{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != `{"input":"x"}` {
			t.Errorf("body changed: %s", body)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer upstream.Close()
	target, _ := url.Parse(upstream.URL)
	rp := &httputil.ReverseProxy{Rewrite: func(pr *httputil.ProxyRequest) {
		pr.SetURL(target)
		pr.Out.Host = target.Host
	}}
	srv := httptest.NewServer(requestLifecycle(rp, fake, &stageSink{Line: func(string) {}, Live: func(string) {}, Done: func(string) {}}))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/embeddings", "application/json", strings.NewReader(`{"input":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if fake.calls != 0 {
		t.Fatalf("non-chat request was rewritten %d times", fake.calls)
	}
}

func TestRewriterProxyCachesIdenticalRequests(t *testing.T) {
	var calls atomic.Int32
	real := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"choices":[{"finish_reason":"stop","message":{"content":"{\"texts\":[\"Provide information about dogs.\"]}"}}]}`))
	}))
	defer real.Close()

	caps := &lineCapture{}
	rpw, err := newRewriterProxy(real.URL, caps.say)
	if err != nil {
		t.Fatal(err)
	}
	defer rpw.Close()

	for i := 0; i < 2; i++ {
		req, _ := http.NewRequest(http.MethodPost, "http://"+rpw.Addr()+"/v1/chat/completions",
			strings.NewReader(`{"messages":[{"role":"user","content":"Tell me about dogs"}]}`))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
	}
	if calls.Load() != 1 {
		t.Fatalf("identical rewrite reached the rewriter %d times, want 1", calls.Load())
	}
	lines := caps.snapshot()
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "Rewrote: ") || !strings.HasPrefix(lines[1], "Rewrote (cached): ") {
		t.Fatalf("cache log lines = %q", lines)
	}
}

func TestResponseMeterSkipsDaemonErrorStatus(t *testing.T) {
	caps := &meterCapture{}
	m := &responseMeter{sink: caps.sink()}
	w := &firstWriteWriter{ResponseWriter: &informationalWriter{}, meter: m}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	_, _ = w.Write([]byte(`{"error":{"code":"upstream_error"}}`))
	m.Finish()
	live, done := caps.snapshot()
	if len(live) != 0 || len(done) != 0 {
		t.Fatalf("daemon error was metered as model output: live=%q done=%q", live, done)
	}
	if code, failed := w.upstreamErrorStatus(); !failed || code != http.StatusBadGateway {
		t.Fatalf("upstream error = %v, %d", failed, code)
	}
}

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
