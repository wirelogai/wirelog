package service

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/mssola/useragent"
)

const propertyNull = "null"

const (
	// MaxIDBytes is the longest user, device, session or insert ID.
	MaxIDBytes = 512
	// earliestEventYear is before any event that a client can really have.
	earliestEventYear = 2015
	// maxVisitorEventAge bounds the times a public key can give. Every month with
	// events makes each deletion slower, so visitors must not be able to add months.
	maxVisitorEventAge = 30 * 24 * time.Hour

	maxUserAgentBytes = 1 << 10
	// maxLabelBytes is for the library's name and what a proxy says of the location.
	maxLabelBytes = 128
)

const (
	// OriginClient marks events that were originated by a client-side SDK.
	OriginClient = "client"
	// OriginServer marks events that were originated server-side.
	OriginServer = "server"
	// OriginUnknown marks events with indeterminate origin.
	OriginUnknown = "unknown"
)

// EnrichedEvent is the fully-enriched event struct written to ClickHouse.
//
//nolint:govet // Field order mirrors analytics payload semantics for maintainability.
type EnrichedEvent struct {
	ProjectID           string
	InsertID            string
	EventType           string
	EventProperties     map[string]string
	EventPropertiesNum  map[string]float64
	EventPropertiesBool map[string]uint8
	EventPropertiesNull []string
	UserID              string
	DeviceID            string
	SessionID           string
	UserProperties      map[string]string
	UserPropertiesNum   map[string]float64
	UserPropertiesBool  map[string]uint8
	UserPropertiesNull  []string
	Time                time.Time
	// ReceivedAt is when the server accepted the event.
	ReceivedAt time.Time
	// Trusted means that the event came with a key that is kept secret.
	Trusted            bool
	IP                 string
	UA                 string
	Browser            string
	BrowserVersion     string
	OS                 string
	OSVersion          string
	DeviceType         string
	Platform           string
	Library            string
	Origin             string
	PageURL            string
	PagePath           string
	PagePathClean      string
	PageHostname       string
	PageTitle          string
	PageReferrer       string
	PageReferrerDomain string
	GeoSource          string
	Country            string
	Region             string
	RegionCode         string
	City               string
	Continent          string
	Timezone           string
	MetroCode          string
	PostalCode         string
	Latitude           string
	Longitude          string
}

// Size estimates the memory an event takes while it waits to be written.
func (e *EnrichedEvent) Size() int {
	const entry = 48 // what a map keeps besides the text itself
	size := int(unsafe.Sizeof(*e))
	for _, text := range []string{
		e.ProjectID, e.InsertID, e.EventType, e.UserID, e.DeviceID, e.SessionID, e.IP, e.UA, e.Browser, e.BrowserVersion,
		e.OS, e.OSVersion, e.DeviceType, e.Platform, e.Library, e.Origin, e.PageURL, e.PagePath, e.PagePathClean, e.PageHostname,
		e.PageTitle, e.PageReferrer, e.PageReferrerDomain, e.GeoSource, e.Country, e.Region, e.RegionCode, e.City, e.Continent,
		e.Timezone, e.MetroCode, e.PostalCode, e.Latitude, e.Longitude,
	} {
		size += len(text)
	}
	for _, properties := range []map[string]string{e.EventProperties, e.UserProperties} {
		for k, v := range properties {
			size += len(k) + len(v) + entry
		}
	}
	return size + entry*(len(e.EventPropertiesNum)+len(e.EventPropertiesBool)+len(e.EventPropertiesNull)+
		len(e.UserPropertiesNum)+len(e.UserPropertiesBool)+len(e.UserPropertiesNull))
}

