package main

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
)

// seenRequest is what an upstream received.
type seenRequest struct {
	header http.Header
	body   []byte
}

// recordingUpstream answers every request with an empty JSON object and
// remembers the last request it saw.
func recordingUpstream(t *testing.T) (*httptest.Server, func() seenRequest) {
	t.Helper()
	var mu sync.Mutex
	var last seenRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		last = seenRequest{header: r.Header.Clone(), body: body}
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() seenRequest {
		mu.Lock()
		defer mu.Unlock()
		return last
	}
}

// sdkRequest is a chat request dressed the way an SDK client sends it: the
// library and platform in the headers, the end user in the body.
func sdkRequest(t *testing.T, base string) *http.Request {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+"/v1/chat/completions", strings.NewReader(`{
		"model": "m",
		"user": "alice@example.com",
		"metadata": {"user_id": "device-7f3a"},
		"safety_identifier": "acct-42",
		"prompt_cache_key": "conv-9911",
		"store": false,
		"temperature": 0.2,
		"messages": [{"role": "user", "content": "hi <there> & co"}]
	}`))
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"Content-Type":                "application/json",
		"Authorization":               "Bearer sk-client-key",
		"User-Agent":                  "OpenAI/Python 1.99.0",
		"X-Stainless-OS":              "MacOS",
		"X-Stainless-Arch":            "arm64",
		"X-Stainless-Runtime-Version": "3.12.4",
		"OpenAI-Organization":         "org-myrealorg",
		"Cookie":                      "session=abc123",
		"Accept-Language":             "de-CH,de;q=0.9",
		"Traceparent":                 "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
		"Session_id":                  "0199-conversation",
	} {
		req.Header.Set(key, value)
	}
	return req
}

func headerNames(h http.Header) []string {
	names := make([]string, 0, len(h))
	for name := range h {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func do(t *testing.T, req *http.Request) {
	t.Helper()
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
}

// In direct mode lunarproxy is the last hop before the remote endpoint. The
// endpoint must learn what the daemon would let it learn in zkapi mode — the
// inference inputs — and nothing about the client that sent them.
func TestDirectRequestCarriesNoClientIdentity(t *testing.T) {
	upstream, last := recordingUpstream(t)
	backend := backendFor(t, upstream)
	backend.direct = true
	srv := proxyTo(t, backend, &stageRecorder{})

	do(t, sdkRequest(t, srv.URL))
	seen := last()

	// Accept-Encoding and Content-Length are the transport's own.
	want := []string{"Accept", "Accept-Encoding", "Authorization", "Content-Length", "Content-Type", "User-Agent"}
	if got := headerNames(seen.header); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("headers sent upstream = %v, want %v", got, want)
	}
	if got := seen.header.Get("User-Agent"); got != directUserAgent {
		t.Errorf("User-Agent = %q, want %q", got, directUserAgent)
	}
	if got := seen.header.Get("Accept"); got != directAccept {
		t.Errorf("Accept = %q, want %q", got, directAccept)
	}
	if got := seen.header.Get("Authorization"); got != "Bearer sk-client-key" {
		t.Errorf("the client's own key was not passed through: %q", got)
	}

	var body map[string]json.RawMessage
	if err := json.Unmarshal(seen.body, &body); err != nil {
		t.Fatalf("upstream body is not JSON: %v (%q)", err, seen.body)
	}
	for _, field := range identityFields {
		if _, present := body[field]; present {
			t.Errorf("identity field %q reached the endpoint: %s", field, seen.body)
		}
	}
	for field, want := range map[string]string{
		"model":       `"m"`,
		"temperature": `0.2`,
		"store":       `false`, // a retention directive, not an identifier
	} {
		if got := string(body[field]); got != want {
			t.Errorf("%s = %s, want %s", field, got, want)
		}
	}
	var messages []struct{ Role, Content string }
	if err := json.Unmarshal(body["messages"], &messages); err != nil || len(messages) != 1 ||
		messages[0].Content != "hi <there> & co" {
		t.Errorf("messages changed in transit: %s", body["messages"])
	}
}

func TestDirectRequestUsesConfiguredKey(t *testing.T) {
	upstream, last := recordingUpstream(t)
	backend := backendFor(t, upstream)
	backend.direct, backend.upstreamKey = true, "sk-configured"
	srv := proxyTo(t, backend, &stageRecorder{})

	do(t, sdkRequest(t, srv.URL))
	if got := last().header.Get("Authorization"); got != "Bearer sk-configured" {
		t.Errorf("Authorization = %q, want the configured key", got)
	}
}

// The zkapi daemon applies its own allow-list, and needs the request as the
// client sent it to do so. lunarproxy must not get in its way.
func TestDaemonRequestIsLeftToTheDaemon(t *testing.T) {
	upstream, last := recordingUpstream(t)
	srv := proxyTo(t, backendFor(t, upstream), &stageRecorder{})

	req := sdkRequest(t, srv.URL)
	sent, _ := io.ReadAll(req.Body)
	req.Body = io.NopCloser(strings.NewReader(string(sent)))
	do(t, req)
	seen := last()

	if string(seen.body) != string(sent) {
		t.Errorf("body changed on the way to the daemon:\n got %s\nwant %s", seen.body, sent)
	}
	if got := seen.header.Get("X-Stainless-OS"); got != "MacOS" {
		t.Errorf("client header dropped on the way to the daemon: %v", headerNames(seen.header))
	}
}

func TestStripIdentityFields(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"removes every identity field", `{"user":"u","metadata":{"a":1},"safety_identifier":"s","prompt_cache_key":"k","model":"m"}`, `{"model":"m"}`},
		{"keeps the retention directive", `{"store":false,"model":"m"}`, `{"model":"m","store":false}`},
		{"canonical key order and spacing", "{ \"stream\" : true,\n \"model\" : \"m\" }", `{"model":"m","stream":true}`},
		{"nested fields are the model's business", `{"messages":[{"role":"user","content":"x","user":"kept"}]}`, `{"messages":[{"role":"user","content":"x","user":"kept"}]}`},
		{"large numbers survive", `{"seed":12345678901234567890}`, `{"seed":12345678901234567890}`},
		{"not an object", `["user"]`, `["user"]`},
		{"not JSON", `user=alice`, `user=alice`},
		{"null", `null`, `null`},
		{"empty", ``, ``},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := string(stripIdentityFields([]byte(tc.in))); got != tc.want {
				t.Errorf("got %s, want %s", got, tc.want)
			}
		})
	}
}

func TestScrubDirectBodyLeavesUploadsAlone(t *testing.T) {
	const upload = "--b\r\nContent-Disposition: form-data; name=\"user\"\r\n\r\nalice\r\n--b--\r\n"
	var got string
	handler := scrubDirectBody(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		got = string(body)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/transcriptions", strings.NewReader(upload))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=b")
	handler.ServeHTTP(httptest.NewRecorder(), req)
	if got != upload {
		t.Errorf("multipart body changed: %q", got)
	}
}

func TestScrubDirectBodyRefusesWhatItCannotCheck(t *testing.T) {
	reached := false
	handler := scrubDirectBody(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions",
		io.LimitReader(neverEnding('x'), maxScrubBody+1))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if reached || rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("oversized body: status %d, forwarded=%v; want 413 and not forwarded", rec.Code, reached)
	}
}

type neverEnding byte

func (b neverEnding) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = byte(b)
	}
	return len(p), nil
}
