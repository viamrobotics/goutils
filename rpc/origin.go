package rpc

import (
	"net"
	"net/http"
	"net/url"
	"strings"
)

// IsLoopbackOrigin reports whether origin, the value of an HTTP Origin header, names a page
// served from this machine: an http or https origin whose host is localhost or a loopback
// IP address, on any port. The opaque origin "null" is never accepted since sandboxed pages
// from any site send it.
func IsLoopbackOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil {
		return false
	}
	if (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.User != nil {
		return false
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func allowAnyOrigin(string) bool {
	return true
}

// grpcWebOriginAllowed reports whether a gRPC-Web request may proceed. Only browsers send
// an Origin header, so requests without one are not subject to the origin check.
//
// The CORS layer inside the gRPC-Web wrapper is not enough on its own: for a disallowed
// origin it only withholds the response headers and still invokes the handler.
func (ss *simpleServer) grpcWebOriginAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	return origin == "" || ss.grpcWebOriginFunc(origin)
}