// TrackEvent represents a single inbound event from the tracking API.
//
//nolint:govet // Field order mirrors JSON payload structure for readability.
type TrackEvent struct {
	EventType             string         `json:"event_type"`
	UserID                string         `json:"user_id,omitempty"`
	DeviceID              string         `json:"device_id,omitempty"`
	SessionID             string         `json:"session_id,omitempty"`
	Time                  string         `json:"time,omitempty"`
	EventProperties       map[string]any `json:"event_properties,omitempty"`
	UserProperties        map[string]any `json:"user_properties,omitempty"`
	InsertID              string         `json:"insert_id,omitempty"`
	Library               string         `json:"library,omitempty"`
	Origin                string         `json:"origin,omitempty"`
	ClientOriginated      *bool          `json:"clientOriginated,omitempty"`
	ClientOriginatedSnake *bool          `json:"client_originated,omitempty"`
}

// TrackRequest is the inbound request body for the /track endpoint.
type TrackRequest struct {
	EventType             string         `json:"event_type,omitempty"`
	UserID                string         `json:"user_id,omitempty"`
	DeviceID              string         `json:"device_id,omitempty"`
	SessionID             string         `json:"session_id,omitempty"`
	Time                  string         `json:"time,omitempty"`
	EventProperties       map[string]any `json:"event_properties,omitempty"`
	UserProperties        map[string]any `json:"user_properties,omitempty"`
	InsertID              string         `json:"insert_id,omitempty"`
	Library               string         `json:"library,omitempty"`
	Origin                string         `json:"origin,omitempty"`
	ClientOriginated      *bool          `json:"clientOriginated,omitempty"`
	ClientOriginatedSnake *bool          `json:"client_originated,omitempty"`
	Events                []TrackEvent   `json:"events,omitempty"`
}

// NormalizedTrackEvent is a raw TrackEvent with scalar property values normalized
// into both canonical strings and typed buckets for query-time ergonomics.
//
//nolint:govet // Field order mirrors inbound event structure for readability.
type NormalizedTrackEvent struct {
	EventType           string
	UserID              string
	DeviceID            string
	SessionID           string
	Time                string
	EventProperties     map[string]string
	EventPropertiesNum  map[string]float64
	EventPropertiesBool map[string]uint8
	EventPropertiesNull []string
	UserProperties      map[string]string
	UserPropertiesNum   map[string]float64
	UserPropertiesBool  map[string]uint8
	UserPropertiesNull  []string
	InsertID            string
	Library             string
	Origin              string
}

// CloudflareGeo carries location values from Cloudflare request headers.
type CloudflareGeo struct {
	City       string
	Country    string
	Continent  string
	Longitude  string
	Latitude   string
	Region     string
	RegionCode string
	MetroCode  string
	PostalCode string
	Timezone   string
}

func (g *CloudflareGeo) hasAny() bool {
	return g.City != "" ||
		g.Country != "" ||
		g.Continent != "" ||
		g.Longitude != "" ||
		g.Latitude != "" ||
		g.Region != "" ||
		g.RegionCode != "" ||
		g.MetroCode != "" ||
		g.PostalCode != "" ||
		g.Timezone != ""
}

// EnrichmentContext contains request-level metadata used during enrichment. It
// remembers what the user agent says, so use one for all events of a request.
type EnrichmentContext struct {
	agent         *userAgent
	CloudflareGeo CloudflareGeo
	TrustedProxy  bool
	// Trusted means that the key is kept secret.
	Trusted bool
}

type userAgent struct {
	raw, browser, browserVersion, os, osVersion, deviceType, platform string
}

func (c *EnrichmentContext) parseUserAgent(raw string) *userAgent {
	if c.agent != nil {
		return c.agent
	}
	raw = shorten(raw, maxUserAgentBytes)
	ua := useragent.New(raw)
	browser, version := ua.Browser()
	osInfo := ua.OSInfo()
	c.agent = &userAgent{
		raw: raw, browser: browser, browserVersion: version, os: osInfo.Name, osVersion: osInfo.Version,
		deviceType: "desktop", platform: "web",
	}
	if ua.Mobile() {
		c.agent.deviceType = "mobile"
	} else if ua.Bot() {
		c.agent.deviceType = "bot"
	}
	lower := strings.ToLower(raw)
	if strings.Contains(lower, "android") {
		c.agent.platform = "android"
	} else if strings.Contains(lower, "iphone") || strings.Contains(lower, "ipad") {
		c.agent.platform = "ios"
	}
	return c.agent
}

