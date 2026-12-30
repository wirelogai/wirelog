package service

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestAnonymizeIPMaskV4(t *testing.T) {
	result := AnonymizeIP("192.168.1.42", "mask", "p", nil)
	assert.Equal(t, "192.168.1.0", result)
}

func TestAnonymizeIPMaskV6(t *testing.T) {
	result := AnonymizeIP("2001:0db8:85a3:0000:0000:8a2e:0370:7334", "mask", "p", nil)
	// Last 80 bits zeroed
	assert.Contains(t, result, "2001:db8:85a3")
	assert.Contains(t, result, "::")
}

func TestAnonymizeIPHash(t *testing.T) {
	hash := func(ip, project, key string) string { return AnonymizeIP(ip, "hash", project, []byte(key)) }
	result := hash("192.168.1.42", "p", "key")
	assert.Len(t, result, 64)
	assert.Equal(t, result, hash("192.168.1.42", "p", "key"))
	for _, other := range []string{hash("192.168.1.43", "p", "key"), hash("192.168.1.42", "q", "key"), hash("192.168.1.42", "p", "other")} {
		assert.NotEqual(t, result, other)
	}
}

func TestAnonymizeIPDrop(t *testing.T) {
	if result := AnonymizeIP("192.168.1.42", "drop", "p", nil); result != "" {
		t.Fatalf("kept %q", result)
	}
}

func TestAnonymizeIPNone(t *testing.T) {
	result := AnonymizeIP("192.168.1.42", "none", "p", nil)
	assert.Equal(t, "192.168.1.42", result)
}

func TestAnonymizeIPDefault(t *testing.T) {
	result := AnonymizeIP("192.168.1.42", "", "p", nil)
	assert.Equal(t, "192.168.1.42", result)
}

func TestAnonymizeIPInvalid(t *testing.T) {
	result := AnonymizeIP("not-an-ip", "mask", "p", nil)
	assert.Equal(t, "not-an-ip", result) // returns unchanged
}

func TestEnrichEventBasic(t *testing.T) {
	raw := TrackEvent{
		EventType:       "page_view",
		UserID:          "user123",
		DeviceID:        "dev456",
		EventProperties: map[string]any{"page": "/home"},
	}

	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Safari/537.36", &EnrichmentContext{})

	assert.Equal(t, "page_view", enriched.EventType)
	assert.Equal(t, "user123", enriched.UserID)
	assert.Equal(t, "dev456", enriched.DeviceID)
	assert.Equal(t, "1.2.3.4", enriched.IP)
	assert.Equal(t, "Chrome", enriched.Browser)
	assert.NotEmpty(t, enriched.OS)
	assert.Equal(t, "desktop", enriched.DeviceType)
	assert.Equal(t, "web", enriched.Platform)
	assert.NotEmpty(t, enriched.InsertID)
	assert.Equal(t, map[string]string{"page": "/home"}, enriched.EventProperties)
}

func TestEnrichEventMobile(t *testing.T) {
	raw := TrackEvent{EventType: "tap"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 16_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/16.0 Mobile/15E148 Safari/604.1", &EnrichmentContext{})

	assert.Equal(t, "mobile", enriched.DeviceType)
	assert.Equal(t, "ios", enriched.Platform)
}

func TestEnrichEventAndroid(t *testing.T) {
	raw := TrackEvent{EventType: "tap"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4",
		"Mozilla/5.0 (Linux; Android 13) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/120.0.0.0 Mobile Safari/537.36", &EnrichmentContext{})

	assert.Equal(t, "mobile", enriched.DeviceType)
	assert.Equal(t, "android", enriched.Platform)
}

func TestEnrichEventBot(t *testing.T) {
	raw := TrackEvent{EventType: "crawl"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Googlebot/2.1 (+http://www.google.com/bot.html)", &EnrichmentContext{})
	assert.Equal(t, "bot", enriched.DeviceType)
}

func TestEnrichEventIPAnonymization(t *testing.T) {
	raw := TrackEvent{EventType: "page_view"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, AnonymizeIP("192.168.1.42", "mask", "p", nil), "Mozilla/5.0", &EnrichmentContext{})
	assert.Equal(t, "192.168.1.0", enriched.IP)
}

func TestEnrichEventCustomTime(t *testing.T) {
	raw := TrackEvent{
		EventType: "page_view",
		Time:      "2026-01-15T10:30:00Z",
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{Trusted: true})
	assert.Equal(t, 2026, enriched.Time.Year())
	assert.Equal(t, 1, int(enriched.Time.Month()))
	assert.Equal(t, 15, enriched.Time.Day())
}

func TestClientEventTime(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	const month = 30 * 24 * time.Hour
	for _, at := range []time.Time{now, now.Add(-month), now.Add(24 * time.Hour)} {
		assert.Equal(t, at, clientEventTime(at.Format(time.RFC3339), false, now))
		assert.Equal(t, at, clientEventTime(at.Format(time.RFC3339), true, now))
	}
	old := now.Add(-month - time.Second)
	assert.Equal(t, now, clientEventTime(old.Format(time.RFC3339), false, now), "a visitor's")
	for _, at := range []time.Time{old, time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)} {
		assert.Equal(t, at, clientEventTime(at.Format(time.RFC3339), true, now))
	}
	for _, raw := range []string{"2014-12-31T23:59:59Z", now.Add(24*time.Hour + time.Second).Format(time.RFC3339), "yesterday", ""} {
		assert.Equal(t, now, clientEventTime(raw, true, now), raw)
	}
}

func TestEnrichEventInsertIDPreserved(t *testing.T) {
	raw := TrackEvent{
		EventType: "click",
		InsertID:  "my-custom-id",
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})
	assert.Equal(t, "my-custom-id", enriched.InsertID)
}

func TestEnrichEventInsertIDGenerated(t *testing.T) {
	raw := TrackEvent{EventType: "click"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})
	require.NotEmpty(t, enriched.InsertID)
	assert.Greater(t, len(enriched.InsertID), 4)
}

