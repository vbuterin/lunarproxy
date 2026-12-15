package main

// Request lifecycle reporting: even in default (non-verbose) mode lunarproxy
// prints the main stages of each inference request to stdout — receipt with a
// content preview, the rewrite stage when a rewriter is configured, progress
// ticks while the tunnel-bound inference runs, and response arrival. These
// are stage updates rather than debug detail, so they print in both modes.

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/OpenAnonymity/oa-chat/oa-clientd/pkg/rewriter"
)

// stillWaitingAfter is the interval between "Still waiting..." ticks. A
// variable so tests can shorten it.
var stillWaitingAfter = 30 * time.Second

// SSE keep-alive: clients with body timeouts (undici's bodyTimeout and kin)
// kill a stream that goes silent while the daemon prepares access or the
// model thinks. A comment line is invisible to every SSE parser, so whenever
// a streaming response goes quiet for sseKeepAliveAfter, lunarproxy injects
// one to keep the client alive. Variables so tests can shorten them.
var (
	sseKeepAliveAfter = 15 * time.Second
	sseKeepAliveCheck = 2 * time.Second
)

const sseKeepAliveComment = ": keep-alive\n\n"

// rewriteCalls counts rewriter HTTP calls seen by the forwarder. A transcript
// cache hit makes no such call, so the state can report it as cached.
var rewriteCalls atomic.Int64

// stageSink receives the console's stage output. Line prints a
// newline-terminated stage; Live shows or replaces the current in-place line;
// Done finalizes the in-place line with its final text.
type stageSink struct {
	Line func(string)
	Live func(string)
	Done func(string)
}

// Terminal-aware in-place stage line. On a terminal the live line is redrawn
// with a carriage return and an erase-line sequence; on redirected output
// only the first value and the final value are printed, so logs stay readable
// instead of collecting one line per token.
var console = struct {
	sync.Mutex
	tty  bool
	live bool
	text string
}{tty: stdoutIsTerminal()}

func stdoutIsTerminal() bool {
	fi, err := os.Stdout.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0 && os.Getenv("TERM") != "dumb"
}

// say prints one stage line to stdout, finalizing any live response counter
// first so the two never overwrite each other.
func say(line string) {
	console.Lock()
	defer console.Unlock()
	if console.live {
		fmt.Fprintln(os.Stdout)
		console.live, console.text = false, ""
	}
	fmt.Fprintln(os.Stdout, line)
}

func liveLine(line string) {
	console.Lock()
	defer console.Unlock()
	if console.tty {
		fmt.Fprintf(os.Stdout, "\r\033[K%s", line)
		console.live, console.text = true, line
		return
	}
	if !console.live {
		fmt.Fprintln(os.Stdout, line)
		console.live = true
	}
	console.text = line
}

func doneLine(line string) {
	console.Lock()
	defer console.Unlock()
	if console.tty {
		fmt.Fprintf(os.Stdout, "\r\033[K%s\n", line)
	} else if console.text != line {
		fmt.Fprintln(os.Stdout, line)
	}
	console.live, console.text = false, ""
}

// stdoutSink is the sink used by the real API handler.
func stdoutSink() *stageSink {
	return &stageSink{Line: say, Live: liveLine, Done: doneLine}
}

// lineSink adapts a plain line collector to a sink; used by tests that only
// care about the stage sequence.
func lineSink(say func(string)) *stageSink {
	return &stageSink{Line: say, Live: say, Done: func(string) {}}
}

// maxTeeBody is the largest request body lunarproxy buffers to preview; a
// larger POST is proxied untouched and stays unreported rather than risking a
// truncated tee.
const maxTeeBody = 8 << 20

// previewOf renders text for a one-line stage report: whitespace is
// normalized to single spaces, long text is truncated, and the total rune
// count is always shown.
func previewOf(text string) string {
	normalized := strings.Join(strings.Fields(text), " ")
	runes := []rune(normalized)
	if len(runes) == 0 {
		return "[empty]"
	}
	if len(runes) > 32 {
		return string(runes[:28]) + " .... [" + strconv.Itoa(len(runes)) + " chars]"
	}
	// The whole text fits: no length annotation needed.
	return normalized
}