// shorten cuts text to at most size bytes, between two characters.
func shorten(text string, size int) string {
	if len(text) <= size {
		return text
	}
	for size > 0 && !utf8.RuneStart(text[size]) {
		size--
	}
	return strings.Clone(text[:size])
}

// clientEventTime returns the time a client gave, or now when it is missing,
// unreadable, before earliestEventYear or more than a day ahead, and also when it is
// older than maxVisitorEventAge and came with a public key. Tables are split
// by month, and a batch that touches many months is slow to store and holds back
// every project's events.
func clientEventTime(raw string, trusted bool, now time.Time) time.Time {
	parsed, err := time.Parse(time.RFC3339, raw) // also reads fractions
	if err != nil || parsed.UTC().Year() < earliestEventYear || parsed.After(now.Add(24*time.Hour)) ||
		!trusted && parsed.Before(now.Add(-maxVisitorEventAge)) {
		return now
	}
	return parsed.UTC()
}

// AnonymizeIP applies the given anonymization mode (mask, hash, drop, or none) to an IP
// address. A hash depends on a key, because there are few enough addresses to try
// them all, and on the project, so that projects cannot be compared.
func AnonymizeIP(ip, mode, projectID string, key []byte) string {
	switch mode {
	case "mask":
		parsed := net.ParseIP(ip)
		if parsed == nil {
			return ip
		}
		if v4 := parsed.To4(); v4 != nil {
			v4[3] = 0
			return v4.String()
		}
		// IPv6: zero last 80 bits
		v6 := parsed.To16()
		for i := 6; i < 16; i++ {
			v6[i] = 0
		}
		return v6.String()
	case "drop":
		return ""
	case "hash":
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(projectID + " " + ip))
		return hex.EncodeToString(mac.Sum(nil))
	default:
		return ip
	}
}

// Shared empty property containers avoid per-event map allocations when optional
// buckets (such as user_properties, bools, or nulls) are empty. Callers must
// never mutate NormalizedTrackEvent or EnrichedEvent property maps.
//
//nolint:gochecknoglobals // read-only empty sentinels
var (
	emptyStringMap   = map[string]string{}
	emptyFloatMap    = map[string]float64{}
	emptyBoolMap     = map[string]uint8{}
	emptyStringSlice = []string{}
)

