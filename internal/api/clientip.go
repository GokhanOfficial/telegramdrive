package api

import (
	"net"
	"net/http"
	"net/netip"
	"strings"
)

// clientIP is the address of the client behind the reverse proxy.
//
// The service sits behind Traefik, so RemoteAddr is Traefik's container
// address for every visitor: keying on it shared one 12-attempt window across
// the whole site, letting a single person lock everyone out. Traefik writes
// X-Real-IP itself (the socket address of a direct client, CF-Connecting-IP
// for a Cloudflare peer) and overwrites any value a client sent, so it is
// trusted, but only when the TCP peer is on a private network, i.e. is our
// proxy. X-Forwarded-For is never read: its first entry is client-written.
func clientIP(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		peer = r.RemoteAddr
	}
	ip := net.ParseIP(peer)
	if ip == nil || !(ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || inCGNAT(ip)) {
		return peer
	}
	if real := net.ParseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); real != nil {
		return real.String()
	}
	return ip.String()
}

// clientNetwork is what the password limiter keys on: the address for IPv4 and
// the /64 for IPv6, the smallest network a single subscriber is given. One
// customer could otherwise use a new address for every attempt.
func clientNetwork(r *http.Request) string {
	client := clientIP(r)
	addr, err := netip.ParseAddr(client)
	if err != nil {
		return client
	}
	if addr = addr.Unmap().WithZone(""); addr.Is4() {
		return addr.String()
	}
	network, _ := addr.Prefix(64)
	return network.String()
}

var cgnat = &net.IPNet{IP: net.IPv4(100, 64, 0, 0), Mask: net.CIDRMask(10, 32)}

func inCGNAT(ip net.IP) bool { return cgnat.Contains(ip) }