// extractPromptPreview pulls the human-meaningful part of a request body: the
// last user message of a chat transcript, or the prompt of a completion
// request. Multimodal content arrays contribute their text parts. Empty when
// the body holds none of those (the caller then reports the byte count).
func extractPromptPreview(body []byte) string {
	var m struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
		Prompt json.RawMessage `json:"prompt"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	// A tool-continuation request ends with a tool result, not a new user
	// message. Show that instead of replaying the previous user prompt, which
	// makes an automatic follow-up look like a duplicate request.
	if len(m.Messages) > 0 {
		last := m.Messages[len(m.Messages)-1]
		if last.Role == "tool" || last.Role == "function" {
			text := contentText(last.Content)
			if text == "" {
				return "[tool result]"
			}
			return "[tool result] " + text
		}
	}
	for i := len(m.Messages) - 1; i >= 0; i-- {
		if m.Messages[i].Role == "user" {
			if text := contentText(m.Messages[i].Content); text != "" {
				return text
			}
		}
	}
	return contentText(m.Prompt)
}

// contentText renders a chat content field: a bare string, or an array of
// parts whose text entries are concatenated.
func contentText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var texts []string
	for _, p := range parts {
		if p.Type == "text" {
			if txt := strings.TrimSpace(p.Text); txt != "" {
				texts = append(texts, txt)
			}
		}
	}
	return strings.Join(texts, " ")
}

// responseMeter turns a proxied response body into a running response-text
// count. The local rewrite prelude is a reasoning_content delta (carrying a
// zkapi_rewrite or lunarproxy_rewrite marker) and arrives before any target
// response exists, so it must not start "Received response".
// Target-model reasoning and tool-call text are real server output and count
// toward the total.
type responseMeter struct {
	sink    *stageSink
	onStart func()

	modeSet      bool
	sse          bool
	buf          []byte // SSE event bytes, or the non-SSE JSON body
	chars        int
	started      bool
	lastReported int
}

func (m *responseMeter) line() string {
	return fmt.Sprintf("Received response: [%d chars]", m.chars)
}

// report publishes the current count, starting the stage on the first real
// response activity.
func (m *responseMeter) report() {
	if m.started && m.chars == m.lastReported {
		return
	}
	if !m.started {
		m.started = true
		if m.onStart != nil {
			m.onStart()
		}
	}
	m.lastReported = m.chars
	m.sink.Live(m.line())
}

// looksLikeSSE recognizes an event stream from its first bytes, for the
// case where a proxy or 1xx response hid the Content-Type from the writer.
func looksLikeSSE(buf []byte) bool {
	trimmed := bytes.TrimLeft(buf, " \t\r\n")
	if len(trimmed) == 0 {
		return false
	}
	for _, prefix := range []string{"data:", "event:", "id:", ":"} {
		p := []byte(prefix)
		if bytes.HasPrefix(trimmed, p) || bytes.HasPrefix(p, trimmed) {
			return true
		}
	}
	return false
}

// Observe accounts for forwarded response bytes. It is called after the
// bytes have been written to the client, so reporting can never delay or
// buffer the response.
func (m *responseMeter) Observe(p []byte, sse bool) {
	if len(p) == 0 {
		return
	}
	if !m.modeSet {
		m.modeSet, m.sse = true, sse
	}
	if !m.sse {
		m.buf = append(m.buf, p...)
		if !looksLikeSSE(m.buf) {
			m.observeJSON()
			return
		}
		m.sse = true
	} else {
		m.buf = append(m.buf, p...)
	}
	dirty := false
	for {
		raw, rest, ok := nextSSEEvent(m.buf)
		if !ok {
			break
		}
		m.buf = rest
		if m.consumeSSEEvent(raw) {
			dirty = true
		}
	}
	if len(m.buf) > 8<<20 {
		// A malformed event larger than any legitimate response: stop
		// parsing rather than growing without bound.
		m.buf = nil
	}
	if dirty {
		m.report()
	}
}

// Finish flushes any final accounting and closes the in-place line.
func (m *responseMeter) Finish() {
	if !m.modeSet {
		return
	}
	if m.sse {
		dirty := false
		if len(bytes.TrimSpace(m.buf)) > 0 {
			dirty = m.consumeSSEEvent(m.buf)
			m.buf = nil
		}
		if dirty {
			m.report()
		}
	} else if len(m.buf) > 0 {
		m.observeJSON()
	}
	if m.started {
		m.sink.Done(m.line())
	}
}

// nextSSEEvent splits one event from buf at a blank line. It accepts LF and
// CRLF line endings and returns the event without its terminating blank line.
func nextSSEEvent(buf []byte) (raw, rest []byte, ok bool) {
	lineStart := 0
	for i := 0; i < len(buf); i++ {
		if buf[i] != '\n' {
			continue
		}
		line := bytes.TrimSuffix(buf[lineStart:i], []byte("\r"))
		if len(line) == 0 {
			return buf[:lineStart], buf[i+1:], true
		}
		lineStart = i + 1
	}
	return nil, buf, false
}

// consumeSSEEvent parses one event and adds its target-model response text
// to the count. Returns whether anything counted as response activity.
func (m *responseMeter) consumeSSEEvent(raw []byte) bool {
	data := sseEventData(raw)
	if data == "" || data == "[DONE]" {
		return false
	}
	chars, activity := responseJSONText([]byte(data))
	if !activity {
		return false
	}
	m.chars += chars
	return true
}

// sseEventData joins an event's data lines per the SSE format, ignoring
// comments (including lunarproxy's own keep-alive) and non-data fields.
func sseEventData(raw []byte) string {
	var data []string
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line == "" || strings.HasPrefix(line, ":") {
			continue
		}
		if value, ok := strings.CutPrefix(line, "data:"); ok {
			data = append(data, strings.TrimPrefix(value, " "))
		}
	}
	return strings.Join(data, "\n")
}

// observeJSON handles a non-streaming response. Most arrive in one write and
// are counted immediately; a split body is counted once it becomes valid.
func (m *responseMeter) observeJSON() {
	if chars, activity := responseJSONText(m.buf); activity {
		m.chars = chars
		m.report()
		return
	}
	// The body is real server output even before it parses (or if it is an
	// error object): report that the response started, with the count so far.
	if !m.started {
		m.report()
	}
}

// responseText extracts text from a string-or-parts content field without
// trimming it, so the character count matches what the client renders.
func responseText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	var b strings.Builder
	for _, p := range parts {
		switch p.Type {
		case "text", "output_text", "input_text":
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// toolCallText counts the function name and argument fragment of a streamed
// tool call. Tool calls are part of the response too; without this a
// tool-only turn would look like a zero-length answer.
func toolCallText(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var call struct {
		Function struct {
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(raw, &call) != nil {
		return 0, true
	}
	return utf8.RuneCountInString(call.Function.Name) + utf8.RuneCountInString(call.Function.Arguments), true
}

func functionCallText(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 {
		return 0, false
	}
	var call struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	}
	if json.Unmarshal(raw, &call) != nil {
		return 0, true
	}
	return utf8.RuneCountInString(call.Name) + utf8.RuneCountInString(call.Arguments), true
}

// isRewriteNotice recognizes the local rewrite prelude even when its
// zkapi_rewrite/lunarproxy_rewrite marker is absent. It is not target-model
// output.
func isRewriteNotice(text string) bool {
	return strings.Contains(text, "[zkapi prompt rewrite") ||
		strings.Contains(text, "[lunarproxy prompt rewrite") ||
		strings.Contains(text, "NOT target-model thinking")
}

// responseJSONText extracts response text from a chat/completions payload:
// answer content, target-model reasoning, and tool-call names/arguments.
// Streaming deltas, non-streaming messages and legacy completion text are
// supported. The local rewrite prelude is metadata, not response output,
// so its reasoning is excluded.
func responseJSONText(raw []byte) (chars int, activity bool) {
	var payload struct {
		Choices []struct {
			Delta struct {
				Content          json.RawMessage   `json:"content"`
				ReasoningContent json.RawMessage   `json:"reasoning_content"`
				ToolCalls        []json.RawMessage `json:"tool_calls"`
				FunctionCall     json.RawMessage   `json:"function_call"`
			} `json:"delta"`
			Message struct {
				Content          json.RawMessage   `json:"content"`
				ReasoningContent json.RawMessage   `json:"reasoning_content"`
				ToolCalls        []json.RawMessage `json:"tool_calls"`
				FunctionCall     json.RawMessage   `json:"function_call"`
			} `json:"message"`
			Text string `json:"text"`
		} `json:"choices"`
		Error        json.RawMessage `json:"error"`
		ZkapiRewrite json.RawMessage `json:"zkapi_rewrite"`
		LunarRewrite json.RawMessage `json:"lunarproxy_rewrite"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return 0, false
	}
	prelude := (len(payload.ZkapiRewrite) > 0 && string(payload.ZkapiRewrite) != "null") ||
		(len(payload.LunarRewrite) > 0 && string(payload.LunarRewrite) != "null")
	for _, choice := range payload.Choices {
		text := responseText(choice.Delta.Content)
		if text == "" {
			text = responseText(choice.Message.Content)
		}
		if text == "" {
			text = choice.Text
		}
		if text != "" {
			chars += utf8.RuneCountInString(text)
			activity = true
		}
		if !prelude {
			reasoning := responseText(choice.Delta.ReasoningContent)
			if reasoning == "" {
				reasoning = responseText(choice.Message.ReasoningContent)
			}
			if reasoning != "" && !isRewriteNotice(reasoning) {
				chars += utf8.RuneCountInString(reasoning)
				activity = true
			}
		}
		calls := choice.Delta.ToolCalls
		if len(calls) == 0 {
			calls = choice.Message.ToolCalls
		}
		for _, call := range calls {
			n, active := toolCallText(call)
			chars += n
			activity = activity || active
		}
		if n, active := functionCallText(choice.Delta.FunctionCall); active {
			chars += n
			activity = true
		}
		if n, active := functionCallText(choice.Message.FunctionCall); active {
			chars += n
			activity = true
		}
	}
	if msg := errorMessage(payload.Error); msg != "" {
		chars += utf8.RuneCountInString(msg)
		activity = true
	}
	return chars, activity
}