// EnrichEvent adds what the server knows: the user agent, the address as
// AnonymizeIP leaves it, and request metadata such as trusted-proxy geo headers.
func EnrichEvent(raw *NormalizedTrackEvent, ip, userAgentStr string, meta *EnrichmentContext) EnrichedEvent {
	ua := meta.parseUserAgent(userAgentStr)

	insertID := raw.InsertID
	if insertID == "" {
		insertID = generateKey("evt_", 16)
	}
	origin := normalizeIngestOrigin(raw.Origin, nil)
	geo := CloudflareGeo{}
	geoSource := ""
	if meta.TrustedProxy && origin == OriginClient && meta.CloudflareGeo.hasAny() {
		geo = meta.CloudflareGeo
		geoSource = "cf_header"
	}

	receivedAt := time.Now().UTC()

	props := raw.EventProperties
	if props == nil {
		props = emptyStringMap
	}
	propsNum := raw.EventPropertiesNum
	if propsNum == nil {
		propsNum = emptyFloatMap
	}
	propsBool := raw.EventPropertiesBool
	if propsBool == nil {
		propsBool = emptyBoolMap
	}
	propsNull := raw.EventPropertiesNull
	if propsNull == nil {
		propsNull = emptyStringSlice
	}

	userProps := raw.UserProperties
	if userProps == nil {
		userProps = emptyStringMap
	}
	userPropsNum := raw.UserPropertiesNum
	if userPropsNum == nil {
		userPropsNum = emptyFloatMap
	}
	userPropsBool := raw.UserPropertiesBool
	if userPropsBool == nil {
		userPropsBool = emptyBoolMap
	}
	userPropsNull := raw.UserPropertiesNull
	if userPropsNull == nil {
		userPropsNull = emptyStringSlice
	}

	// Extract promoted page/referrer fields from event properties.
	pageURL := props["url"]
	pagePath, pageHostname := extractURLComponents(pageURL)
	pagePathClean := NormalizePathSegments(pagePath)
	pageTitle := props["title"]
	pageReferrer := props["referrer"]
	pageReferrerDomain := props["referring_domain"]

	return EnrichedEvent{
		InsertID:            insertID,
		EventType:           raw.EventType,
		EventProperties:     props,
		EventPropertiesNum:  propsNum,
		EventPropertiesBool: propsBool,
		EventPropertiesNull: propsNull,
		UserID:              raw.UserID,
		DeviceID:            raw.DeviceID,
		SessionID:           raw.SessionID,
		UserProperties:      userProps,
		UserPropertiesNum:   userPropsNum,
		UserPropertiesBool:  userPropsBool,
		UserPropertiesNull:  userPropsNull,
		Time:                clientEventTime(raw.Time, meta.Trusted, receivedAt),
		Trusted:             meta.Trusted,
		ReceivedAt:          receivedAt,
		IP:                  ip,
		UA:                  ua.raw,
		Browser:             ua.browser,
		BrowserVersion:      ua.browserVersion,
		OS:                  ua.os,
		OSVersion:           ua.osVersion,
		DeviceType:          ua.deviceType,
		Platform:            ua.platform,
		Library:             shorten(raw.Library, maxLabelBytes),
		Origin:              origin,
		PageURL:             pageURL,
		PagePath:            pagePath,
		PagePathClean:       pagePathClean,
		PageHostname:        pageHostname,
		PageTitle:           pageTitle,
		PageReferrer:        pageReferrer,
		PageReferrerDomain:  pageReferrerDomain,
		GeoSource:           geoSource,
		Country:             geo.Country,
		Region:              geo.Region,
		RegionCode:          geo.RegionCode,
		City:                geo.City,
		Continent:           geo.Continent,
		Timezone:            geo.Timezone,
		MetroCode:           geo.MetroCode,
		PostalCode:          geo.PostalCode,
		Latitude:            geo.Latitude,
		Longitude:           geo.Longitude,
	}
}

// extractURLComponents parses a URL string and returns (path, hostname).
// Returns empty strings for both if the URL is empty or invalid.
func extractURLComponents(rawURL string) (path, hostname string) {
	if rawURL == "" {
		return "", ""
	}
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return "", ""
	}
	p := parsed.Path
	if p == "" {
		p = "/"
	}
	return p, parsed.Hostname()
}

// Path segment ID detection patterns.
var (
	allDigitsRe        = regexp.MustCompile(`^\d+$`)
	uuidRe             = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	hexLongRe          = regexp.MustCompile(`(?i)^[0-9a-f]{12,}$`)
	ulidRe             = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
	denseAlphanumRe    = regexp.MustCompile(`^[A-Za-z0-9]{20,}$`)
	denseAlphanumDigit = regexp.MustCompile(`\d`)
	prefixedIDRe       = regexp.MustCompile(`^[a-zA-Z]{1,8}_[A-Za-z0-9]{10,}$`)
)

const pathIDPlaceholder = "{id}"

// NormalizePathSegments replaces likely ID segments in a URL path with {id}.
// It detects: all-digit, UUID, hex ≥12 chars, ULID, dense alphanumeric ≥20 chars
// with at least one digit, and prefix_id patterns (e.g. cus_NffrFeUfNV2Hib).
// Returns the original path unchanged if it is empty or "/".
func NormalizePathSegments(rawPath string) string {
	if rawPath == "" || rawPath == "/" {
		return rawPath
	}
	segments := strings.Split(rawPath, "/")
	changed := false
	for i, seg := range segments {
		if seg == "" {
			continue
		}
		if isIDSegment(seg) {
			segments[i] = pathIDPlaceholder
			changed = true
		}
	}
	if !changed {
		return rawPath
	}
	return strings.Join(segments, "/")
}

