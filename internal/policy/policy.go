// Package policy resolves the limits and switches that protect the service: code
// defaults, overlaid by the instance-wide policy, overlaid by the project's policy.
package policy

import (
	"net"
	"slices"
)

// Policy holds configurable rate limits, size limits, and switches. Stored
// policies are JSON objects that name only the fields they change.
type Policy struct {
	IPAnonymization     string   `json:"ip_anonymization"`
	BlockedCIDRs        []string `json:"blocked_cidrs"`
	AllowedOrigins      []string `json:"allowed_origins"`
	BlockedUAs          []string `json:"blocked_uas"`
	MaxPropertyValueLen int      `json:"max_property_value_len"`
	MaxUserPropsCount   int      `json:"max_user_props_count"`
	IPRatePerMinute     int      `json:"ip_rate_per_minute"`
	MaxBatchSize        int      `json:"max_batch_size"`
	MaxRequestBytes     int      `json:"max_request_bytes"`
	MaxPropertiesCount  int      `json:"max_properties_count"`
	MaxPropertyKeyLen   int      `json:"max_property_key_len"`
	EventsPerMinute     int      `json:"events_per_minute"`
	MaxEventTypeLen     int      `json:"max_event_type_len"`
	RetentionDays       int      `json:"retention_days"`
	QueriesPerMinute    int      `json:"queries_per_minute"`
	QueriesPerHour      int      `json:"queries_per_hour"`
	EventsPerDay        int      `json:"events_per_day"`
	EventsPerHour       int      `json:"events_per_hour"`
	BytesPerDay         int      `json:"bytes_per_day"`
	IngestEnabled       bool     `json:"ingest_enabled"`
	QueryEnabled        bool     `json:"query_enabled"`
}

// DefaultPolicy returns a Policy populated with sensible production defaults.
func DefaultPolicy() *Policy {
	return &Policy{
		EventsPerMinute:     10000,
		EventsPerHour:       500000,
		EventsPerDay:        10000000,
		BytesPerDay:         5_000_000_000,
		IPRatePerMinute:     1000,
		MaxBatchSize:        2000,
		MaxRequestBytes:     1048576,
		MaxPropertiesCount:  200,
		MaxPropertyKeyLen:   256,
		MaxPropertyValueLen: 8192,
		MaxUserPropsCount:   100,
		MaxEventTypeLen:     256,
		RetentionDays:       0,
		QueriesPerMinute:    60,
		QueriesPerHour:      1000,
		IPAnonymization:     "none",
		IngestEnabled:       true,
		QueryEnabled:        true,
	}
}

// CompiledPolicy wraps a Policy with pre-parsed CIDR networks for fast
// IP-block lookups.
type CompiledPolicy struct { //nolint:govet // fieldalignment conflicts with embeddedstructfieldcheck
	Policy

	blockedNets []*net.IPNet
}

// Compile pre-parses a Policy's BlockedCIDRs into net.IPNet values for
// efficient runtime checks.
func Compile(p *Policy) *CompiledPolicy {
	cp := &CompiledPolicy{Policy: *p}
	for _, list := range []*[]string{&cp.BlockedCIDRs, &cp.AllowedOrigins, &cp.BlockedUAs} {
		if *list == nil {
			*list = []string{} // reads as [] in the API
		}
	}
	for _, cidr := range p.BlockedCIDRs {
		_, ipNet, err := net.ParseCIDR(cidr)
		if err == nil {
			cp.blockedNets = append(cp.blockedNets, ipNet)
		}
	}
	return cp
}

// IsIPBlocked returns true if the given IP address falls within any of the
// compiled blocked CIDR ranges.
func (cp *CompiledPolicy) IsIPBlocked(ip string) bool {
	parsed := net.ParseIP(ip)
	if parsed == nil {
		return false
	}
	for _, cidr := range cp.blockedNets {
		if cidr.Contains(parsed) {
			return true
		}
	}
	return false
}

// IsUABlocked returns true if the given user-agent string matches any entry
// in the policy's blocked UA list.
func (cp *CompiledPolicy) IsUABlocked(ua string) bool {
	return slices.Contains(cp.BlockedUAs, ua)
}
