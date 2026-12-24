package service

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"strconv"
	"strings"
	"time"

	"wirelog/internal/db"
)

const (
	settingSessionKey     = "session_key"
	settingAdminKeyHash   = "admin_key_hash"
	settingAdminKeyPrefix = "admin_key_prefix"
	settingAdminKeyMade   = "admin_key_created_at"
	settingAdminKeyUsed   = "admin_key_last_used_at"
	settingAddressKey     = "address_key"
	settingRestoredAt     = "restored_at"
)

const randomKeyBytes = 32

// InstanceService stores the settings that belong to the whole instance.
type InstanceService struct {
	db *sql.DB
}

// NewInstanceService creates an instance settings service.
func NewInstanceService(sqlDB *sql.DB) *InstanceService {
	return &InstanceService{db: sqlDB}
}

// SessionKey returns the key that signs admin sessions, creating it on first use.
func (s *InstanceService) SessionKey(ctx context.Context) ([]byte, error) {
	return s.randomKey(ctx, settingSessionKey)
}

// AddressKey returns the key that hashed addresses depend on, creating it on first
// use. A restore keeps it, so that an address goes on having the same hash.
func (s *InstanceService) AddressKey(ctx context.Context) ([]byte, error) {
	return s.randomKey(ctx, settingAddressKey)
}

// RotateAdminKey replaces the instance admin key (ak_) and returns the new one once.
func (s *InstanceService) RotateAdminKey(ctx context.Context) (string, error) {
	key := GenerateAdminKey()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2), ($3, $4), ($5, $6), ($7, '')
		ON CONFLICT (key) DO UPDATE SET value = excluded.value
	`, settingAdminKeyHash, HashToken(key), settingAdminKeyPrefix, TokenPrefix(key),
		settingAdminKeyMade, millisText(time.Now()), settingAdminKeyUsed)
	if err != nil {
		return "", fmt.Errorf("rotate admin key: %w", err)
	}
	return key, nil
}

// AdminKey describes the instance admin key without revealing it.
type AdminKey struct {
	CreatedAt time.Time
	// LastUsedAt is zero until the key is used, and up to lastUsedInterval behind.
	LastUsedAt time.Time
	// Prefix is empty when no key was created.
	Prefix string
}

// AdminKey returns what is known about the current admin key.
func (s *InstanceService) AdminKey(ctx context.Context) (AdminKey, error) {
	var key AdminKey
	var err error
	key.Prefix, err = s.get(ctx, settingAdminKeyPrefix)
	if err == nil {
		key.CreatedAt, err = s.getTime(ctx, settingAdminKeyMade)
	}
	if err == nil {
		key.LastUsedAt, err = s.getTime(ctx, settingAdminKeyUsed)
	}
	return key, err
}

// AdminKeyValid reports whether key is the current instance admin key.
func (s *InstanceService) AdminKeyValid(ctx context.Context, key string) (bool, error) {
	if !strings.HasPrefix(key, "ak_") {
		return false, nil
	}
	hash, err := s.get(ctx, settingAdminKeyHash)
	if err != nil {
		return false, err
	}
	if hash == "" || subtle.ConstantTimeCompare([]byte(hash), []byte(HashToken(key))) != 1 {
		return false, nil
	}
	s.touchAdminKey(ctx)
	return true, nil
}

// EndAllSessions replaces the session key after a restore. The restored database
// would otherwise accept sessions that were ended after its backup. It also notes
// the time, because keys that were revoked since then work again.
func (s *InstanceService) EndAllSessions(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM settings WHERE key = $1", settingSessionKey)
	if err != nil {
		return fmt.Errorf("end all sessions: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = excluded.value
	`, settingRestoredAt, millisText(time.Now()))
	if err != nil {
		return fmt.Errorf("note the restore: %w", err)
	}
	return nil
}

// RestoredAt returns when a backup was last restored, or zero.
func (s *InstanceService) RestoredAt(ctx context.Context) (time.Time, error) {
	return s.getTime(ctx, settingRestoredAt)
}

// EndSession remembers that a session was ended before it expired.
func (s *InstanceService) EndSession(ctx context.Context, id string, expires time.Time) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM ended_sessions WHERE expires_at < $1", db.Millis(time.Now()))
	if err != nil {
		return fmt.Errorf("remove expired sessions: %w", err)
	}
	_, err = s.db.ExecContext(ctx, "INSERT INTO ended_sessions (id, expires_at) VALUES ($1, $2) ON CONFLICT DO NOTHING", id, db.Millis(expires))
	if err != nil {
		return fmt.Errorf("end session: %w", err)
	}
	return nil
}

// SessionEnded reports whether EndSession was called for a session.
func (s *InstanceService) SessionEnded(ctx context.Context, id string) (bool, error) {
	var ended bool
	err := s.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM ended_sessions WHERE id = $1)", id).Scan(&ended)
	if err != nil {
		return false, fmt.Errorf("look up session: %w", err)
	}
	return ended, nil
}

func (s *InstanceService) randomKey(ctx context.Context, setting string) ([]byte, error) {
	fresh := make([]byte, randomKeyBytes)
	_, err := rand.Read(fresh)
	if err != nil {
		return nil, fmt.Errorf("generate %s: %w", setting, err)
	}
	_, err = s.db.ExecContext(ctx, `
		INSERT INTO settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO NOTHING
	`, setting, hex.EncodeToString(fresh))
	if err != nil {
		return nil, fmt.Errorf("store %s: %w", setting, err)
	}
	stored, err := s.get(ctx, setting)
	if err != nil {
		return nil, err
	}
	key, err := hex.DecodeString(stored)
	if err != nil {
		return nil, fmt.Errorf("decode %s: %w", setting, err)
	}
	return key, nil
}

// touchAdminKey records a use, at most once per lastUsedInterval.
func (s *InstanceService) touchAdminKey(ctx context.Context) {
	now := time.Now()
	used, err := s.getTime(ctx, settingAdminKeyUsed)
	if err == nil && now.Sub(used) <= lastUsedInterval {
		return
	}
	if err == nil {
		_, err = s.db.ExecContext(ctx, "UPDATE settings SET value = $1 WHERE key = $2", millisText(now), settingAdminKeyUsed)
	}
	if err != nil {
		log.Printf("update the admin key's last use: %v", err)
	}
}

func millisText(t time.Time) string { return strconv.FormatInt(db.Millis(t), 10) }

// getTime returns zero for a time that is not set.
func (s *InstanceService) getTime(ctx context.Context, key string) (time.Time, error) {
	value, err := s.get(ctx, key)
	if err != nil || value == "" {
		return time.Time{}, err
	}
	millis, err := strconv.ParseInt(value, 10, 64)
	if err != nil {
		return time.Time{}, fmt.Errorf("read setting %s: %w", key, err)
	}
	return time.UnixMilli(millis).UTC(), nil
}

func (s *InstanceService) get(ctx context.Context, key string) (string, error) {
	var value string
	err := s.db.QueryRowContext(ctx, "SELECT value FROM settings WHERE key = $1", key).Scan(&value)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read setting %s: %w", key, err)
	}
	return value, nil
}