func isIDSegment(seg string) bool {
	switch {
	case allDigitsRe.MatchString(seg):
		return true
	case uuidRe.MatchString(seg):
		return true
	case hexLongRe.MatchString(seg):
		return true
	case ulidRe.MatchString(seg):
		return true
	case denseAlphanumRe.MatchString(seg) && denseAlphanumDigit.MatchString(seg):
		return true
	case prefixedIDRe.MatchString(seg):
		return true
	default:
		return false
	}
}

func normalizeIngestOrigin(origin string, clientOriginated *bool) string {
	trimmed := strings.TrimSpace(origin)
	if trimmed != "" {
		switch strings.ToLower(trimmed) {
		case OriginClient:
			return OriginClient
		case OriginServer:
			return OriginServer
		default:
			return OriginUnknown
		}
	}
	if clientOriginated != nil {
		if *clientOriginated {
			return OriginClient
		}
		return OriginServer
	}
	return OriginUnknown
}

// ParseCloudflareGeoHeaders extracts geo metadata from Cloudflare request headers.
func ParseCloudflareGeoHeaders(getHeader func(string) string) CloudflareGeo {
	if getHeader == nil {
		return CloudflareGeo{}
	}
	value := func(name string) string { return shorten(strings.TrimSpace(getHeader(name)), maxLabelBytes) }
	return CloudflareGeo{
		City:       value("CF-IPCity"),
		Country:    strings.ToUpper(value("CF-IPCountry")),
		Continent:  strings.ToUpper(value("CF-IPContinent")),
		Longitude:  value("CF-IPLongitude"),
		Latitude:   value("CF-IPLatitude"),
		Region:     value("CF-Region"),
		RegionCode: strings.ToUpper(value("CF-Region-Code")),
		MetroCode:  value("CF-Metro-Code"),
		PostalCode: value("CF-Postal-Code"),
		Timezone:   value("CF-Timezone"),
	}
}

// ErrTooManyEvents means that a request holds more events than it may.
var ErrTooManyEvents = errors.New("too many events")

var (
	errEventsList    = errors.New("events must be a list")
	errRequestObject = errors.New("track request must be a JSON object")
)

// ReadTrackRequest reads the body of a /track request with at most the given
// number of events. Streaming the top-level object keeps the JSON decoder's
// buffer small (~512 B per event) instead of buffering the entire batch twice.
func ReadTrackRequest(body []byte, maxEvents int) ([]TrackEvent, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('{') {
		return nil, fmt.Errorf("read events: %w", errRequestObject)
	}

	var req TrackRequest
	for dec.More() {
		keyTok, keyErr := dec.Token()
		if keyErr != nil {
			return nil, fmt.Errorf("read events: %w", keyErr)
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, fmt.Errorf("read events: %w", errRequestObject)
		}
		err = decodeTrackField(dec, &req, key, maxEvents, len(body))
		if err != nil {
			return nil, err
		}
	}
	_, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	return NormalizeEvents(&req), nil
}

func decodeTrackField(dec *json.Decoder, req *TrackRequest, key string, maxEvents, bodyLen int) error {
	const eventsKey = "events"
	var err error
	switch strings.ToLower(key) {
	case eventsKey:
		req.Events, err = decodeTrackEvents(dec, maxEvents, bodyLen)
		return err
	case "event_type":
		err = dec.Decode(&req.EventType)
	case "user_id":
		err = dec.Decode(&req.UserID)
	case "device_id":
		err = dec.Decode(&req.DeviceID)
	case "session_id":
		err = dec.Decode(&req.SessionID)
	case "time":
		err = dec.Decode(&req.Time)
	case "event_properties":
		err = dec.Decode(&req.EventProperties)
	case "user_properties":
		err = dec.Decode(&req.UserProperties)
	case "insert_id":
		err = dec.Decode(&req.InsertID)
	case "library":
		err = dec.Decode(&req.Library)
	case "origin":
		err = dec.Decode(&req.Origin)
	case "clientoriginated":
		err = dec.Decode(&req.ClientOriginated)
	case "client_originated":
		err = dec.Decode(&req.ClientOriginatedSnake)
	default:
		var discard json.RawMessage
		err = dec.Decode(&discard)
	}
	if err != nil {
		return fmt.Errorf("read events: %w", err)
	}
	return nil
}

