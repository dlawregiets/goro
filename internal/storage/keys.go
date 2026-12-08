package storage

import (
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"time"
)

// APIKey is a client credential issued by Goro. The plaintext is never stored.
type APIKey struct {
	ID        int64
	UserID    int64
	Name      string
	CreatedAt time.Time
	RevokedAt *time.Time
	// InUse means request history refers to this key, so it can only be
	// revoked: deleting it would leave the audit rows pointing at nothing.
	InUse bool
}

// hashKey returns the SHA-256 hex digest used as the stored lookup value.
func hashKey(plaintext string) string {
	sum := sha256.Sum256([]byte(plaintext))
	return hex.EncodeToString(sum[:])
}

// CreateAPIKey issues a key and returns its plaintext once. It refuses a
// disabled owner, so a request that raced the disable sweep cannot mint a key
// that outlives the account's revocation.
func (db *DB) CreateAPIKey(userID int64, name string) (APIKey, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return APIKey{}, "", err
	}
	plaintext := "goro-" + base64.RawURLEncoding.EncodeToString(buf)
	now := time.Now().UTC()

	res, err := db.sql.Exec(
		`INSERT INTO api_keys (user_id, name, key_hash, created_at)
		 SELECT ?, ?, ?, ? FROM users WHERE id = ? AND disabled = 0`,
		userID, name, hashKey(plaintext), formatTime(now), userID)
	if err != nil {
		return APIKey{}, "", fmt.Errorf("create api key: %w", err)
	}
	if err := requireAffected(res); err != nil {
		return APIKey{}, "", err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return APIKey{}, "", err
	}
	return APIKey{ID: id, UserID: userID, Name: name, CreatedAt: now}, plaintext, nil
}

// LookupAPIKey resolves a plaintext key to its record, rejecting revoked keys
// and keys whose owner is disabled.
func (db *DB) LookupAPIKey(plaintext string) (APIKey, error) {
	var (
		k         APIKey
		createdAt string
		revokedAt sql.NullString
	)
	err := db.sql.QueryRow(
		`SELECT k.id, k.user_id, k.name, k.created_at, k.revoked_at
		 FROM api_keys k JOIN users u ON u.id = k.user_id
		 WHERE k.key_hash = ? AND k.revoked_at IS NULL AND u.disabled = 0`,
		hashKey(plaintext)).Scan(&k.ID, &k.UserID, &k.Name, &createdAt, &revokedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, err
	}
	if k.CreatedAt, err = parseTime(createdAt); err != nil {
		return APIKey{}, err
	}
	if revokedAt.Valid {
		t, err := parseTime(revokedAt.String)
		if err != nil {
			return APIKey{}, err
		}
		k.RevokedAt = &t
	}
	return k, nil
}

// ListAPIKeys returns a user's keys, or every key when userID is 0.
func (db *DB) ListAPIKeys(userID int64) ([]APIKey, error) {
	query := `SELECT id, user_id, name, created_at, revoked_at,
		EXISTS (SELECT 1 FROM requests WHERE api_key_id = api_keys.id)
		FROM api_keys`
	args := []any{}
	if userID != 0 {
		query += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY created_at DESC`

	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var keys []APIKey
	for rows.Next() {
		var (
			k         APIKey
			createdAt string
			revokedAt sql.NullString
			inUse     int
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &createdAt, &revokedAt, &inUse); err != nil {
			return nil, err
		}
		k.InUse = inUse != 0
		if k.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		if revokedAt.Valid {
			t, err := parseTime(revokedAt.String)
			if err != nil {
				return nil, err
			}
			k.RevokedAt = &t
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// RevokeAPIKey marks a key unusable.
func (db *DB) RevokeAPIKey(id int64) error {
	res, err := db.sql.Exec(
		`UPDATE api_keys SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		formatTime(time.Now().UTC()), id)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

// DeleteAPIKey removes a key no request refers to. History keeps the key's id,
// so a used key can only be revoked.
func (db *DB) DeleteAPIKey(id int64) error {
	var used int
	if err := db.sql.QueryRow(`SELECT COUNT(*) FROM requests WHERE api_key_id = ?`, id).Scan(&used); err != nil {
		return fmt.Errorf("delete api key: count requests: %w", err)
	}
	if used > 0 {
		return ErrInUse
	}
	res, err := db.sql.Exec(`DELETE FROM api_keys WHERE id = ?`, id)
	if err != nil {
		return fmt.Errorf("delete api key: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