func errorMessage(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var obj struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		return obj.Message
	}
	return ""
}

var errRewriteTooLarge = errors.New("request body too large to rewrite")

func rewriteErrorSummary(err error) string {
	if errors.Is(err, rewriter.ErrFailed) {
		return rewriter.ErrFailed.Error()
	}
	if errors.Is(err, errRewriteTooLarge) {
		return "request body is too large"
	}
	return "rewriter call failed"
}

// requestLifecycle reports the main stages of each POST under /v1: receipt
// with a preview and the destination (rewrite or remote model), "Still
// waiting..." ticks until the real response starts, and a live
// "Received response: [N chars]" counter. The rewrite prelude is not the
// response, so it never starts the counter. GETs (the cached /v1/models
// included) are not reported here.
func requestLifecycle(next http.Handler, rw requestRewriter, sink *stageSink, background ...*modelCache) http.Handler {
	var models *modelCache
	if len(background) > 0 {
		models = background[0]
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Local test/control headers: skip rewriting entirely, choose a
		// strategy for this request, or return the rewritten request without
		// calling the target. They are stripped before proxying.
		hasRewriter := rw != nil && r.Header.Get("X-Lunarproxy-No-Rewrite") != "1"
		// The rewriter only understands chat-completions messages. Any other
		// request with a body (Responses API input, legacy completions
		// prompt, delegation task, ...) would reach the upstream with the
		// user's original wording and system prompt, so refuse it instead.
		if hasRewriter && !rewritableRequest(r) {
			sink.Line(fmt.Sprintf("Rewrite refused: %s %s cannot be rewritten; it was not sent", r.Method, r.URL.Path))
			writeRewriteRefused(w, "rewrite_unsupported_endpoint",
				"The prompt rewriter only supports POST /v1/chat/completions. "+
					r.Method+" "+r.URL.Path+" was not sent, because it would bypass the rewriter.")
			return
		}
		if r.Method != http.MethodPost {
			next.ServeHTTP(w, r)
			return
		}
		atomic.AddInt32(&activePosts, 1)
		defer atomic.AddInt32(&activePosts, -1)
		if models != nil {
			models.cancelBackground()
		}
		if !hasRewriter && r.ContentLength > maxTeeBody {
			next.ServeHTTP(w, r)
			return
		}
		var body []byte
		var err error
		if hasRewriter {
			body, err = io.ReadAll(io.LimitReader(r.Body, maxTeeBody+1))
			if err == nil && len(body) > maxTeeBody {
				err = errRewriteTooLarge
			}
		} else {
			body, err = io.ReadAll(r.Body)
		}
		_ = r.Body.Close()
		if err != nil {
			if hasRewriter {
				sink.Line("Rewrite failed: request body could not be read")
				writeRewriteError(w, err)
				return
			}
			next.ServeHTTP(w, r)
			return
		}
		rewrite := hasRewriter && hasMessages(body)
		// A body whose messages cannot be parsed (a compressed body, trailing
		// data, a prompt field instead of messages) would otherwise pass
		// through unrewritten. An empty body carries no text and passes.
		if hasRewriter && !rewrite && len(body) > 0 {
			sink.Line("Rewrite refused: the request has no readable messages; it was not sent")
			writeRewriteRefused(w, "rewrite_no_messages",
				"The prompt rewriter needs an uncompressed JSON body with a non-empty messages array. The request was not sent.")
			return
		}
		destination := "remote model"
		if rewrite {
			destination = "rewrite"
		}
		preview := "[" + strconv.Itoa(len(body)) + " bytes]"
		if text := extractPromptPreview(body); text != "" {
			preview = previewOf(text)
		}
		sink.Line(fmt.Sprintf("Request received: %q. Sending to %s", preview, destination))

		streaming := requestStream(body)
		var notice *rewriter.Notice
		if rewrite {
			ctx := r.Context()
			if strategy := r.Header.Get("X-Lunarproxy-Rewriter-Strategy"); strategy != "" {
				ctx = withRewriterStrategy(ctx, strategy)
			}
			rewritten, n, rerr := rw.Rewrite(ctx, body)
			if rerr != nil {
				sink.Line("Rewrite failed: " + rewriteErrorSummary(rerr))
				writeRewriteError(w, rerr)
				return
			}
			body = rewritten
			notice = n
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		if r.Header.Get("X-Lunarproxy-Rewrite-Only") == "1" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"rewritten": json.RawMessage(body),
				"notice":    notice,
			})
			return
		}
		r.Header.Del("X-Lunarproxy-No-Rewrite")
		r.Header.Del("X-Lunarproxy-Rewriter-Strategy")
		r.Header.Del("X-Lunarproxy-Rewrite-Only")

		start := time.Now()
		firstResp := make(chan struct{})
		done := make(chan struct{})
		defer close(done)
		tickerReady := make(chan struct{})
		go func() {
			ticker := time.NewTicker(stillWaitingAfter)
			close(tickerReady)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-firstResp:
					return
				case <-ticker.C:
					sink.Line(fmt.Sprintf("Still waiting... %ds", int(time.Since(start).Seconds())))
				}
			}
		}()
		<-tickerReady
		var firstOnce sync.Once
		meter := &responseMeter{sink: sink, onStart: func() {
			firstOnce.Do(func() { close(firstResp) })
		}}
		mode := "off"
		if rewrite {
			mode = rw.NoticeMode()
		}
		emitPrelude := rewrite && streaming && notice != nil && mode != "off"
		var lw *firstWriteWriter
		var guard *streamGuard
		var capture *captureWriter
		switch {
		case rewrite && !streaming && notice != nil && mode != "off":
			capture = newCaptureWriter()
			lw = &firstWriteWriter{ResponseWriter: capture, meter: meter}
		case emitPrelude:
			guard = newStreamGuard(w)
			lw = &firstWriteWriter{ResponseWriter: guard, meter: meter}
		default:
			lw = &firstWriteWriter{ResponseWriter: w, meter: meter}
		}

		// The reverse proxy aborts a failed response copy with
		// panic(http.ErrAbortHandler), which skips ordinary post-handler
		// cleanup. Stop and join the keep-alive watchdog from a defer so it
		// can never touch the ResponseWriter after net/http tears the
		// connection down (which panics in net/http's chunk writer).
		watchdogStop := make(chan struct{})
		var watchdogWG sync.WaitGroup
		watchdogWG.Add(1)
		go func() {
			defer watchdogWG.Done()
			lw.keepAliveWatchdog(watchdogStop)
		}()
		defer func() {
			lw.mu.Lock()
			lw.finished = true
			lw.mu.Unlock()
			close(watchdogStop)
			watchdogWG.Wait()
			meter.Finish()
		}()
		if emitPrelude {
			if err := writeRewritePrelude(lw, requestModel(body), mode, notice); err != nil {
				return
			}
		}
		next.ServeHTTP(lw, r)
		if guard != nil && guard.failed {
			guard.writeError(w)
		}
		if capture != nil {
			capture.finish(w, notice, mode)
		}
		if lw.isLocalError() {
			sink.Line("No response: the zkapi daemon is unavailable")
		} else if code, failed := lw.upstreamErrorStatus(); failed {
			sink.Line(fmt.Sprintf("No response: the zkapi daemon returned HTTP %d", code))
		}
	})
}

