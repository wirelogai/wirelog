package service

import (
	"context"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
)

const settingPublicURL = "public_url"

// ErrPublicURL is returned for an address that browsers cannot use.
var ErrPublicURL = errors.New("enter an address such as https://example.com/wl or https://events.example.com, not ending in /public")

// Dots, slashes and escapes that a proxy might read in another way are left out.
var publicPath = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*$`)

// PublicURL returns the address that browsers send events to, or "" when none is set.
func (s *InstanceService) PublicURL(ctx context.Context) (string, error) {
	return s.get(ctx, settingPublicURL)
}

// SetPublicURL stores the address that browsers send events to. An empty one clears it.
// The script takes a last /public for its own old location, and would leave it out.
func (s *InstanceService) SetPublicURL(ctx context.Context, raw string) error {
	u, err := url.Parse(strings.TrimRight(strings.TrimSpace(raw), "/"))
	if err != nil {
		return ErrPublicURL
	}
	address := u.String()
	if address != "" && (u.Scheme != "http" && u.Scheme != "https" || u.Hostname() == "" || !publicPath.MatchString(u.Path) || strings.HasSuffix(u.Path, "/public") || address != u.Scheme+"://"+u.Host+u.Path) {
		return ErrPublicURL
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = excluded.value
	`, settingPublicURL, address)
	if err != nil {
		return fmt.Errorf("store public address: %w", err)
	}
	return nil
}

// OnlyReachableNearby reports whether an address works only on this computer or
// network, as far as its name tells.
func OnlyReachableNearby(address string) bool {
	u, err := url.Parse(address)
	if err != nil {
		return false
	}
	host := strings.ToLower(u.Hostname())
	ip, err := netip.ParseAddr(host)
	if err == nil {
		ip = ip.Unmap()
		return !ip.IsGlobalUnicast() || ip.IsPrivate()
	}
	if !strings.Contains(host, ".") {
		return true
	}
	for _, suffix := range []string{".localhost", ".local", ".internal", ".lan", ".home.arpa"} {
		if strings.HasSuffix(host, suffix) {
			return true
		}
	}
	return false
}
