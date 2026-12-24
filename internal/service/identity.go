package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"wirelog/internal/db"
	"wirelog/internal/gate"

	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

const (
	// profilesPerQuery bounds what one read of stored profiles holds.
	profilesPerQuery = 500
	profileTimeout   = 30 * time.Second
)

// UserPropertyOps describes identify-style user profile operations.
type UserPropertyOps struct {
	Set     map[string]any     `json:"$set,omitempty"`
	SetOnce map[string]any     `json:"$set_once,omitempty"`
	Add     map[string]float64 `json:"$add,omitempty"`
	Unset   []string           `json:"$unset,omitempty"`
}

// IdentifyCommand is the normalized identify command for profile updates.
type IdentifyCommand struct {
	ProjectID       string
	UserID          string
	DeviceID        string
	UserProperties  map[string]any
	UserPropertyOps UserPropertyOps
	// Trusted means that the request came with a key that is kept secret.
	Trusted bool
}

// userKey is a project and a user in it.
type userKey struct{ projectID, userID string }

// IdentityService keeps device mappings and user profiles in ClickHouse. A change
// reads the stored profile and writes a new one, so only one caller at a time does
// that, for all changes that are waiting.
type IdentityService struct {
	db       *sql.DB
	ch       driver.Conn
	gate     *gate.Gate
	projects *ProjectService
	waiting  []*profileChange
	mu       sync.Mutex // guards waiting
	turn     sync.Mutex
}

// NewIdentityService creates a new identity service.
func NewIdentityService(sqlDB *sql.DB, ch driver.Conn, g *gate.Gate, projects *ProjectService) *IdentityService {
	return &IdentityService{db: sqlDB, ch: ch, gate: g, projects: projects}
}

// ApplyIdentify links the device and changes the profile. It returns
// ErrProfileChange when the result could not be stored.
func (s *IdentityService) ApplyIdentify(ctx context.Context, cmd *IdentifyCommand) error {
	leave, err := s.gate.Insert(ctx)
	if err != nil {
		return err //nolint:wrapcheck // the gate says what it waited for
	}
	defer leave()

	live, release, err := s.projects.HoldWrites(ctx, []string{cmd.ProjectID})
	if err != nil {
		return err
	}
	defer release()
	if !live[cmd.ProjectID] {
		return ErrProjectNotFound
	}

	now := time.Now().UTC()
	change := &profileChange{
		projectID: cmd.ProjectID, userID: cmd.UserID, trusted: cmd.Trusted, receivedAt: now, from: now, to: now,
		// user_properties behaves like $set.
		set:     []properties{readProperties(cmd.UserProperties), readProperties(cmd.UserPropertyOps.Set)},
		setOnce: readProperties(cmd.UserPropertyOps.SetOnce), add: cmd.UserPropertyOps.Add, unset: cmd.UserPropertyOps.Unset,
	}
	// The device comes first: a client repeats a request that failed, and $add must
	// not count twice.
	if cmd.DeviceID != "" {
		err = upsertDeviceMappings(ctx, s.ch, map[[2]string]mapUpsert{
			{}: {ProjectID: cmd.ProjectID, DeviceID: cmd.DeviceID, UserID: cmd.UserID, UpdatedAt: now},
		})
		if err != nil {
			return err
		}
	}
	err = s.apply(ctx, change)
	if err != nil {
		return err
	}
	return change.refused
}

// ApplyEvents links the devices and changes the profiles that stored events name.
// The caller has passed the gate and holds the projects.
func (s *IdentityService) ApplyEvents(ctx context.Context, events []EnrichedEvent) error {
	mappings := map[[2]string]mapUpsert{}
	var changes []*profileChange
	for i := range events {
		e := &events[i]
		if e.UserID == "" {
			continue
		}
		device := [2]string{e.ProjectID, e.DeviceID}
		if e.DeviceID != "" && !e.ReceivedAt.Before(mappings[device].UpdatedAt) {
			// A later time than the event's would beat changes made in the meantime.
			mappings[device] = mapUpsert{ProjectID: e.ProjectID, DeviceID: e.DeviceID, UserID: e.UserID, UpdatedAt: e.ReceivedAt}
		}
		if len(e.UserProperties) > 0 {
			changes = append(changes, &profileChange{
				projectID: e.ProjectID, userID: e.UserID, trusted: e.Trusted, receivedAt: e.ReceivedAt, from: e.Time, to: e.Time,
				set: []properties{{text: e.UserProperties, num: e.UserPropertiesNum, flags: e.UserPropertiesBool, null: keySet(e.UserPropertiesNull)}},
			})
		}
	}
	err := upsertDeviceMappings(ctx, s.ch, mappings)
	if err != nil {
		return err
	}
	return s.apply(ctx, changes...)
}

// apply makes changes, or waits while another caller makes them with its own.
func (s *IdentityService) apply(ctx context.Context, changes ...*profileChange) error {
	if len(changes) == 0 {
		return nil
	}
	s.mu.Lock()
	s.waiting = append(s.waiting, changes...)
	s.mu.Unlock()

	s.turn.Lock()
	defer s.turn.Unlock()
	if !changes[0].done {
		s.mu.Lock()
		batch := s.waiting
		s.waiting = nil
		s.mu.Unlock()
		// Others wait for this too, so it goes on when this caller hangs up.
		batchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), profileTimeout)
		defer cancel()
		err := s.applyBatch(batchCtx, batch)
		for _, change := range batch {
			if !change.done && err != nil {
				change.refused = err
			}
			change.done = true
		}
	}
	for _, change := range changes {
		if change.refused != nil && !errors.Is(change.refused, ErrProfileChange) {
			return change.refused
		}
	}
	return nil
}