func decodeTrackEvents(dec *json.Decoder, maxEvents, bodyLen int) ([]TrackEvent, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	if tok == nil {
		return nil, nil
	}
	if tok != json.Delim('[') {
		return nil, fmt.Errorf("read events: %w", errEventsList)
	}
	const bytesPerEventHint = 512
	hint := min(maxEvents, max(bodyLen/bytesPerEventHint, 8))
	events := make([]TrackEvent, 0, hint)
	for dec.More() {
		if len(events) == maxEvents {
			return nil, fmt.Errorf("read events: %w", ErrTooManyEvents)
		}
		var event TrackEvent
		err = dec.Decode(&event)
		if err != nil {
			return nil, fmt.Errorf("read event: %w", err)
		}
		events = append(events, event)
	}
	_, err = dec.Token()
	if err != nil {
		return nil, fmt.Errorf("read events: %w", err)
	}
	return events, nil
}

// NormalizeEvents extracts TrackEvents from a TrackRequest, handling both single and batch formats.
func NormalizeEvents(req *TrackRequest) []TrackEvent {
	if req == nil {
		return nil
	}
	defaultClientOriginated := req.clientOriginatedFlag()
	if len(req.Events) > 0 {
		for i := range req.Events {
			ev := &req.Events[i]
			if strings.TrimSpace(ev.Origin) == "" {
				ev.Origin = req.Origin
			}
			if ev.clientOriginatedFlag() == nil {
				ev.ClientOriginated = cloneBoolPtr(defaultClientOriginated)
				ev.ClientOriginatedSnake = nil
			}
		}
		return req.Events
	}
	if req.EventType != "" {
		return []TrackEvent{{
			EventType:        req.EventType,
			UserID:           req.UserID,
			DeviceID:         req.DeviceID,
			SessionID:        req.SessionID,
			Time:             req.Time,
			EventProperties:  req.EventProperties,
			UserProperties:   req.UserProperties,
			InsertID:         req.InsertID,
			Library:          req.Library,
			Origin:           req.Origin,
			ClientOriginated: cloneBoolPtr(defaultClientOriginated),
		}}
	}
	return nil
}

// NormalizeTrackEvent normalizes property values into canonical string maps and
// typed buckets so ingestion can stay permissive while queries remain ergonomic.
func NormalizeTrackEvent(raw *TrackEvent) NormalizedTrackEvent {
	if raw == nil {
		return NormalizedTrackEvent{
			EventProperties:     emptyStringMap,
			EventPropertiesNum:  emptyFloatMap,
			EventPropertiesBool: emptyBoolMap,
			EventPropertiesNull: emptyStringSlice,
			UserProperties:      emptyStringMap,
			UserPropertiesNum:   emptyFloatMap,
			UserPropertiesBool:  emptyBoolMap,
			UserPropertiesNull:  emptyStringSlice,
		}
	}

	eventProps, eventNums, eventBools, eventNulls := normalizeProperties(raw.EventProperties)
	userProps, userNums, userBools, userNulls := normalizeProperties(raw.UserProperties)

	return NormalizedTrackEvent{
		EventType:           raw.EventType,
		UserID:              raw.UserID,
		DeviceID:            raw.DeviceID,
		SessionID:           raw.SessionID,
		Time:                raw.Time,
		EventProperties:     eventProps,
		EventPropertiesNum:  eventNums,
		EventPropertiesBool: eventBools,
		EventPropertiesNull: eventNulls,
		UserProperties:      userProps,
		UserPropertiesNum:   userNums,
		UserPropertiesBool:  userBools,
		UserPropertiesNull:  userNulls,
		InsertID:            raw.InsertID,
		Library:             raw.Library,
		Origin:              normalizeIngestOrigin(raw.Origin, raw.clientOriginatedFlag()),
	}
}

func (e *TrackEvent) clientOriginatedFlag() *bool {
	if e == nil {
		return nil
	}
	if e.ClientOriginated != nil {
		return e.ClientOriginated
	}
	return e.ClientOriginatedSnake
}

