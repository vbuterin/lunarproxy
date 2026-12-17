package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

func TestSanitizeSystemMessages(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"secret cwd /home/alice"},{"role":"user","content":"hello"},{"role":"developer","content":"more secrets"},{"role":"assistant","content":"hi"}]}`)
	out, err := sanitizeSystemMessages(body)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("secret")) || bytes.Contains(out, []byte("/home/alice")) {
		t.Fatalf("identity leaked: %s", out)
	}
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(out, &request) != nil {
		t.Fatalf("invalid JSON: %s", out)
	}
	if len(request.Messages) != 3 {
		t.Fatalf("messages = %d, want fixed system + user + assistant", len(request.Messages))
	}
	if request.Messages[0].Role != "system" || request.Messages[0].Content != minimalSystemPrompt {
		t.Fatalf("first message = %+v", request.Messages[0])
	}
	if request.Messages[1].Role != "user" || request.Messages[1].Content != "hello" {
		t.Fatalf("user message changed: %+v", request.Messages[1])
	}
	if request.Messages[2].Role != "assistant" || request.Messages[2].Content != "hi" {
		t.Fatalf("assistant message changed: %+v", request.Messages[2])
	}
}

func TestSanitizeSystemMessagesNoMessages(t *testing.T) {
	body := []byte(`{"model":"m"}`)
	out, err := sanitizeSystemMessages(body)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(out, body) {
		t.Fatalf("body changed: %s", out)
	}
}

func TestSanitizeSystemMessagesUsesPiDefault(t *testing.T) {
	body := []byte(`{"model":"m","messages":[{"role":"system","content":"You are a coding assistant running inside pi, a coding agent harness.\n<skills>/home/alice/secret</skills>"},{"role":"user","content":"hello"}]}`)
	out, err := sanitizeSystemMessages(body)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(out, []byte("/home/alice")) || bytes.Contains(out, []byte("<skills>")) {
		t.Fatalf("custom system content leaked: %s", out)
	}
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content string `json:"content"`
		} `json:"messages"`
	}
	if json.Unmarshal(out, &request) != nil {
		t.Fatalf("invalid JSON: %s", out)
	}
	if len(request.Messages) != 2 || request.Messages[0].Content != piHarnessPrompt {
		t.Fatalf("pi system prompt not installed: %+v", request.Messages)
	}
	if !bytes.Contains(out, []byte("Use read to examine files instead of cat or sed.")) {
		t.Fatalf("pi tool rules missing: %s", out)
	}
}

func TestCanonicalHarnessPromptProfiles(t *testing.T) {
	cases := []struct {
		name   string
		marker string
		want   string
	}{
		{"pi", "You are an expert coding assistant operating inside pi, a coding agent harness.", piHarnessPrompt},
		{"claude", "You are Claude Code, Anthropic's official CLI for Claude.", claudeCodeHarnessPrompt},
		{"codex", "You are a coding agent running in the Codex CLI, a terminal-based coding assistant.", codexHarnessPrompt},
		{"gemini", "You are Gemini CLI, an interactive CLI agent specializing in software engineering tasks.", geminiHarnessPrompt},
		{"opencode", "You are opencode, an interactive CLI tool that helps users with software engineering tasks.", opencodeHarnessPrompt},
		{"unknown", "You are a custom harness.", minimalSystemPrompt},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(map[string]string{"role": "system", "content": tc.marker})
			if got := canonicalHarnessPrompt([]json.RawMessage{raw}); got != tc.want {
				t.Fatalf("profile = %q, want %q", got, tc.want)
			}
		})
	}
}

type countingRewriter struct {
	calls   atomic.Int32
	release chan struct{}
}

func (s *countingRewriter) RoundTrip(r *http.Request) (*http.Response, error) {
	s.calls.Add(1)
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-s.release:
	}
	const body = `{"choices":[{"finish_reason":"stop","message":{"content":"English"}}]}`
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

func TestOverlappingFirstTurns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stub := &countingRewriter{release: make(chan struct{})}
		s := &rewriterState{
			cfg:             rewriter.Config{Model: "test"},
			defaultStrategy: strategyChain,
			logf:            func(string) {},
			forwarders:      map[string]*rewriterProxy{strategyChain: {endpoint: "http://model.test", client: &http.Client{Transport: stub}}},
		}
		run := func(ctx context.Context, text string) error {
			body := []byte(`{"messages":[{"role":"user","content":"` + text + `"}]}`)
			_, n, err := s.Rewrite(ctx, body)
			if err == nil && (n == nil || len(n.Texts) != 1 || n.Texts[0] != "English") {
				t.Errorf("unexpected notice: %v", n)
			}
			return err
		}
		check := func(text string) {
			if err := run(t.Context(), text); err != nil {
				t.Error(err)
			}
		}
		for range 8 {
			go check("hi")
		}
		synctest.Wait()
		if n := stub.calls.Load(); n != 1 {
			t.Errorf("identical first turns started %d calls", n)
		}
		ctx, cancel := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() { left <- run(ctx, "hi") }()
		synctest.Wait()
		cancel()
		if err := <-left; err == nil {
			t.Error("ignored cancelled waiter")
		}
		go check("different")
		synctest.Wait()
		if n := stub.calls.Load(); n != 2 {
			t.Errorf("two distinct inputs started %d calls", n)
		}
		close(stub.release)
		synctest.Wait()
		if n := stub.calls.Load(); n != 6 {
			t.Fatalf("got %d calls, want two three-step rewrites", n)
		}

		// A later request starts fresh. If it disconnects while another
		// caller waits, that caller can take over.
		stub.release = make(chan struct{})
		ctx, stop := context.WithCancel(t.Context())
		go func() { left <- run(ctx, "hi") }()
		synctest.Wait()
		go check("hi")
		synctest.Wait()
		stop()
		if err := <-left; err == nil {
			t.Error("ignored leader cancellation")
		}
		synctest.Wait()
		close(stub.release)
		synctest.Wait()
		if n := stub.calls.Load(); n != 10 {
			t.Errorf("after takeover got %d calls, want 10", n)
		}
	})
}
