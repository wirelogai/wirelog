package middleware

import (
	"crypto/tls"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func resolved(t *testing.T, trusted, peer string, header http.Header) clientInfo {
	t.Helper()
	return resolvedBy(t, trusted, false, peer, header)
}

func resolvedBy(t *testing.T, trusted string, privatePeers bool, peer string, header http.Header) clientInfo {
	t.Helper()
	networks, err := ParseCIDRs(trusted)
	require.NoError(t, err)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/track", http.NoBody)
	req.RemoteAddr = peer
	req.Header = header

	var info clientInfo
	NewClients(networks, privatePeers).Resolve(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		info = clientInfo{ip: ClientIP(r), https: IsHTTPS(r), viaProxy: ViaTrustedProxy(r)}
	})).ServeHTTP(httptest.NewRecorder(), req)
	return info
}

func TestResolveClient_IgnoresForgedHeaders(t *testing.T) {
	forged := http.Header{
		"X-Forwarded-For":   {"198.51.100.2"},
		"X-Real-Ip":         {"198.51.100.3"},
		"X-Forwarded-Proto": {"https"},
	}
	for _, trusted := range []string{"", "127.0.0.1/32,::1/128", "10.0.0.0/8"} {
		assert.Equal(t, clientInfo{ip: "203.0.113.10"}, resolved(t, trusted, "203.0.113.10:1234", forged), trusted)
	}
}

func TestResolveClient_WalksTrustedChain(t *testing.T) {
	const trusted = "10.0.0.0/8,127.0.0.1/32"
	tests := map[string]struct {
		header http.Header
		ip     string
	}{
		"nearest untrusted hop":       {http.Header{"X-Forwarded-For": {"1.1.1.1, 198.51.100.8, 10.0.0.3, 10.0.0.4"}}, "198.51.100.8"},
		"repeated header lines":       {http.Header{"X-Forwarded-For": {"1.1.1.1", "198.51.100.8"}}, "198.51.100.8"},
		"garbage ends the chain":      {http.Header{"X-Forwarded-For": {"1.1.1.1, nonsense, 10.0.0.3"}}, "10.0.0.3"},
		"real ip without a chain":     {http.Header{"X-Real-Ip": {"198.51.100.9"}}, "198.51.100.9"},
		"no headers":                  {http.Header{}, "10.0.0.2"},
		"chain of only trusted peers": {http.Header{"X-Forwarded-For": {"10.0.0.9"}}, "10.0.0.9"},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			info := resolved(t, trusted, "10.0.0.2:1234", tc.header)
			assert.Equal(t, tc.ip, info.ip)
			assert.True(t, info.viaProxy)
		})
	}
}

func TestResolveClient_PrivatePeers(t *testing.T) {
	header := func(chain string) http.Header { return http.Header{"X-Forwarded-For": {chain}} }
	for peer, want := range map[string]bool{
		"172.18.0.2:1": true, "10.1.2.3:1": true, "192.168.0.9:1": true, "127.0.0.1:1": true, "[::1]:1": true, "[fd00::2]:1": true,
		"203.0.113.1:1": false, "[2001:db8::1]:1": false, "172.32.0.1:1": false,
	} {
		info := resolvedBy(t, "", true, peer, header("198.51.100.8"))
		assert.Equal(t, want, info.viaProxy, peer)
		assert.Equal(t, want, info.ip == "198.51.100.8", peer)
	}
	// Only the peer's own word counts. What stands before it came from the visitor,
	// who may reach the proxy from a private address too.
	assert.Equal(t, "172.18.0.1", resolvedBy(t, "", true, "172.18.0.2:1", header("6.6.6.6, 172.18.0.1")).ip)
	// Listed networks, such as Cloudflare's, are still walked through.
	assert.Equal(t, "198.51.100.8", resolvedBy(t, "192.0.2.0/24", true, "172.18.0.2:1", header("6.6.6.6, 198.51.100.8, 192.0.2.7")).ip)
}

func TestResolveClient_Scheme(t *testing.T) {
	assert.True(t, resolved(t, "10.0.0.2", "10.0.0.2:1", http.Header{"X-Forwarded-Proto": {"https, http"}}).https)
	assert.False(t, resolved(t, "10.0.0.2", "10.0.0.2:1", http.Header{"X-Forwarded-Proto": {"http"}}).https)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
	assert.False(t, IsHTTPS(req))
	req.TLS = &tls.ConnectionState{}
	assert.True(t, IsHTTPS(req))
}

func TestParseCIDRs(t *testing.T) {
	networks, err := ParseCIDRs(" 10.0.0.0/8, 192.0.2.1 ,, 2001:db8::1")
	require.NoError(t, err)
	require.Len(t, networks, 3)
	assert.Equal(t, "192.0.2.1/32", networks[1].String())
	assert.Equal(t, "2001:db8::1/128", networks[2].String())

	_, err = ParseCIDRs("not-a-cidr")
	assert.Error(t, err)
}

func TestClientNetwork(t *testing.T) {
	for peer, want := range map[string]string{
		"203.0.113.7:1":            "203.0.113.7",
		"[2001:db8:1:2:3:4:5:6]:1": "2001:db8:1:2::/64",
		"[2001:db8:1:2::9]:1":      "2001:db8:1:2::/64",
		"[2001:db8:1:3::9]:1":      "2001:db8:1:3::/64",
		"[::ffff:203.0.113.7]:1":   "203.0.113.7",
		"[fe80::1%eth0]:1":         "fe80::/64",
		"[fe80::1%eth1]:1":         "fe80::/64",
		"unknown":                  "unknown",
	} {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", http.NoBody)
		req.RemoteAddr = peer
		assert.Equal(t, want, ClientNetwork(req), peer)
	}
}

func TestClients_NoticeAnUntrustedProxyOnce(t *testing.T) {
	networks, err := ParseCIDRs("10.0.0.1")
	require.NoError(t, err)
	var logged strings.Builder
	log.SetOutput(&logged)
	defer log.SetOutput(os.Stderr)
	clients := NewClients(networks, false)
	call := func(peer, forwarded string) {
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/track", http.NoBody)
		req.RemoteAddr = peer + ":1"
		if forwarded != "" {
			req.Header.Set("X-Forwarded-For", forwarded)
		}
		clients.Resolve(http.NotFoundHandler()).ServeHTTP(httptest.NewRecorder(), req)
	}
	call("10.0.0.1", "198.51.100.1")    // trusted
	call("203.0.113.1", "198.51.100.1") // anyone on the internet
	call("172.18.0.2", "")              // no proxy
	assert.Empty(t, clients.UntrustedProxy())
	assert.Empty(t, logged.String())

	call("172.18.0.2", "198.51.100.1")
	call("172.18.0.2", "198.51.100.2")
	call("172.18.0.3", "198.51.100.2")
	assert.Equal(t, "172.18.0.2", clients.UntrustedProxy())
	assert.Equal(t, 1, strings.Count(logged.String(), "WARNING"))
	assert.Contains(t, logged.String(), "172.18.0.2 sends X-Forwarded-For")
	assert.NotContains(t, logged.String(), "198.51.100")
}
