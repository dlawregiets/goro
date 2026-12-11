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
	// ExpiresAt is nil for a key that never expires.
	ExpiresAt *time.Time
	// Expired reports whether ExpiresAt is in the past. Only listings that
	// include expired keys (ListAPIKeysIncludingExpired) set it.
	Expired bool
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
	return db.CreateAPIKeyExpiring(userID, name, nil)
}

// CreateAPIKeyExpiring is CreateAPIKey with an optional expiry; nil means the
// key never expires.
func (db *DB) CreateAPIKeyExpiring(userID int64, name string, expiresAt *time.Time) (APIKey, string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return APIKey{}, "", err
	}
	plaintext := "goro-" + base64.RawURLEncoding.EncodeToString(buf)
	now := time.Now().UTC()

	var expires sql.NullString
	if expiresAt != nil {
		expires = sql.NullString{String: formatTime(*expiresAt), Valid: true}
	}
	res, err := db.sql.Exec(
		`INSERT INTO api_keys (user_id, name, key_hash, created_at, expires_at)
		 SELECT ?, ?, ?, ?, ? FROM users WHERE id = ? AND disabled = 0`,
		userID, name, hashKey(plaintext), formatTime(now), expires, userID)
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
	return APIKey{ID: id, UserID: userID, Name: name, CreatedAt: now, ExpiresAt: expiresAt}, plaintext, nil
}

// LookupAPIKey resolves a plaintext key to its record, rejecting revoked
// keys, expired keys, keys whose owner is disabled, and keys whose owner
// still has to change a reset password (such an owner reaches only the
// account page, so their keys wait with them).
func (db *DB) LookupAPIKey(plaintext string) (APIKey, error) {
	var (
		k         APIKey
		createdAt string
	)
	err := db.sql.QueryRow(
		`SELECT k.id, k.user_id, k.name, k.created_at
		 FROM api_keys k JOIN users u ON u.id = k.user_id
		 WHERE k.key_hash = ? AND k.revoked_at IS NULL AND u.disabled = 0
		   AND u.must_change_password = 0
		   AND (k.expires_at IS NULL OR k.expires_at > ?)`,
		hashKey(plaintext), formatTime(time.Now().UTC())).Scan(&k.ID, &k.UserID, &k.Name, &createdAt)
	if errors.Is(err, sql.ErrNoRows) {
		return APIKey{}, ErrNotFound
	}
	if err != nil {
		return APIKey{}, err
	}
	if k.CreatedAt, err = parseTime(createdAt); err != nil {
		return APIKey{}, err
	}
	return k, nil
}

// ListAPIKeys returns a user's active keys, or every active key when userID is
// 0: not revoked and not expired. A revoked or expired key keeps its row for
// the usage history that points at it, but it is no longer shown as live.
func (db *DB) ListAPIKeys(userID int64) ([]APIKey, error) {
	return db.listAPIKeys(userID, false)
}

// ListAPIKeysIncludingExpired is ListAPIKeys plus expired keys (marked via
// Expired), for the admin users page: an admin responding to a leaked key
// must still be able to see and revoke a key whose expiry has passed.
func (db *DB) ListAPIKeysIncludingExpired(userID int64) ([]APIKey, error) {
	return db.listAPIKeys(userID, true)
}

// APIKeyUserID resolves a live key id to its owner's id, whether or not the
// key has expired (revoking an expired key is still a meaningful cleanup).
// Revoked or unknown ids report ErrNotFound.
func (db *DB) APIKeyUserID(id int64) (int64, error) {
	var userID int64
	err := db.sql.QueryRow(
		`SELECT user_id FROM api_keys WHERE id = ? AND revoked_at IS NULL`, id).Scan(&userID)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrNotFound
	}
	return userID, err
}

func (db *DB) listAPIKeys(userID int64, includeExpired bool) ([]APIKey, error) {
	now := time.Now().UTC()
	query := `SELECT id, user_id, name, created_at, expires_at FROM api_keys WHERE revoked_at IS NULL`
	args := []any{}
	if !includeExpired {
		query += ` AND (expires_at IS NULL OR expires_at > ?)`
		args = append(args, formatTime(now))
	}
	if userID != 0 {
		query += ` AND user_id = ?`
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
			expiresAt sql.NullString
		)
		if err := rows.Scan(&k.ID, &k.UserID, &k.Name, &createdAt, &expiresAt); err != nil {
			return nil, err
		}
		if k.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, err
		}
		if expiresAt.Valid {
			t, err := parseTime(expiresAt.String)
			if err != nil {
				return nil, err
			}
			k.ExpiresAt = new(t)
			k.Expired = !t.After(now)
		}
		keys = append(keys, k)
	}
	return keys, rows.Err()
}

// RevokeAPIKey marks a key unusable and deletes its digest, so a leaked hash
// cannot come back to life.
func (db *DB) RevokeAPIKey(id int64) error {
	res, err := db.sql.Exec(
		`UPDATE api_keys SET revoked_at = ?, key_hash = NULL WHERE id = ? AND revoked_at IS NULL`,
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