func TestEnrichEventNilMaps(t *testing.T) {
	raw := TrackEvent{EventType: "test"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})
	assert.NotNil(t, enriched.EventProperties)
	assert.NotNil(t, enriched.UserProperties)
}

func TestNormalizeEventsFromBatch(t *testing.T) {
	req := TrackRequest{
		Events: []TrackEvent{
			{EventType: "a"},
			{EventType: "b"},
		},
	}
	events := NormalizeEvents(&req)
	require.Len(t, events, 2)
	assert.Equal(t, "a", events[0].EventType)
	assert.Equal(t, "b", events[1].EventType)
}

func TestNormalizeEventsSingle(t *testing.T) {
	req := TrackRequest{
		EventType:       "page_view",
		UserID:          "u1",
		DeviceID:        "d1",
		SessionID:       "s1",
		InsertID:        "i1",
		EventProperties: map[string]any{"k": "v"},
	}
	events := NormalizeEvents(&req)
	require.Len(t, events, 1)
	assert.Equal(t, "page_view", events[0].EventType)
	assert.Equal(t, "u1", events[0].UserID)
	assert.Equal(t, "d1", events[0].DeviceID)
	assert.Equal(t, "s1", events[0].SessionID)
	assert.Equal(t, "i1", events[0].InsertID)
	assert.Equal(t, map[string]any{"k": "v"}, events[0].EventProperties)
}

func TestNormalizeEventsEmpty(t *testing.T) {
	req := TrackRequest{}
	events := NormalizeEvents(&req)
	assert.Nil(t, events)
}

func TestNormalizeEventsBatchOverridesSingle(t *testing.T) {
	req := TrackRequest{
		EventType: "ignored",
		Events: []TrackEvent{
			{EventType: "used"},
		},
	}
	events := NormalizeEvents(&req)
	require.Len(t, events, 1)
	assert.Equal(t, "used", events[0].EventType)
}

func TestNormalizeTrackEvent_TypedProperties(t *testing.T) {
	raw := TrackEvent{
		EventType: "purchase",
		EventProperties: map[string]any{
			"amount": 49,
			"paid":   true,
			"coupon": nil,
			"meta": map[string]any{
				"source": "ad",
			},
		},
	}

	normalized := NormalizeTrackEvent(&raw)

	assert.Equal(t, "49", normalized.EventProperties["amount"])
	assert.InDelta(t, float64(49), normalized.EventPropertiesNum["amount"], 1e-9)
	assert.Equal(t, "true", normalized.EventProperties["paid"])
	assert.Equal(t, uint8(1), normalized.EventPropertiesBool["paid"])
	assert.Equal(t, "null", normalized.EventProperties["coupon"])
	assert.Contains(t, normalized.EventPropertiesNull, "coupon")
	assert.JSONEq(t, `{"source":"ad"}`, normalized.EventProperties["meta"])
}

