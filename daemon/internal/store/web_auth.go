package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// WebSessionRecord persists only the SHA-256 hash of an opaque browser session cookie.
type WebSessionRecord struct {
	TokenHash  string    `json:"token_hash"`
	DeviceID   string    `json:"device_id"`
	DeviceName string    `json:"device_name"`
	ExpiresAt  time.Time `json:"expires_at"`
	CreatedAt  time.Time `json:"created_at"`
}

// PasskeyRecord stores only the WebAuthn credential ID and P-256 public key (no secrets).
type PasskeyRecord struct {
	ID         string     `json:"id"`
	DeviceID   string     `json:"device_id"`
	Label      string     `json:"label"`
	PublicKeyX string     `json:"-"`
	PublicKeyY string     `json:"-"`
	SignCount  uint32     `json:"sign_count"`
	RPID       string     `json:"rp_id"`
	CreatedAt  time.Time  `json:"created_at"`
	LastUsedAt *time.Time `json:"last_used_at,omitempty"`
}

func (s *Store) SaveWebSession(ctx context.Context, tokenHash, deviceID, deviceName string, expiresAt time.Time) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO web_sessions (token_hash, device_id, device_name, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(token_hash) DO UPDATE SET
			device_id = excluded.device_id,
			device_name = excluded.device_name,
			expires_at = excluded.expires_at
	`, tokenHash, deviceID, deviceName, formatTime(expiresAt), formatTime(now))
	if err != nil {
		return fmt.Errorf("save web session: %w", err)
	}
	return nil
}

func (s *Store) GetWebSession(ctx context.Context, tokenHash string) (*WebSessionRecord, error) {
	var rec WebSessionRecord
	var expiresRaw, createdRaw string
	err := s.db.QueryRowContext(ctx, `
		SELECT token_hash, device_id, device_name, expires_at, created_at
		FROM web_sessions
		WHERE token_hash = ?
	`, tokenHash).Scan(&rec.TokenHash, &rec.DeviceID, &rec.DeviceName, &expiresRaw, &createdRaw)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get web session: %w", err)
	}
	rec.ExpiresAt = parseTime(expiresRaw)
	rec.CreatedAt = parseTime(createdRaw)
	if time.Now().UTC().After(rec.ExpiresAt) {
		_, _ = s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE token_hash = ?`, tokenHash)
		return nil, ErrNotFound
	}
	return &rec, nil
}

func (s *Store) DeleteWebSession(ctx context.Context, tokenHash string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE token_hash = ?`, tokenHash)
	if err != nil {
		return fmt.Errorf("delete web session: %w", err)
	}
	return nil
}

func (s *Store) DeleteWebSessionsForDevice(ctx context.Context, deviceID string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM web_sessions WHERE device_id = ?`, deviceID)
	if err != nil {
		return fmt.Errorf("delete web sessions for device: %w", err)
	}
	return nil
}

func (s *Store) SavePasskey(ctx context.Context, pk *PasskeyRecord) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO passkeys (id, device_id, label, public_key_x, public_key_y, sign_count, rp_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)
	`, pk.ID, pk.DeviceID, pk.Label, pk.PublicKeyX, pk.PublicKeyY, pk.SignCount, pk.RPID, formatTime(now))
	if err != nil {
		return fmt.Errorf("save passkey: %w", err)
	}
	pk.CreatedAt = now
	return nil
}

func (s *Store) GetPasskey(ctx context.Context, id string) (*PasskeyRecord, error) {
	var pk PasskeyRecord
	var createdRaw string
	var lastUsed sql.NullString
	err := s.db.QueryRowContext(ctx, `
		SELECT id, device_id, label, public_key_x, public_key_y, sign_count, rp_id, created_at, last_used_at
		FROM passkeys WHERE id = ?
	`, id).Scan(&pk.ID, &pk.DeviceID, &pk.Label, &pk.PublicKeyX, &pk.PublicKeyY, &pk.SignCount, &pk.RPID, &createdRaw, &lastUsed)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, fmt.Errorf("get passkey: %w", err)
	}
	pk.CreatedAt = parseTime(createdRaw)
	if lastUsed.Valid {
		t := parseTime(lastUsed.String)
		pk.LastUsedAt = &t
	}
	return &pk, nil
}

func (s *Store) ListPasskeys(ctx context.Context, rpID string) ([]PasskeyRecord, error) {
	var (
		rows *sql.Rows
		err  error
	)
	if rpID != "" {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, device_id, label, public_key_x, public_key_y, sign_count, rp_id, created_at, last_used_at
			FROM passkeys WHERE rp_id = ? ORDER BY created_at DESC
		`, rpID)
	} else {
		rows, err = s.db.QueryContext(ctx, `
			SELECT id, device_id, label, public_key_x, public_key_y, sign_count, rp_id, created_at, last_used_at
			FROM passkeys ORDER BY created_at DESC
		`)
	}
	if err != nil {
		return nil, fmt.Errorf("list passkeys: %w", err)
	}
	defer rows.Close()

	out := make([]PasskeyRecord, 0)
	for rows.Next() {
		var pk PasskeyRecord
		var createdRaw string
		var lastUsed sql.NullString
		if err := rows.Scan(&pk.ID, &pk.DeviceID, &pk.Label, &pk.PublicKeyX, &pk.PublicKeyY, &pk.SignCount, &pk.RPID, &createdRaw, &lastUsed); err != nil {
			return nil, fmt.Errorf("scan passkey: %w", err)
		}
		pk.CreatedAt = parseTime(createdRaw)
		if lastUsed.Valid {
			t := parseTime(lastUsed.String)
			pk.LastUsedAt = &t
		}
		out = append(out, pk)
	}
	return out, rows.Err()
}

func (s *Store) UpdatePasskeySignCount(ctx context.Context, id string, signCount uint32) error {
	now := time.Now().UTC()
	_, err := s.db.ExecContext(ctx, `
		UPDATE passkeys SET sign_count = ?, last_used_at = ? WHERE id = ?
	`, signCount, formatTime(now), id)
	if err != nil {
		return fmt.Errorf("update passkey sign count: %w", err)
	}
	return nil
}

func (s *Store) DeletePasskey(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `DELETE FROM passkeys WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete passkey: %w", err)
	}
	return nil
}
