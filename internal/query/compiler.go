//nolint:goconst // Query compiler field/mode literals are repeated intentionally to keep SQL mappings auditable inline.
package query

import (
	"errors"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
)

// Sentinel errors for the query compiler.
var (
	ErrInvalidPropertyKey      = errors.New("invalid property key")
	ErrUnknownField            = errors.New("unknown field")
	ErrUnsupportedOperator     = errors.New("unsupported operator")
	ErrInvalidDatetime         = errors.New("invalid datetime")
	ErrInvalidTimeRange        = errors.New("invalid time range")
	ErrInvalidDuration         = errors.New("invalid duration")
	ErrInvalidDurationUnit     = errors.New("invalid duration unit")
	ErrUnknownTimeShortcut     = errors.New("unknown time shortcut")
	ErrUnknownAggregateFunc    = errors.New("unknown aggregate function")
	ErrFieldRequired           = errors.New("field required")
	ErrUnknownSourceType       = errors.New("unknown source type")
	ErrUnsupportedFormulaFn    = errors.New("unsupported formula function")
	ErrFormulaFieldRequired    = errors.New("field required in formula")
	ErrFormulaUnsupportedStage = errors.New("unsupported stage in formula")
	ErrInvalidSortField        = errors.New("invalid sort field")
	ErrInvalidLatestPerField   = errors.New("invalid latest per field")
	ErrDurationTooLong         = errors.New("duration too long: the maximum is 50 years")
)

// String constants for repeated literals.
const (
	maxQueryLimit           = 10000
	maxSQLBytes             = 2 << 20 // max_query_size in internal/chserver
	defaultTimeClause       = "time >= now() - INTERVAL 7 DAY"
	projectIDPredicate      = "project_id = {projectID:UUID}"
	eventProjectIDPredicate = "events.project_id = {projectID:UUID}"
	fieldUserID             = "user_id"
	fieldDistinctID         = "distinct_id"
	fieldDeviceID           = "device_id"
	fieldSessionID          = "session_id"
	fieldTime               = "time"
	fieldUserEmail          = "user.email"
	fieldUserEmailDomain    = "user.email_domain"
	fieldUserFirstSeen      = "user.first_seen"
	fieldUserLastSeen       = "user.last_seen"
	fieldUserLastSession    = "user_last_session."
	sessionFieldStartTime   = "session.start_time"
	sessionFieldEndTime     = "session.end_time"
	sessionFieldDuration    = "session.duration"
	sessionFieldEventCount  = "session.event_count"
	eventDistinctExpr       = "coalesce(nullIf(events.user_id, ''), nullIf(mapped_user_id, ''), nullIf(events.device_id, ''))"
	funcCount               = "count"
	funcUnique              = "unique"
	funcSum                 = "sum"
	funcAvg                 = "avg"
)

// ExecutionHints carries query-shape information used to select safe ClickHouse settings.
type ExecutionHints struct {
	DisableSkipIndexesUnderFinal bool
}

// CompileOptions tunes SQL generation for the instance's memory budget.
type CompileOptions struct {
	// LowMemory rewrites Map-reading events FINAL scans to avoid opening every
	// active part's Map column reader simultaneously, keeping 512 MB instances
	// well under their memory cap while preserving exact FINAL semantics.
	LowMemory bool
}

// CompiledQuery is the output of the compiler: a SQL string, named params, mode, and execution hints.
type CompiledQuery struct {
	SQL    string
	Mode   string
	Params []any
	Hints  ExecutionHints
}

// --- Field resolution ---

// canonicalizeField resolves short convenience aliases to their canonical
// system field names. This lets LLMs and analysts write _country instead of
// _geo_country, etc.
func canonicalizeField(f string) string {
	switch f {
	case "_country":
		return "_geo_country"
	case "_city":
		return "_geo_city"
	case "_region":
		return "_geo_region"
	case "_region_code":
		return "_geo_region_code"
	case "_continent":
		return "_geo_continent"
	case "_timezone":
		return "_geo_timezone"
	case "_latitude":
		return "_geo_latitude"
	case "_longitude":
		return "_geo_longitude"
	case "_postal_code":
		return "_geo_postal_code"
	case "_metro_code":
		return "_geo_metro_code"
	case "_page":
		return "_path"
	default:
		return f
	}
}

func isSystemField(f string) bool {
	switch f {
	case "_ip", "_ua", "_browser", "_browser_version",
		"_os", "_os_version", "_device_type",
		"_platform", "_library",
		"_ingest_origin",
		"_url", "_path", "_path_clean", "_hostname", "_title", "_referrer", "_referrer_domain",
		"_geo_source",
		"_geo_country", "_geo_region", "_geo_region_code", "_geo_city",
		"_geo_continent", "_geo_timezone", "_geo_metro_code", "_geo_postal_code",
		"_geo_latitude", "_geo_longitude":
		return true
	}
	return false
}

func isCoreField(f string) bool {
	switch f {
	case "event_type", fieldUserID, fieldDistinctID, fieldDeviceID,
		fieldSessionID, fieldTime, "insert_id":
		return true
	}
	return false
}

// suggestField returns a hint string for an unknown field name.
// The hint is appended to the "unknown field" error message to help LLMs
// and analysts self-correct common mistakes.
func suggestField(field string) string {
	// Static table of common wrong guesses → helpful hints.
	suggestions := map[string]string{
		"_page":         "use _path (URL path), _path_clean (ID-normalized path), or _url (full URL)",
		"_page_url":     "use _url (page URL), _path (path component), or _path_clean (ID-normalized)",
		"url":           "use _url (page URL), _path (path component), or _path_clean (ID-normalized)",
		"path":          "use _path (URL path), _path_clean (ID-normalized path), or _url (full URL)",
		"page":          "use _path (URL path), _path_clean (ID-normalized path), or _url (full URL)",
		"_current_url":  "use _url (page URL), _path (path component), or _path_clean (ID-normalized)",
		"_host":         "use _hostname (URL hostname)",
		"_domain":       "use _hostname (URL hostname) or user.email_domain (user's email domain)",
		"host":          "use _hostname (URL hostname)",
		"hostname":      "use _hostname (URL hostname)",
		"domain":        "use _hostname (URL hostname) or user.email_domain",
		"title":         "use _title (page title)",
		"_page_title":   "use _title (page title)",
		"referrer":      "use _referrer (full referrer URL) or _referrer_domain",
		"_referrer_url": "use _referrer (full referrer URL) or _referrer_domain",
		"country":       "use _country (geo country code)",
		"city":          "use _city (geo city name)",
		"region":        "use _region (geo region name)",
		"continent":     "use _continent (geo continent code)",
		"language":      "use event_properties.language or session.language",
		"_language":     "use event_properties.language or session.language",
		"timezone":      "use event_properties.timezone or session.timezone",
		"_screen_width": "use event_properties.screen_width",
		"_viewport":     "use event_properties.viewport_width / event_properties.viewport_height",
	}
	if hint, ok := suggestions[field]; ok {
		return ". Hint: " + hint
	}
	// For _-prefixed fields, suggest checking event_properties as a fallback.
	if strings.HasPrefix(field, "_") {
		return ". System fields: _browser, _os, _platform, _device_type, _country, _city, _path, _hostname. " +
			"Custom properties: event_properties.KEY"
	}
	return ". Use event_properties.KEY for custom event data, or _field for system fields"
}

var validKeyRe = regexp.MustCompile(`^[a-zA-Z0-9_.\-]+$`)
var durationRegex = regexp.MustCompile(`^(\d+)([mhdw])$`)

func resolveField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case field == fieldDistinctID:
		// Generic fallback identity expression for sources that do not join identity maps.
		// Event-specific compilers can override this with mapped_user_id-aware resolution.
		return "coalesce(nullIf(user_id, ''), nullIf(device_id, ''))", nil
	case strings.HasPrefix(field, "event_properties."):
		key := strings.TrimPrefix(field, "event_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("event_properties['%s']", escapeValue(key)), nil
	case strings.HasPrefix(field, "user_properties."):
		key := strings.TrimPrefix(field, "user_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("user_properties['%s']", escapeValue(key)), nil
	case isSystemField(field):
		return field, nil
	case isCoreField(field):
		return field, nil
	default:
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
}

func resolveNumericField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case strings.HasPrefix(field, "event_properties."):
		key := strings.TrimPrefix(field, "event_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		escapedKey := escapeValue(key)
		return fmt.Sprintf(
			"if(mapContains(event_properties_num, '%[1]s'), event_properties_num['%[1]s'], toFloat64OrNull(event_properties['%[1]s']))",
			escapedKey,
		), nil
	case strings.HasPrefix(field, "user_properties."):
		key := strings.TrimPrefix(field, "user_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		escapedKey := escapeValue(key)
		return fmt.Sprintf(
			"if(mapContains(user_properties_num, '%[1]s'), user_properties_num['%[1]s'], toFloat64OrNull(user_properties['%[1]s']))",
			escapedKey,
		), nil
	default:
		resolved, err := resolveField(field)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("toFloat64OrNull(%s)", resolved), nil
	}
}

func resolveMapContainsField(field string) (expr string, isMapField bool, err error) {
	field = canonicalizeField(field)
	switch {
	case strings.HasPrefix(field, "event_properties."):
		key := strings.TrimPrefix(field, "event_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", false, fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("mapContains(event_properties, '%s')", escapeValue(key)), true, nil
	case strings.HasPrefix(field, "user_properties."):
		key := strings.TrimPrefix(field, "user_properties.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", false, fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("mapContains(user_properties, '%s')", escapeValue(key)), true, nil
	default:
		return "", false, nil
	}
}

func escapeValue(v string) string {
	return strings.ReplaceAll(strings.ReplaceAll(v, `\`, `\\`), `'`, `\'`)
}

func fieldNeedsEventIdentity(field string) bool {
	f := canonicalizeField(field)
	return f == fieldDistinctID || strings.HasPrefix(f, "user.") || isUserLastSessionField(f)
}

func resolveEventField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case field == fieldDistinctID:
		return eventDistinctExpr, nil
	case field == fieldUserEmail:
		return "uprof.email", nil
	case field == fieldUserEmailDomain:
		return "uprof.email_domain", nil
	case field == fieldUserFirstSeen:
		return "uprof.first_seen", nil
	case field == fieldUserLastSeen:
		return "uprof.last_seen", nil
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("uprof.user_properties['%s']", escapeValue(key)), nil
	default:
		return resolveField(field)
	}
}

func resolveEventNumericField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		escapedKey := escapeValue(key)
		return fmt.Sprintf(
			"if(mapContains(uprof.user_properties_num, '%[1]s'), uprof.user_properties_num['%[1]s'], toFloat64OrNull(uprof.user_properties['%[1]s']))",
			escapedKey,
		), nil
	default:
		return resolveNumericField(field)
	}
}

func resolveEventMapContainsField(field string) (expr string, isMapField bool, err error) {
	field = canonicalizeField(field)
	switch {
	case field == fieldUserEmail || field == fieldUserEmailDomain || field == fieldUserFirstSeen || field == fieldUserLastSeen:
		return "", false, nil
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", false, fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("mapContains(uprof.user_properties, '%s')", escapeValue(key)), true, nil
	default:
		return resolveMapContainsField(field)
	}
}

func resolveUsersField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case field == fieldDistinctID:
		return fieldUserID, nil
	case field == fieldUserEmail:
		return "email", nil
	case field == fieldUserEmailDomain:
		return "email_domain", nil
	case field == fieldUserFirstSeen:
		return "first_seen", nil
	case field == fieldUserLastSeen:
		return "last_seen", nil
	case field == fieldUserID || field == "email" || field == "email_domain" || field == "first_seen" || field == "last_seen":
		return field, nil
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("user_properties['%s']", escapeValue(key)), nil
	case strings.HasPrefix(field, "user_properties."):
		return resolveField(field)
	default:
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
}

func resolveUsersNumericField(field string) (string, error) {
	field = canonicalizeField(field)
	switch {
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		escapedKey := escapeValue(key)
		return fmt.Sprintf(
			"if(mapContains(user_properties_num, '%[1]s'), user_properties_num['%[1]s'], toFloat64OrNull(user_properties['%[1]s']))",
			escapedKey,
		), nil
	default:
		return resolveNumericField(field)
	}
}

func resolveUsersMapContainsField(field string) (expr string, isMapField bool, err error) {
	field = canonicalizeField(field)
	switch {
	case field == fieldUserEmail || field == fieldUserEmailDomain || field == fieldUserFirstSeen || field == fieldUserLastSeen:
		return "", false, nil
	case strings.HasPrefix(field, "user."):
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", false, fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("mapContains(user_properties, '%s')", escapeValue(key)), true, nil
	default:
		return resolveMapContainsField(field)
	}
}

func isSessionField(field string) bool {
	return strings.HasPrefix(field, "session.")
}

func isUserLastSessionField(field string) bool {
	return strings.HasPrefix(field, fieldUserLastSession)
}

