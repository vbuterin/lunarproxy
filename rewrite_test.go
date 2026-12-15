package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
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

func TestSemanticRetryUsesOnlyAcceptedForm(t *testing.T) {
	var calls atomic.Int32
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct{ Messages []struct{ Content string } }
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
			return
		}
		var answer string
		switch calls.Add(1) {
		case 1:
			answer = `{"language":"unknown","points":["discarded"],"terms":["discarded"]}`
		case 2:
			answer = `{"language":"English","kind":"request","points":["accepted"]}`
		case 3:
			var got semanticForm
			if err := json.Unmarshal([]byte(req.Messages[1].Content), &got); err != nil {
				t.Error(err)
				return
			}
			if len(got.Terms) != 0 || len(got.Points) != 1 || got.Points[0] != "accepted" {
				t.Errorf("generation received fields from the rejected attempt: %+v", got)
			}
			answer = "accepted"
		default:
			t.Error("unexpected extra model call")
		}
		json.NewEncoder(w).Encode(map[string]any{"choices": []any{map[string]any{"message": map[string]string{"content": answer}}}})
	}))
	defer model.Close()
	rp := &rewriterProxy{endpoint: model.URL, client: model.Client()}
	out, err := rp.semanticRewrite(context.Background(), "fixture", "", "fixture")
	if err != nil || out != "accepted" || calls.Load() != 3 {
		t.Fatalf("out=%q err=%v calls=%d", out, err, calls.Load())
	}
}