// firstWriteWriter forwards each write immediately and feeds the response
// meter afterwards; it also tracks the response's content type and last-write
// time so the keep-alive watchdog can inject an SSE comment when a stream
// goes silent. All writes and injections are serialized by mu.
type firstWriteWriter struct {
	http.ResponseWriter
	meter         *responseMeter
	mu            sync.Mutex
	headersSent   bool
	sse           bool
	last          time.Time
	finished      bool
	localError    bool // response generated by lunarproxy, not the daemon
	upstreamError bool // daemon/upstream returned a non-success status
	status        int
}

// MarkLocalError records that the body about to be written is lunarproxy's
// own upstream-error response. It must not be reported as a model response.
func (w *firstWriteWriter) MarkLocalError() {
	w.mu.Lock()
	w.localError = true
	w.mu.Unlock()
}

func (w *firstWriteWriter) isLocalError() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.localError
}

func (w *firstWriteWriter) upstreamErrorStatus() (int, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status, w.upstreamError
}

// mark records that the response has started and refreshes the idle
// timestamp. Callers hold mu. A 1xx response may precede the final headers,
// so the content type is re-checked on every call; sse only ever turns on.
func (w *firstWriteWriter) mark() {
	w.headersSent = true
	if strings.Contains(strings.ToLower(w.Header().Get("Content-Type")), "text/event-stream") {
		w.sse = true
	}
	w.last = time.Now()
}