// applyBatch marks the changes that are stored as done, also when it fails later.
func (s *IdentityService) applyBatch(ctx context.Context, batch []*profileChange) error {
	byUser := map[userKey][]*profileChange{}
	var users []userKey
	for _, change := range batch {
		user := userKey{change.projectID, change.userID}
		if byUser[user] == nil {
			users = append(users, user)
		}
		byUser[user] = append(byUser[user], change)
	}
	// While an erasure is under way, or waits to be tried again, what is stored from
	// before it must not come back in a newer profile.
	erased, err := erasedSince(ctx, s.db, time.Now())
	if err != nil {
		return err
	}
	for len(users) > 0 {
		some := users[:min(len(users), profilesPerQuery)]
		users = users[len(some):]
		profiles, loadErr := s.load(ctx, some)
		if loadErr != nil {
			return loadErr
		}
		changed := make(map[userKey]*profile, len(some))
		for _, user := range some {
			current := profiles[user]
			if at, ok := erased[user]; current == nil || ok && !current.updatedAt.After(at) {
				current = newProfile()
			}
			for _, change := range byUser[user] {
				next, changeErr := current.apply(change)
				if changeErr != nil {
					change.refused = changeErr
					continue
				}
				current, changed[user] = next, next
			}
		}
		err = insertProfiles(ctx, s.ch, changed)
		if err != nil {
			return err
		}
		for _, user := range some {
			for _, change := range byUser[user] {
				change.done = true
			}
		}
	}
	return nil
}

func (s *IdentityService) load(ctx context.Context, users []userKey) (map[userKey]*profile, error) {
	projectIDs, userIDs := map[string]struct{}{}, map[string]struct{}{}
	for _, user := range users {
		projectIDs[user.projectID], userIDs[user.userID] = struct{}{}, struct{}{}
	}
	rows, err := s.ch.Query(ctx, `
		SELECT toString(project_id), user_id, user_properties, user_properties_num, user_properties_bool, user_properties_null,
			user_properties_protected, first_seen, last_seen, updated_at
		FROM user_profiles FINAL
		WHERE project_id IN {projectIDs:Array(UUID)} AND user_id IN {userIDs:Array(String)}
	`, db.Param("projectIDs", sortedKeys(projectIDs)), db.Param("userIDs", sortedKeys(userIDs)))
	if err != nil {
		return nil, fmt.Errorf("load user profiles: %w", err)
	}
	defer rows.Close()

	profiles := make(map[userKey]*profile, len(users))
	for rows.Next() {
		var user userKey
		var null, protected []string
		p := newProfile()
		err = rows.Scan(&user.projectID, &user.userID, &p.text, &p.num, &p.flags, &null, &protected, &p.firstSeen, &p.lastSeen, &p.updatedAt)
		if err != nil {
			return nil, fmt.Errorf("scan user profile: %w", err)
		}
		p.null, p.protected = keySet(null), keySet(protected)
		profiles[user] = p
	}
	err = rows.Err()
	if err != nil {
		return nil, fmt.Errorf("read user profiles: %w", err)
	}
	return profiles, nil
}

func insertProfiles(ctx context.Context, ch driver.Conn, profiles map[userKey]*profile) error {
	if len(profiles) == 0 {
		return nil
	}
	batch, err := ch.PrepareBatch(ctx, `INSERT INTO user_profiles (
		project_id, user_id, email, email_domain,
		user_properties, user_properties_num, user_properties_bool, user_properties_null, user_properties_protected,
		first_seen, last_seen, updated_at
	)`)
	if err != nil {
		return fmt.Errorf("prepare user profiles: %w", err)
	}
	defer batch.Close()
	for user, p := range profiles {
		email := p.email()
		err = batch.Append(
			user.projectID, user.userID, email, emailDomain(email),
			p.text, p.num, p.flags, sortedKeys(p.null), sortedKeys(p.protected),
			p.firstSeen, p.lastSeen, p.updatedAt,
		)
		if err != nil {
			return fmt.Errorf("append user profile: %w", err)
		}
	}
	err = batch.Send()
	if err != nil {
		return fmt.Errorf("store user profiles: %w", err)
	}
	return nil
}

type mapUpsert struct {
	UpdatedAt time.Time
	ProjectID string
	DeviceID  string
	UserID    string
}

func upsertDeviceMappings(ctx context.Context, ch driver.Conn, mappings map[[2]string]mapUpsert) error {
	if len(mappings) == 0 {
		return nil
	}
	batch, err := ch.PrepareBatch(ctx, "INSERT INTO device_user_map (project_id, device_id, user_id, updated_at)")
	if err != nil {
		return fmt.Errorf("prepare device mappings: %w", err)
	}
	defer batch.Close()
	for _, m := range mappings {
		err = batch.Append(m.ProjectID, m.DeviceID, m.UserID, m.UpdatedAt)
		if err != nil {
			return fmt.Errorf("append device mapping: %w", err)
		}
	}
	err = batch.Send()
	if err != nil {
		return fmt.Errorf("store device mappings: %w", err)
	}
	return nil
}

func emailDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at <= 0 || at >= len(email)-1 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}
