package main

// The boundary a direct API endpoint sees.
//
// In zkapi mode the daemon is the boundary: it forwards an allow-list of
// inference fields and builds its own request headers, so nothing else about
// the client crosses ("user, metadata, safety_identifier, prompt_cache_key,
// store, and extra transport headers do not", in the daemon's words).
//
// Direct mode has no daemon in the path. lunarproxy is the last hop before
// the remote endpoint, so it applies the same rule here: a transport that
// hides the client's address is of little use if every request still carries
// the SDK's name and version, the operating system and CPU architecture, an
// organization ID, cookies, a session ID, or a per-user tag in the body.

import (
	"bytes"
	"encoding/json"
	"io"
	"mime"
	"net/http"
	"strings"
)

const (
	// directUserAgent replaces the client's User-Agent. It is deliberately
	// versionless: every lunarproxy looks the same to the endpoint.
	directUserAgent = "lunarproxy"
	// directAccept is the Accept header the zkapi daemon sends upstream.
	directAccept = "application/json, text/event-stream"
	// maxScrubBody bounds the request body buffered to remove identity
	// fields. Larger non-upload bodies are refused rather than forwarded
	// unchecked.
	maxScrubBody = 64 << 20
)

// identityFields are top-level request fields that describe the caller rather
// than the inference: an end-user tag, free-form caller metadata, and stable
// per-user or per-conversation keys. They are removed from direct requests.
//
// "store" is deliberately not listed, although the daemon drops it. It is a
// retention directive, not an identifier, and on the Responses API its default
// is true: removing a client's "store": false would turn retention on.
var identityFields = []string{"user", "metadata", "safety_identifier", "prompt_cache_key"}

// directRequestHeader builds the header set a direct endpoint receives from
// an allow-list. Everything not named here stays behind: User-Agent,
// X-Stainless-*, OpenAI-Organization, cookies, Accept-Language, tracing and
// session headers, and whatever the next SDK release adds.
//
// Authorization is the client's own key; the caller replaces it when a
// direct API key is configured.
func directRequestHeader(in http.Header) http.Header {
	out := make(http.Header, 4)
	if value := in.Get("Content-Type"); value != "" {
		out.Set("Content-Type", value)
	}
	if value := in.Get("Authorization"); value != "" {
		out.Set("Authorization", value)
	}
	out.Set("Accept", directAccept)
	out.Set("User-Agent", directUserAgent)
	return out
}

// stripIdentityFields removes identityFields from a JSON object body and
// re-encodes it with sorted keys and no insignificant whitespace, so the
// client's JSON serializer leaves no trace either. A body that is not a JSON
// object is returned unchanged for the endpoint to reject.
func stripIdentityFields(body []byte) []byte {
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) != nil || object == nil {
		return body
	}
	for _, field := range identityFields {
		delete(object, field)
	}
	clean, err := json.Marshal(object)
	if err != nil {
		return body
	}
	return clean
}

// scrubDirectBody applies stripIdentityFields to request bodies on their way
// to a direct endpoint. Multipart uploads stream through untouched.
func scrubDirectBody(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Body == nil || r.Body == http.NoBody || r.ContentLength == 0 {
			next.ServeHTTP(w, r)
			return
		}
		if media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type")); err == nil && strings.HasPrefix(media, "multipart/") {
			next.ServeHTTP(w, r)
			return
		}
		body, err := io.ReadAll(io.LimitReader(r.Body, maxScrubBody+1))
		_ = r.Body.Close()
		if err != nil {
			localError(w, http.StatusBadRequest, "invalid_body", "The request body could not be read.")
			return
		}
		if len(body) > maxScrubBody {
			localError(w, http.StatusRequestEntityTooLarge, "invalid_body",
				"The request body is too large to check before it leaves lunarproxy (64 MiB maximum).")
			return
		}
		body = stripIdentityFields(body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		r.ContentLength = int64(len(body))
		next.ServeHTTP(w, r)
	})
}

// localError writes an OpenAI-shaped error that lunarproxy itself produced,
// and tells the lifecycle wrapper so: it is never counted as model output.
func localError(w http.ResponseWriter, status int, kind, message string) {
	if marker, ok := w.(interface{ MarkLocalError() }); ok {
		marker.MarkLocalError()
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]string{"message": message, "type": kind, "code": kind},
	})
}
