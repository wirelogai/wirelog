package service

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"
)

// ErrProfileChange means that a change would leave a profile that cannot be
// stored. Its message is meant for the caller.
var ErrProfileChange = errors.New("the profile change was refused")

var (
	errProfileSize   = fmt.Errorf("%w: it would be larger than 64 KB", ErrProfileChange)
	errProfileNumber = fmt.Errorf("%w: $add would give a number that is too large", ErrProfileChange)
)

const (
	// maxProfileBytes is counted apart for protected properties and for the others,
	// so that visitors cannot use up the space of the site's own servers.
	maxProfileBytes = 64 << 10
	// profileEntryBytes is what a property takes besides its text.
	profileEntryBytes = 16
)

// properties are values as they are stored: all as text, and some also by type.
type properties struct {
	text  map[string]string
	num   map[string]float64
	flags map[string]uint8
	null  map[string]struct{}
}

func newProperties() properties {
	return properties{text: map[string]string{}, num: map[string]float64{}, flags: map[string]uint8{}, null: map[string]struct{}{}}
}

func readProperties(values map[string]any) properties {
	text, num, flags, null := normalizeProperties(values)
	return properties{text: text, num: num, flags: flags, null: keySet(null)}
}

func keySet(keys []string) map[string]struct{} {
	set := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		set[key] = struct{}{}
	}
	return set
}

func (p *properties) remove(key string) {
	delete(p.text, key)
	delete(p.num, key)
	delete(p.flags, key)
	delete(p.null, key)
}

func (p *properties) copyFrom(from *properties, key string) {
	p.remove(key)
	p.text[key] = from.text[key]
	if number, ok := from.num[key]; ok {
		p.num[key] = number
	}
	if flag, ok := from.flags[key]; ok {
		p.flags[key] = flag
	}
	if _, ok := from.null[key]; ok {
		p.null[key] = struct{}{}
	}
}

// profile is what is stored about a user.
type profile struct {
	properties

	firstSeen, lastSeen time.Time
	// updatedAt decides which of a user's rows counts.
	updatedAt time.Time
	// protected are the properties last written with a key that is kept secret.
	protected map[string]struct{}
	// late are properties that only came from events stored late. It is not stored.
	late map[string]struct{}
}

func newProfile() *profile {
	return &profile{properties: newProperties(), protected: map[string]struct{}{}, late: map[string]struct{}{}}
}

func (p *profile) clone() *profile {
	next := *p
	next.properties = properties{text: maps.Clone(p.text), num: maps.Clone(p.num), flags: maps.Clone(p.flags), null: maps.Clone(p.null)}
	next.protected, next.late = maps.Clone(p.protected), maps.Clone(p.late)
	return &next
}

// profileChange is what one event or identify request does to a profile.
type profileChange struct {
	receivedAt time.Time
	// from and to are when the user was seen.
	from, to          time.Time
	projectID, userID string
	// refused is why the change was left out.
	refused error
	setOnce properties
	add     map[string]float64
	set     []properties
	unset   []string
	// trusted means that the key is kept secret. Others may not touch protected
	// properties.
	trusted bool
	// done means that the change was made or refused.
	done bool
}

// apply returns the changed profile, or why there is none. An event can be stored
// after changes that arrived later, and then only adds what the profile lacked.
func (p *profile) apply(c *profileChange) (*profile, error) {
	next := p.clone()
	mayWrite := func(key string) bool {
		_, protected := p.protected[key]
		return c.trusted || !protected
	}
	wrote := func(key string) {
		if c.trusted {
			next.protected[key] = struct{}{}
		}
	}
	late := c.receivedAt.Before(p.updatedAt)
	for i := range c.set {
		for key := range c.set[i].text {
			_, known := next.text[key]
			_, fromLate := next.late[key]
			if !mayWrite(key) || late && known && !fromLate {
				continue
			}
			next.copyFrom(&c.set[i], key)
			wrote(key)
			delete(next.late, key)
			if late {
				next.late[key] = struct{}{}
			}
		}
	}
	for key := range c.setOnce.text {
		if _, known := next.text[key]; !known {
			next.copyFrom(&c.setOnce, key)
			wrote(key)
		}
	}
	for key, delta := range c.add {
		if !mayWrite(key) {
			continue
		}
		sum := next.number(key) + delta
		if math.IsNaN(sum) || math.IsInf(sum, 0) {
			return nil, errProfileNumber
		}
		next.remove(key)
		next.num[key], next.text[key] = sum, strconv.FormatFloat(sum, 'f', -1, 64)
		wrote(key)
	}
	for _, key := range c.unset {
		if mayWrite(key) {
			next.remove(key)
			delete(next.protected, key)
		}
	}
	size := next.size(c.trusted)
	if size > maxProfileBytes && size > p.size(c.trusted) {
		return nil, errProfileSize
	}

	if next.firstSeen.IsZero() || c.from.Before(next.firstSeen) {
		next.firstSeen = c.from
	}
	if c.to.After(next.lastSeen) {
		next.lastSeen = c.to
	}
	// Of two rows with the same time, the one inserted last counts.
	if c.receivedAt.After(next.updatedAt) {
		next.updatedAt = c.receivedAt
	}
	return next, nil
}

// number is what $add starts from: zero unless the property is a number.
func (p *profile) number(key string) float64 {
	if number, ok := p.num[key]; ok {
		return number
	}
	number, err := strconv.ParseFloat(p.text[key], 64)
	if err != nil || math.IsNaN(number) || math.IsInf(number, 0) {
		return 0
	}
	return number
}

// size counts either the protected properties or the others.
func (p *profile) size(protected bool) int {
	size := 0
	for key, value := range p.text {
		if _, ok := p.protected[key]; ok == protected {
			size += len(key) + len(value) + profileEntryBytes
		}
	}
	return size
}

// email is empty when the profile has none or it was set to null.
func (p *profile) email() string {
	if _, null := p.null["email"]; null {
		return ""
	}
	return p.text["email"]
}

func sortedKeys(set map[string]struct{}) []string { return slices.Sorted(maps.Keys(set)) }
