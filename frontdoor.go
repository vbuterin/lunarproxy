package main

// Who may knock on lunarproxy's own API.
//
// The API key is optional, and the setup wizard does not ask for one. Without
// it, anything that can reach the listener can use the API — and a web page
// in the user's browser can reach 127.0.0.1:
//
//   - a cross-site "simple" POST (Content-Type: text/plain) needs no CORS
//     preflight. The page cannot read the reply, but the request is served.
//   - with DNS rebinding the page's own hostname resolves to 127.0.0.1, its
//     requests are same-origin, and it reads the replies too.
//
// In zkapi mode the daemon stops both: it refuses any request that carries an
// Origin header (browsers send one with every POST), and lunarproxy forwards
// that header to it. In direct mode there is no daemon. When lunarproxy holds
// the endpoint's key (--direct-api-key) and its own API has none, nothing
// stood between such a page and that key: lunarproxy attached it and
// forwarded the request. So in exactly that configuration the daemon's policy
// is applied here, at the front door.

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// spendsForCaller reports whether lunarproxy pays for requests it cannot
// attribute, with nothing else to stop a web page: no API key guards its own
// API, the backend is a direct endpoint (no daemon to refuse browser
// requests), and the endpoint's key is lunarproxy's rather than the caller's.
func spendsForCaller(backend apiBackend, apiKey string) bool {
	return apiKey == "" && backend.direct && backend.upstreamKey != ""
}

// browserGuard refuses requests that come from a web page. Browsers attach
// Origin to every request that is not a GET or HEAD, same-origin ones
// included, so no page can POST without it; command-line and SDK clients
// never send it. Sec-Fetch-Site catches the cross-site GETs that carry no
// Origin. The Host check covers what is left, a rebound page's same-origin
// GET: a DNS name other than localhost is refused, and an IP literal cannot
// be rebound.
func browserGuard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
			localError(w, http.StatusForbidden, "browser_origin_denied",
				"Requests from web pages are refused: lunarproxy would pay for them. "+
					"Connect from a server-side client, or set a key with lunarproxy config --api-key.")
			return
		}
		if !localHostHeader(r.Host) {
			localError(w, http.StatusForbidden, "local_connection_required",
				"Connect to this API through localhost or an IP address, or set a key with lunarproxy config --api-key.")
			return
		}
		next.ServeHTTP(w, r)
	})
}

// localHostHeader reports whether a Host header names localhost or an IP
// literal, with or without a port.
func localHostHeader(hostport string) bool {
	host := hostport
	if h, _, err := net.SplitHostPort(hostport); err == nil {
		host = h
	}
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if strings.EqualFold(host, "localhost") {
		return true
	}
	_, err := netip.ParseAddr(host)
	return err == nil
}
