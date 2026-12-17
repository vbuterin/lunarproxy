package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

// requestRewriter is the slice of rewriting lunarproxy needs. It is an
// interface so tests can substitute a deterministic rewriter.
type requestRewriter interface {
	Rewrite(context.Context, []byte) ([]byte, *rewriter.Notice, error)
	NoticeMode() string
	Close() error
}

// rewriterState owns the prompt-rewrite transcripts. The daemon no longer
// sees the rewriter: lunarproxy rewrites the request body first, then sends
// the normalized transcript to the daemon with --clear-rewriter. Each
// strategy has its own forwarder and transcript so a strategy change cannot
// replay another strategy's cached wording.
type rewriterState struct {
	cfg             rewriter.Config
	noticeMode      string
	logf            func(string)
	defaultStrategy string

	mu      sync.Mutex
	pending map[[32]byte]*pendingRewrite

	forwarders  map[string]*rewriterProxy
	locks       map[string]*sync.Mutex
	transcripts map[string]*rewriter.Transcript
}

type rewriterStrategyKey struct{}

func withRewriterStrategy(ctx context.Context, strategy string) context.Context {
	return context.WithValue(ctx, rewriterStrategyKey{}, strategy)
}

func strategyFromContext(ctx context.Context) string {
	strategy, _ := ctx.Value(rewriterStrategyKey{}).(string)
	return strategy
}

func newRewriterState(cfg *Config, log ...func(string)) (requestRewriter, error) {
	if cfg.RewriterURL == "" {
		return nil, nil
	}
	if cfg.RewriterModel == "" {
		return nil, errors.New("rewriter model is required when rewriter_url is set")
	}
	logf := say
	if len(log) > 0 && log[0] != nil {
		logf = log[0]
	}
	defaultStrategy := normalizeStrategy(cfg.RewriterStrategy)
	if defaultStrategy == "" {
		return nil, errors.New("rewriter strategy must be simple, chain, or semantic")
	}
	forwarders := make(map[string]*rewriterProxy, 3)
	locks := make(map[string]*sync.Mutex, 3)
	transcripts := make(map[string]*rewriter.Transcript, 3)
	for _, strategy := range []string{strategySimple, strategyChain, strategySemantic, strategyChainStyleA, strategyChainStyleB, strategyChainDouble} {
		forwarder, err := newRewriterProxy(cfg.RewriterURL, logf, strategy)
		if err != nil {
			for _, open := range forwarders {
				open.Close()
			}
			return nil, err
		}
		forwarders[strategy] = forwarder
		locks[strategy] = &sync.Mutex{}
		transcripts[strategy] = &rewriter.Transcript{}
	}
	rc := rewriter.Config{
		URL:         "http://" + forwarders[defaultStrategy].Addr(),
		Model:       cfg.RewriterModel,
		APIKey:      cfg.RewriterAPIKey,
		Notice:      cfg.RewriterNotice,
		Instruction: cfg.RewriterInstruction,
	}
	if rc.Notice == "" {
		rc.Notice = "reasoning"
	}
	if err := rc.Validate(); err != nil {
		for _, forwarder := range forwarders {
			forwarder.Close()
		}
		return nil, fmt.Errorf("rewriter config: %w", err)
	}
	return &rewriterState{
		cfg:             rc,
		noticeMode:      rc.Notice,
		logf:            logf,
		defaultStrategy: defaultStrategy,
		forwarders:      forwarders,
		locks:           locks,
		transcripts:     transcripts,
	}, nil
}

func (s *rewriterState) NoticeMode() string { return s.noticeMode }

func (s *rewriterState) Close() error {
	if s == nil {
		return nil
	}
	for _, forwarder := range s.forwarders {
		forwarder.Close()
	}
	return nil
}

func (s *rewriterState) configFor(strategy string) rewriter.Config {
	cfg := s.cfg
	cfg.URL = "http://" + s.forwarders[strategy].Addr()
	return cfg
}

// minimalSystemPrompt replaces the caller's system/developer messages before
// the request leaves lunarproxy. Harness prompts commonly embed the user's
// home directory, cwd, installed skills, and local paths; none of that is
// needed by the target model, and forwarding it defeats the rewriter's
// identity-privacy purpose.
const minimalSystemPrompt = "You are a helpful AI assistant. Follow the user's instructions."