func (w *firstWriteWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	// Forward first: the client must never wait on lifecycle accounting.
	n, err := w.ResponseWriter.Write(p)
	w.mark()
	sse := w.sse
	failed := w.localError || w.upstreamError
	w.mu.Unlock()
	if n > 0 && w.meter != nil && !failed {
		w.meter.Observe(p[:n], sse)
	}
	return n, err
}

func (w *firstWriteWriter) WriteHeader(code int) {
	w.mu.Lock()
	w.ResponseWriter.WriteHeader(code)
	if code >= 200 {
		w.status = code
		w.upstreamError = code >= 400
	}
	w.mark()
	w.mu.Unlock()
}

// Flush forwards to the underlying writer when it supports flushing. This
// must be an explicit method: embedding an http.ResponseWriter interface
// promotes only the interface's own methods, so the wrapper would not
// implement http.Flusher, the reverse proxy's ResponseController would not
// see a flusher, and every SSE stream would buffer until completion.
func (w *firstWriteWriter) Flush() {
	w.mu.Lock()
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
	w.mu.Unlock()
}

// keepAliveWatchdog injects SSE comment lines while the stream is quiet. It
// never touches the response meter: "Received response" stays the model's
// first real answer byte, not a heartbeat. Injection stops once the handler
// chain has returned.
func (w *firstWriteWriter) keepAliveWatchdog(done <-chan struct{}) {
	ticker := time.NewTicker(sseKeepAliveCheck)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			if !w.injectKeepAlive() {
				return
			}
		}
	}
}

