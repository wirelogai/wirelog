package middleware

import (
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
)

type clientInfo struct {
	ip       string
	https    bool
	viaProxy bool
}

type clientKey struct{}

// Clients works out who is calling. Forwarding headers count only when the direct
// peer is a trusted proxy; anyone else could forge them.
type Clients struct {
	untrusted atomic.Pointer[string]
	trusted   []*net.IPNet
	// privatePeers trusts whoever connects from a private address, but not the
	// private addresses in the header: a visitor can arrive at the proxy through
	// Docker's gateway, and would then choose the address before it.
	privatePeers bool
}

// NewClients trusts the forwarding headers of these peers, and with privatePeers
// those of every direct peer on a private network.
func NewClients(trustedProxies []*net.IPNet, privatePeers bool) *Clients {
	return &Clients{trusted: trustedProxies, privatePeers: privatePeers}
}

// Resolve is the middleware that ClientIP and the other functions here rely on.
func (c *Clients) Resolve(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		info := c.resolve(r)
		if !info.viaProxy && r.Header.Get("X-Forwarded-For") != "" {
			c.noteUntrusted(info.ip)
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), clientKey{}, info)))
	})
}

// UntrustedProxy returns the first peer that looked like a reverse proxy nobody
// told us to trust, or "".
func (c *Clients) UntrustedProxy() string {
	peer := c.untrusted.Load()
	if peer == nil {
		return ""
	}
	return *peer
}

// noteUntrusted warns once. A peer with a public address may be anyone.
func (c *Clients) noteUntrusted(peer string) {
	ip := net.ParseIP(peer)
	if ip == nil || !ip.IsPrivate() && !ip.IsLoopback() || !c.untrusted.CompareAndSwap(nil, &peer) {
		return
	}
	log.Printf("WARNING: %s sends X-Forwarded-For but is not a trusted proxy, so everyone behind it counts as one address. "+
		"Do you run a reverse proxy there? Then set WIRELOG_TRUSTED_PROXIES to its address, or to private. If not, ignore this: any caller can send that header", ip)
}

func clientFrom(r *http.Request) clientInfo {
	info, ok := r.Context().Value(clientKey{}).(clientInfo)
	if !ok {
		return new(Clients).resolve(r)
	}
	return info
}

// ClientIP returns the caller's address.
func ClientIP(r *http.Request) string { return clientFrom(r).ip }

const ipv6SitePrefix = 64

// ClientNetwork returns the address to count a caller's requests by. IPv6 callers
// share their /64, since each usually has a whole one.
func ClientNetwork(r *http.Request) string {
	ip := ClientIP(r)
	addr, err := netip.ParseAddr(ip)
	if err != nil || addr.Unmap().Is4() {
		return ip
	}
	prefix, err := addr.WithZone("").Prefix(ipv6SitePrefix)
	if err != nil {
		return ip
	}
	return prefix.String()
}

// ViaTrustedProxy reports whether a trusted proxy sent the request.
func ViaTrustedProxy(r *http.Request) bool { return clientFrom(r).viaProxy }

// IsHTTPS reports whether the caller used HTTPS, directly or through a trusted proxy.
func IsHTTPS(r *http.Request) bool { return clientFrom(r).https }

func (c *Clients) resolve(r *http.Request) clientInfo {
	info := clientInfo{ip: r.RemoteAddr, https: r.TLS != nil}
	peer := parseIP(r.RemoteAddr)
	if peer == nil {
		return info
	}
	info.ip = peer.String()
	if !isTrusted(peer, c.trusted) && (!c.privatePeers || !peer.IsPrivate() && !peer.IsLoopback()) {
		return info
	}
	info.viaProxy = true
	info.ip = forwardedIP(r, peer, c.trusted)
	proto, _, _ := strings.Cut(r.Header.Get("X-Forwarded-Proto"), ",")
	if proto = strings.TrimSpace(proto); proto != "" {
		info.https = strings.EqualFold(proto, "https")
	}
	return info
}

// forwardedIP walks the proxy chain from the nearest hop to the first address
// that is not a trusted proxy. Entries beyond it came from the caller.
func forwardedIP(r *http.Request, peer net.IP, trusted []*net.IPNet) string {
	last := peer
	chain := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for _, hop := range slices.Backward(chain) {
		ip := parseIP(strings.TrimSpace(hop))
		if ip == nil {
			break
		}
		last = ip
		if !isTrusted(ip, trusted) {
			return ip.String()
		}
	}
	if last.Equal(peer) {
		if ip := parseIP(strings.TrimSpace(r.Header.Get("X-Real-IP"))); ip != nil {
			return ip.String()
		}
	}
	return last.String()
}

// ParseCIDRs parses a comma-separated list of networks. A bare address means that host.
func ParseCIDRs(raw string) ([]*net.IPNet, error) {
	var networks []*net.IPNet
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if ip := net.ParseIP(part); ip != nil {
			bits := 8 * net.IPv6len
			if ip4 := ip.To4(); ip4 != nil {
				ip, bits = ip4, 8*net.IPv4len
			}
			networks = append(networks, &net.IPNet{IP: ip, Mask: net.CIDRMask(bits, bits)})
			continue
		}
		_, network, err := net.ParseCIDR(part)
		if err != nil {
			return nil, fmt.Errorf("parse CIDR %q: %w", part, err)
		}
		networks = append(networks, network)
	}
	return networks, nil
}

func parseIP(raw string) net.IP {
	host, _, err := net.SplitHostPort(raw)
	if err == nil {
		raw = host
	}
	raw, _, _ = strings.Cut(raw, "%") // the interface that a link-local address came in on
	return net.ParseIP(raw)
}

func isTrusted(ip net.IP, trusted []*net.IPNet) bool {
	return slices.ContainsFunc(trusted, func(network *net.IPNet) bool { return network.Contains(ip) })
}