// sanitizeSystemMessages drops every system/developer message and prepends
// one fixed, identity-free system prompt. Non-system messages (including
// assistant/tool history) are preserved verbatim.
func sanitizeSystemMessages(body []byte) ([]byte, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil || request == nil {
		return nil, errors.New("not a JSON object")
	}
	rawMessages, ok := request["messages"]
	if !ok {
		return body, nil
	}
	var messages []json.RawMessage
	if json.Unmarshal(rawMessages, &messages) != nil {
		return nil, errors.New("invalid messages")
	}
	fixed, _ := json.Marshal(map[string]string{
		"role":    "system",
		"content": canonicalHarnessPrompt(messages),
	})
	kept := make([]json.RawMessage, 0, len(messages)+1)
	kept = append(kept, fixed)
	for _, raw := range messages {
		var message struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &message) != nil {
			return nil, errors.New("invalid message")
		}
		if message.Role == "system" || message.Role == "developer" {
			continue
		}
		kept = append(kept, raw)
	}
	request["messages"], _ = json.Marshal(kept)
	return json.Marshal(request)
}

// Rewrite normalizes the request's user turns and replaces the caller's
// system prompt with a fixed identity-free one. Single-turn requests use a
// direct concurrent path; multi-turn requests use a per-strategy transcript
// so cached wording cannot leak across strategies.
func (s *rewriterState) Rewrite(ctx context.Context, body []byte) ([]byte, *rewriter.Notice, error) {
	strategy := s.defaultStrategy
	if override := strategyFromContext(ctx); override != "" {
		if normalized := normalizeStrategy(override); normalized != "" {
			strategy = normalized
		}
	}
	if rewritten, notice, ok, err := s.rewriteSingle(ctx, body, strategy); ok {
		return rewritten, notice, err
	}
	lock := s.locks[strategy]
	lock.Lock()
	defer lock.Unlock()
	calls := rewriteCalls.Load()
	rewritten, notice, err := s.transcripts[strategy].Rewrite(ctx, body, s.configFor(strategy))
	if err != nil {
		return nil, nil, err
	}
	rewritten, err = sanitizeSystemMessages(rewritten)
	if err != nil {
		return nil, nil, err
	}
	if notice == nil {
		return rewritten, nil, nil
	}
	n := *notice
	n.Source = "lunarproxy-rewriter"
	if rewriteCalls.Load() == calls {
		// The transcript answered from memory: no HTTP call reached the
		// forwarder, so report the cache hit here.
		s.logf(fmt.Sprintf("Rewrote (cached): %q. Sending to remote model", previewOf(strings.Join(n.Texts, " "))))
	}
	return rewritten, &n, nil
}

type pendingRewrite struct {
	done  chan struct{}
	texts []string
	err   error
	retry bool
}

// Only the text rewrite is shared. Each caller rebuilds its own envelope,
// including tool settings, non-text parts and notice position.
func (s *rewriterState) rewriteFirst(ctx context.Context, strategy string, texts []string) ([]string, error) {
	// The model, endpoint and instruction are fixed for the life of s.
	input, _ := json.Marshal([]any{strategy, texts})
	key := sha256.Sum256(input)
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		s.mu.Lock()
		if p := s.pending[key]; p != nil {
			s.mu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-p.done:
				if p.retry {
					continue
				}
				return slices.Clone(p.texts), p.err
			}
		}
		p := &pendingRewrite{done: make(chan struct{})}
		if s.pending == nil {
			s.pending = make(map[[32]byte]*pendingRewrite)
		}
		s.pending[key] = p
		s.mu.Unlock()

		out, err := s.forwarders[strategy].rewriteTexts(ctx, texts, strategy, s.cfg.Model, s.cfg.APIKey, s.cfg.EffectiveInstruction())
		s.mu.Lock()
		delete(s.pending, key)
		p.texts, p.err = out, err
		// A disconnected leader must not cancel the other callers.
		p.retry = err != nil && ctx.Err() != nil
		close(p.done)
		s.mu.Unlock()
		return slices.Clone(out), err
	}
}