// injectKeepAlive writes one comment when a stream has gone quiet. It reports
// false when the watchdog should stop. A dead response writer must never
// crash the proxy, so an unexpected panic ends injection instead.
func (w *firstWriteWriter) injectKeepAlive() (ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.finished || !w.headersSent || !w.sse || time.Since(w.last) < sseKeepAliveAfter {
		return true
	}
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	_, _ = w.ResponseWriter.Write([]byte(sseKeepAliveComment))
	if f, isFlusher := w.ResponseWriter.(http.Flusher); isFlusher {
		f.Flush()
	}
	w.last = time.Now()
	return true
}

// cachedRewrite is a successful rewriter response kept for replay. The
// daemon re-normalizes every user turn after a restart; replaying the exact
// earlier response keeps that backfill from changing the target transcript.
type cachedRewrite struct {
	status int
	header http.Header
	body   []byte
}

type rewriteCache struct {
	mu      sync.Mutex
	entries map[[32]byte]cachedRewrite
	order   [][32]byte
	bytes   int
}

const (
	maxRewriteCacheEntries = 512
	maxRewriteCacheBytes   = 32 << 20
)

func (c *rewriteCache) get(key [32]byte) (cachedRewrite, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry, ok
}

func (c *rewriteCache) put(key [32]byte, entry cachedRewrite) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries == nil {
		c.entries = make(map[[32]byte]cachedRewrite)
	}
	if _, exists := c.entries[key]; exists {
		return
	}
	c.entries[key] = entry
	c.order = append(c.order, key)
	c.bytes += len(entry.body)
	for len(c.order) > maxRewriteCacheEntries || (c.bytes > maxRewriteCacheBytes && len(c.order) > 1) {
		oldest := c.order[0]
		c.order = c.order[1:]
		if old, ok := c.entries[oldest]; ok {
			c.bytes -= len(old.body)
			delete(c.entries, oldest)
		}
	}
}

