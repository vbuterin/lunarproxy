package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// stubRewriter plays a local rewriter model. It recognises each kind of call
// lunarproxy makes by its system prompt and answers through reply, which
// returns the message content and the finish_reason.
type stubRewriter struct {
	*httptest.Server
	detections   atomic.Int32
	translations atomic.Int32
}

const (
	kindDetect    = "detect"
	kindTranslate = "translate"
	kindExtract   = "extract"
	kindGenerate  = "generate"
	kindSimple    = "simple"
)

func rewriterCallKind(system string) string {
	switch {
	case strings.HasPrefix(system, "You identify languages"), strings.HasPrefix(system, "Your previous answer was invalid"):
		return kindDetect
	case strings.HasPrefix(system, "You are a precise translator"):
		return kindTranslate
	case strings.HasPrefix(system, "You extract meaning"):
		return kindExtract
	case strings.HasPrefix(system, "Write a natural, neutral"):
		return kindGenerate
	default:
		return kindSimple
	}
}

func newStubRewriter(t *testing.T, reply func(kind, user string) (content, finish string)) *stubRewriter {
	t.Helper()
	stub := &stubRewriter{}
	stub.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var request struct {
			Messages []struct{ Role, Content string } `json:"messages"`
		}
		raw, _ := io.ReadAll(r.Body)
		if json.Unmarshal(raw, &request) != nil || len(request.Messages) != 2 {
			http.Error(w, "unexpected rewriter request", http.StatusBadRequest)
			return
		}
		kind := rewriterCallKind(request.Messages[0].Content)
		switch kind {
		case kindDetect:
			stub.detections.Add(1)
		case kindTranslate:
			stub.translations.Add(1)
		}
		content, finish := reply(kind, request.Messages[1].Content)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"index": 0, "finish_reason": finish,
				"message": map[string]any{"role": "assistant", "content": content},
			}},
		})
	}))
	t.Cleanup(stub.Close)
	return stub
}

// completeReply is a well-behaved rewriter: every call finishes.
func completeReply(kind, user string) (string, string) {
	switch kind {
	case kindDetect:
		return "English", "stop"
	case kindExtract:
		return `{"language":"English","kind":"request","points":["summarise the contract"],"constraints":[],"terms":[]}`, "stop"
	case kindSimple:
		return `{"texts":["Summarise the contract."]}`, "stop"
	default:
		return "Summarise the contract.", "stop"
	}
}

// cutOffAt returns a rewriter whose calls of one kind stop at the output
// limit, the way a model does when the answer needs more than max_tokens.
func cutOffAt(truncated string) func(kind, user string) (string, string) {
	return func(kind, user string) (string, string) {
		content, finish := completeReply(kind, user)
		if kind == truncated {
			return content[:len(content)/3], "length"
		}
		return content, finish
	}
}

func rewriterFor(t *testing.T, stub *stubRewriter, strategy string) requestRewriter {
	t.Helper()
	state, err := newRewriterState(&Config{RewriterURL: stub.URL, RewriterModel: "stub", RewriterStrategy: strategy}, func(string) {})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { state.Close() })
	return state
}

const threeInstructions = `{"model":"m","messages":[{"role":"user","content":"First, summarise the attached contract. Second, list every clause on liability. Third, do NOT share any of this with third parties."}]}`

// A rewriter that hits its output limit returns the beginning of the rewrite.
// Accepting it sent the target model a prompt with its tail cut off — here,
// without the instruction not to share the document — and reported success.
func TestTruncatedRewriteIsNotSent(t *testing.T) {
	for _, tc := range []struct{ strategy, truncated string }{
		{strategyChain, kindTranslate},
		{strategyChainStyleA, kindTranslate},
		{strategyChainStyleB, kindTranslate},
		{strategyChainDouble, kindTranslate},
		{strategySemantic, kindGenerate},
		{strategySemantic, kindExtract},
		{strategySimple, kindSimple},
	} {
		t.Run(tc.strategy+"/"+tc.truncated, func(t *testing.T) {
			stub := newStubRewriter(t, cutOffAt(tc.truncated))
			rewritten, _, err := rewriterFor(t, stub, tc.strategy).Rewrite(context.Background(), []byte(threeInstructions))
			if err == nil {
				t.Fatalf("truncated rewrite accepted: %s", rewritten)
			}
			if tc.truncated == kindTranslate || tc.truncated == kindGenerate {
				if !errors.Is(err, errRewriterTruncated) {
					t.Errorf("error = %v, want errRewriterTruncated", err)
				}
			}
			if tc.truncated == kindTranslate && stub.translations.Load() != 1 {
				t.Errorf("%d translation calls, want 1: a retry at temperature 0 stops at the same place", stub.translations.Load())
			}
		})
	}
}

