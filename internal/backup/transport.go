package backup

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/minio/minio-go/v7"
)

const (
	dialTimeout    = 30 * time.Second
	resolveTimeout = 4 * time.Second
	// stallTimeout ends a connection on which nothing moves in either direction.
	stallTimeout = time.Minute

	// A transfer may take transferBase plus its size at transferRate, so that a
	// store that sends a byte now and then cannot hold a backup or a restore up
	// for ever.
	transferBase = 10 * time.Minute
	transferRate = 256 << 10 // bytes per second
)

func transferLimit(size uint64) time.Duration {
	const most = 100 * 365 * 24 * 3600 // seconds; more would overflow
	return transferBase + time.Duration(min(size/transferRate, most))*time.Second
}

// newTransport is the client's own, except that a stalled connection fails.
func newTransport(secure bool, stall time.Duration) (*http.Transport, error) {
	transport, err := minio.DefaultTransport(secure)
	if err != nil {
		return nil, fmt.Errorf("prepare bucket client: %w", err)
	}
	dialer := &net.Dialer{Timeout: dialTimeout, KeepAlive: dialTimeout}
	transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, dialErr := dialer.DialContext(ctx, network, address)
		if dialErr != nil {
			return nil, dialErr //nolint:wrapcheck // the HTTP client adds the address
		}
		return &movingConn{Conn: conn, stall: stall}, nil
	}
	return transport, nil
}

// movingConn moves its deadline with every byte. Both directions share it: while
// a long upload goes out, nothing comes in.
type movingConn struct {
	net.Conn

	stall time.Duration
}

func (c *movingConn) Read(p []byte) (int, error) {
	c.extend()
	n, err := c.Conn.Read(p)
	c.extend()
	return n, err //nolint:wrapcheck // a transparent connection
}

func (c *movingConn) Write(p []byte) (int, error) {
	c.extend()
	n, err := c.Conn.Write(p)
	c.extend()
	return n, err //nolint:wrapcheck // a transparent connection
}

func (c *movingConn) extend() {
	_ = c.SetDeadline(time.Now().Add(c.stall)) //nolint:errcheck // a closed connection says so when it is used
}

// PlainText returns a warning if backups would cross a public network without
// encryption, and "" otherwise.
func (b *Bucket) PlainText(ctx context.Context) string {
	endpoint := b.client.EndpointURL()
	if endpoint.Scheme == schemeTLS {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, resolveTimeout)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupNetIP(ctx, "ip", endpoint.Hostname())
	private := err == nil && len(addresses) > 0
	for _, address := range addresses {
		private = private && isPrivate(address.Unmap())
	}
	if private {
		return ""
	}
	return "WIRELOG_BUCKET_URL starts with http://, and " + endpoint.Hostname() + " is not known to be on a private network. " +
		"Anyone on the way can read every event and key in the backups, and change them. Use https://"
}

func isPrivate(address netip.Addr) bool {
	shared := netip.MustParsePrefix("100.64.0.0/10") // carriers, and overlay networks such as Tailscale
	return address.IsLoopback() || address.IsPrivate() || address.IsLinkLocalUnicast() || shared.Contains(address)
}
