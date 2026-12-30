package policy

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"reflect"
	"slices"
	"strings"
)

// ErrInvalid is returned for a policy that names an unknown field or has a value
// that cannot work. Its message is meant for the caller.
var ErrInvalid = errors.New("invalid policy")

const maxRequestBytes = 32 << 20

// MaxRetentionDays is twenty years. Without a limit, events are kept for good.
const MaxRetentionDays = 7305

// Parse checks a stored or submitted policy, an object with only the fields it
// changes, and returns it in the form that is stored.
func Parse(raw []byte) (json.RawMessage, error) {
	fields, err := parseFields(raw)
	if err != nil {
		return nil, err
	}
	stored, err := json.Marshal(fields)
	if err != nil {
		return nil, fmt.Errorf("encode policy: %w", err)
	}
	p := DefaultPolicy()
	err = json.Unmarshal(stored, p) // what is stored is what was checked
	if typeErr, ok := errors.AsType[*json.UnmarshalTypeError](err); ok {
		return nil, fmt.Errorf("%w: %s cannot be a %s", ErrInvalid, typeErr.Field, typeErr.Value)
	}
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalid, err)
	}
	err = p.check()
	if err != nil {
		return nil, err
	}
	return stored, nil
}

// parseFields reads one object. encoding/json alone would also match names in
// another case, and let the last of two values win.
func parseFields(raw []byte) (map[string]json.RawMessage, error) {
	errObject := fmt.Errorf("%w: a JSON object is required", ErrInvalid)
	known := reflect.VisibleFields(reflect.TypeFor[Policy]())
	decoder := json.NewDecoder(bytes.NewReader(raw))
	start, err := decoder.Token()
	if err != nil || start != json.Delim('{') {
		return nil, errObject
	}
	fields := map[string]json.RawMessage{}
	for decoder.More() {
		token, tokenErr := decoder.Token()
		name, ok := token.(string)
		if tokenErr != nil || !ok {
			return nil, errObject
		}
		if !slices.ContainsFunc(known, func(f reflect.StructField) bool { return f.Tag.Get("json") == name }) {
			return nil, fmt.Errorf("%w: unknown field %q", ErrInvalid, name)
		}
		if fields[name] != nil {
			return nil, fmt.Errorf("%w: %s is there twice", ErrInvalid, name)
		}
		var value json.RawMessage
		err = decoder.Decode(&value)
		if err != nil {
			return nil, errObject
		}
		if string(value) == "null" {
			return nil, fmt.Errorf("%w: %s is null; leave a field out to inherit it", ErrInvalid, name)
		}
		fields[name] = value
	}
	_, err = decoder.Token() // the closing brace
	if err != nil {
		return nil, errObject
	}
	_, err = decoder.Token()
	if !errors.Is(err, io.EOF) {
		return nil, errObject
	}
	return fields, nil
}

func (p *Policy) check() error {
	for _, n := range []struct {
		name             string
		value, low, high int
	}{
		{"events_per_minute", p.EventsPerMinute, 0, 0},
		{"events_per_hour", p.EventsPerHour, 0, 0},
		{"events_per_day", p.EventsPerDay, 0, 0},
		{"bytes_per_day", p.BytesPerDay, 0, 0},
		{"ip_rate_per_minute", p.IPRatePerMinute, 0, 0},
		{"queries_per_minute", p.QueriesPerMinute, 0, 0},
		{"queries_per_hour", p.QueriesPerHour, 0, 0},
		{"max_batch_size", p.MaxBatchSize, 1, 0},
		{"max_request_bytes", p.MaxRequestBytes, 1, maxRequestBytes},
		{"max_properties_count", p.MaxPropertiesCount, 0, 0},
		{"max_property_key_len", p.MaxPropertyKeyLen, 1, 0},
		{"max_property_value_len", p.MaxPropertyValueLen, 1, 0},
		{"max_user_props_count", p.MaxUserPropsCount, 0, 0},
		{"max_event_type_len", p.MaxEventTypeLen, 1, 0},
		{"retention_days", p.RetentionDays, 0, MaxRetentionDays},
	} {
		if n.value < n.low {
			return fmt.Errorf("%w: %s must be at least %d", ErrInvalid, n.name, n.low)
		}
		if n.high > 0 && n.value > n.high {
			return fmt.Errorf("%w: %s must be at most %d", ErrInvalid, n.name, n.high)
		}
	}
	switch p.IPAnonymization {
	case "none", "mask", "hash", "drop":
	default:
		return fmt.Errorf("%w: ip_anonymization must be none, mask, hash, or drop", ErrInvalid)
	}
	for _, cidr := range p.BlockedCIDRs {
		_, _, err := net.ParseCIDR(cidr)
		if err != nil {
			return fmt.Errorf("%w: blocked_cidrs: %q is not a network such as 203.0.113.0/24", ErrInvalid, cidr)
		}
	}
	for _, origin := range p.AllowedOrigins {
		u, err := url.Parse(origin)
		if origin != "*" && (err != nil || u.Scheme == "" || u.Host == "" || strings.Contains(u.Host, "*") ||
			!strings.EqualFold(origin, u.Scheme+"://"+u.Host)) {
			return fmt.Errorf("%w: allowed_origins: %q is not an origin such as https://app.example.com", ErrInvalid, origin)
		}
	}
	return nil
}
