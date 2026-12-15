package main

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// A malformed Authorization header must be answered with a 401, never with a
// handler panic: net/http recovers the panic by dropping the connection, so
// the client sees an empty reply instead of an authentication error.
func TestWithAuthRejectsMalformedHeaders(t *testing.T) {
	served := 0
	handler := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		served++
		w.WriteHeader(http.StatusNoContent)
	}), "front-door-key")

	for _, tc := range []struct {
		name   string
		header string
		want   int
	}{
		{"valid key", "Bearer front-door-key", http.StatusNoContent},
		{"wrong key", "Bearer wrong", http.StatusUnauthorized},
		{"key is a prefix of the header", "Bearer front-door-key-and-more", http.StatusUnauthorized},
		{"header is a prefix of the key", "Bearer front", http.StatusUnauthorized},
		{"missing header", "", http.StatusUnauthorized},
		{"shorter than the scheme", "abc", http.StatusUnauthorized},
		{"scheme only", "Bearer", http.StatusUnauthorized},
		{"scheme and space only", "Bearer ", http.StatusUnauthorized},
		{"another scheme", "Basic front-door-key", http.StatusUnauthorized},
		{"lower-case scheme", "bearer front-door-key", http.StatusUnauthorized},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req) // a panic here fails the test
			if rec.Code != tc.want {
				t.Fatalf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
	if served != 1 {
		t.Fatalf("handler ran %d times, want exactly once (the valid key)", served)
	}
}

func TestWithAuthDisabledWithoutKey(t *testing.T) {
	handler := withAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), "")
	for _, header := range []string{"", "abc", "Bearer anything"} {
		req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("header %q: status = %d, want %d", header, rec.Code, http.StatusNoContent)
		}
	}
}