// rewriterProxy is lunarproxy's loopback forwarder to the real rewriter.
// The transcript calls it for each user turn that needs normalization; it
// makes the rewritten prompt observable for the stage report, forwards to
// the real endpoint, and caches identical requests so a daemon restart
// cannot re-paraphrase earlier turns differently.
type rewriterProxy struct {
	endpoint string // the real rewriter's chat-completions endpoint
	say      func(string)
	ln       net.Listener
	client   *http.Client
	cache    rewriteCache
	strategy string
}

// rewriterEndpoint resolves a configured rewriter URL to its chat-completions
// endpoint using the same rules the daemon's rewriter used: a URL already
// ending in /chat/completions is used as-is, a URL without a path gains /v1
// (http://host:8012 -> http://host:8012/v1/chat/completions), and a URL with
// any other path keeps it.
func rewriterEndpoint(rawURL string) string {
	endpoint := strings.TrimRight(rawURL, "/")
	if !strings.HasSuffix(endpoint, "/chat/completions") {
		u, _ := url.Parse(endpoint)
		if u.Path == "" {
			endpoint += "/v1"
		}
		endpoint += "/chat/completions"
	}
	return endpoint
}

// newRewriterProxy starts the forwarder on a free loopback port. The
// transcript calls /v1/chat/completions on it; the forwarder relays to the
// endpoint resolved from the configured URL.
func newRewriterProxy(rawURL string, say func(string), strategy ...string) (*rewriterProxy, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	selected := strategySimple
	if len(strategy) > 0 && strategy[0] != "" {
		selected = strategy[0]
	}
	rp := &rewriterProxy{endpoint: rewriterEndpoint(rawURL), say: say, ln: ln, client: directRewriterClient(), strategy: selected}
	go func() { _ = http.Serve(ln, rp) }()
	return rp, nil
}

