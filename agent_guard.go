package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Deliberately narrow indicators. Keep the original bytes and tool-call
// relationships intact: decline the request instead of editing its history.
var (
	agentHome  = regexp.MustCompile(`(?i)(?:^|[^a-z0-9_./\\-])(?:[a-z]:)?[/\\]+(?:users|home)[/\\]+[^/\\[:space:]]`)
	agentEmail = regexp.MustCompile(`[a-zA-Z0-9._%+~-]+@[a-zA-Z0-9-]+(?:\.[a-zA-Z0-9-]+)+`)
)

func guardError(w http.ResponseWriter, status int) {
	message := "Agent guard requires an uncompressed JSON object up to 8 MiB."
	if status == http.StatusForbidden {
		message = "Agent guard found a possible home path or email address. Remove it from the request history and retry."
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{
		"type": "lunarproxy_agent_guard", "message": message,
	}})
}

// Scan every JSON string, including keys and duplicate fields. Scanning
// decoded tokens handles escapes and covers arbitrary tool result shapes
// without a role allowlist or a second in-memory representation of the tree.
func guardBody(w http.ResponseWriter, body []byte, readErr error) bool {
	if len(body) > maxTeeBody {
		guardError(w, http.StatusRequestEntityTooLarge)
		return false
	}
	body = bytes.Trim(body, " \r\n\t")
	if readErr != nil || len(body) == 0 || body[0] != '{' || !utf8.Valid(body) || !json.Valid(body) {
		guardError(w, http.StatusBadRequest)
		return false
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return true
		}
		if err != nil {
			guardError(w, http.StatusBadRequest)
			return false
		}
		s, ok := tok.(string)
		if ok && ((strings.ContainsAny(s, "/\\") && agentHome.MatchString(s)) ||
			(strings.Contains(s, "@") && agentEmail.MatchString(s))) {
			guardError(w, http.StatusForbidden)
			return false
		}
	}
}