func TestNormalizeTrackEvent_NumberStringNotForcedNumeric(t *testing.T) {
	raw := TrackEvent{
		EventType: "purchase",
		EventProperties: map[string]any{
			"amount": "49",
		},
	}

	normalized := NormalizeTrackEvent(&raw)
	assert.Equal(t, "49", normalized.EventProperties["amount"])
	_, hasNumeric := normalized.EventPropertiesNum["amount"]
	assert.False(t, hasNumeric)
}

func TestNormalizeTrackEvent_ClientOriginatedFlag(t *testing.T) {
	client := true
	server := false

	normalizedClient := NormalizeTrackEvent(&TrackEvent{EventType: "a", ClientOriginated: &client})
	assert.Equal(t, OriginClient, normalizedClient.Origin)

	normalizedServer := NormalizeTrackEvent(&TrackEvent{EventType: "a", ClientOriginated: &server})
	assert.Equal(t, OriginServer, normalizedServer.Origin)

	normalizedExplicit := NormalizeTrackEvent(&TrackEvent{
		EventType:        "a",
		Origin:           OriginServer,
		ClientOriginated: &client,
	})
	assert.Equal(t, OriginServer, normalizedExplicit.Origin)
}

func TestNormalizeEventsBatchInheritsTopLevelClientOriginated(t *testing.T) {
	client := true
	req := TrackRequest{
		ClientOriginated: &client,
		Events: []TrackEvent{
			{EventType: "a"},
			{EventType: "b"},
		},
	}
	events := NormalizeEvents(&req)
	require.Len(t, events, 2)
	n0 := NormalizeTrackEvent(&events[0])
	n1 := NormalizeTrackEvent(&events[1])
	assert.Equal(t, OriginClient, n0.Origin)
	assert.Equal(t, OriginClient, n1.Origin)
}

func TestEnrichEvent_AppliesCFGeoOnlyForTrustedClient(t *testing.T) {
	client := true
	raw := NormalizeTrackEvent(&TrackEvent{
		EventType:        "page_view",
		ClientOriginated: &client,
	})
	meta := &EnrichmentContext{
		TrustedProxy: true,
		CloudflareGeo: CloudflareGeo{
			Country:    "DE",
			Region:     "Berlin",
			RegionCode: "BE",
			City:       "Berlin",
			Timezone:   "Europe/Berlin",
		},
	}
	enriched := EnrichEvent(&raw, "1.2.3.4", "Mozilla/5.0", meta)
	assert.Equal(t, OriginClient, enriched.Origin)
	assert.Equal(t, "cf_header", enriched.GeoSource)
	assert.Equal(t, "DE", enriched.Country)
	assert.Equal(t, "Berlin", enriched.Region)
	assert.Equal(t, "BE", enriched.RegionCode)
	assert.Equal(t, "Berlin", enriched.City)

	server := false
	rawServer := NormalizeTrackEvent(&TrackEvent{
		EventType:        "compute_spend",
		ClientOriginated: &server,
	})
	enrichedServer := EnrichEvent(&rawServer, "1.2.3.4", "Mozilla/5.0", meta)
	assert.Equal(t, OriginServer, enrichedServer.Origin)
	assert.Empty(t, enrichedServer.GeoSource)
	assert.Empty(t, enrichedServer.Country)
	assert.Empty(t, enrichedServer.Region)
}

func TestEnrichEvent_PromotedPageFields(t *testing.T) {
	raw := TrackEvent{
		EventType: "page_view",
		EventProperties: map[string]any{
			"url":              "https://example.com/dashboard/settings?tab=billing",
			"title":            "Settings | Example",
			"referrer":         "https://www.google.com/search?q=example",
			"referring_domain": "www.google.com",
		},
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})

	assert.Equal(t, "https://example.com/dashboard/settings?tab=billing", enriched.PageURL)
	assert.Equal(t, "/dashboard/settings", enriched.PagePath)
	assert.Equal(t, "example.com", enriched.PageHostname)
	assert.Equal(t, "Settings | Example", enriched.PageTitle)
	assert.Equal(t, "https://www.google.com/search?q=example", enriched.PageReferrer)
	assert.Equal(t, "www.google.com", enriched.PageReferrerDomain)
}

func TestEnrichEvent_PromotedFieldsEmptyWhenMissing(t *testing.T) {
	raw := TrackEvent{
		EventType: "custom_event",
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})

	assert.Empty(t, enriched.PageURL)
	assert.Empty(t, enriched.PagePath)
	assert.Empty(t, enriched.PageHostname)
	assert.Empty(t, enriched.PageTitle)
	assert.Empty(t, enriched.PageReferrer)
	assert.Empty(t, enriched.PageReferrerDomain)
}