// rewriteSingle handles the common one-user-message case without the
// transcript lock. It returns ok=false for multi-turn or non-user requests so
// the caller can use the stateful transcript path.
func (s *rewriterState) rewriteSingle(ctx context.Context, body []byte, strategy string) ([]byte, *rewriter.Notice, bool, error) {
	var request map[string]json.RawMessage
	if json.Unmarshal(body, &request) != nil {
		return nil, nil, false, nil
	}
	rawMessages, ok := request["messages"]
	if !ok {
		return nil, nil, false, nil
	}
	var messages []json.RawMessage
	if json.Unmarshal(rawMessages, &messages) != nil || len(messages) == 0 {
		return nil, nil, false, nil
	}
	// A first turn may carry system/developer context, but any assistant or
	// tool history means the stateful transcript must handle it.
	userIndex := -1
	for i, raw := range messages {
		var meta struct {
			Role string `json:"role"`
		}
		if json.Unmarshal(raw, &meta) != nil {
			return nil, nil, false, nil
		}
		switch meta.Role {
		case "user":
			if userIndex >= 0 {
				return nil, nil, false, nil
			}
			userIndex = i
		case "system", "developer":
		default:
			return nil, nil, false, nil
		}
	}
	if userIndex < 0 {
		return nil, nil, false, nil
	}
	var message map[string]json.RawMessage
	if json.Unmarshal(messages[userIndex], &message) != nil {
		return nil, nil, false, nil
	}
	rawContent, ok := message["content"]
	if !ok {
		return nil, nil, false, nil
	}
	var text string
	var texts []string
	var parts []map[string]json.RawMessage
	var indices []int
	if json.Unmarshal(rawContent, &text) == nil {
		if strings.TrimSpace(text) == "" {
			rewritten, err := sanitizeSystemMessages(body)
			return rewritten, nil, true, err
		}
		texts = []string{text}
	} else {
		if json.Unmarshal(rawContent, &parts) != nil {
			return nil, nil, false, nil
		}
		for i, part := range parts {
			var kind string
			_ = json.Unmarshal(part["type"], &kind)
			if kind != "text" {
				continue
			}
			var partText string
			if json.Unmarshal(part["text"], &partText) != nil {
				return nil, nil, false, nil
			}
			if strings.TrimSpace(partText) == "" {
				continue
			}
			indices = append(indices, i)
			texts = append(texts, partText)
		}
		if len(texts) == 0 {
			rewritten, err := sanitizeSystemMessages(body)
			return rewritten, nil, true, err
		}
	}
	rewrittenTexts, err := s.rewriteFirst(ctx, strategy, texts)
	if err != nil {
		return nil, nil, true, err
	}
	if parts == nil {
		message["content"], _ = json.Marshal(rewrittenTexts[0])
	} else {
		for i, index := range indices {
			parts[index]["text"], _ = json.Marshal(rewrittenTexts[i])
		}
		message["content"], _ = json.Marshal(parts)
	}
	messages[userIndex], _ = json.Marshal(message)
	request["messages"], _ = json.Marshal(messages)
	rewritten, err := json.Marshal(request)
	if err != nil {
		return nil, nil, true, err
	}
	rewritten, err = sanitizeSystemMessages(rewritten)
	if err != nil {
		return nil, nil, true, err
	}
	notice := &rewriter.Notice{MessageIndex: userIndex, Texts: rewrittenTexts, Source: "lunarproxy-rewriter"}
	s.logf(fmt.Sprintf("Rewrote: %q. Sending to remote model", previewOf(strings.Join(rewrittenTexts, " "))))
	return rewritten, notice, true, nil
}

func hasMessages(body []byte) bool {
	var request struct {
		Messages []json.RawMessage `json:"messages"`
	}
	return json.Unmarshal(body, &request) == nil && len(request.Messages) > 0
}

func requestStream(body []byte) bool {
	var request struct {
		Stream bool `json:"stream"`
	}
	return json.Unmarshal(body, &request) == nil && request.Stream
}

func requestModel(body []byte) string {
	var request struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &request)
	return request.Model
}

// rewritePreviewText mirrors the daemon's former prelude wording. Quoted
// strings make control characters and delimiters unambiguous.
func rewritePreviewText(label string, notice rewriter.Notice) string {
	var b strings.Builder
	b.WriteString("[" + label + " prompt rewrite — NOT target-model thinking]\n")
	for _, text := range notice.Texts {
		fmt.Fprintf(&b, "%q\n", text)
	}
	b.WriteString("[end prompt rewrite]\n\n")
	return b.String()
}