func userLastSessionToSessionField(field string) (string, error) {
	if !isUserLastSessionField(field) {
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
	suffix := strings.TrimPrefix(field, fieldUserLastSession)
	return "session." + suffix, nil
}

//nolint:gocyclo // Simple flat switch on field names; no real branching complexity.
func sessionFieldAlias(field string) (string, error) {
	switch field {
	case sessionFieldStartTime:
		return "min_time", nil
	case sessionFieldEndTime:
		return "max_time", nil
	case sessionFieldDuration:
		return "duration", nil
	case sessionFieldEventCount:
		return "event_count", nil
	case "session.landing_url":
		return "landing_url", nil
	case "session.referrer":
		return "referrer", nil
	case "session.referring_domain":
		return "referring_domain", nil
	case "session.utm_source":
		return "utm_source", nil
	case "session.utm_medium":
		return "utm_medium", nil
	case "session.utm_campaign":
		return "utm_campaign", nil
	case "session.utm_term":
		return "utm_term", nil
	case "session.utm_content":
		return "utm_content", nil
	case "session.gclid":
		return "gclid", nil
	case "session.fbclid":
		return "fbclid", nil
	case "session.language":
		return "language", nil
	case "session.timezone":
		return "timezone", nil
	case "session.ingest_origin":
		return "ingest_origin", nil
	case "session.geo_source":
		return "geo_source", nil
	case "session.country":
		return "country", nil
	case "session.region":
		return "region", nil
	case "session.region_code":
		return "region_code", nil
	case "session.city":
		return "city", nil
	case "session.continent":
		return "continent", nil
	case "session.geo_timezone":
		return "geo_timezone", nil
	case "session.metro_code":
		return "metro_code", nil
	case "session.postal_code":
		return "postal_code", nil
	case "session.latitude":
		return "latitude", nil
	case "session.longitude":
		return "longitude", nil
	case "session.first_event":
		return "first_event", nil
	case "session.last_event":
		return "last_event", nil
	case "session.exit_url":
		return "exit_url", nil
	case "session.landing_path":
		return "landing_path", nil
	case "session.landing_path_clean":
		return "landing_path_clean", nil
	case "session.exit_path":
		return "exit_path", nil
	case "session.exit_path_clean":
		return "exit_path_clean", nil
	case "session.landing_hostname":
		return "landing_hostname", nil
	default:
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
}

func resolveSessionFieldWithPrefix(field, prefix string) (string, error) {
	alias, err := sessionFieldAlias(field)
	if err != nil {
		return "", err
	}
	return prefix + alias, nil
}

func resolveSessionNumericFieldWithPrefix(field, prefix string) (string, error) {
	switch field {
	case sessionFieldDuration, sessionFieldEventCount:
		alias, err := sessionFieldAlias(field)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("toFloat64(%s%s)", prefix, alias), nil
	default:
		resolved, err := resolveSessionFieldWithPrefix(field, prefix)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("toFloat64OrNull(%s)", resolved), nil
	}
}

func resolveSessionMapContainsFieldWithPrefix(field, prefix string) (expr string, isMapField bool, err error) {
	switch field {
	case sessionFieldDuration:
		return prefix + "duration > 0", true, nil
	case sessionFieldEventCount:
		return prefix + "event_count > 0", true, nil
	case sessionFieldStartTime, sessionFieldEndTime:
		alias, resolveErr := sessionFieldAlias(field)
		if resolveErr != nil {
			return "", false, resolveErr
		}
		return "isNotNull(" + prefix + alias + ")", true, nil
	default:
		col, resolveErr := resolveSessionFieldWithPrefix(field, prefix)
		if resolveErr != nil {
			return "", false, resolveErr
		}
		return col + " != ''", true, nil
	}
}

func resolveUserLastSessionFieldWithPrefix(field, prefix string) (string, error) {
	sessionField, err := userLastSessionToSessionField(field)
	if err != nil {
		return "", err
	}
	alias, err := sessionFieldAlias(sessionField)
	if err != nil {
		return "", err
	}
	return prefix + alias, nil
}

func resolveUserLastSessionNumericFieldWithPrefix(field, prefix string) (string, error) {
	sessionField, err := userLastSessionToSessionField(field)
	if err != nil {
		return "", err
	}
	return resolveSessionNumericFieldWithPrefix(sessionField, prefix)
}

func resolveUserLastSessionMapContainsFieldWithPrefix(field, prefix string) (expr string, isMapField bool, err error) {
	sessionField, err := userLastSessionToSessionField(field)
	if err != nil {
		return "", false, err
	}
	return resolveSessionMapContainsFieldWithPrefix(sessionField, prefix)
}

func resolveFieldWithJoins(field, distinctExpr, profilePrefix, sessionPrefix, userLastSessionPrefix string) (string, error) {
	field = canonicalizeField(field)
	if sessionPrefix != "" && isSessionField(field) {
		return resolveSessionFieldWithPrefix(field, sessionPrefix)
	}
	if userLastSessionPrefix != "" && isUserLastSessionField(field) {
		return resolveUserLastSessionFieldWithPrefix(field, userLastSessionPrefix)
	}
	switch {
	case field == fieldDistinctID:
		return distinctExpr, nil
	case field == fieldUserEmail:
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		return profilePrefix + "email", nil
	case field == fieldUserEmailDomain:
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		return profilePrefix + "email_domain", nil
	case field == fieldUserFirstSeen:
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		return profilePrefix + "first_seen", nil
	case field == fieldUserLastSeen:
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		return profilePrefix + "last_seen", nil
	case strings.HasPrefix(field, "user."):
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("%suser_properties['%s']", profilePrefix, escapeValue(key)), nil
	default:
		return resolveField(field)
	}
}

func resolveNumericFieldWithJoins(field, distinctExpr, profilePrefix, sessionPrefix, userLastSessionPrefix string) (string, error) {
	field = canonicalizeField(field)
	if sessionPrefix != "" && isSessionField(field) {
		return resolveSessionNumericFieldWithPrefix(field, sessionPrefix)
	}
	if userLastSessionPrefix != "" && isUserLastSessionField(field) {
		return resolveUserLastSessionNumericFieldWithPrefix(field, userLastSessionPrefix)
	}
	switch {
	case field == fieldDistinctID:
		return fmt.Sprintf("toFloat64OrNull(%s)", distinctExpr), nil
	case strings.HasPrefix(field, "user."):
		if profilePrefix == "" {
			return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		escapedKey := escapeValue(key)
		return fmt.Sprintf(
			"if(mapContains(%[1]suser_properties_num, '%[2]s'), %[1]suser_properties_num['%[2]s'], toFloat64OrNull(%[1]suser_properties['%[2]s']))",
			profilePrefix,
			escapedKey,
		), nil
	default:
		return resolveNumericField(field)
	}
}

func resolveMapContainsFieldWithJoins(field, profilePrefix, sessionPrefix, userLastSessionPrefix string) (expr string, isMapField bool, err error) {
	field = canonicalizeField(field)
	if sessionPrefix != "" && isSessionField(field) {
		return resolveSessionMapContainsFieldWithPrefix(field, sessionPrefix)
	}
	if userLastSessionPrefix != "" && isUserLastSessionField(field) {
		return resolveUserLastSessionMapContainsFieldWithPrefix(field, userLastSessionPrefix)
	}
	switch {
	case field == fieldUserEmail || field == fieldUserEmailDomain || field == fieldUserFirstSeen || field == fieldUserLastSeen:
		return "", false, nil
	case strings.HasPrefix(field, "user."):
		if profilePrefix == "" {
			return "", false, fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
		}
		key := strings.TrimPrefix(field, "user.")
		if !validKeyRe.MatchString(key) || len(key) > 256 {
			return "", false, fmt.Errorf("%w: %s", ErrInvalidPropertyKey, key)
		}
		return fmt.Sprintf("mapContains(%suser_properties, '%s')", profilePrefix, escapeValue(key)), true, nil
	default:
		return resolveMapContainsField(field)
	}
}

func resolveGroupByFieldsWithResolver(fields []string, resolveFieldFn fieldResolverFn) (selectCols, groupCols []string, err error) {
	for _, f := range fields {
		if IsGranularity(f) {
			sqlExpr, alias := granularityToSQL(f)
			timeExpr, resolveErr := resolveFieldFn(fieldTime)
			if resolveErr != nil {
				err = resolveErr
				return
			}
			sqlExpr = strings.Replace(sqlExpr, "(time)", "("+timeExpr+")", 1)
			selectCols = append(selectCols, fmt.Sprintf("%s AS %s", sqlExpr, alias))
			groupCols = append(groupCols, alias)
			continue
		}

		resolved, e := resolveFieldFn(f)
		if e != nil {
			err = e
			return
		}
		alias := breakdownAlias(f, len(selectCols))
		selectCols = append(selectCols, fmt.Sprintf("%s AS %s", resolved, alias))
		groupCols = append(groupCols, resolved)
	}
	return
}

func compileTimeRangeForColumn(tr *TimeRangeStage, column string) (string, error) {
	if tr.Last != "" {
		clause, err := compileDuration(tr.Last)
		if err != nil {
			return "", err
		}
		return strings.ReplaceAll(clause, "time", column), nil
	}
	if tr.From != "" && tr.To != "" {
		for _, dt := range []string{tr.From, tr.To} {
			if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}:\d{2})?$`).MatchString(dt) {
				return "", fmt.Errorf("%w: %s", ErrInvalidDatetime, dt)
			}
		}
		return fmt.Sprintf("%s >= '%s' AND %s < '%s'", column, escapeValue(tr.From), column, escapeValue(tr.To)), nil
	}
	if tr.Shortcut != "" {
		clause, err := compileShortcut(tr.Shortcut)
		if err != nil {
			return "", err
		}
		return strings.ReplaceAll(clause, "time", column), nil
	}
	return "", ErrInvalidTimeRange
}

// --- Extracted stages struct ---

// stages holds the typed stages extracted from a query pipeline.
type stages struct {
	timeRange *TimeRangeStage
	agg       *AggregateStage
	window    *WindowStage
	depth     *DepthStage
	sort      *SortStage
	limit     *LimitStage
	groupBy   *GroupByStage
	latest    *LatestStage
	wheres    []*WhereStage
	list      bool
}

// extractStages pulls typed stages from the query into a struct.
func extractStages(q *Query) stages {
	var s stages
	for _, st := range q.Stages {
		switch v := st.(type) {
		case *WhereStage:
			s.wheres = append(s.wheres, v)
		case *TimeRangeStage:
			s.timeRange = v
		case *AggregateStage:
			s.agg = v
		case *ListStage:
			s.list = true
		case *WindowStage:
			s.window = v
		case *DepthStage:
			s.depth = v
		case *SortStage:
			s.sort = v
		case *LimitStage:
			s.limit = v
		case *GroupByStage:
			s.groupBy = v
		case *LatestStage:
			s.latest = v
		}
	}
	return s
}

// --- Compile entry point ---

// Compile translates a parsed Query AST into a CompiledQuery containing
// ClickHouse SQL, bind parameters, and the result mode.
func Compile(q *Query, projectID string, defaultLimit, defaultOffset int) (*CompiledQuery, error) {
	return CompileWithOptions(q, projectID, defaultLimit, defaultOffset, CompileOptions{})
}

// CompileWithOptions translates a parsed Query AST using the given options.
func CompileWithOptions(q *Query, projectID string, defaultLimit, defaultOffset int, opts CompileOptions) (*CompiledQuery, error) {
	compiled, err := compileSource(q, projectID, defaultLimit, defaultOffset, opts)
	if err != nil {
		return nil, err
	}
	if len(compiled.SQL) > maxSQLBytes {
		return nil, fmt.Errorf("%w: its SQL has %d bytes, and the maximum is %d. Use fewer conditions, shorter value lists or several queries", ErrTooLarge, len(compiled.SQL), maxSQLBytes)
	}
	return compiled, nil
}

func compileSource(q *Query, projectID string, defaultLimit, defaultOffset int, opts CompileOptions) (*CompiledQuery, error) {
	if defaultLimit <= 0 {
		defaultLimit = 100
	}
	defaultLimit = clampQueryLimit(defaultLimit)

	switch src := q.Source.(type) {
	case *EventSource:
		compiled, err := compileEvent(q, src, projectID, defaultLimit, defaultOffset, opts)
		if err != nil {
			return nil, err
		}
		applyFinalExecutionHints(compiled, q, src.EventType != "")
		return compiled, nil
	case *FunnelSource:
		return compileFunnel(q, src, projectID, opts)
	case *RetentionSource:
		return compileRetention(q, src, projectID, opts)
	case *PathSource:
		return compilePath(q, src, projectID, opts)
	case *SessionSource:
		return compileSession(q, projectID, defaultLimit)
	case *LifecycleSource:
		return compileLifecycle(q, src, projectID, opts)
	case *StickinessSource:
		compiled, err := compileStickiness(q, src, projectID, opts)
		if err != nil {
			return nil, err
		}
		applyFinalExecutionHints(compiled, q, true)
		return compiled, nil
	case *UserSource:
		compiled, err := compileUser(q, src, projectID, defaultLimit, opts)
		if err != nil {
			return nil, err
		}
		applyFinalExecutionHints(compiled, q, false)
		return compiled, nil
	case *UsersSource:
		return compileUsers(q, projectID, defaultLimit, defaultOffset)
	case *FormulaSource:
		return compileFormula(q, src, projectID, defaultLimit, opts)
	case *FieldsSource:
		return compileFields(q, projectID)
	case *InspectSource:
		return compileInspect(q, src, projectID)
	case *ChoiceSource:
		return compileChoiceExposureRecords(q, src.Key, defaultLimit)
	default:
		return nil, ErrUnknownSourceType
	}
}

func applyFinalExecutionHints(compiled *CompiledQuery, q *Query, exactEventSource bool) {
	// With FINAL, ClickHouse's exact skip-index mode can expand a range already
	// narrowed by (project_id, event_type, time) back to most of the partition.
	// An exact event type has strong primary-key pruning; unconstrained event
	// scans still benefit substantially from the bloom indexes.
	compiled.Hints.DisableSkipIndexesUnderFinal = exactEventSource || hasConjunctiveEventTypeEquality(q.Stages)
}

func hasConjunctiveEventTypeEquality(queryStages []Stage) bool {
	for _, stage := range queryStages {
		where, ok := stage.(*WhereStage)
		if ok && whereHasConjunctiveEventTypeEquality(where) {
			return true
		}
	}
	return false
}

func whereHasConjunctiveEventTypeEquality(where *WhereStage) bool {
	if slices.Contains(where.Operators, "or") {
		return false
	}
	for _, condition := range where.Conditions {
		if condition.Group != nil && whereHasConjunctiveEventTypeEquality(condition.Group) {
			return true
		}
		if condition.Group == nil && condition.Field == "event_type" && condition.Operator == "=" {
			return true
		}
	}
	return false
}

func clampQueryLimit(limit int) int {
	if limit > maxQueryLimit {
		return maxQueryLimit
	}
	return limit
}

// limitOr returns the query's own limit, or the source's usual one.
func limitOr(stage *LimitStage, usual int) int {
	if stage == nil {
		return usual
	}
	return clampQueryLimit(stage.N)
}

// limitClause limits a source that otherwise returns every row it has. The
// server refuses too many rows, so a part is never taken for the whole.
func limitClause(stage *LimitStage) string {
	if stage == nil {
		return ""
	}
	return fmt.Sprintf("\nLIMIT %d", clampQueryLimit(stage.N))
}

type fieldResolverFn func(field string) (string, error)
type numericFieldResolverFn func(field string) (string, error)
type mapContainsResolverFn func(field string) (expr string, isMapField bool, err error)

func compileWhereStageWithResolvers(
	ws *WhereStage,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
	resolveMapContainsFieldFn mapContainsResolverFn,
) (string, error) {
	if len(ws.Conditions) == 0 {
		return "1=1", nil
	}
	var parts []string
	for i, cond := range ws.Conditions {
		clause, err := compileConditionWithResolvers(&cond, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if err != nil {
			return "", err
		}
		if i > 0 && i-1 < len(ws.Operators) {
			op := strings.ToUpper(ws.Operators[i-1])
			parts = append(parts, op)
		}
		parts = append(parts, clause)
	}
	return strings.Join(parts, " "), nil
}

func compileConditionWithResolvers(
	c *WhereCondition,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
	resolveMapContainsFieldFn mapContainsResolverFn,
) (string, error) {
	if c.Group != nil {
		inner, err := compileWhereStageWithResolvers(c.Group, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if err != nil {
			return "", err
		}
		return "(" + inner + ")", nil
	}

	col, err := resolveFieldFn(c.Field)
	if err != nil {
		return "", err
	}
	switch c.Operator {
	case "=", "!=":
		return fmt.Sprintf("%s %s '%s'", col, c.Operator, escapeValue(c.Value)), nil
	case ">", "<", ">=", "<=":
		numericValue, parseErr := strconv.ParseFloat(c.Value, 64)
		if parseErr == nil {
			numericCol, numericErr := resolveNumericFieldFn(c.Field)
			if numericErr == nil {
				return fmt.Sprintf("%s %s %s",
					numericCol, c.Operator, strconv.FormatFloat(numericValue, 'f', -1, 64)), nil
			}
		}
		return fmt.Sprintf("%s %s '%s'", col, c.Operator, escapeValue(c.Value)), nil
	case "~":
		return fmt.Sprintf("match(%s, '%s')", col, escapeValue(c.Value)), nil
	case "!~":
		return fmt.Sprintf("NOT match(%s, '%s')", col, escapeValue(c.Value)), nil
	case "in":
		vals := make([]string, len(c.Values))
		for i, v := range c.Values {
			vals[i] = fmt.Sprintf("'%s'", escapeValue(v))
		}
		return fmt.Sprintf("%s IN (%s)", col, strings.Join(vals, ", ")), nil
	case "not in":
		vals := make([]string, len(c.Values))
		for i, v := range c.Values {
			vals[i] = fmt.Sprintf("'%s'", escapeValue(v))
		}
		return fmt.Sprintf("%s NOT IN (%s)", col, strings.Join(vals, ", ")), nil
	case "contains":
		return fmt.Sprintf("position(%s, '%s') > 0", col, escapeValue(c.Value)), nil
	case "not contains":
		return fmt.Sprintf("position(%s, '%s') = 0", col, escapeValue(c.Value)), nil
	case "exists":
		mapContainsExpr, isMapField, mapContainsErr := resolveMapContainsFieldFn(c.Field)
		if mapContainsErr != nil {
			return "", mapContainsErr
		}
		if isMapField {
			return mapContainsExpr, nil
		}
		return fmt.Sprintf("%s != ''", col), nil
	case "not exists":
		mapContainsExpr, isMapField, mapContainsErr := resolveMapContainsFieldFn(c.Field)
		if mapContainsErr != nil {
			return "", mapContainsErr
		}
		if isMapField {
			return fmt.Sprintf("NOT %s", mapContainsExpr), nil
		}
		return fmt.Sprintf("%s = ''", col), nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedOperator, c.Operator)
	}
}

func compileTimeRange(tr *TimeRangeStage) (string, error) {
	if tr.Last != "" {
		return compileDuration(tr.Last)
	}
	if tr.From != "" && tr.To != "" {
		for _, dt := range []string{tr.From, tr.To} {
			if !regexp.MustCompile(`^\d{4}-\d{2}-\d{2}(T\d{2}:\d{2}:\d{2})?$`).MatchString(dt) {
				return "", fmt.Errorf("%w: %s", ErrInvalidDatetime, dt)
			}
		}
		return fmt.Sprintf("time >= '%s' AND time < '%s'", escapeValue(tr.From), escapeValue(tr.To)), nil
	}
	if tr.Shortcut != "" {
		return compileShortcut(tr.Shortcut)
	}
	return "", ErrInvalidTimeRange
}

func compileDuration(dur string) (string, error) {
	interval, err := durationToInterval(dur)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("time >= now() - INTERVAL %s", interval), nil
}

func compileShortcut(shortcut string) (string, error) {
	switch shortcut {
	case "today":
		return "time >= toStartOfDay(now())", nil
	case "yesterday":
		return "time >= toStartOfDay(now()) - INTERVAL 1 DAY AND time < toStartOfDay(now())", nil
	case "this week":
		return "time >= toMonday(now())", nil
	case "this month":
		return "time >= toStartOfMonth(now())", nil
	case "this quarter":
		return "time >= toStartOfQuarter(now())", nil
	case "this year":
		return "time >= toStartOfYear(now())", nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnknownTimeShortcut, shortcut)
	}
}

// parseDuration splits a duration such as 7d into its number and unit. Before
// 1970 ClickHouse's times wrap around, so a longer duration would find nothing.
func parseDuration(dur string) (n int, unit durationUnit, err error) {
	matches := durationRegex.FindStringSubmatch(dur)
	if matches == nil {
		return 0, unit, fmt.Errorf("%w: %s", ErrInvalidDuration, dur)
	}
	unit, ok := durationUnits[matches[2]]
	if !ok {
		return 0, unit, fmt.Errorf("%w: %s", ErrInvalidDurationUnit, matches[2])
	}
	n, err = strconv.Atoi(matches[1])
	if err != nil || n > maxDurationSeconds/unit.seconds {
		return 0, unit, fmt.Errorf("%w: %s", ErrDurationTooLong, dur)
	}
	return n, unit, nil
}

const maxDurationSeconds = 50 * 365 * 24 * 60 * 60

type durationUnit struct {
	sql     string
	seconds int
}

//nolint:gochecknoglobals // constant after initialization
var durationUnits = map[string]durationUnit{
	"m": {"MINUTE", 60},
	"h": {"HOUR", 60 * 60},
	"d": {"DAY", 24 * 60 * 60},
	"w": {"WEEK", 7 * 24 * 60 * 60},
}

func durationToSeconds(dur string) (int, error) {
	n, unit, err := parseDuration(dur)
	return n * unit.seconds, err
}

func durationToInterval(dur string) (string, error) {
	n, unit, err := parseDuration(dur)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("%d %s", n, unit.sql), nil
}

func granularityToSQL(g string) (sqlExpr, alias string) {
	switch g {
	case granularityHour:
		return "toStartOfHour(time)", granularityHour
	case granularityDay:
		return "toStartOfDay(time)", granularityDay
	case granularityWeek:
		return "toMonday(time)", granularityWeek
	case granularityMonth:
		return "toStartOfMonth(time)", granularityMonth
	case granularityQuarter:
		return "toStartOfQuarter(time)", granularityQuarter
	default:
		return "", ""
	}
}

//nolint:gocyclo // Simple flat switch on field names; no real branching complexity.
func sessionFieldAggregateExpr(field string) (string, error) {
	switch field {
	case sessionFieldStartTime:
		return "min(sa.min_time) AS min_time", nil
	case sessionFieldEndTime:
		return "max(sa.max_time) AS max_time", nil
	case sessionFieldDuration:
		return "dateDiff('second', min(sa.min_time), max(sa.max_time)) AS duration", nil
	case sessionFieldEventCount:
		return "sum(sa.event_count) AS event_count", nil
	case "session.landing_url":
		return "argMinMerge(sa.landing_url) AS landing_url", nil
	case "session.referrer":
		return "argMinMerge(sa.referrer) AS referrer", nil
	case "session.referring_domain":
		return "argMinMerge(sa.referring_domain) AS referring_domain", nil
	case "session.utm_source":
		return "argMinMerge(sa.utm_source) AS utm_source", nil
	case "session.utm_medium":
		return "argMinMerge(sa.utm_medium) AS utm_medium", nil
	case "session.utm_campaign":
		return "argMinMerge(sa.utm_campaign) AS utm_campaign", nil
	case "session.utm_term":
		return "argMinMerge(sa.utm_term) AS utm_term", nil
	case "session.utm_content":
		return "argMinMerge(sa.utm_content) AS utm_content", nil
	case "session.gclid":
		return "argMinMerge(sa.gclid) AS gclid", nil
	case "session.fbclid":
		return "argMinMerge(sa.fbclid) AS fbclid", nil
	case "session.language":
		return "argMinMerge(sa.language) AS language", nil
	case "session.timezone":
		return "argMinMerge(sa.timezone) AS timezone", nil
	case "session.ingest_origin":
		return "argMinMerge(sa.ingest_origin) AS ingest_origin", nil
	case "session.geo_source":
		return "argMinMerge(sa.geo_source) AS geo_source", nil
	case "session.country":
		return "argMinMerge(sa.country) AS country", nil
	case "session.region":
		return "argMinMerge(sa.region) AS region", nil
	case "session.region_code":
		return "argMinMerge(sa.region_code) AS region_code", nil
	case "session.city":
		return "argMinMerge(sa.city) AS city", nil
	case "session.continent":
		return "argMinMerge(sa.continent) AS continent", nil
	case "session.geo_timezone":
		return "argMinMerge(sa.geo_timezone) AS geo_timezone", nil
	case "session.metro_code":
		return "argMinMerge(sa.metro_code) AS metro_code", nil
	case "session.postal_code":
		return "argMinMerge(sa.postal_code) AS postal_code", nil
	case "session.latitude":
		return "argMinMerge(sa.latitude) AS latitude", nil
	case "session.longitude":
		return "argMinMerge(sa.longitude) AS longitude", nil
	case "session.first_event":
		return "argMinMerge(sa.first_event) AS first_event", nil
	case "session.last_event":
		return "argMaxMerge(sa.last_event) AS last_event", nil
	case "session.exit_url":
		return "argMaxMerge(sa.exit_url) AS exit_url", nil
	case "session.landing_path":
		return "argMinMerge(sa.landing_path) AS landing_path", nil
	case "session.landing_path_clean":
		return "argMinMerge(sa.landing_path_clean) AS landing_path_clean", nil
	case "session.exit_path":
		return "argMaxMerge(sa.exit_path) AS exit_path", nil
	case "session.exit_path_clean":
		return "argMaxMerge(sa.exit_path_clean) AS exit_path_clean", nil
	case "session.landing_hostname":
		return "argMinMerge(sa.landing_hostname) AS landing_hostname", nil
	default:
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
}

func normalizeSessionFieldSet(fields map[string]struct{}, includeMaxTime bool) (map[string]struct{}, error) {
	out := map[string]struct{}{
		sessionFieldStartTime: {},
	}
	if includeMaxTime {
		out[sessionFieldEndTime] = struct{}{}
	}
	for field := range fields {
		if !isSessionField(field) {
			continue
		}
		_, aliasErr := sessionFieldAlias(field)
		if aliasErr != nil {
			return nil, aliasErr
		}
		out[field] = struct{}{}
	}
	return out, nil
}

func buildSessionsSubquery(sessionFields map[string]struct{}, includeIdentity bool) (string, error) {
	normalizedFields, err := normalizeSessionFieldSet(sessionFields, includeIdentity)
	if err != nil {
		return "", err
	}

	sortedFields := make([]string, 0, len(normalizedFields))
	for field := range normalizedFields {
		sortedFields = append(sortedFields, field)
	}
	sort.Strings(sortedFields)

	selectCols := []string{
		"sa.project_id",
		"sa.session_id",
	}
	hasDuration := false
	hasEventCount := false
	hasStart := false
	for _, field := range sortedFields {
		switch field {
		case sessionFieldDuration:
			hasDuration = true
			continue
		case sessionFieldEventCount:
			hasEventCount = true
			continue
		case sessionFieldStartTime:
			hasStart = true
		}
		col, exprErr := sessionFieldAggregateExpr(field)
		if exprErr != nil {
			return "", exprErr
		}
		selectCols = append(selectCols, col)
	}
	if !hasStart {
		selectCols = append(selectCols, "min(sa.min_time) AS min_time")
	}
	if hasDuration {
		selectCols = append(selectCols, "dateDiff('second', min(sa.min_time), max(sa.max_time)) AS duration")
	}
	if hasEventCount {
		selectCols = append(selectCols, "sum(sa.event_count) AS event_count")
	}

	if includeIdentity {
		selectCols = append(selectCols,
			"argMinMerge(sa.first_user_id) AS first_user_id",
			"argMinMerge(sa.first_device_id) AS first_device_id",
		)
	}

	// sessions_agg is AggregatingMergeTree ordered by (project_id, session_id).
	// GROUP BY with *Merge already folds unmerged parts identically to FINAL,
	// and omitting FINAL lets optimize_aggregation_in_order stream in O(1) memory.
	sql := fmt.Sprintf(`SELECT
	%s
FROM sessions_agg AS sa
WHERE sa.project_id = {projectID:UUID}
GROUP BY sa.project_id, sa.session_id`, strings.Join(selectCols, ",\n\t"))
	return sql, nil
}

func buildUserLastSessionSubquery(fields map[string]struct{}) (string, error) {
	sessionFields := make(map[string]struct{}, len(fields))
	aliases := make([]string, 0, len(fields))
	for field := range fields {
		sessionField, err := userLastSessionToSessionField(field)
		if err != nil {
			return "", err
		}
		sessionFields[sessionField] = struct{}{}
		alias, err := sessionFieldAlias(sessionField)
		if err != nil {
			return "", err
		}
		aliases = append(aliases, alias)
	}
	sort.Strings(aliases)

	sessionSQL, err := buildSessionsSubquery(sessionFields, true)
	if err != nil {
		return "", err
	}

	var argMaxCols []string
	for _, alias := range aliases {
		argMaxCols = append(argMaxCols, fmt.Sprintf("argMax(sess.%s, tuple(sess.max_time, sess.min_time, sess.session_id)) AS %s", alias, alias))
	}
	selectSuffix := ""
	if len(argMaxCols) > 0 {
		selectSuffix = ",\n    " + strings.Join(argMaxCols, ",\n    ")
	}

	// Each session_id is unique in sess, so argMax over (max_time, min_time, session_id)
	// picks the exact same latest session as row_number() without sorting every session in memory.
	sql := fmt.Sprintf(`SELECT
    coalesce(nullIf(sess.first_user_id, ''), nullIf(mapped_user_id, ''), nullIf(sess.first_device_id, '')) AS distinct_id%s
FROM (%s) sess
LEFT JOIN (
    SELECT device_id, user_id AS mapped_user_id
    FROM device_user_map FINAL
    WHERE project_id = {projectID:UUID}
) m
ON sess.first_device_id = m.device_id AND sess.first_device_id != ''
WHERE coalesce(nullIf(sess.first_user_id, ''), nullIf(mapped_user_id, ''), nullIf(sess.first_device_id, '')) != ''
GROUP BY distinct_id`, selectSuffix, sessionSQL)
	return sql, nil
}

func collectFieldsFromStages(st *stages, agg *AggregateStage, includeGroupByStage bool) []string {
	var fields []string
	add := func(field string) {
		if field != "" && !IsGranularity(field) {
			fields = append(fields, field)
		}
	}

	if agg != nil {
		add(agg.Field)
		for _, g := range agg.GroupBy {
			add(g)
		}
	}
	if st.sort != nil {
		add(st.sort.Field)
	}
	if includeGroupByStage && st.groupBy != nil {
		for _, f := range st.groupBy.Fields {
			add(f)
		}
	}
	for _, ws := range st.wheres {
		walkWhereStageFields(ws, add)
	}
	return fields
}

// usedInSQL are the names by which a compiled query, or the answer made from it,
// refers to its own columns. A property's column must not take one.
var usedInSQL = regexp.MustCompile(`^(?i:event_type|event_properties|time|distinct_id|mapped_user_id|null|` +
	`count|unique_count|total|average|(min|max|median)_value|p9[059]|value|metric|` +
	`users|level|evts|_wl_.*|t\d+|cohort_.*|minute|hour|day|week|month|quarter|year)$`)

// breakdownAlias names the column of a group. It is what the answer shows.
func breakdownAlias(field string, idx int) string {
	field, property := strings.CutPrefix(field, "event_properties.")
	if property && usedInSQL.MatchString(field) {
		return "event_properties_" + field
	}
	alias := strings.ReplaceAll(field, ".", "_")
	alias = strings.ReplaceAll(alias, "-", "_")
	alias = strings.ReplaceAll(alias, " ", "_")
	if alias == "" || alias == "*" {
		return fmt.Sprintf("b%d", idx)
	}
	first := alias[0]
	if (first < 'a' || first > 'z') && (first < 'A' || first > 'Z') && first != '_' {
		return fmt.Sprintf("b%d", idx)
	}
	return alias
}

func ternaryPrefix(cond bool, value string) string {
	if cond {
		return value
	}
	return ""
}

type joinNeeds struct {
	profileCols         map[string]struct{}
	sessionRefs         map[string]struct{}
	userLastSessionRefs map[string]struct{}
	needProfile         bool
	needSessions        bool
	needUserLastSession bool
	needEventMaps       bool
}

func isEventMapField(field string) bool {
	f := canonicalizeField(field)
	return strings.HasPrefix(f, "event_properties.") || strings.HasPrefix(f, "user_properties.")
}

func addProfileCols(cols map[string]struct{}, field string) {
	f := canonicalizeField(field)
	switch {
	case f == fieldUserEmail:
		cols["email"] = struct{}{}
	case f == fieldUserEmailDomain:
		cols["email_domain"] = struct{}{}
	case f == fieldUserFirstSeen:
		cols["first_seen"] = struct{}{}
	case f == fieldUserLastSeen:
		cols["last_seen"] = struct{}{}
	case strings.HasPrefix(f, "user."):
		cols["user_properties"] = struct{}{}
		cols["user_properties_num"] = struct{}{}
	}
}

func buildUserProfilesSubquery(profileCols map[string]struct{}, extraWhere string) string {
	cols := make([]string, 0, len(profileCols)+1)
	cols = append(cols, "user_id")
	if len(profileCols) > 0 {
		extra := make([]string, 0, len(profileCols))
		for c := range profileCols {
			extra = append(extra, c)
		}
		sort.Strings(extra)
		cols = append(cols, extra...)
	}
	where := projectIDPredicate
	if extraWhere != "" {
		where += " AND " + extraWhere
	}
	return fmt.Sprintf("SELECT %s FROM user_profiles FINAL WHERE %s", strings.Join(cols, ", "), where)
}

func detectJoinNeeds(fields []string) joinNeeds {
	out := joinNeeds{
		profileCols:         make(map[string]struct{}),
		sessionRefs:         make(map[string]struct{}),
		userLastSessionRefs: make(map[string]struct{}),
	}
	for _, field := range fields {
		if isEventMapField(field) {
			out.needEventMaps = true
		}
		if strings.HasPrefix(field, "user.") {
			out.needProfile = true
			addProfileCols(out.profileCols, field)
		}
		if isSessionField(field) {
			out.needSessions = true
			out.sessionRefs[field] = struct{}{}
		}
		if isUserLastSessionField(field) {
			out.needUserLastSession = true
			out.userLastSessionRefs[field] = struct{}{}
		}
	}
	return out
}

func metricExprWithResolvers(
	funcName, field string,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
) (expr, alias string, err error) {
	switch funcName {
	case funcCount:
		return "count()", funcCount, nil
	case funcUnique:
		if field == "" {
			field = fieldUserID
		}
		resolved, resolveErr := resolveFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("uniqExact(%s)", resolved), "unique_count", nil
	case funcSum:
		if field == "" {
			return "", "", fmt.Errorf("%w: sum", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(sum(%s), 0)", resolved), "total", nil
	case funcAvg:
		if field == "" {
			return "", "", fmt.Errorf("%w: avg", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(avg(%s), 0)", resolved), "average", nil
	case "min":
		if field == "" {
			return "", "", fmt.Errorf("%w: min", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(min(%s), 0)", resolved), "min_value", nil
	case "max":
		if field == "" {
			return "", "", fmt.Errorf("%w: max", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(max(%s), 0)", resolved), "max_value", nil
	case "median":
		if field == "" {
			return "", "", fmt.Errorf("%w: median", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(median(%s), 0)", resolved), "median_value", nil
	case "p90":
		if field == "" {
			return "", "", fmt.Errorf("%w: p90", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(quantile(0.90)(%s), 0)", resolved), "p90", nil
	case "p95":
		if field == "" {
			return "", "", fmt.Errorf("%w: p95", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(quantile(0.95)(%s), 0)", resolved), "p95", nil
	case "p99":
		if field == "" {
			return "", "", fmt.Errorf("%w: p99", ErrFieldRequired)
		}
		resolved, resolveErr := resolveNumericFieldFn(field)
		if resolveErr != nil {
			return "", "", resolveErr
		}
		return fmt.Sprintf("coalesce(quantile(0.99)(%s), 0)", resolved), "p99", nil
	default:
		return "", "", fmt.Errorf("%w: %s", ErrUnknownAggregateFunc, funcName)
	}
}

// --- Event queries ---

type eventIdentityNeeds struct {
	profileCols         map[string]struct{}
	sessionRefs         map[string]struct{}
	userLastSessionRefs map[string]struct{}
	needIdentity        bool
	needProfile         bool
	needSessions        bool
	needUserLastSession bool
	needEventMaps       bool
}

func walkWhereStageFields(ws *WhereStage, visit func(field string)) {
	var walk func(*WhereStage)
	walk = func(stage *WhereStage) {
		if stage == nil {
			return
		}
		for i := range stage.Conditions {
			cond := stage.Conditions[i]
			if cond.Group != nil {
				walk(cond.Group)
				continue
			}
			visit(cond.Field)
		}
	}
	walk(ws)
}

func detectEventIdentityNeeds(st *stages, agg *AggregateStage, extraFields ...string) eventIdentityNeeds {
	needIdentity := agg.Func == funcUnique && agg.Field == ""
	needProfile := false
	needSessions := false
	needUserLastSession := false
	needEventMaps := st.list
	profileCols := make(map[string]struct{})
	sessionRefs := make(map[string]struct{})
	userLastSessionRefs := make(map[string]struct{})

	checkField := func(field string) {
		if field == "" {
			return
		}
		if isEventMapField(field) {
			needEventMaps = true
		}
		if isSessionField(field) {
			needSessions = true
			sessionRefs[field] = struct{}{}
		}
		if isUserLastSessionField(field) {
			needUserLastSession = true
			userLastSessionRefs[field] = struct{}{}
		}
		if fieldNeedsEventIdentity(field) {
			needIdentity = true
		}
		if strings.HasPrefix(field, "user.") {
			needProfile = true
			addProfileCols(profileCols, field)
		}
	}

	checkField(agg.Field)
	if st.sort != nil {
		checkField(st.sort.Field)
	}
	for _, g := range agg.GroupBy {
		checkField(g)
	}
	for _, ws := range st.wheres {
		walkWhereStageFields(ws, checkField)
	}
	for _, field := range extraFields {
		checkField(field)
	}

	if needProfile {
		needIdentity = true
	}
	return eventIdentityNeeds{
		needIdentity:        needIdentity,
		needProfile:         needProfile,
		needSessions:        needSessions,
		needUserLastSession: needUserLastSession,
		needEventMaps:       needEventMaps,
		profileCols:         profileCols,
		sessionRefs:         sessionRefs,
		userLastSessionRefs: userLastSessionRefs,
	}
}

func eventResolvers(useIdentity, useProfile, useSessions, useUserLastSession bool) (fieldResolverFn, numericFieldResolverFn, mapContainsResolverFn) {
	distinctExpr := fieldDistinctID
	if useIdentity {
		distinctExpr = eventDistinctExpr
	}
	profilePrefix := ""
	if useProfile {
		profilePrefix = "uprof."
	}
	sessionPrefix := ""
	if useSessions {
		sessionPrefix = "sess."
	}
	userLastSessionPrefix := ""
	if useUserLastSession {
		userLastSessionPrefix = "uls."
	}
	resolveFieldFn := func(field string) (string, error) {
		if !useIdentity && !useProfile && !useSessions && !useUserLastSession {
			return resolveField(field)
		}
		return resolveFieldWithJoins(field, distinctExpr, profilePrefix, sessionPrefix, userLastSessionPrefix)
	}
	resolveNumericFieldFn := func(field string) (string, error) {
		if !useIdentity && !useProfile && !useSessions && !useUserLastSession {
			return resolveNumericField(field)
		}
		return resolveNumericFieldWithJoins(field, distinctExpr, profilePrefix, sessionPrefix, userLastSessionPrefix)
	}
	resolveMapContainsFieldFn := func(field string) (string, bool, error) {
		if !useIdentity && !useProfile && !useSessions && !useUserLastSession {
			return resolveMapContainsField(field)
		}
		return resolveMapContainsFieldWithJoins(field, profilePrefix, sessionPrefix, userLastSessionPrefix)
	}
	return resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn
}

func buildEventWhereClause(
	src *EventSource,
	st *stages,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
	resolveMapContainsFieldFn mapContainsResolverFn,
) (string, error) {
	whereParts := []string{eventProjectIDPredicate}
	if src.EventType != "" {
		whereParts = append(whereParts, fmt.Sprintf("event_type = '%s'", escapeValue(src.EventType)))
	}
	for _, ws := range st.wheres {
		clause, err := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if err != nil {
			return "", err
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	if st.timeRange != nil {
		tc, err := compileTimeRange(st.timeRange)
		if err != nil {
			return "", err
		}
		whereParts = append(whereParts, tc)
	} else {
		whereParts = append(whereParts, defaultTimeClause)
	}
	return strings.Join(whereParts, " AND "), nil
}

// dedupEventsSource replaces "events FINAL" when a low-memory instance reads Map
// columns (event_properties / user_properties). ClickHouse's ReplacingSorted FINAL
// opens every active part's Map reader simultaneously (~10 MiB per part); this
// split finds duplicate sorting keys first using only tiny key columns, reads
// non-duplicate rows sequentially one part at a time without FINAL, and runs FINAL
// only on the duplicate keys. Results are mathematically identical to events FINAL.
func dedupEventsSource(eventFilter, timeClause string) string {
	parts := []string{projectIDPredicate}
	if eventFilter != "" {
		parts = append(parts, eventFilter)
	}
	if timeClause != "" {
		parts = append(parts, timeClause)
	}
	baseWhere := strings.Join(parts, " AND ")
	//nolint:unqueryvet // ClickHouse's analyzer pushes only referenced columns through UNION ALL.
	return fmt.Sprintf(`(
    WITH _wl_resent AS MATERIALIZED (
        SELECT event_type, time, insert_id
        FROM events
        WHERE %[1]s
        GROUP BY project_id, event_type, time, insert_id
        HAVING count() > 1
    )
    SELECT * FROM events
    WHERE %[1]s AND (event_type, time, insert_id) NOT IN _wl_resent
    UNION ALL
    SELECT * FROM events FINAL
    WHERE %[1]s AND (event_type, time, insert_id) IN _wl_resent
) AS events`, baseWhere)
}

func buildEventFromClause(
	needIdentity, needProfile, needSessions, needUserLastSession bool,
	profileCols, sessionRefs, userLastSessionRefs map[string]struct{},
	lowMemMapScan bool, eventFilter, timeClause string,
) (string, error) {
	fromClause := "events FINAL"
	if lowMemMapScan {
		fromClause = dedupEventsSource(eventFilter, timeClause)
	}
	if needIdentity {
		fromClause += `
LEFT JOIN (
    SELECT device_id, user_id AS mapped_user_id
    FROM device_user_map FINAL
    WHERE project_id = {projectID:UUID}
) m
ON events.device_id = m.device_id AND events.device_id != ''`
	}
	if needProfile {
		fromClause += fmt.Sprintf(`
LEFT JOIN (
    %s
) AS uprof
ON uprof.user_id = coalesce(nullIf(events.user_id, ''), nullIf(mapped_user_id, ''))`,
			buildUserProfilesSubquery(profileCols, ""))
	}
	if needSessions {
		sessSQL, err := buildSessionsSubquery(sessionRefs, false)
		if err != nil {
			return "", err
		}
		fromClause += fmt.Sprintf(`
INNER JOIN (
    %s
) sess
ON events.session_id = sess.session_id`, sessSQL)
	}
	if needUserLastSession {
		ulsSQL, err := buildUserLastSessionSubquery(userLastSessionRefs)
		if err != nil {
			return "", err
		}
		fromClause += fmt.Sprintf(`
LEFT JOIN (
    %s
) uls
ON uls.distinct_id = %s`, ulsSQL, eventDistinctExpr)
	}
	return fromClause, nil
}

// resolveSortField finds the column of an aggregate answer that field names: a
// group, by its field or its column's name, or the metric.
func resolveSortField(field string, resolveFieldFn fieldResolverFn, groupBy []string, metricAlias string) (string, error) {
	resolved, err := resolveFieldFn(field)
	columns := make([]string, 0, len(groupBy)+1)
	for i, group := range groupBy {
		if IsGranularity(group) {
			_, alias := granularityToSQL(group)
			if field == alias || field == group {
				return alias, nil
			}
			columns = append(columns, alias)
			continue
		}
		expr, groupErr := resolveFieldFn(group)
		if groupErr != nil {
			return "", groupErr
		}
		if err == nil && resolved == expr || field == breakdownAlias(group, i) {
			return expr, nil
		}
		columns = append(columns, group)
	}
	if field == metricAlias {
		return metricAlias, nil
	}
	err = invalidSort(field, append(columns, metricAlias))
	if len(groupBy) == 0 {
		err = fmt.Errorf("%w. To sort the events or users themselves, add list", err)
	}
	return "", err
}

func invalidSort(field string, columns []string) error {
	return fmt.Errorf("%w: %q. This answer can be sorted by %s", ErrInvalidSortField, field, strings.Join(columns, ", "))
}

// applyAggregateOrderBy orders by the sort stage, or else by time, or else by the metric.
func applyAggregateOrderBy(sql string, sortStage *SortStage, resolveFieldFn fieldResolverFn, groupBy []string, metricAlias string) (string, error) {
	if sortStage != nil {
		resolved, err := resolveSortField(sortStage.Field, resolveFieldFn, groupBy, metricAlias)
		if err != nil {
			return "", err
		}
		return sql + fmt.Sprintf(" ORDER BY %s %s", resolved, strings.ToUpper(sortStage.Direction)), nil
	}
	for _, group := range slices.Backward(groupBy) {
		if IsGranularity(group) {
			_, alias := granularityToSQL(group)
			return sql + " ORDER BY " + alias, nil
		}
	}
	if len(groupBy) > 0 {
		sql += fmt.Sprintf(" ORDER BY %s DESC", metricAlias)
	}
	return sql, nil
}

// listOrder is the order of a list. Properties are stored as text, so one that
// holds numbers is ordered by them first.
func listOrder(sortStage *SortStage, resolveFieldFn fieldResolverFn, resolveNumericFieldFn numericFieldResolverFn, newest string) (string, error) {
	if sortStage == nil {
		return newest + " DESC", nil
	}
	direction := strings.ToUpper(sortStage.Direction)
	resolved, err := resolveFieldFn(sortStage.Field)
	if err != nil {
		return "", fmt.Errorf("%w: %q: %w", ErrInvalidSortField, sortStage.Field, err)
	}
	order := resolved + " " + direction
	if strings.Contains(resolved, "_properties[") {
		numeric, numericErr := resolveNumericFieldFn(sortStage.Field)
		if numericErr != nil {
			return "", numericErr
		}
		order = fmt.Sprintf("%s %s NULLS LAST, %s", numeric, direction, order)
	}
	return order, nil
}

func compileEvent(q *Query, src *EventSource, projectID string, defaultLimit, defaultOffset int, opts CompileOptions) (*CompiledQuery, error) {
	_ = projectID
	st := extractStages(q)

	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	if st.latest != nil {
		return compileEventLatest(src, &st, limit, defaultOffset, opts)
	}

	agg := st.agg
	// Default to count if no aggregation specified.
	if agg == nil {
		agg = &AggregateStage{Func: funcCount}
	}

	needs := detectEventIdentityNeeds(&st, agg)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
	)

	where, err := buildEventWhereClause(src, &st, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
	if err != nil {
		return nil, err
	}
	eventFilter := ""
	if src.EventType != "" {
		eventFilter = fmt.Sprintf("event_type = '%s'", escapeValue(src.EventType))
	}
	timeClause := defaultTimeClause
	if st.timeRange != nil {
		timeClause, err = compileTimeRange(st.timeRange)
		if err != nil {
			return nil, err
		}
	}
	fromClause, err := buildEventFromClause(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
		needs.profileCols,
		needs.sessionRefs,
		needs.userLastSessionRefs,
		opts.LowMemory && needs.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	if st.list {
		order, orderErr := listOrder(st.sort, resolveFieldFn, resolveNumericFieldFn, "events.time")
		if orderErr != nil {
			return nil, orderErr
		}
		sql := fmt.Sprintf(`SELECT
	events.insert_id AS insert_id, events.event_type AS event_type, events.time AS time,
	events.user_id AS user_id, events.device_id AS device_id, events.session_id AS session_id,
	events.event_properties AS event_properties, events.user_properties AS user_properties,
	events._ip AS _ip, events._browser AS _browser, events._browser_version AS _browser_version,
	events._os AS _os, events._os_version AS _os_version, events._device_type AS _device_type,
	events._platform AS _platform, events._library AS _library,
	events._ingest_origin AS _ingest_origin, events._geo_source AS _geo_source,
	events._geo_country AS _geo_country, events._geo_region AS _geo_region,
	events._geo_region_code AS _geo_region_code, events._geo_city AS _geo_city,
	events._geo_continent AS _geo_continent, events._geo_timezone AS _geo_timezone,
	events._geo_metro_code AS _geo_metro_code, events._geo_postal_code AS _geo_postal_code,
	events._geo_latitude AS _geo_latitude, events._geo_longitude AS _geo_longitude
FROM %s
WHERE %s
ORDER BY %s
LIMIT %d`, fromClause, where, order, limit)
		if defaultOffset > 0 {
			sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
		}
		return &CompiledQuery{SQL: sql, Mode: "list"}, nil
	}

	aggField := agg.Field
	if agg.Func == funcUnique && aggField == "" {
		aggField = fieldDistinctID
	}

	selectCols, groupCols, err := resolveGroupByFieldsWithResolver(agg.GroupBy, resolveFieldFn)
	if err != nil {
		return nil, err
	}

	metric, metricAlias, err := metricExprWithResolvers(agg.Func, aggField, resolveFieldFn, resolveNumericFieldFn)
	if err != nil {
		return nil, err
	}
	selectCols = append(selectCols, fmt.Sprintf("%s AS %s", metric, metricAlias))

	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s",
		strings.Join(selectCols, ", "), fromClause, where)

	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql, err = applyAggregateOrderBy(sql, st.sort, resolveFieldFn, agg.GroupBy, metricAlias)
	if err != nil {
		return nil, err
	}

	sql += fmt.Sprintf(" LIMIT %d", limit)
	if defaultOffset > 0 {
		sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
	}

	return &CompiledQuery{SQL: sql, Mode: "aggregate"}, nil
}

func validateLatestPerField(field string) error {
	field = canonicalizeField(field)
	switch field {
	case fieldDistinctID, fieldUserID, fieldDeviceID, fieldSessionID:
		return nil
	}
	switch {
	case strings.HasPrefix(field, "event_properties."):
		return nil
	case strings.HasPrefix(field, "user_properties."):
		return nil
	case field == fieldUserFirstSeen || field == fieldUserLastSeen:
		return fmt.Errorf("%w: %s. Use distinct_id, user_id, device_id, session_id, event_properties.KEY, user_properties.KEY, or user.KEY. Use inspect <event> to discover candidate keys", ErrInvalidLatestPerField, field)
	case strings.HasPrefix(field, "user."):
		return nil
	default:
		return fmt.Errorf("%w: %s. Use distinct_id, user_id, device_id, session_id, event_properties.KEY, user_properties.KEY, or user.KEY. Use inspect <event> to discover candidate keys", ErrInvalidLatestPerField, field)
	}
}

func latestDetectionAggregate(agg *AggregateStage) *AggregateStage {
	if agg == nil {
		return &AggregateStage{Func: funcCount, GroupBy: []string{"last_value"}}
	}
	out := *agg
	if out.Func == funcUnique && out.Field == "" {
		out.Field = "entity"
	}
	return &out
}

func buildLatestEventWhereClause(
	src *EventSource,
	st *stages,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
	resolveMapContainsFieldFn mapContainsResolverFn,
) (string, error) {
	whereParts := []string{eventProjectIDPredicate}
	if src.EventType != "" {
		whereParts = append(whereParts, fmt.Sprintf("events.event_type = '%s'", escapeValue(src.EventType)))
	}
	for _, ws := range st.wheres {
		clause, err := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if err != nil {
			return "", err
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	if st.timeRange != nil {
		tc, err := compileTimeRangeForColumn(st.timeRange, "events.time")
		if err != nil {
			return "", err
		}
		whereParts = append(whereParts, tc)
	} else {
		whereParts = append(whereParts, strings.ReplaceAll(defaultTimeClause, "time", "events.time"))
	}
	return strings.Join(whereParts, " AND "), nil
}

func resolveLatestResultField(field string) (string, error) {
	field = canonicalizeField(field)
	switch field {
	case "last_value":
		return "last_value", nil
	case "entity", fieldDistinctID:
		return "entity", nil
	case "set_at", fieldTime:
		return "set_at", nil
	default:
		return "", fmt.Errorf("%w: %s. Latest results expose last_value, entity, and set_at", ErrUnknownField, field)
	}
}

func resolveLatestResultNumericField(field string) (string, error) {
	field = canonicalizeField(field)
	switch field {
	case "last_value":
		return "last_value_num", nil
	case "entity", fieldDistinctID:
		return "toFloat64OrNull(entity)", nil
	case "set_at", fieldTime:
		return "toFloat64OrNull(toString(set_at))", nil
	default:
		resolved, err := resolveLatestResultField(field)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("toFloat64OrNull(%s)", resolved), nil
	}
}

func resolveLatestGroupByFields(fields []string) (selectCols, groupCols []string, err error) {
	for _, f := range fields {
		if IsGranularity(f) {
			sqlExpr, alias := granularityToSQL(f)
			sqlExpr = strings.Replace(sqlExpr, "(time)", "(set_at)", 1)
			selectCols = append(selectCols, fmt.Sprintf("%s AS %s", sqlExpr, alias))
			groupCols = append(groupCols, alias)
			continue
		}
		resolved, resolveErr := resolveLatestResultField(f)
		if resolveErr != nil {
			err = resolveErr
			return
		}
		alias := breakdownAlias(f, len(selectCols))
		selectCols = append(selectCols, fmt.Sprintf("%s AS %s", resolved, alias))
		groupCols = append(groupCols, resolved)
	}
	return
}

func latestValuesCTE(fromClause, where, entityExpr, valueExpr, valueNumExpr string) string {
	return fmt.Sprintf(`WITH latest_values AS (
    SELECT
        entity,
        argMax(candidate_value, tuple(candidate_set_at, candidate_ingested_at)) AS last_value,
        argMax(candidate_value_num, tuple(candidate_set_at, candidate_ingested_at)) AS last_value_num,
        max(candidate_set_at) AS set_at
    FROM (
        SELECT
            %s AS entity,
            %s AS candidate_value,
            %s AS candidate_value_num,
            events.time AS candidate_set_at,
            events._server_time AS candidate_ingested_at
        FROM %s
        WHERE %s
    )
    WHERE entity != '' AND candidate_value != ''
    GROUP BY entity
)
`, entityExpr, valueExpr, valueNumExpr, fromClause, where)
}

func compileEventLatest(src *EventSource, st *stages, limit, defaultOffset int, opts CompileOptions) (*CompiledQuery, error) {
	err := validateLatestPerField(st.latest.PerField)
	if err != nil {
		return nil, err
	}

	detectionAgg := latestDetectionAggregate(st.agg)
	needs := detectEventIdentityNeeds(st, detectionAgg, st.latest.Field, st.latest.PerField)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
	)

	entityExpr, err := resolveFieldFn(st.latest.PerField)
	if err != nil {
		return nil, err
	}
	valueExpr, err := resolveFieldFn(st.latest.Field)
	if err != nil {
		return nil, err
	}
	valueNumExpr, err := resolveNumericFieldFn(st.latest.Field)
	if err != nil {
		return nil, err
	}

	where, err := buildLatestEventWhereClause(src, st, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
	if err != nil {
		return nil, err
	}
	eventFilter := ""
	if src.EventType != "" {
		eventFilter = fmt.Sprintf("event_type = '%s'", escapeValue(src.EventType))
	}
	timeClause := defaultTimeClause
	if st.timeRange != nil {
		timeClause, err = compileTimeRange(st.timeRange)
		if err != nil {
			return nil, err
		}
	}
	fromClause, err := buildEventFromClause(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
		needs.profileCols,
		needs.sessionRefs,
		needs.userLastSessionRefs,
		opts.LowMemory && needs.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	cte := latestValuesCTE(fromClause, where, entityExpr, valueExpr, valueNumExpr)
	if st.list { //nolint:nestif // latest-mode SQL assembly keeps closely related ordering branches together.
		sql := cte + "SELECT entity, last_value, set_at FROM latest_values"
		if st.sort != nil {
			resolved, resolveErr := resolveLatestResultField(st.sort.Field)
			if resolveErr != nil {
				return nil, invalidSort(st.sort.Field, []string{"entity", "last_value", "set_at"})
			}
			sql += fmt.Sprintf(" ORDER BY %s %s", resolved, strings.ToUpper(st.sort.Direction))
		} else {
			sql += " ORDER BY set_at DESC"
		}
		sql += fmt.Sprintf(" LIMIT %d", limit)
		if defaultOffset > 0 {
			sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
		}
		return &CompiledQuery{SQL: sql, Mode: "latest"}, nil
	}

	agg := st.agg
	if agg == nil {
		agg = &AggregateStage{Func: funcCount, GroupBy: []string{"last_value"}}
	}
	aggField := agg.Field
	if agg.Func == funcUnique && aggField == "" {
		aggField = "entity"
	}

	selectCols, groupCols, err := resolveLatestGroupByFields(agg.GroupBy)
	if err != nil {
		return nil, err
	}
	metric, metricAlias, err := metricExprWithResolvers(agg.Func, aggField, resolveLatestResultField, resolveLatestResultNumericField)
	if err != nil {
		return nil, err
	}
	selectCols = append(selectCols, fmt.Sprintf("%s AS %s", metric, metricAlias))

	sql := cte + fmt.Sprintf("SELECT %s FROM latest_values", strings.Join(selectCols, ", "))
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql, err = applyAggregateOrderBy(sql, st.sort, resolveLatestResultField, agg.GroupBy, metricAlias)
	if err != nil {
		return nil, err
	}

	sql += fmt.Sprintf(" LIMIT %d", limit)
	if defaultOffset > 0 {
		sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
	}
	return &CompiledQuery{SQL: sql, Mode: "latest_aggregate"}, nil
}

// --- Funnel queries ---

func compileFunnel(q *Query, src *FunnelSource, projectID string, opts CompileOptions) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)
	fields := collectFieldsFromStages(&st, nil, true)
	joins := detectJoinNeeds(fields)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
	)

	// Funnel window defaults to 30d when omitted.
	var err error
	windowSec := 30 * 86400
	if st.window != nil {
		windowSec, err = durationToSeconds(st.window.Duration)
		if err != nil {
			return nil, err
		}
	}

	eventSet := make([]string, 0, len(src.Steps)+len(src.Excludes))
	eventSet = append(eventSet, src.Steps...)
	eventSet = append(eventSet, src.Excludes...)
	inList := make([]string, 0, len(eventSet))
	for _, eventType := range eventSet {
		inList = append(inList, fmt.Sprintf("'%s'", escapeValue(eventType)))
	}
	eventFilter := fmt.Sprintf("event_type IN (%s)", strings.Join(inList, ", "))
	timeClause := defaultTimeClause
	if st.timeRange != nil {
		timeClause, err = compileTimeRange(st.timeRange)
		if err != nil {
			return nil, err
		}
	}
	fromClause, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s != ''", eventDistinctExpr),
		eventFilter,
	}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	whereParts = append(whereParts, timeClause)

	// Breakdown projection.
	var breakdownSelect []string
	var breakdownAliases []string
	if st.groupBy != nil {
		for i, field := range st.groupBy.Fields {
			resolved, resolveErr := resolveFieldFn(field)
			if resolveErr != nil {
				return nil, resolveErr
			}
			alias := breakdownAlias(field, i)
			breakdownSelect = append(breakdownSelect, fmt.Sprintf("%s AS %s", resolved, alias))
			breakdownAliases = append(breakdownAliases, alias)
		}
	}

	// Map distinct step/exclude event types to compact UInt8 codes so groupArray
	// stores fixed-width (Int64, UInt8) tuples instead of strings per event.
	codeByEvent := make(map[string]int, len(eventSet))
	uniqueEvents := make([]string, 0, len(eventSet))
	for _, ev := range eventSet {
		if _, exists := codeByEvent[ev]; !exists {
			codeByEvent[ev] = len(uniqueEvents) + 1
			uniqueEvents = append(uniqueEvents, ev)
		}
	}
	eventCodeExpr := "toUInt8(1)"
	if len(uniqueEvents) > 1 {
		cases := make([]string, 0, len(uniqueEvents)*2+1)
		for _, ev := range uniqueEvents {
			cases = append(cases, fmt.Sprintf("event_type = '%s'", escapeValue(ev)), fmt.Sprintf("toUInt8(%d)", codeByEvent[ev]))
		}
		cases = append(cases, "toUInt8(0)")
		eventCodeExpr = "multiIf(" + strings.Join(cases, ", ") + ")"
	}
	stepCodes := make([]string, len(src.Steps))
	for i, ev := range src.Steps {
		stepCodes[i] = fmt.Sprintf("toUInt8(%d)", codeByEvent[ev])
	}
	excludeCodes := make([]string, len(src.Excludes))
	for i, ev := range src.Excludes {
		excludeCodes[i] = fmt.Sprintf("toUInt8(%d)", codeByEvent[ev])
	}

	identitySelect := make([]string, 0, 3+len(breakdownSelect))
	identitySelect = append(identitySelect,
		"time",
		eventCodeExpr+" AS _wl_step",
		fmt.Sprintf("%s AS distinct_id", eventDistinctExpr),
	)
	identitySelect = append(identitySelect, breakdownSelect...)

	userStreamSelect := make([]string, 0, 1+len(breakdownAliases)+1)
	userStreamSelect = append(userStreamSelect, "distinct_id")
	userStreamSelect = append(userStreamSelect, breakdownAliases...)
	userStreamSelect = append(userStreamSelect, "arraySort(x -> x.1, groupArray((toUnixTimestamp64Milli(time), _wl_step))) AS evts")
	userStreamGroup := make([]string, 0, 1+len(breakdownAliases))
	userStreamGroup = append(userStreamGroup, "distinct_id")
	userStreamGroup = append(userStreamGroup, breakdownAliases...)

	scoredSelect := make([]string, 0, len(breakdownAliases)+1)
	scoredSelect = append(scoredSelect, breakdownAliases...)
	scoredSelect = append(scoredSelect, funnelLevelExpr(stepCodes, excludeCodes, windowSec))

	finalSelect := []string{"level", "count() AS users"}
	finalGroup := []string{"level"}
	finalOrder := []string{"level"}
	if len(breakdownAliases) > 0 {
		finalSelect = append(append([]string{}, breakdownAliases...), finalSelect...)
		finalGroup = append(append([]string{}, breakdownAliases...), finalGroup...)
		finalOrder = append(append([]string{}, breakdownAliases...), finalOrder...)
	}

	sql := fmt.Sprintf(`WITH identity_events AS (
    SELECT
        %s
    FROM %s
    WHERE %s
),
user_event_stream AS (
    SELECT
        %s
    FROM identity_events
    GROUP BY %s
),
scored AS (
    SELECT
        %s
    FROM user_event_stream
)
SELECT %s
FROM scored
WHERE level > 0
GROUP BY %s
ORDER BY %s`,
		strings.Join(identitySelect, ",\n        "),
		fromClause,
		strings.Join(whereParts, " AND "),
		strings.Join(userStreamSelect, ",\n        "),
		strings.Join(userStreamGroup, ", "),
		strings.Join(scoredSelect, ",\n        "),
		strings.Join(finalSelect, ", "),
		strings.Join(finalGroup, ", "),
		strings.Join(finalOrder, ", "),
	)

	return &CompiledQuery{
		SQL:   sql + limitClause(st.limit),
		Mode:  "funnel",
		Hints: ExecutionHints{DisableSkipIndexesUnderFinal: true},
	}, nil
}

// funnelLevelExpr counts the steps that a user reached. It is one loop over the
// steps. With an expression for each step, which contains the one before, planning
// a long funnel took ClickHouse longer than reading the events.
//
// The progress is the steps reached, the times of the first and last of them, and
// whether the funnel has ended.
func funnelLevelExpr(steps, excludes []string, windowSec int) string {
	excluded := ""
	if len(excludes) > 0 {
		excluded = fmt.Sprintf(" OR (progress.1 > 0 AND arrayExists(x -> x.2 IN (%s) AND x.1 > progress.3 AND x.1 < found, evts))", strings.Join(excludes, ", "))
	}
	//nolint:dupword // two zero times
	return fmt.Sprintf(`arrayFold(
            (progress, step) -> arrayMap(
                found -> if(found = 0%s,
                    (progress.1, progress.2, progress.3, toUInt8(1)),
                    (toUInt8(progress.1 + 1), if(progress.1 = 0, found, progress.2), found, toUInt8(0))),
                [if(progress.4 = 1, 0, arrayFirst(
                    x -> x.2 = step AND (progress.1 = 0 OR (x.1 > progress.3 AND x.1 <= progress.2 + %d)), evts).1)]
            )[1],
            [%s],
            (toUInt8(0), toInt64(0), toInt64(0), toUInt8(0))
        ).1 AS level`, excluded, int64(windowSec)*1000, strings.Join(steps, ", "))
}

// --- Retention queries ---

func compileRetention(q *Query, src *RetentionSource, projectID string, opts CompileOptions) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	// Determine granularity from groupBy (required for retention)
	granularity := ""
	var breakdownFields []string
	if st.groupBy != nil {
		for _, f := range st.groupBy.Fields {
			switch {
			case IsGranularity(f):
				granularity = f
			default:
				breakdownFields = append(breakdownFields, f)
			}
		}
	}
	if granularity == "" {
		granularity = granularityWeek // default
	}

	// Compute the cohort truncation function
	var truncFunc string
	var dateDiffUnit string
	var numPeriods int
	switch granularity {
	case granularityDay:
		truncFunc = "toStartOfDay"
		dateDiffUnit = granularityDay
		numPeriods = 30
	case granularityWeek:
		truncFunc = "toMonday"
		dateDiffUnit = granularityWeek
		numPeriods = 12
	case granularityMonth:
		truncFunc = "toStartOfMonth"
		dateDiffUnit = granularityMonth
		numPeriods = 6
	default:
		truncFunc = "toMonday"
		dateDiffUnit = granularityWeek
		numPeriods = 12
	}

	fields := collectFieldsFromStages(&st, nil, true)
	joins := detectJoinNeeds(fields)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
	)

	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s != ''", eventDistinctExpr),
	}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	timeClause := "time >= now() - INTERVAL 12 WEEK"
	if st.timeRange != nil {
		tc, tcErr := compileTimeRange(st.timeRange)
		if tcErr != nil {
			return nil, tcErr
		}
		timeClause = tc
	}
	whereParts = append(whereParts, timeClause)
	whereStr := strings.Join(whereParts, " AND ")

	hints := ExecutionHints{DisableSkipIndexesUnderFinal: src.ReturnEvent != ""}

	// Build period retention columns using countIf over per-user _wl_periods arrays:
	// each row is already one unique (distinct_id[, breakdown]), eliminating 12-30
	// uniqExact string hash sets per cohort.
	var periodCols []string
	for i := 1; i <= numPeriods; i++ {
		periodCols = append(periodCols,
			fmt.Sprintf("countIf(arrayExists(p -> dateDiff('%s', cohort_%s, p) = %d, _wl_periods)) AS %s_%d",
				dateDiffUnit, dateDiffUnit, i, dateDiffUnit, i))
	}

	// Single-pass retention when there are no breakdown fields: avoids scanning
	// events twice and avoids joining cohorts with activity.
	if len(breakdownFields) == 0 {
		return compileRetentionSinglePass(src, &st, joins, whereStr, timeClause, truncFunc, dateDiffUnit, periodCols, hints, opts)
	}
	return compileRetentionWithBreakdown(src, &st, joins, breakdownFields, resolveFieldFn, whereStr, timeClause, truncFunc, dateDiffUnit, periodCols, hints, opts)
}

func compileRetentionSinglePass(
	src *RetentionSource,
	st *stages,
	joins joinNeeds,
	whereStr, timeClause, truncFunc, dateDiffUnit string,
	periodCols []string,
	hints ExecutionHints,
	opts CompileOptions,
) (*CompiledQuery, error) {
	startEsc := escapeValue(src.StartEvent)
	returnEsc := escapeValue(src.ReturnEvent)
	scanWhere := whereStr
	eventFilter := ""
	activeExpr := fmt.Sprintf("groupUniqArray(%s(events.time))", truncFunc)
	havingClause := "_wl_starts > 0"
	if src.ReturnEvent != "" {
		eventFilter = fmt.Sprintf("event_type IN ('%s', '%s')", startEsc, returnEsc)
		if src.ReturnEvent == src.StartEvent {
			eventFilter = fmt.Sprintf("event_type = '%s'", startEsc)
		}
		scanWhere += " AND " + eventFilter
		activeExpr = fmt.Sprintf("groupUniqArrayIf(%s(events.time), events.event_type = '%s')", truncFunc, returnEsc)
		havingClause += fmt.Sprintf(" AND arrayExists(p -> p >= cohort_%s, _wl_periods)", dateDiffUnit)
	}
	fromClause, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}
	selectCols := fmt.Sprintf("cohort_%s, count() AS cohort_size, %s", dateDiffUnit, strings.Join(periodCols, ", "))
	sql := fmt.Sprintf(`WITH cohorts AS (
    SELECT
        %s AS distinct_id,
        %s(minIf(events.time, events.event_type = '%s')) AS cohort_%s,
        countIf(events.event_type = '%s') AS _wl_starts,
        %s AS _wl_periods
    FROM %s
    WHERE %s
    GROUP BY distinct_id
    HAVING %s
)
SELECT %s
FROM cohorts
GROUP BY cohort_%s
ORDER BY cohort_%s`,
		eventDistinctExpr,
		truncFunc, startEsc, dateDiffUnit,
		startEsc,
		activeExpr,
		fromClause,
		scanWhere,
		havingClause,
		selectCols,
		dateDiffUnit,
		dateDiffUnit,
	)
	return &CompiledQuery{SQL: sql + limitClause(st.limit), Mode: "retention", Hints: hints}, nil
}

func compileRetentionWithBreakdown(
	src *RetentionSource,
	st *stages,
	joins joinNeeds,
	breakdownFields []string,
	resolveFieldFn fieldResolverFn,
	whereStr, timeClause, truncFunc, dateDiffUnit string,
	periodCols []string,
	hints ExecutionHints,
	opts CompileOptions,
) (*CompiledQuery, error) {
	startEsc := escapeValue(src.StartEvent)
	returnEsc := escapeValue(src.ReturnEvent)
	// Breakdown retention: read breakdown columns ONLY in cohorts (filtered by StartEvent)
	// and collapse activity to one row per distinct_id before joining.
	cohortFrom, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		fmt.Sprintf("event_type = '%s'", startEsc),
		timeClause,
	)
	if err != nil {
		return nil, err
	}
	activityFields := collectFieldsFromStages(st, nil, false)
	activityJoins := detectJoinNeeds(activityFields)
	// A group by a field of the session counts only events that have a session.
	activityJoins.needSessions = joins.needSessions
	activityEventFilter := ""
	if src.ReturnEvent != "" {
		activityEventFilter = fmt.Sprintf("event_type = '%s'", returnEsc)
	}
	activityFrom, err := buildEventFromClause(
		true,
		activityJoins.needProfile,
		activityJoins.needSessions,
		activityJoins.needUserLastSession,
		activityJoins.profileCols,
		activityJoins.sessionRefs,
		activityJoins.userLastSessionRefs,
		opts.LowMemory && activityJoins.needEventMaps,
		activityEventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	var breakdownCohortSelect []string
	var breakdownAliases []string
	var breakdownSelect, breakdownGroupBy []string
	for i, f := range breakdownFields {
		resolved, resolveErr := resolveFieldFn(f)
		if resolveErr != nil {
			return nil, resolveErr
		}
		alias := breakdownAlias(f, i)
		breakdownAliases = append(breakdownAliases, alias)
		breakdownCohortSelect = append(breakdownCohortSelect, fmt.Sprintf("%s AS %s", resolved, alias))
		breakdownSelect = append(breakdownSelect, "c."+alias)
		breakdownGroupBy = append(breakdownGroupBy, "c."+alias)
	}

	selectCols := fmt.Sprintf("cohort_%s, count() AS cohort_size, %s, %s",
		dateDiffUnit, strings.Join(breakdownSelect, ", "), strings.Join(periodCols, ", "))
	groupByStr := "cohort_" + dateDiffUnit + ", " + strings.Join(breakdownGroupBy, ", ")

	activityWhere := whereStr
	if src.ReturnEvent != "" {
		activityWhere += fmt.Sprintf(" AND events.event_type = '%s'", returnEsc)
	}

	sql := fmt.Sprintf(`WITH cohorts AS (
    SELECT
        %s AS distinct_id,
        %s(min(events.time)) AS cohort_%s,
        %s
    FROM %s
    WHERE %s AND events.event_type = '%s'
    GROUP BY distinct_id, %s
), activity AS (
    SELECT
        %s AS distinct_id,
        groupUniqArray(%s(events.time)) AS _wl_periods
    FROM %s
    WHERE %s
    GROUP BY distinct_id
)
SELECT %s
FROM cohorts c
INNER JOIN activity a
    ON c.distinct_id = a.distinct_id
WHERE arrayExists(p -> p >= cohort_%s, a._wl_periods)
GROUP BY %s
ORDER BY cohort_%s`,
		eventDistinctExpr,
		truncFunc, dateDiffUnit,
		strings.Join(breakdownCohortSelect, ",\n        "),
		cohortFrom,
		whereStr, startEsc,
		strings.Join(breakdownAliases, ", "),
		eventDistinctExpr,
		truncFunc,
		activityFrom,
		activityWhere,
		selectCols,
		dateDiffUnit,
		groupByStr,
		dateDiffUnit,
	)

	return &CompiledQuery{SQL: sql + limitClause(st.limit), Mode: "retention", Hints: hints}, nil
}

// --- Path queries ---

func compilePath(q *Query, src *PathSource, projectID string, opts CompileOptions) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	depth := 5
	if st.depth != nil {
		depth = st.depth.N
	}

	limit := 20
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	windowInterval := "1 HOUR"
	if st.window != nil {
		interval, err := durationToInterval(st.window.Duration)
		if err != nil {
			return nil, err
		}
		windowInterval = interval
	}

	fields := collectFieldsFromStages(&st, nil, true)
	joins := detectJoinNeeds(fields)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
	)

	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s != ''", eventDistinctExpr),
	}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	timeClause := defaultTimeClause
	if st.timeRange != nil {
		tc, tcErr := compileTimeRange(st.timeRange)
		if tcErr != nil {
			return nil, tcErr
		}
		timeClause = tc
	}
	whereParts = append(whereParts, timeClause)
	whereStr := strings.Join(whereParts, " AND ")

	fromClause, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		"",
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	// Determine the path node label expression.
	// Default: event_type. With "| by <field>", use the resolved field.
	pathNodeExpr := "events.event_type"
	if st.groupBy != nil && len(st.groupBy.Fields) > 0 {
		byField := st.groupBy.Fields[0]
		resolved, resolveErr := resolveFieldFn(byField)
		if resolveErr != nil {
			return nil, resolveErr
		}
		pathNodeExpr = resolved
	}

	var sql string
	switch src.Direction {
	case "from":
		sql = fmt.Sprintf(`WITH identity_events AS (
    SELECT
        events.time AS time,
        events.event_type AS event_type,
        %s AS path_node,
        %s AS distinct_id
    FROM %s
    WHERE %s
),
user_starts AS (
    SELECT distinct_id, min(time) AS start_time
    FROM identity_events
    WHERE event_type = '%s'
    GROUP BY distinct_id
),
user_paths AS (
    SELECT s.distinct_id,
           arraySort(x -> x.1, groupArray(tuple(e.time, e.path_node))).2 AS all_events
    FROM user_starts s
	    INNER JOIN identity_events e
	        ON s.distinct_id = e.distinct_id
	    WHERE e.time >= s.start_time
	      AND e.time <= s.start_time + INTERVAL %s
	    GROUP BY s.distinct_id
)
SELECT arraySlice(all_events, 1, %d) AS path,
       count() AS users
FROM user_paths
GROUP BY path
ORDER BY users DESC
LIMIT %d`,
			pathNodeExpr,
			eventDistinctExpr,
			fromClause,
			whereStr,
			escapeValue(src.EventType),
			windowInterval,
			depth, limit)
	default:
		// "to" direction -- events leading up to the target
		sql = fmt.Sprintf(`WITH identity_events AS (
    SELECT
        events.time AS time,
        events.event_type AS event_type,
        %s AS path_node,
        %s AS distinct_id
    FROM %s
    WHERE %s
),
user_ends AS (
    SELECT distinct_id, max(time) AS end_time
    FROM identity_events
    WHERE event_type = '%s'
    GROUP BY distinct_id
),
user_paths AS (
    SELECT s.distinct_id,
           arraySort(x -> x.1, groupArray(tuple(e.time, e.path_node))).2 AS all_events
    FROM user_ends s
	    INNER JOIN identity_events e
	        ON s.distinct_id = e.distinct_id
	    WHERE e.time <= s.end_time
	      AND e.time >= s.end_time - INTERVAL %s
	    GROUP BY s.distinct_id
)
SELECT arraySlice(all_events, -(%d), %d) AS path,
       count() AS users
FROM user_paths
GROUP BY path
ORDER BY users DESC
LIMIT %d`,
			pathNodeExpr,
			eventDistinctExpr,
			fromClause,
			whereStr,
			escapeValue(src.EventType),
			windowInterval,
			depth, depth, limit)
	}

	return &CompiledQuery{SQL: sql, Mode: "path"}, nil
}

// --- Session queries ---

//nolint:gocyclo,maintidx // Session compilation combines join-aware resolvers, default metrics, and aggregate mode in one path.
func compileSession(q *Query, projectID string, defaultLimit int) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	agg := st.agg
	if agg == nil {
		agg = &AggregateStage{Func: funcCount, GroupBy: []string{granularityDay}}
	}

	fields := collectFieldsFromStages(&st, agg, false)
	needProfile := false
	needIdentity := agg.Func == funcUnique && agg.Field == ""
	needUserLastSession := false
	profileCols := make(map[string]struct{})
	sessionRefs := make(map[string]struct{})
	userLastSessionRefs := make(map[string]struct{})
	for _, field := range fields {
		if strings.HasPrefix(field, "user.") {
			needProfile = true
			needIdentity = true
			addProfileCols(profileCols, field)
		}
		if field == fieldDistinctID {
			needIdentity = true
		}
		if isSessionField(field) {
			sessionRefs[field] = struct{}{}
		}
		if isUserLastSessionField(field) {
			needUserLastSession = true
			needIdentity = true
			userLastSessionRefs[field] = struct{}{}
		}
	}
	if st.agg == nil {
		sessionRefs[sessionFieldDuration] = struct{}{}
		sessionRefs[sessionFieldEventCount] = struct{}{}
	}
	includeIdentity := needIdentity || needProfile
	sessionSQL, err := buildSessionsSubquery(sessionRefs, includeIdentity)
	if err != nil {
		return nil, err
	}

	fromClause := fmt.Sprintf("(%s) sess", sessionSQL)
	sessionDistinctExpr := "coalesce(nullIf(sess.first_user_id, ''), nullIf(mapped_user_id, ''), nullIf(sess.first_device_id, ''))"
	if includeIdentity {
		fromClause += `
LEFT JOIN (
    SELECT device_id, user_id AS mapped_user_id
    FROM device_user_map FINAL
    WHERE project_id = {projectID:UUID}
) m
ON sess.first_device_id = m.device_id AND sess.first_device_id != ''`
	}
	if needProfile {
		fromClause += fmt.Sprintf(`
LEFT JOIN (
    %s
) AS uprof
ON uprof.user_id = %s`, buildUserProfilesSubquery(profileCols, ""), sessionDistinctExpr)
	}
	if needUserLastSession {
		ulsSQL, ulsErr := buildUserLastSessionSubquery(userLastSessionRefs)
		if ulsErr != nil {
			return nil, ulsErr
		}
		fromClause += fmt.Sprintf(`
LEFT JOIN (
    %s
) uls
ON uls.distinct_id = %s`, ulsSQL, sessionDistinctExpr)
	}

	resolveFieldFn := func(field string) (string, error) {
		switch field {
		case fieldSessionID:
			return "sess.session_id", nil
		case fieldUserID:
			return "sess.first_user_id", nil
		case fieldDeviceID:
			return "sess.first_device_id", nil
		case "time":
			return "sess.min_time", nil
		}
		return resolveFieldWithJoins(
			field,
			sessionDistinctExpr,
			ternaryPrefix(needProfile, "uprof."),
			"sess.",
			ternaryPrefix(needUserLastSession, "uls."),
		)
	}
	resolveNumericFieldFn := func(field string) (string, error) {
		switch field {
		case fieldSessionID:
			return "toFloat64OrNull(sess.session_id)", nil
		case fieldUserID:
			return "toFloat64OrNull(sess.first_user_id)", nil
		case fieldDeviceID:
			return "toFloat64OrNull(sess.first_device_id)", nil
		case "time":
			return "toFloat64OrNull(sess.min_time)", nil
		}
		return resolveNumericFieldWithJoins(
			field,
			sessionDistinctExpr,
			ternaryPrefix(needProfile, "uprof."),
			"sess.",
			ternaryPrefix(needUserLastSession, "uls."),
		)
	}
	resolveMapContainsFieldFn := func(field string) (string, bool, error) {
		switch field {
		case fieldSessionID:
			return "sess.session_id != ''", true, nil
		case fieldUserID:
			return "sess.first_user_id != ''", true, nil
		case fieldDeviceID:
			return "sess.first_device_id != ''", true, nil
		}
		return resolveMapContainsFieldWithJoins(
			field,
			ternaryPrefix(needProfile, "uprof."),
			"sess.",
			ternaryPrefix(needUserLastSession, "uls."),
		)
	}

	whereParts := []string{"sess.project_id = {projectID:UUID}"}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	if st.timeRange != nil {
		tc, tcErr := compileTimeRangeForColumn(st.timeRange, "sess.min_time")
		if tcErr != nil {
			return nil, tcErr
		}
		whereParts = append(whereParts, tc)
	} else {
		whereParts = append(whereParts, "sess.min_time >= now() - INTERVAL 7 DAY")
	}
	whereStr := strings.Join(whereParts, " AND ")

	// Default sessions mode: count + avg duration + avg events.
	if st.agg == nil {
		orderBy := granularityDay
		if st.sort != nil {
			columns := []string{granularityDay, "sessions", "avg_duration", "avg_events"}
			if !slices.Contains(columns, st.sort.Field) {
				return nil, invalidSort(st.sort.Field, columns)
			}
			orderBy = st.sort.Field + " " + strings.ToUpper(st.sort.Direction)
		}
		sql := fmt.Sprintf(`SELECT toStartOfDay(sess.min_time) AS day, count() AS sessions,
	coalesce(avg(sess.duration), 0) AS avg_duration, coalesce(avg(sess.event_count), 0) AS avg_events
FROM %s WHERE %s GROUP BY day ORDER BY %s LIMIT %d`, fromClause, whereStr, orderBy, limit)
		return &CompiledQuery{SQL: sql, Mode: "session"}, nil
	}

	aggField := agg.Field
	if agg.Func == funcUnique && aggField == "" {
		aggField = fieldDistinctID
	}

	selectCols, groupCols, err := resolveGroupByFieldsWithResolver(agg.GroupBy, resolveFieldFn)
	if err != nil {
		return nil, err
	}
	metric, metricAlias, err := metricExprWithResolvers(agg.Func, aggField, resolveFieldFn, resolveNumericFieldFn)
	if err != nil {
		return nil, err
	}
	selectCols = append(selectCols, fmt.Sprintf("%s AS %s", metric, metricAlias))

	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(selectCols, ", "), fromClause, whereStr)
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql, err = applyAggregateOrderBy(sql, st.sort, resolveFieldFn, agg.GroupBy, metricAlias)
	if err != nil {
		return nil, err
	}
	sql += fmt.Sprintf(" LIMIT %d", limit)

	return &CompiledQuery{SQL: sql, Mode: "session"}, nil
}

// --- Lifecycle queries ---

func compileLifecycle(q *Query, src *LifecycleSource, projectID string, opts CompileOptions) (*CompiledQuery, error) {
	_ = projectID
	st := extractStages(q)

	granularity := granularityWeek
	if st.groupBy != nil {
		granularity = st.groupBy.Fields[0] // checkStages allows one
	}

	var truncExpr string
	var intervalExpr string
	switch granularity {
	case granularityDay:
		truncExpr = "toStartOfDay(time)"
		intervalExpr = "1 DAY"
	case granularityMonth:
		truncExpr = "toStartOfMonth(time)"
		intervalExpr = "1 MONTH"
	default:
		truncExpr = "toMonday(time)"
		intervalExpr = "1 WEEK"
	}

	fields := collectFieldsFromStages(&st, nil, true)
	joins := detectJoinNeeds(fields)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
	)
	eventFilter := fmt.Sprintf("event_type = '%s'", escapeValue(src.EventType))
	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s != ''", eventDistinctExpr),
		eventFilter,
	}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	timeClause := "time >= now() - INTERVAL 12 WEEK"
	if st.timeRange != nil {
		tc, tcErr := compileTimeRange(st.timeRange)
		if tcErr != nil {
			return nil, tcErr
		}
		timeClause = tc
	}
	whereParts = append(whereParts, timeClause)

	fromClause, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	// Compute Active (New/Returning/Resurrected) and Dormant statuses in a single
	// scan of events using lagInFrame/leadInFrame instead of self-joining period_activity.
	sql := fmt.Sprintf(`WITH period_activity AS (
    SELECT
        %s AS distinct_id,
        %s AS period_start
    FROM %s
    WHERE %s
    GROUP BY distinct_id, period_start
),
with_neighbors AS (
    SELECT
        period_start,
        lagInFrame(period_start) OVER (PARTITION BY distinct_id ORDER BY period_start) AS prev_period,
        leadInFrame(toNullable(period_start), 1) OVER (PARTITION BY distinct_id ORDER BY period_start ROWS BETWEEN UNBOUNDED PRECEDING AND UNBOUNDED FOLLOWING) AS next_period,
        min(period_start) OVER (PARTITION BY distinct_id) AS first_period,
        max(period_start) OVER () AS global_max_period
    FROM period_activity
),
lifecycle_rows AS (
    SELECT
        arrayJoin(
            arrayConcat(
                [(period_start, multiIf(
                    period_start = first_period, 'New',
                    prev_period = period_start - INTERVAL %s, 'Returning',
                    'Resurrected'
                ))],
                if(
                    period_start + INTERVAL %s <= global_max_period
                    AND (isNull(next_period) OR next_period != period_start + INTERVAL %s),
                    [(period_start + INTERVAL %s, 'Dormant')],
                    []
                )
            )
        ) AS entry
    FROM with_neighbors
)
SELECT
    entry.1 AS period,
    entry.2 AS status,
    count() AS users
FROM lifecycle_rows
GROUP BY period, status
ORDER BY period, status`,
		eventDistinctExpr,
		truncExpr,
		fromClause,
		strings.Join(whereParts, " AND "),
		intervalExpr,
		intervalExpr,
		intervalExpr,
		intervalExpr,
	)

	return &CompiledQuery{
		SQL:   sql + limitClause(st.limit),
		Mode:  "lifecycle",
		Hints: ExecutionHints{DisableSkipIndexesUnderFinal: true},
	}, nil
}

// --- Stickiness queries ---

func compileStickiness(q *Query, src *StickinessSource, projectID string, opts CompileOptions) (*CompiledQuery, error) {
	_ = projectID
	st := extractStages(q)

	fields := collectFieldsFromStages(&st, nil, false)
	joins := detectJoinNeeds(fields)
	resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn := eventResolvers(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
	)
	eventFilter := fmt.Sprintf("event_type = '%s'", escapeValue(src.EventType))
	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s != ''", eventDistinctExpr),
		eventFilter,
	}
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(ws, resolveFieldFn, resolveNumericFieldFn, resolveMapContainsFieldFn)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	timeClause := "time >= now() - INTERVAL 30 DAY"
	if st.timeRange != nil {
		tc, tcErr := compileTimeRange(st.timeRange)
		if tcErr != nil {
			return nil, tcErr
		}
		timeClause = tc
	}
	whereParts = append(whereParts, timeClause)

	fromClause, err := buildEventFromClause(
		true,
		joins.needProfile,
		joins.needSessions,
		joins.needUserLastSession,
		joins.profileCols,
		joins.sessionRefs,
		joins.userLastSessionRefs,
		opts.LowMemory && joins.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	sql := fmt.Sprintf(`WITH identity_events AS (
    SELECT
        %s AS distinct_id,
        toDate(time) AS active_day
    FROM %s
    WHERE %s
),
per_user AS (
    SELECT
        distinct_id,
        uniqExact(active_day) AS active_days
    FROM identity_events
    GROUP BY distinct_id
)
SELECT
    active_days,
    count() AS users
FROM per_user
GROUP BY active_days
ORDER BY active_days`,
		eventDistinctExpr,
		fromClause,
		strings.Join(whereParts, " AND "),
	)

	return &CompiledQuery{SQL: sql + limitClause(st.limit), Mode: "stickiness"}, nil
}

// --- User queries ---

func userQueryProfileCols(st *stages) (map[string]struct{}, bool) {
	cols := make(map[string]struct{})
	check := func(field string) {
		if strings.HasPrefix(field, "user.") {
			addProfileCols(cols, field)
		}
	}
	if st.sort != nil {
		check(st.sort.Field)
	}
	if st.agg != nil {
		check(st.agg.Field)
		for _, g := range st.agg.GroupBy {
			check(g)
		}
	}
	for _, ws := range st.wheres {
		walkWhereStageFields(ws, check)
	}
	return cols, len(cols) > 0
}

// userEventKeys selects the keys of all events that may be a user's. It reads them
// from events_by_user, which is sorted by user, so that only these rows of events
// have to be read. An event that was sent again for another user has a row for each
// in events_by_user, and only the latest in events: so events decides whose it is.
func userEventKeys(targetUser, timeClause string) string {
	return fmt.Sprintf(`(event_type, time, insert_id) IN (
    SELECT event_type, time, insert_id
    FROM events_by_user
    WHERE project_id = {projectID:UUID} AND user_id IN ('%[1]s', '')
      AND (user_id = '%[1]s' OR device_id = '%[1]s' OR device_id IN (
          SELECT device_id FROM device_user_map FINAL WHERE project_id = {projectID:UUID} AND user_id = '%[1]s'))
      AND %[2]s
)`, escapeValue(targetUser), timeClause)
}

func buildUserFromClause(targetUser, timeClause string, needProfile, lowMemory bool, profileCols map[string]struct{}) string {
	esc := escapeValue(targetUser)
	source := "events FINAL"
	if lowMemory {
		source = dedupEventsSource(userEventKeys(targetUser, timeClause), timeClause)
	}
	fromClause := fmt.Sprintf(`%[2]s
LEFT JOIN (
    SELECT device_id, user_id AS mapped_user_id
    FROM device_user_map FINAL
    WHERE project_id = {projectID:UUID} AND (user_id = '%[1]s' OR device_id = '%[1]s')
) m
ON events.device_id = m.device_id AND events.device_id != ''`, esc, source)
	if needProfile {
		fromClause += fmt.Sprintf(`
LEFT JOIN (
    %s
) AS uprof
ON uprof.user_id = coalesce(nullIf(events.user_id, ''), nullIf(mapped_user_id, ''))`,
			buildUserProfilesSubquery(profileCols, fmt.Sprintf("user_id = '%s'", esc)))
	}
	return fromClause
}

func buildUserWhereClause(st *stages, src *UserSource, timeClause string) (string, error) {
	whereParts := []string{
		eventProjectIDPredicate,
		fmt.Sprintf("%s = '%s'", eventDistinctExpr, escapeValue(src.UserID)),
	}
	for _, ws := range st.wheres {
		clause, err := compileWhereStageWithResolvers(ws, resolveEventField, resolveEventNumericField, resolveEventMapContainsField)
		if err != nil {
			return "", err
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	return strings.Join(append(whereParts, timeClause), " AND "), nil
}

func compileUserAggregate(
	st *stages,
	agg *AggregateStage,
	fromClause, whereStr string,
	limit int,
) (*CompiledQuery, error) {
	aggField := agg.Field
	if agg.Func == funcUnique && aggField == "" {
		aggField = fieldDistinctID
	}

	selectCols, groupCols, err := resolveGroupByFieldsWithResolver(agg.GroupBy, resolveEventField)
	if err != nil {
		return nil, err
	}
	metric, metricAlias, err := metricExprWithResolvers(agg.Func, aggField, resolveEventField, resolveEventNumericField)
	if err != nil {
		return nil, err
	}
	selectCols = append(selectCols, fmt.Sprintf("%s AS %s", metric, metricAlias))

	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s", strings.Join(selectCols, ", "), fromClause, whereStr)
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql, err = applyAggregateOrderBy(sql, st.sort, resolveEventField, agg.GroupBy, metricAlias)
	if err != nil {
		return nil, err
	}
	sql += fmt.Sprintf(" LIMIT %d", limit)
	return &CompiledQuery{SQL: sql, Mode: "aggregate"}, nil
}

func compileUser(q *Query, src *UserSource, projectID string, defaultLimit int, opts CompileOptions) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	timeClause := "time >= now() - INTERVAL 30 DAY"
	if st.timeRange != nil {
		var err error
		timeClause, err = compileTimeRange(st.timeRange)
		if err != nil {
			return nil, err
		}
	}
	profileCols, needProfile := userQueryProfileCols(&st)
	fromClause := buildUserFromClause(src.UserID, timeClause, needProfile, opts.LowMemory, profileCols)
	whereStr, err := buildUserWhereClause(&st, src, timeClause)
	if err != nil {
		return nil, err
	}

	if st.agg != nil {
		return compileUserAggregate(&st, st.agg, fromClause, whereStr, limit)
	}

	// Default: list events
	order, err := listOrder(st.sort, resolveEventField, resolveEventNumericField, "time")
	if err != nil {
		return nil, err
	}
	sql := fmt.Sprintf(`SELECT
	events.insert_id AS insert_id, events.event_type AS event_type, events.time AS time,
	events.user_id AS user_id, events.device_id AS device_id, events.session_id AS session_id,
	%s AS distinct_id,
	events.event_properties AS event_properties, events.user_properties AS user_properties,
	_ip, _browser, _browser_version, _os, _os_version, _device_type, _platform, _library,
	_ingest_origin, _geo_source, _geo_country, _geo_region, _geo_region_code,
	_geo_city, _geo_continent, _geo_timezone, _geo_metro_code, _geo_postal_code,
	_geo_latitude, _geo_longitude
FROM %s
WHERE %s
ORDER BY %s
LIMIT %d`, eventDistinctExpr, fromClause, whereStr, order, limit)

	return &CompiledQuery{SQL: sql, Mode: "user"}, nil
}

// --- Users queries ---

func compileUsers(q *Query, projectID string, defaultLimit, defaultOffset int) (*CompiledQuery, error) {
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	whereParts := []string{projectIDPredicate}
	for _, ws := range st.wheres {
		clause, err := compileWhereStageWithResolvers(ws, resolveUsersField, resolveUsersNumericField, resolveUsersMapContainsField)
		if err != nil {
			return nil, err
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	if st.timeRange != nil {
		tc, err := compileTimeRangeForColumn(st.timeRange, "last_seen")
		if err != nil {
			return nil, err
		}
		whereParts = append(whereParts, tc)
	} else {
		whereParts = append(whereParts, "last_seen >= now() - INTERVAL 30 DAY")
	}
	whereStr := strings.Join(whereParts, " AND ")

	if st.list {
		sql := fmt.Sprintf(`SELECT
	user_id, email, email_domain, first_seen, last_seen, user_properties
FROM user_profiles FINAL
WHERE %s`, whereStr)

		order, err := listOrder(st.sort, resolveUsersField, resolveUsersNumericField, "last_seen")
		if err != nil {
			return nil, err
		}
		sql += " ORDER BY " + order
		sql += fmt.Sprintf(" LIMIT %d", limit)
		if defaultOffset > 0 {
			sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
		}
		return &CompiledQuery{SQL: sql, Mode: "users"}, nil
	}

	agg := st.agg
	if agg == nil {
		agg = &AggregateStage{Func: funcCount}
	}

	aggField := agg.Field
	if agg.Func == funcUnique && aggField == "" {
		aggField = fieldUserID
	}

	var selectCols []string
	var groupCols []string
	for _, f := range agg.GroupBy {
		if IsGranularity(f) {
			sqlExpr, alias := granularityToSQL(f)
			sqlExpr = strings.Replace(sqlExpr, "(time)", "(last_seen)", 1)
			selectCols = append(selectCols, fmt.Sprintf("%s AS %s", sqlExpr, alias))
			groupCols = append(groupCols, alias)
			continue
		}
		resolved, err := resolveUsersField(f)
		if err != nil {
			return nil, err
		}
		groupCols = append(groupCols, resolved)
		if strings.Contains(resolved, "[") { // a property has no column of its own
			resolved += " AS " + breakdownAlias(f, len(selectCols))
		}
		selectCols = append(selectCols, resolved)
	}

	metric, metricAlias, err := metricExprWithResolvers(agg.Func, aggField, resolveUsersField, resolveUsersNumericField)
	if err != nil {
		return nil, err
	}
	selectCols = append(selectCols, fmt.Sprintf("%s AS %s", metric, metricAlias))

	sql := fmt.Sprintf("SELECT %s FROM user_profiles FINAL WHERE %s", strings.Join(selectCols, ", "), whereStr)
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}

	sql, err = applyAggregateOrderBy(sql, st.sort, resolveUsersField, agg.GroupBy, metricAlias)
	if err != nil {
		return nil, err
	}

	sql += fmt.Sprintf(" LIMIT %d", limit)
	if defaultOffset > 0 {
		sql += fmt.Sprintf(" OFFSET %d", defaultOffset)
	}
	return &CompiledQuery{SQL: sql, Mode: "aggregate"}, nil
}

// --- Formula queries ---

func compileFormula(q *Query, src *FormulaSource, projectID string, defaultLimit int, opts CompileOptions) (*CompiledQuery, error) { //nolint:gocyclo // formula compilation handles multiple stage/metric combinations in one pass.
	// projectID is bound via ClickHouse named parameter {projectID:UUID} at execution time.
	_ = projectID
	st := extractStages(q)

	groupBy := st.groupBy
	if groupBy != nil {
		for _, field := range groupBy.Fields {
			if !IsGranularity(field) {
				return nil, fmt.Errorf("%w: by %s. A formula can be grouped by hour, day, week, month or quarter", ErrFormulaUnsupportedStage, field)
			}
		}
	}

	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)

	// Build time clause
	timeClause := defaultTimeClause
	if st.timeRange != nil {
		tc, err := compileTimeRange(st.timeRange)
		if err != nil {
			return nil, err
		}
		timeClause = tc
	}

	// Collect all metric refs
	allRefs := make([]*MetricRef, 0, 1+len(src.Expr.Right))
	allRefs = append(allRefs, src.Expr.Left)
	allRefs = append(allRefs, src.Expr.Right...)

	needs := eventIdentityNeeds{
		profileCols:         make(map[string]struct{}),
		sessionRefs:         make(map[string]struct{}),
		userLastSessionRefs: make(map[string]struct{}),
	}
	checkFormulaField := func(field string) {
		if field == "" {
			return
		}
		if isEventMapField(field) {
			needs.needEventMaps = true
		}
		if isSessionField(field) {
			needs.needSessions = true
			needs.sessionRefs[field] = struct{}{}
		}
		if isUserLastSessionField(field) {
			needs.needUserLastSession = true
			needs.userLastSessionRefs[field] = struct{}{}
		}
		if fieldNeedsEventIdentity(field) {
			needs.needIdentity = true
		}
		if strings.HasPrefix(canonicalizeField(field), "user.") {
			needs.needProfile = true
			addProfileCols(needs.profileCols, field)
		}
	}
	for _, ref := range allRefs {
		checkFormulaField(ref.Field)
		if ref.Func == funcUnique && (ref.Field == "" || canonicalizeField(ref.Field) == fieldDistinctID) {
			needs.needIdentity = true
		}
	}
	for _, ws := range st.wheres {
		walkWhereStageFields(ws, checkFormulaField)
	}
	if needs.needProfile {
		needs.needIdentity = true
	}

	resolveFormulaField, resolveFormulaNumericField, resolveFormulaMapContainsField := eventResolvers(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
	)
	uniqueDefaultExpr := fieldUserID
	if needs.needIdentity {
		uniqueDefaultExpr = eventDistinctExpr
	}
	var eventTypes []string
	for _, ref := range allRefs {
		eventTypes = append(eventTypes, fmt.Sprintf("'%s'", escapeValue(ref.EventType)))
	}
	eventFilter := fmt.Sprintf("event_type IN (%s)", strings.Join(eventTypes, ", "))

	fromClause, err := buildEventFromClause(
		needs.needIdentity,
		needs.needProfile,
		needs.needSessions,
		needs.needUserLastSession,
		needs.profileCols,
		needs.sessionRefs,
		needs.userLastSessionRefs,
		opts.LowMemory && needs.needEventMaps,
		eventFilter,
		timeClause,
	)
	if err != nil {
		return nil, err
	}

	var whereParts []string
	for _, ws := range st.wheres {
		clause, whereErr := compileWhereStageWithResolvers(
			ws,
			resolveFormulaField,
			resolveFormulaNumericField,
			resolveFormulaMapContainsField,
		)
		if whereErr != nil {
			return nil, whereErr
		}
		whereParts = append(whereParts, "("+clause+")")
	}

	// Build the SELECT expression
	var metricExprs []string
	for i, ref := range allRefs {
		alias := fmt.Sprintf("m%d", i)
		expr, err := formulaMetricExpr(ref, resolveFormulaField, resolveFormulaNumericField, uniqueDefaultExpr)
		if err != nil {
			return nil, err
		}
		metricExprs = append(metricExprs, fmt.Sprintf("%s AS %s", expr, alias))
	}

	// Build the formula expression
	var formulaExpr strings.Builder
	formulaExpr.WriteString(strings.Repeat("(", len(src.Expr.Ops)) + "m0")
	for i, op := range src.Expr.Ops {
		fmt.Fprintf(&formulaExpr, ") %s m%d", op, i+1)
	}

	// Group by
	var selectCols, groupCols []string
	hasTimeBucket := false
	timeBucketAlias := ""
	if groupBy != nil {
		for _, f := range groupBy.Fields {
			if !IsGranularity(f) {
				continue
			}

			sqlExpr, alias := granularityToSQL(f)
			selectCols = append(selectCols, fmt.Sprintf("%s AS %s", sqlExpr, alias))
			groupCols = append(groupCols, alias)
			hasTimeBucket = true
			timeBucketAlias = alias
		}
	}

	selectCols = append(selectCols, metricExprs...)
	selectCols = append(selectCols, fmt.Sprintf("%s AS value", formulaExpr.String()))

	where := fmt.Sprintf("%s AND %s AND %s",
		eventProjectIDPredicate,
		eventFilter, timeClause)
	if len(whereParts) > 0 {
		where += " AND " + strings.Join(whereParts, " AND ")
	}

	sql := fmt.Sprintf("SELECT %s FROM %s WHERE %s",
		strings.Join(selectCols, ", "), fromClause, where)

	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}

	if hasTimeBucket {
		sql += fmt.Sprintf(" ORDER BY %s", timeBucketAlias)
	}

	sql += fmt.Sprintf(" LIMIT %d", limit)

	return &CompiledQuery{
		SQL:   sql,
		Mode:  "formula",
		Hints: ExecutionHints{DisableSkipIndexesUnderFinal: true},
	}, nil
}

func formulaMetricExpr(
	ref *MetricRef,
	resolveFieldFn fieldResolverFn,
	resolveNumericFieldFn numericFieldResolverFn,
	uniqueDefaultExpr string,
) (string, error) {
	eventFilter := fmt.Sprintf("event_type = '%s'", escapeValue(ref.EventType))
	switch ref.Func {
	case funcCount:
		return fmt.Sprintf("countIf(%s)", eventFilter), nil
	case funcUnique:
		field := uniqueDefaultExpr
		if ref.Field != "" {
			resolved, err := resolveFieldFn(ref.Field)
			if err != nil {
				return "", err
			}
			field = resolved
		}
		return fmt.Sprintf("uniqExactIf(%s, %s)", field, eventFilter), nil
	case funcSum:
		if ref.Field == "" {
			return "", fmt.Errorf("%w: sum", ErrFormulaFieldRequired)
		}
		resolved, err := resolveNumericFieldFn(ref.Field)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("coalesce(sumIf(%s, %s), 0)", resolved, eventFilter), nil
	case funcAvg:
		if ref.Field == "" {
			return "", fmt.Errorf("%w: avg", ErrFormulaFieldRequired)
		}
		resolved, err := resolveNumericFieldFn(ref.Field)
		if err != nil {
			return "", err
		}
		return fmt.Sprintf("coalesce(avgIf(%s, %s), 0)", resolved, eventFilter), nil
	default:
		return "", fmt.Errorf("%w: %s", ErrUnsupportedFormulaFn, ref.Func)
	}
}

// compileFields returns a SQL query that lists all queryable fields for a project.
// Static system/core fields are unioned with dynamic property keys from the data.
func compileFields(q *Query, projectID string) (*CompiledQuery, error) {
	s := extractStages(q)

	timeClause := defaultTimeClause
	if s.timeRange != nil {
		tc, err := compileTimeRange(s.timeRange)
		if err != nil {
			return nil, err
		}
		timeClause = tc
	}

	// Static fields: core + system + aliases.
	staticRows := []string{
		// Core fields
		"('event_type', 'core')", "('user_id', 'core')", "('distinct_id', 'core')",
		"('device_id', 'core')", "('session_id', 'core')", "('time', 'core')",
		// System fields: device/UA
		"('_browser', 'system')", "('_browser_version', 'system')",
		"('_os', 'system')", "('_os_version', 'system')",
		"('_device_type', 'system')", "('_platform', 'system')", "('_library', 'system')",
		// System fields: page/referrer
		"('_url', 'system')", "('_path', 'system')", "('_path_clean', 'system')", "('_hostname', 'system')",
		"('_title', 'system')", "('_referrer', 'system')", "('_referrer_domain', 'system')",
		// System fields: geo (with aliases noted)
		"('_country', 'system')", "('_city', 'system')", "('_region', 'system')",
		"('_continent', 'system')", "('_timezone', 'system')",
		// System fields: other
		"('_ingest_origin', 'system')", "('_ip', 'system')", "('_ua', 'system')",
		// Session fields
		"('session.landing_url', 'session')", "('session.landing_path', 'session')",
		"('session.landing_path_clean', 'session')", "('session.landing_hostname', 'session')",
		"('session.exit_url', 'session')", "('session.exit_path', 'session')",
		"('session.exit_path_clean', 'session')", "('session.referrer', 'session')",
		"('session.referring_domain', 'session')", "('session.duration', 'session')",
		"('session.event_count', 'session')", "('session.country', 'session')",
		"('session.city', 'session')", "('session.region', 'session')",
		"('session.utm_source', 'session')", "('session.utm_medium', 'session')",
		"('session.utm_campaign', 'session')", "('session.language', 'session')",
	}

	sql := fmt.Sprintf(`SELECT field, category FROM (
    SELECT field, category, 1 AS sort_order FROM (
        SELECT field, category FROM VALUES('field String, category String', %s)
    )
    UNION ALL
    SELECT entry.1 AS field, entry.2 AS category, entry.3 AS sort_order
    FROM (
        SELECT DISTINCT arrayJoin(arrayConcat(
            arrayMap(k -> (concat('event_properties.', k), 'event_property', toUInt8(2)), event_properties.keys),
            arrayMap(k -> (concat('user_properties.', k), 'user_property', toUInt8(3)), user_properties.keys)
        )) AS entry
        FROM events
        WHERE %s AND %s
    )
) ORDER BY sort_order, field
LIMIT %d`,
		strings.Join(staticRows, ", "),
		projectIDPredicate, timeClause,
		limitOr(s.limit, 500),
	)

	return &CompiledQuery{
		SQL:    sql,
		Mode:   "fields",
		Params: []any{projectID},
	}, nil
}

// compileInspect returns SQL that inspects event types and their properties.
// "inspect *" → event type summary (counts, unique users, top property keys).
// "inspect signup" → property-level detail for a single event type (coverage, top values, type).
func compileInspect(q *Query, src *InspectSource, projectID string) (*CompiledQuery, error) {
	s := extractStages(q)

	timeClause := defaultTimeClause
	if s.timeRange != nil {
		tc, err := compileTimeRange(s.timeRange)
		if err != nil {
			return nil, err
		}
		timeClause = tc
	}

	if src.EventType == "" {
		return compileInspectAll(timeClause, projectID, limitOr(s.limit, 100))
	}
	return compileInspectEvent(src.EventType, timeClause, projectID)
}

// inspectDistinctExpr is a lightweight distinct-user expression for inspect queries
// that do not join the identity_mappings table.
const inspectDistinctExpr = "coalesce(nullIf(user_id, ''), nullIf(device_id, ''))"

// compileInspectAll returns per-event-type summary: count, unique users, first/last seen, top property keys.
func compileInspectAll(timeClause, projectID string, limit int) (*CompiledQuery, error) {
	// Use a subquery to compute top property keys per event type, then join.
	sql := fmt.Sprintf(`SELECT
    s.event_type AS event_type,
    s.count AS count,
    s.unique_users AS unique_users,
    s.first_seen AS first_seen,
    s.last_seen AS last_seen,
    ifNull(ep.top_keys, '') AS top_event_properties,
    ifNull(up.top_keys, '') AS top_user_properties
FROM (
    SELECT
        event_type,
        count() AS count,
        uniq(%s) AS unique_users,
        min(time) AS first_seen,
        max(time) AS last_seen
    FROM events
    WHERE %s AND %s
    GROUP BY event_type
) AS s
LEFT JOIN (
    SELECT
        event_type,
        arrayStringConcat(arraySlice(arraySort((x, y) -> -y, groupArray(key), groupArray(cnt)), 1, 10), ', ') AS top_keys
    FROM (
        SELECT event_type, key, count() AS cnt
        FROM events
        ARRAY JOIN event_properties.keys AS key
        WHERE %s AND %s
        GROUP BY event_type, key
    ) AS ek
    GROUP BY event_type
) AS ep ON s.event_type = ep.event_type
LEFT JOIN (
    SELECT
        event_type,
        arrayStringConcat(arraySlice(arraySort((x, y) -> -y, groupArray(key), groupArray(cnt)), 1, 10), ', ') AS top_keys
    FROM (
        SELECT event_type, key, count() AS cnt
        FROM events
        ARRAY JOIN user_properties.keys AS key
        WHERE %s AND %s
        GROUP BY event_type, key
    ) AS uk
    GROUP BY event_type
) AS up ON s.event_type = up.event_type
ORDER BY s.count DESC
LIMIT %d`,
		inspectDistinctExpr,
		projectIDPredicate, timeClause,
		projectIDPredicate, timeClause,
		projectIDPredicate, timeClause,
		limit,
	)

	return &CompiledQuery{
		SQL:    sql,
		Mode:   "inspect",
		Params: []any{projectID},
	}, nil
}

// compileInspectEvent returns property-level detail for a single event type:
// property name, category, coverage %, inferred type, and top sample values.
func compileInspectEvent(eventType, timeClause, projectID string) (*CompiledQuery, error) {
	escaped := escapeValue(eventType)
	eventFilter := fmt.Sprintf("event_type = '%s'", escaped)

	// Build three separate queries and UNION ALL them for a single result set.
	sql := fmt.Sprintf(`WITH total AS (
    SELECT count() AS cnt
    FROM events
    WHERE %s AND %s AND %s
)
SELECT section, property, category, total_events, unique_users, first_seen, last_seen, coverage, top_values, inferred_type FROM (
    SELECT
        'summary' AS section,
        '' AS property,
        '' AS category,
        toString(t.cnt) AS total_events,
        toString(uniq(%s)) AS unique_users,
        toString(min(time)) AS first_seen,
        toString(max(time)) AS last_seen,
        '' AS coverage,
        '' AS top_values,
        '' AS inferred_type
    FROM events
    CROSS JOIN total AS t
    WHERE %s AND %s AND %s
    GROUP BY t.cnt

    UNION ALL

    SELECT
        'property' AS section,
        ep_inner.key AS property,
        'event_property' AS category,
        '' AS total_events,
        '' AS unique_users,
        '' AS first_seen,
        '' AS last_seen,
        toString(round(100.0 * ep_inner.cnt / t.cnt, 1)) AS coverage,
        arrayStringConcat(ep_inner.top_vals, ', ') AS top_values,
        multiIf(
            ep_inner.num_cnt > ep_inner.cnt / 2, 'numeric',
            ep_inner.bool_cnt > ep_inner.cnt / 2, 'boolean',
            'string'
        ) AS inferred_type
    FROM (
        SELECT
            key,
            count() AS cnt,
            topK(5)(event_properties[key]) AS top_vals,
            countIf(event_properties_num[key] != 0 OR event_properties[key] = '0') AS num_cnt,
            countIf(event_properties_bool[key] != 0 OR lower(event_properties[key]) IN ('true','false','0','1')) AS bool_cnt
        FROM events
        ARRAY JOIN mapKeys(event_properties) AS key
        WHERE %s AND %s AND %s
        GROUP BY key
    ) AS ep_inner
    CROSS JOIN total AS t
    ORDER BY ep_inner.cnt DESC
    LIMIT 50

    UNION ALL

    SELECT
        'property' AS section,
        up_inner.key AS property,
        'user_property' AS category,
        '' AS total_events,
        '' AS unique_users,
        '' AS first_seen,
        '' AS last_seen,
        toString(round(100.0 * up_inner.cnt / t.cnt, 1)) AS coverage,
        arrayStringConcat(up_inner.top_vals, ', ') AS top_values,
        'string' AS inferred_type
    FROM (
        SELECT
            key,
            count() AS cnt,
            topK(5)(user_properties[key]) AS top_vals
        FROM events
        ARRAY JOIN mapKeys(user_properties) AS key
        WHERE %s AND %s AND %s
        GROUP BY key
    ) AS up_inner
    CROSS JOIN total AS t
    ORDER BY up_inner.cnt DESC
    LIMIT 20
) AS combined`,
		projectIDPredicate, timeClause, eventFilter,
		inspectDistinctExpr,
		projectIDPredicate, timeClause, eventFilter,
		projectIDPredicate, timeClause, eventFilter,
		projectIDPredicate, timeClause, eventFilter,
	)

	return &CompiledQuery{
		SQL:    sql,
		Mode:   "inspect",
		Params: []any{projectID},
	}, nil
}

func compileChoiceExposureRecords(q *Query, choiceKey string, defaultLimit int) (*CompiledQuery, error) {
	st := extractStages(q)
	limit := defaultLimit
	if st.limit != nil {
		limit = st.limit.N
	}
	limit = clampQueryLimit(limit)
	timeClause := "exposed_at >= now() - INTERVAL 7 DAY"
	if st.timeRange != nil {
		clause, err := compileTimeRangeForColumn(st.timeRange, "exposed_at")
		if err != nil {
			return nil, err
		}
		timeClause = clause
	}
	whereParts := []string{projectIDPredicate, timeClause}
	whereParts = append(whereParts, fmt.Sprintf("choice_key = '%s'", escapeValue(choiceKey)))
	for _, where := range st.wheres {
		clause, err := compileWhereStageWithResolvers(where, resolveExposureField, resolveExposureNumericField, resolveExposureMapContainsField)
		if err != nil {
			return nil, err
		}
		whereParts = append(whereParts, "("+clause+")")
	}
	if st.list {
		sql := fmt.Sprintf(`
			SELECT
				exposed_at AS time,
				environment_key,
				choice_key,
				choice_version,
				variant_key,
				randomization_unit,
				reason,
				user_id,
				device_id,
				session_id,
				assignment_id
			FROM choice_exposures FINAL
			WHERE %s
			ORDER BY exposed_at DESC
			LIMIT %d
		`, strings.Join(whereParts, " AND "), limit)
		return &CompiledQuery{SQL: sql, Mode: "exposures"}, nil
	}
	groupFields := exposureGroupFields(&st)
	selectCols := []string{"count() AS count"}
	groupCols := []string{}
	for _, field := range groupFields {
		resolved, err := resolveExposureField(field)
		if err != nil {
			return nil, err
		}
		alias := breakdownAlias(field, len(selectCols))
		selectCols = append([]string{fmt.Sprintf("%s AS %s", resolved, alias)}, selectCols...)
		groupCols = append(groupCols, resolved)
	}
	sql := fmt.Sprintf(`
		SELECT %s
		FROM choice_exposures FINAL
		WHERE %s
	`, strings.Join(selectCols, ", "), strings.Join(whereParts, " AND "))
	if len(groupCols) > 0 {
		sql += " GROUP BY " + strings.Join(groupCols, ", ")
	}
	sql += " ORDER BY count DESC"
	sql += fmt.Sprintf(" LIMIT %d", limit)
	return &CompiledQuery{SQL: sql, Mode: "exposures"}, nil
}

func exposureGroupFields(st *stages) []string {
	if st.agg != nil && len(st.agg.GroupBy) > 0 {
		return st.agg.GroupBy
	}
	if st.groupBy != nil {
		return st.groupBy.Fields
	}
	return nil
}

func resolveExposureField(field string) (string, error) {
	switch field {
	case "time":
		return "exposed_at", nil
	case "variant":
		return "variant_key", nil
	case "environment_key", "choice_key", "choice_version", "variant_key", "randomization_unit",
		"subject_key_hash", "assignment_id", "allocation_key", "reason", "payload_hash",
		"user_id", "device_id", "session_id", "exposed_at":
		return field, nil
	default:
		return "", fmt.Errorf("%w: %s%s", ErrUnknownField, field, suggestField(field))
	}
}

func resolveExposureNumericField(field string) (string, error) {
	resolved, err := resolveExposureField(field)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("toFloat64OrNull(%s)", resolved), nil
}

func resolveExposureMapContainsField(field string) (expr string, isMapField bool, err error) {
	_, err = resolveExposureField(field)
	return "", false, err
}