func TestNormalizePathSegments(t *testing.T) {
	tests := []struct {
		name string
		path string
		want string
	}{
		// Empty / root
		{"empty string", "", ""},
		{"root only", "/", "/"},

		// All-digit IDs
		{"numeric ID", "/users/12345", "/users/{id}"},
		{"nested numeric", "/users/12345/settings", "/users/{id}/settings"},
		{"long snowflake ID", "/tweets/1234567890123456789", "/tweets/{id}"},

		// UUIDs
		{"uuid v4", "/items/550e8400-e29b-41d4-a716-446655440000", "/items/{id}"},
		{"uuid uppercase", "/items/550E8400-E29B-41D4-A716-446655440000", "/items/{id}"},
		{"uuid in middle", "/org/550e8400-e29b-41d4-a716-446655440000/settings", "/org/{id}/settings"},

		// Hex ≥12 chars
		{"mongo objectid", "/docs/507f1f77bcf86cd799439011", "/docs/{id}"},
		{"hex 12 chars", "/objects/abcdef123456", "/objects/{id}"},
		{"sha prefix 16", "/commits/abcdef1234567890", "/commits/{id}"},

		// ULIDs
		{"ulid", "/chat/01ARZ3NDEKTSV4RRFFQ69G5FAV", "/chat/{id}"},

		// Dense alphanumeric ≥20 chars with digit
		{"nanoid", "/doc/xK9mP2nQvR4tY7wB1jL3f", "/doc/{id}"},
		{"firebase push id", "/nodes/LNz1XfJk9Y2pW3qR5sT6u", "/nodes/{id}"},
		{"base62 uuid", "/items/6FbWHEMOQJelr45RCjBD0Z", "/items/{id}"},

		// Prefixed IDs (prefix_alphanumeric)
		{"stripe customer", "/payments/cus_NffrFeUfNV2Hib", "/payments/{id}"},
		{"stripe payment", "/payments/pi_3MtwBwLkdIwHu7ix28a3tqPa", "/payments/{id}"},
		{"generic prefix", "/tokens/tok_1234567890abcdef", "/tokens/{id}"},

		// Should NOT normalize (slugs, short strings, regular words)
		{"slug with hyphens", "/blog/my-great-post-title", "/blog/my-great-post-title"},
		{"normal path", "/dashboard/settings", "/dashboard/settings"},
		{"short word", "/about", "/about"},
		{"version", "/api/v2/users", "/api/v2/users"},
		{"short hex", "/color/ff0000", "/color/ff0000"},
		{"country code", "/region/us-east-1", "/region/us-east-1"},
		{"plan name", "/pricing/enterprise", "/pricing/enterprise"},

		// Multiple IDs in one path
		{"multiple ids", "/orgs/550e8400-e29b-41d4-a716-446655440000/projects/12345", "/orgs/{id}/projects/{id}"},

		// Mixed: some segments are IDs, some are not
		{"mixed segments", "/dashboard/focus/550e8400-e29b-41d4-a716-446655440000", "/dashboard/focus/{id}"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := NormalizePathSegments(tc.path)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestNormalizePathSegments_IDPatterns(t *testing.T) {
	// Verify each pattern class individually.
	t.Run("all digits", func(t *testing.T) {
		assert.Equal(t, "/{id}", NormalizePathSegments("/999"))
		assert.Equal(t, "/{id}", NormalizePathSegments("/0"))
	})
	t.Run("hex boundary", func(t *testing.T) {
		// 11 hex chars: too short
		assert.Equal(t, "/abcdef12345", NormalizePathSegments("/abcdef12345"))
		// 12 hex chars: matches
		assert.Equal(t, "/{id}", NormalizePathSegments("/abcdef123456"))
	})
	t.Run("dense alphanum boundary", func(t *testing.T) {
		// 19 chars: too short
		assert.Equal(t, "/aB3dE6gH9jK2mN4pQ7s", NormalizePathSegments("/aB3dE6gH9jK2mN4pQ7s"))
		// 20 chars with digit: matches
		assert.Equal(t, "/{id}", NormalizePathSegments("/aB3dE6gH9jK2mN4pQ7sT"))
		// 20 chars without digit: does not match
		assert.Equal(t, "/aBcDeFgHiJkLmNoPqRsT", NormalizePathSegments("/aBcDeFgHiJkLmNoPqRsT"))
	})
	t.Run("prefixed ID boundary", func(t *testing.T) {
		// Prefix too long (9 chars)
		assert.Equal(t, "/longprefi_1234567890", NormalizePathSegments("/longprefi_1234567890"))
		// Short suffix (9 chars)
		assert.Equal(t, "/tok_123456789", NormalizePathSegments("/tok_123456789"))
		// Valid: 3-char prefix + 10-char suffix
		assert.Equal(t, "/{id}", NormalizePathSegments("/tok_1234567890"))
	})
}

func TestEnrichEvent_PathClean(t *testing.T) {
	raw := TrackEvent{
		EventType: "page_view",
		EventProperties: map[string]any{
			"url": "https://example.com/dashboard/focus/550e8400-e29b-41d4-a716-446655440000",
		},
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})

	assert.Equal(t, "/dashboard/focus/550e8400-e29b-41d4-a716-446655440000", enriched.PagePath)
	assert.Equal(t, "/dashboard/focus/{id}", enriched.PagePathClean)
}

func TestEnrichEvent_PathClean_NoIDs(t *testing.T) {
	raw := TrackEvent{
		EventType: "page_view",
		EventProperties: map[string]any{
			"url": "https://example.com/pricing/enterprise",
		},
	}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})

	assert.Equal(t, "/pricing/enterprise", enriched.PagePath)
	assert.Equal(t, "/pricing/enterprise", enriched.PagePathClean)
}