// writeRewritePrelude emits the early SSE preview. It is written before the
// daemon is called, matching the old daemon-side behavior: after this point
// the HTTP status is committed and later failures are SSE error frames.
func writeRewritePrelude(w http.ResponseWriter, model, mode string, notice *rewriter.Notice) error {
	if notice == nil || mode == "off" {
		return nil
	}
	delta := map[string]any{"role": "assistant"}
	if mode != "metadata" {
		delta["reasoning_content"] = rewritePreviewText("lunarproxy", *notice)
	}
	raw, err := json.Marshal(map[string]any{
		"id":                 "chatcmpl-lunarproxy-rewrite",
		"model":              model,
		"object":             "chat.completion.chunk",
		"created":            time.Now().Unix(),
		"choices":            []any{map[string]any{"index": 0, "delta": delta, "finish_reason": nil}},
		"lunarproxy_rewrite": notice,
	})
	if err != nil {
		return err
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "data: %s\n\n", raw); err != nil {
		return err
	}
	return http.NewResponseController(w).Flush()
}

func writeRewriteError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	code := "rewrite_failed"
	message := rewriter.ErrFailed.Error()
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		status = http.StatusRequestTimeout
		code = "request_cancelled"
		message = "The request was canceled or timed out while waiting for the rewriter."
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": message, "type": code, "code": code, "param": nil},
	})
}

func annotateRewriteJSON(body []byte, notice *rewriter.Notice) ([]byte, error) {
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		return nil, errors.New("not a JSON object")
	}
	raw, err := json.Marshal(notice)
	if err != nil {
		return nil, err
	}
	object["lunarproxy_rewrite"] = raw
	return json.Marshal(object)
}

// captureWriter buffers a non-streaming response so the rewrite metadata can
// be added before it reaches the client.
type captureWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func newCaptureWriter() *captureWriter {
	return &captureWriter{header: make(http.Header), status: http.StatusOK}
}

func (c *captureWriter) Header() http.Header         { return c.header }
func (c *captureWriter) WriteHeader(code int)        { c.status = code }
func (c *captureWriter) Write(p []byte) (int, error) { return c.body.Write(p) }
func (c *captureWriter) Flush()                      {}

func (c *captureWriter) finish(w http.ResponseWriter, notice *rewriter.Notice, mode string) {
	body := c.body.Bytes()
	header := c.header.Clone()
	if notice != nil && mode != "off" && c.status >= 200 && c.status < 300 &&
		strings.Contains(strings.ToLower(header.Get("Content-Type")), "application/json") && len(body) <= 16<<20 {
		if annotated, err := annotateRewriteJSON(body, notice); err == nil {
			body = annotated
			header.Del("Content-Length")
		}
	}
	for key, values := range header {
		if forwardSkipHeaders[key] {
			continue
		}
		for _, value := range values {
			w.Header().Add(key, value)
		}
	}
	w.WriteHeader(c.status)
	_, _ = w.Write(body)
}

// streamGuard lets the early rewrite prelude commit a 200 response while
// still allowing a daemon error to be converted into an SSE error frame.
type streamGuard struct {
	dst         http.ResponseWriter
	header      http.Header
	status      int
	failed      bool
	wroteHeader bool
	body        bytes.Buffer
}

func newStreamGuard(dst http.ResponseWriter) *streamGuard {
	return &streamGuard{dst: dst, header: make(http.Header), status: http.StatusOK}
}

func (g *streamGuard) Header() http.Header { return g.header }

func (g *streamGuard) WriteHeader(code int) {
	if code >= 300 {
		g.failed = true
		g.status = code
		return
	}
	if code >= 200 {
		g.status = code
		for key, values := range g.header {
			if forwardSkipHeaders[key] {
				continue
			}
			g.dst.Header()[key] = append([]string(nil), values...)
		}
		if g.wroteHeader {
			return
		}
		g.wroteHeader = true
		g.dst.WriteHeader(code)
	}
}

func (g *streamGuard) Write(p []byte) (int, error) {
	if g.failed {
		return g.body.Write(p)
	}
	return g.dst.Write(p)
}

func (g *streamGuard) Flush() {
	if g.failed {
		return
	}
	if f, ok := g.dst.(http.Flusher); ok {
		f.Flush()
	}
}

func (g *streamGuard) writeError(w http.ResponseWriter) {
	payload := g.body.Bytes()
	var object map[string]json.RawMessage
	if json.Unmarshal(payload, &object) != nil || object == nil {
		payload, _ = json.Marshal(map[string]any{
			"error": map[string]any{
				"code": "upstream_error", "type": "upstream_error",
				"message": "The inference provider rejected the request.",
			},
		})
	}
	_, _ = fmt.Fprintf(w, "data: %s\n\ndata: [DONE]\n\n", payload)
	if f, ok := w.(http.Flusher); ok {
		f.Flush()
	}
}

var _ requestRewriter = (*rewriterState)(nil)