// directRewriterClient is direct, cookie-free, environment-proxy-free, with
// no redirects and bounded timeouts. It must not honour HTTP_PROXY/ALL_PROXY:
// the rewriter is a local service and a proxy would break loopback access.
func directRewriterClient() *http.Client {
	tr := &http.Transport{
		Proxy:               nil,
		DialContext:         (&net.Dialer{Timeout: 10 * time.Second}).DialContext,
		TLSClientConfig:     &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
		// A local rewriter model may need to load before its first token;
		// 90s turns a cold model load into a failed chat.
		ResponseHeaderTimeout:  5 * time.Minute,
		DisableKeepAlives:      true,
		MaxResponseHeaderBytes: 64 << 10,
	}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

// forwardSkipHeaders are response headers the forwarder must not copy:
// hop-by-hop headers plus the framing headers Go's server manages itself.
// Copying upstream Transfer-Encoding or Content-Length (or a gzip
// Content-Encoding whose body the transport already decoded) can corrupt the
// response the daemon then has to parse.
var forwardSkipHeaders = map[string]bool{
	"Connection":          true,
	"Keep-Alive":          true,
	"Proxy-Authenticate":  true,
	"Proxy-Authorization": true,
	"Te":                  true,
	"Trailer":             true,
	"Transfer-Encoding":   true,
	"Upgrade":             true,
	"Content-Length":      true,
}

// Addr is the loopback address the transcript calls for rewrites.
func (rp *rewriterProxy) Addr() string { return rp.ln.Addr().String() }

// Close stops the forwarder listener.
func (rp *rewriterProxy) Close() { _ = rp.ln.Close() }

func (rp *rewriterProxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, 32<<20))
	if err != nil {
		http.Error(w, "rewriter proxy: read body: "+err.Error(), http.StatusBadGateway)
		return
	}
	key := rp.cacheKey(body)
	if cached, ok := rp.cache.get(key); ok {
		rp.writeResponse(w, cached.status, cached.header, cached.body)
		rp.logRewrite(cached.status, cached.body, true)
		return
	}
	if rp.strategy != strategySimple {
		model, texts, err := extractRequestTexts(body)
		if err != nil {
			rp.say("Rewrite call failed: " + err.Error())
			http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
			return
		}
		apiKey := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		rewritten, err := rp.rewriteTexts(r.Context(), texts, rp.strategy, model, apiKey, "")
		if err != nil {
			rp.say("Rewrite call failed: " + err.Error())
			http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
			return
		}
		respBody := buildRewriterResponse(rewritten)
		header := make(http.Header)
		header.Set("Content-Type", "application/json")
		rp.cache.put(key, cachedRewrite{status: http.StatusOK, header: header.Clone(), body: append([]byte(nil), respBody...)})
		rp.logRewrite(http.StatusOK, respBody, false)
		rp.writeResponse(w, http.StatusOK, header, respBody)
		return
	}
	rewriteCalls.Add(1)
	up, err := http.NewRequestWithContext(r.Context(), r.Method, rp.endpoint, bytes.NewReader(body))
	if err != nil {
		http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	up.Header.Set("Content-Type", r.Header.Get("Content-Type"))
	if auth := r.Header.Get("Authorization"); auth != "" {
		up.Header.Set("Authorization", auth)
	}
	resp, err := rp.client.Do(up)
	if err != nil {
		rp.say(fmt.Sprintf("Rewrite call failed: %v", err))
		http.Error(w, "rewriter proxy: "+err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	respBody, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		rp.say(fmt.Sprintf("Rewrite call failed while reading: %v", err))
		http.Error(w, "rewriter proxy: read response: "+err.Error(), http.StatusBadGateway)
		return
	}
	if resp.StatusCode/100 == 2 {
		if !validRewriterResponse(respBody) {
			rp.say("Rewrite call failed: invalid response")
			rp.writeResponse(w, resp.StatusCode, resp.Header, respBody)
			return
		}
		rp.cache.put(key, cachedRewrite{status: resp.StatusCode, header: resp.Header.Clone(), body: append([]byte(nil), respBody...)})
	}
	rp.logRewrite(resp.StatusCode, respBody, false)
	rp.writeResponse(w, resp.StatusCode, resp.Header, respBody)
}

func (rp *rewriterProxy) cacheKey(body []byte) [32]byte {
	h := sha256.New()
	_, _ = io.WriteString(h, rp.endpoint)
	_, _ = h.Write([]byte{0})
	_, _ = h.Write(body)
	var key [32]byte
	copy(key[:], h.Sum(nil))
	return key
}

// validRewriterResponse reports whether body satisfies the rewriter
// contract. Only these responses are safe to cache and replay.
func validRewriterResponse(body []byte) bool {
	var result struct {
		Choices []struct {
			FinishReason string `json:"finish_reason"`
			Message      struct {
				Content   string          `json:"content"`
				ToolCalls json.RawMessage `json:"tool_calls"`
				Refusal   string          `json:"refusal"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &result) != nil || len(result.Choices) != 1 {
		return false
	}
	choice := result.Choices[0]
	if choice.FinishReason != "stop" || choice.Message.Refusal != "" ||
		(len(choice.Message.ToolCalls) != 0 && string(choice.Message.ToolCalls) != "null" && string(choice.Message.ToolCalls) != "[]") {
		return false
	}
	var output struct {
		Texts []string `json:"texts"`
	}
	decoder := json.NewDecoder(strings.NewReader(choice.Message.Content))
	decoder.DisallowUnknownFields()
	if decoder.Decode(&output) != nil || decoder.Decode(new(any)) != io.EOF || len(output.Texts) == 0 {
		return false
	}
	return true
}

func (rp *rewriterProxy) logRewrite(status int, body []byte, cached bool) {
	switch {
	case status/100 != 2:
		rp.say(fmt.Sprintf("Rewrite call failed: HTTP %d", status))
	default:
		prefix := "Rewrote"
		if cached {
			prefix = "Rewrote (cached)"
		}
		if content := chatChoiceContent(body); content != "" {
			rp.say(fmt.Sprintf("%s: %q. Sending to remote model", prefix, previewOf(rewriterContentPreview(content))))
		} else {
			rp.say(prefix + ": [response carried no content]. Sending to remote model")
		}
	}
}

func (rp *rewriterProxy) writeResponse(w http.ResponseWriter, status int, header http.Header, body []byte) {
	for k, vs := range header {
		if forwardSkipHeaders[k] {
			continue
		}
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// rewriterContentPreview unwraps the rewriter's response contract — a JSON
// {"texts":[...]} envelope inside the message content — so the stage line
// shows the rewritten prompt rather than the envelope.
func rewriterContentPreview(content string) string {
	var t struct {
		Texts []string `json:"texts"`
	}
	if json.Unmarshal([]byte(content), &t) == nil && len(t.Texts) > 0 {
		return strings.Join(t.Texts, " ")
	}
	return content
}

// chatChoiceContent extracts the first choice's message content from a chat
// completions response — the rewritten prompt the rewriter produced.
func chatChoiceContent(body []byte) string {
	var c struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &c) != nil || len(c.Choices) == 0 {
		return ""
	}
	return c.Choices[0].Message.Content
}

// ensure rewriterProxy is an http.Handler.
var _ http.Handler = (*rewriterProxy)(nil)