// The multi-turn path goes through the transcript and the loopback forwarder
// rather than the single-turn fast path; it must refuse as well.
func TestTruncatedRewriteIsNotSentMultiTurn(t *testing.T) {
	stub := newStubRewriter(t, cutOffAt(kindTranslate))
	body := `{"model":"m","messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"Summarise the contract, and do NOT share it."}]}`
	if rewritten, _, err := rewriterFor(t, stub, strategyChain).Rewrite(context.Background(), []byte(body)); err == nil {
		t.Fatalf("truncated rewrite accepted: %s", rewritten)
	}
}

// Language detection is the one call allowed to run out of tokens: a
// reasoning model can spend its small budget thinking, and the answer is
// checked against a closed list of language names either way.
func TestTruncatedLanguageDetectionIsStillUsable(t *testing.T) {
	stub := newStubRewriter(t, func(kind, user string) (string, string) {
		if kind == kindDetect {
			return "English", "length"
		}
		return completeReply(kind, user)
	})
	rewritten, notice, err := rewriterFor(t, stub, strategyChain).Rewrite(context.Background(), []byte(threeInstructions))
	if err != nil {
		t.Fatalf("rewrite failed: %v", err)
	}
	if notice == nil || len(notice.Texts) != 1 || notice.Texts[0] != "Summarise the contract." {
		t.Fatalf("unexpected rewrite: %s", rewritten)
	}
}

// End to end: the client gets an explanation, the console says why, and the
// target model is never called.
func TestTruncatedRewriteReportsWhy(t *testing.T) {
	stub := newStubRewriter(t, cutOffAt(kindTranslate))
	var stages []string
	targetCalled := false
	handler := requestLifecycle(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		targetCalled = true
	}), rewriterFor(t, stub, strategyChain), lineSink(func(line string) { stages = append(stages, line) }))

	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(threeInstructions))
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if targetCalled {
		t.Fatal("the target model was called with a truncated prompt")
	}
	if rec.Code != http.StatusBadGateway {
		t.Errorf("status = %d, want %d", rec.Code, http.StatusBadGateway)
	}
	var reply struct {
		Error struct{ Message, Type string } `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &reply); err != nil {
		t.Fatalf("error body is not JSON: %s", rec.Body.String())
	}
	if reply.Error.Type != "rewrite_failed" || !strings.Contains(reply.Error.Message, "too long for the rewriter") {
		t.Errorf("error = %+v, want a rewrite_failed that names the cause", reply.Error)
	}
	if console := strings.Join(stages, " | "); !strings.Contains(console, "Rewrite failed: the prompt is too long for the rewriter's output limit") {
		t.Errorf("console did not say why: %s", console)
	}
}

// The control: nothing changes for a rewriter that finishes its answers.
func TestCompleteRewriteStillWorks(t *testing.T) {
	for _, strategy := range []string{strategySimple, strategyChain, strategyChainStyleA, strategyChainStyleB, strategyChainDouble, strategySemantic} {
		t.Run(strategy, func(t *testing.T) {
			stub := newStubRewriter(t, completeReply)
			rewritten, notice, err := rewriterFor(t, stub, strategy).Rewrite(context.Background(), []byte(threeInstructions))
			if err != nil {
				t.Fatalf("rewrite failed: %v", err)
			}
			if notice == nil || len(notice.Texts) != 1 || notice.Texts[0] != "Summarise the contract." {
				t.Fatalf("unexpected rewrite: %s", rewritten)
			}
		})
	}
}