func TestEnrichEvent_PathClean_EmptyURL(t *testing.T) {
	raw := TrackEvent{EventType: "custom_event"}
	normalized := NormalizeTrackEvent(&raw)
	enriched := EnrichEvent(&normalized, "1.2.3.4", "Mozilla/5.0", &EnrichmentContext{})

	assert.Empty(t, enriched.PagePath)
	assert.Empty(t, enriched.PagePathClean)
}

func TestExtractURLComponents(t *testing.T) {
	tests := []struct {
		name         string
		url          string
		wantPath     string
		wantHostname string
	}{
		{"full URL", "https://example.com/foo/bar?q=1", "/foo/bar", "example.com"},
		{"root path", "https://example.com", "/", "example.com"},
		{"root with slash", "https://example.com/", "/", "example.com"},
		{"with port", "https://example.com:8080/path", "/path", "example.com"},
		{"empty string", "", "", ""},
		{"relative path", "/foo/bar", "/foo/bar", ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path, hostname := extractURLComponents(tc.url)
			assert.Equal(t, tc.wantPath, path)
			assert.Equal(t, tc.wantHostname, hostname)
		})
	}
}

func TestReadTrackRequest(t *testing.T) {
	t.Run("batch with top-level defaults and large integer", func(t *testing.T) {
		body := []byte(`{
			"origin": "server",
			"clientOriginated": false,
			"ignored": {"nested": [1, 2, 3]},
			"events": [
				{"event_type": "signup", "event_properties": {"big": 9007199254740993}},
				{"event_type": "purchase", "origin": "client"}
			]
		}`)
		events, err := ReadTrackRequest(body, 10)
		require.NoError(t, err)
		require.Len(t, events, 2)
		assert.Equal(t, "signup", events[0].EventType)
		assert.Equal(t, "server", events[0].Origin)
		norm := NormalizeTrackEvent(&events[0])
		assert.Equal(t, "9007199254740993", norm.EventProperties["big"])
		assert.Equal(t, "client", events[1].Origin)
	})

	t.Run("single event", func(t *testing.T) {
		events, err := ReadTrackRequest([]byte(`{"event_type":"ping","user_id":"u1"}`), 10)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "ping", events[0].EventType)
		assert.Equal(t, "u1", events[0].UserID)
	})

	t.Run("too many events", func(t *testing.T) {
		_, err := ReadTrackRequest([]byte(`{"events":[{"event_type":"a"},{"event_type":"b"},{"event_type":"c"}]}`), 2)
		require.ErrorIs(t, err, ErrTooManyEvents)
	})

	t.Run("events null and non-array", func(t *testing.T) {
		events, err := ReadTrackRequest([]byte(`{"events":null,"event_type":"fallback"}`), 10)
		require.NoError(t, err)
		require.Len(t, events, 1)
		assert.Equal(t, "fallback", events[0].EventType)

		_, err = ReadTrackRequest([]byte(`{"events":"bad"}`), 10)
		require.Error(t, err)

		_, err = ReadTrackRequest([]byte(`[]`), 10)
		require.Error(t, err)

		events, err = ReadTrackRequest([]byte(`null`), 10)
		require.NoError(t, err)
		assert.Nil(t, events)
	})
}
