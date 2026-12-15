package main

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

// keyedUpstream lists models the way a hosted endpoint does: only for a
// caller that presents a key, and with a catalog that depends on the key.
func keyedUpstream(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		key, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || key == "" {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"error":{"message":"missing API key"}}`)
			return
		}
		_, _ = io.WriteString(w, `{"object":"list","data":[{"id":"models-of-`+key+`"}]}`)
	}))
	t.Cleanup(srv.Close)
	return srv, &hits
}

func listModels(handler http.Handler, key string) (int, string) {
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Host = "127.0.0.1:8790"
	if key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// Without --direct-api-key the caller's own Authorization is the upstream
// credential. The model cache has no credential of its own: its fetch went out
// with no key, so against an endpoint that requires one, listing models
// failed for every caller, including those presenting a valid key.
func TestModelsUseTheCallersKeyInPassThroughMode(t *testing.T) {
	upstream, hits := keyedUpstream(t)
	handler := apiFor(t, upstream, true, "", "")

	if code, body := listModels(handler, "sk-alice"); code != http.StatusOK || !strings.Contains(body, "models-of-sk-alice") {
		t.Fatalf("first caller: status %d, body %s", code, body)
	}
	if code, body := listModels(handler, "sk-bob"); code != http.StatusOK || !strings.Contains(body, "models-of-sk-bob") {
		t.Fatalf("second caller got another caller's list: status %d, body %s", code, body)
	}
	if code, body := listModels(handler, ""); code != http.StatusUnauthorized || !strings.Contains(body, "missing API key") {
		t.Fatalf("keyless caller: status %d, body %s; want the endpoint's own 401", code, body)
	}
	if n := hits.Load(); n != 3 {
		t.Errorf("upstream saw %d requests, want 3 (nothing cached across callers)", n)
	}
}

// With a configured key the list is lunarproxy's own to cache.
func TestModelsStayCachedWithAConfiguredKey(t *testing.T) {
	upstream, hits := keyedUpstream(t)
	handler := apiFor(t, upstream, true, "sk-configured", "")

	for i := 0; i < 3; i++ {
		if code, body := listModels(handler, "sk-ignored"); code != http.StatusOK || !strings.Contains(body, "models-of-sk-configured") {
			t.Fatalf("call %d: status %d, body %s", i, code, body)
		}
	}
	if n := hits.Load(); n != 1 {
		t.Errorf("upstream saw %d requests, want 1 (served from cache after the first)", n)
	}
}