func (r *TrackRequest) clientOriginatedFlag() *bool {
	if r == nil {
		return nil
	}
	if r.ClientOriginated != nil {
		return r.ClientOriginated
	}
	return r.ClientOriginatedSnake
}

func cloneBoolPtr(v *bool) *bool {
	if v == nil {
		return nil
	}
	out := *v
	return &out
}

func normalizeProperties(props map[string]any) (
	stringsMap map[string]string,
	numberMap map[string]float64,
	boolMap map[string]uint8,
	nullKeys []string,
) {
	if len(props) == 0 {
		return emptyStringMap, emptyFloatMap, emptyBoolMap, emptyStringSlice
	}

	stringsMap = make(map[string]string, len(props))
	for key, val := range props {
		canonical, numeric, boolValue, isNull := normalizePropertyValue(val)
		stringsMap[key] = canonical
		if numeric != nil {
			if numberMap == nil {
				numberMap = make(map[string]float64)
			}
			numberMap[key] = *numeric
		}
		if boolValue != nil {
			if boolMap == nil {
				boolMap = make(map[string]uint8)
			}
			boolMap[key] = *boolValue
		}
		if isNull {
			nullKeys = append(nullKeys, key)
		}
	}
	if numberMap == nil {
		numberMap = emptyFloatMap
	}
	if boolMap == nil {
		boolMap = emptyBoolMap
	}
	if len(nullKeys) == 0 {
		nullKeys = emptyStringSlice
	} else if len(nullKeys) > 1 {
		sort.Strings(nullKeys)
	}

	return stringsMap, numberMap, boolMap, nullKeys
}

func normalizePropertyValue(value any) (canonical string, numeric *float64, boolValue *uint8, isNull bool) {
	switch v := value.(type) {
	case nil:
		return propertyNull, nil, nil, true
	case string:
		return v, nil, nil, false
	case bool:
		canonical = strconv.FormatBool(v)
		b := uint8(0)
		if v {
			b = 1
		}
		return canonical, nil, &b, false
	case json.Number:
		canonical = v.String()
		f, err := v.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return canonical, nil, nil, false
		}
		return canonical, &f, nil, false
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return propertyNull, nil, nil, true
		}
		canonical = strconv.FormatFloat(v, 'f', -1, 64)
		return canonical, &v, nil, false
	case float32:
		f := float64(v)
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return propertyNull, nil, nil, true
		}
		canonical = strconv.FormatFloat(f, 'f', -1, 64)
		return canonical, &f, nil, false
	case int:
		f := float64(v)
		canonical = strconv.Itoa(v)
		return canonical, &f, nil, false
	case int8:
		f := float64(v)
		canonical = strconv.FormatInt(int64(v), 10)
		return canonical, &f, nil, false
	case int16:
		f := float64(v)
		canonical = strconv.FormatInt(int64(v), 10)
		return canonical, &f, nil, false
	case int32:
		f := float64(v)
		canonical = strconv.FormatInt(int64(v), 10)
		return canonical, &f, nil, false
	case int64:
		f := float64(v)
		canonical = strconv.FormatInt(v, 10)
		return canonical, &f, nil, false
	case uint:
		f := float64(v)
		canonical = strconv.FormatUint(uint64(v), 10)
		return canonical, &f, nil, false
	case uint8:
		f := float64(v)
		canonical = strconv.FormatUint(uint64(v), 10)
		return canonical, &f, nil, false
	case uint16:
		f := float64(v)
		canonical = strconv.FormatUint(uint64(v), 10)
		return canonical, &f, nil, false
	case uint32:
		f := float64(v)
		canonical = strconv.FormatUint(uint64(v), 10)
		return canonical, &f, nil, false
	case uint64:
		f := float64(v)
		canonical = strconv.FormatUint(v, 10)
		return canonical, &f, nil, false
	default:
		encoded, err := json.Marshal(v)
		if err == nil {
			return string(encoded), nil, nil, false
		}
		return fmt.Sprint(v), nil, nil, false
	}
}
