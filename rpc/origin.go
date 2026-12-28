package rpc

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// IsLoopbackOrigin reports whether an HTTP Origin header names a page served
// from this machine: an http or https origin whose host is localhost or a
// loopback IP address, on any port. The opaque origin "null" is never accepted
// since sandboxed pages from any site send it.
func IsLoopbackOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	// Origin headers should always include a scheme and never userinfo. This check
	// is a bit paranoid to catch maliciously constructed requests.
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func allowAnyOrigin(string) bool {
	return true
}

// grpcWebOriginAllowed reports whether a gRPC-Web request may proceed. Only browsers send
// an Origin header, so requests without one are not subject to the origin check. Callers
// must reject the request themselves: the gRPC-Web wrapper's CORS layer only withholds
// response headers for a disallowed origin and still runs the handler.
func (ss *simpleServer) grpcWebOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || ss.grpcWebOriginFunc(origin)
}
