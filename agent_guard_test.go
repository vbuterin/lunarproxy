package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

func TestAgentGuardConfig(t *testing.T) {
	t.Setenv("LUNARPROXY_CONFIG", filepath.Join(t.TempDir(), "guard.json"))
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{nil, false},
		{[]string{"--agent-guard", "strict"}, true},
		{[]string{"--transport", "direct"}, true},
		{[]string{"--agent-guard", "off"}, false},
	} {
		if err := cmdConfig(tc.args); err != nil {
			t.Fatal(err)
		}
		got, _, err := loadConfig()
		if err != nil || got.AgentGuard != tc.want {
			t.Fatalf("guard setting %v: want %t, error %v", tc.args, tc.want, err)
		}
	}
	if cmdConfig([]string{"--agent-guard", "maybe"}) == nil {
		t.Fatal("accepted unknown mode")
	}
}

func TestAgentGuardHistory(t *testing.T) {
	var lines lineCapture
	rw := &fakeRewriter{}
	h := requestLifecycle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("target reached") }), rw, lineSink(lines.say), lifecycleOptions{agentGuard: true})
	for _, body := range []string{
		`{"messages":[{"role":"user","content":"open /Users/example_user/work/main.go"}]}`,
		`{"messages":[{"role":"tool","content":"Traceback: /home/example_user/project/a.py:2"},{"role":"user","content":"continue"}]}`,
		`{"messages":[{"role":"user","content":[{"type":"tool_result","content":[{"text":"C:\\Users\\example_user\\private"}]}]}]}`,
		`{"messages":[{"role":"assistant","tool_calls":[{"function":{"arguments":"{\"cwd\":\"/home/example_user/prj\"}"}}]}]}`,
		`{"messages":[{"role":"system","content":"cwd: /Users/example_user"}]}`,
		`{"input":[{"type":"function_call_output","output":{"value":"example_user\u0040mail.invalid"}}]}`,
		`{"messages":[{"role":"tool","content":"\/Users\/example_user","content":"safe"}]}`,
		`{"messages":[],"metadata":{"example_user@example.org":1}}`,
	} {
		for _, header := range []string{"", "X-Lunarproxy-No-Rewrite", "X-Lunarproxy-Rewrite-Only"} {
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
			if header != "" {
				req.Header.Set(header, "1")
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)
			if w.Code != 403 || !json.Valid(w.Body.Bytes()) || strings.Contains(w.Body.String(), "example_user") {
				t.Fatalf("unexpected guard result: %d", w.Code)
			}
		}
	}
	if rw.calls != 0 || len(lines.snapshot()) != 0 {
		t.Fatal("guard must run before rewriting and content logging")
	}
}

func TestAgentGuardRejectsUnchecked(t *testing.T) {
	h := requestLifecycle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("target reached") }), nil, lineSink(func(string) {}), lifecycleOptions{agentGuard: true})
	for _, tc := range []struct {
		body   string
		status int
	}{
		{"", 400}, {"[]", 400}, {`{"input":"unfinished"`, 400}, {"{} {}", 400}, {"{\"a\":\"\xff\"}", 400},
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/responses", strings.NewReader(tc.body)))
		if w.Code != tc.status {
			t.Fatalf("want %d, got %d", tc.status, w.Code)
		}
	}
	for _, size := range []int64{-1, maxTeeBody + 1} {
		req := httptest.NewRequest("POST", "/v1/responses", bytes.NewReader(make([]byte, maxTeeBody+1)))
		req.ContentLength = size
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		if w.Code != 413 {
			t.Fatalf("oversize %d: %d", size, w.Code)
		}
	}
	req := httptest.NewRequest("POST", "/v1/responses", strings.NewReader("{}"))
	req.Header.Set("Content-Encoding", "gzip")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	if w.Code != 415 {
		t.Fatalf("encoded: %d", w.Code)
	}
}

func TestAgentGuardRechecksAfterRewrite(t *testing.T) {
	rw := &fakeRewriter{rewrite: func([]byte) ([]byte, *rewriter.Notice, error) {
		return []byte(`{"messages":[{"role":"user","content":"injected@example.org"}]}`), nil, nil
	}}
	h := requestLifecycle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Fatal("target reached") }), rw, lineSink(func(string) {}), lifecycleOptions{agentGuard: true})
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"summarize"}]}`)))
	if rw.calls != 1 || w.Code != 403 {
		t.Fatal("missed rewritten body")
	}
}

func TestAgentGuardLoopback(t *testing.T) {
	var calls atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		_, _ = io.Copy(w, r.Body)
	}))
	defer target.Close()
	u, _ := url.Parse(target.URL)
	safe := `{"messages":[{"role":"assistant","tool_calls":[{"id":"call_17"}]},{"role":"tool","tool_call_id":"call_17","content":"src/main.go:18, status=429"}],"stream":true}`
	risk := strings.Replace(safe, "src/main.go", "/home/example_user/main.go", 1)
	for _, strict := range []bool{false, true} {
		var lines lineCapture
		h := requestLifecycle(httputil.NewSingleHostReverseProxy(u), nil, lineSink(lines.say), lifecycleOptions{agentGuard: strict})
		proxy := httptest.NewServer(h)
		defer proxy.Close()
		for _, body := range []string{safe, risk, safe} {
			before := calls.Load()
			res, err := http.Post(proxy.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
			if err != nil {
				t.Fatal(err)
			}
			got, err := io.ReadAll(res.Body)
			res.Body.Close()
			if err != nil {
				t.Fatal(err)
			}
			if strict && body == risk {
				if res.StatusCode != 403 || calls.Load() != before {
					t.Fatal("unsafe continuation reached target")
				}
			} else if res.StatusCode != 200 || calls.Load() != before+1 || string(got) != body {
				t.Fatal("pass-through changed")
			}
		}
		if strict && strings.Contains(strings.Join(lines.snapshot(), " "), "main.go") {
			t.Fatal("request content in log")
		}
	}
}

func TestAgentGuardRewriterLogs(t *testing.T) {
	// Exercise the real loopback forwarder, including its cache-hit logger.
	for _, strict := range []bool{false, true} {
		up := newFakeRewriterServer(t, []string{"result@example.org"})
		defer up.Close()
		var lines lineCapture
		state, err := newRewriterState(&Config{
			AgentGuard: strict, RewriterURL: up.URL, RewriterModel: "synthetic",
			RewriterStrategy: strategySimple,
		}, lines.say)
		if err != nil {
			t.Fatal(err)
		}
		defer state.Close()
		target := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strict {
				t.Error("unsafe rewrite reached the target")
			}
			w.WriteHeader(200)
		})
		h := requestLifecycle(target, state, lineSink(lines.say), lifecycleOptions{agentGuard: strict})
		for range 2 {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"messages":[{"role":"user","content":"synthetic marker"}]}`)))
			if strict && (w.Code != 403 || strings.Contains(w.Body.String(), "result@example.org")) {
				t.Fatalf("unexpected rejection: %d", w.Code)
			}
			if !strict && w.Code != 200 {
				t.Fatalf("unexpected default status: %d", w.Code)
			}
		}
		log := strings.Join(lines.snapshot(), " ")
		for _, marker := range []string{"synthetic marker", "result@example.org"} {
			if strings.Contains(log, marker) == strict {
				t.Fatalf("unexpected preview visibility, strict=%v", strict)
			}
		}
	}
}
