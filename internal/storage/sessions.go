package storage

import (
	"crypto/rand"
	"encoding/base64"
	"time"
)

// sessionLifetime is how long a UI session stays valid.
const sessionLifetime = 30 * 24 * time.Hour

// CreateSession starts a UI session and returns its opaque token.
func (db *DB) CreateSession(userID int64) (string, error) {
	// Sweep expired rows here: nothing else ever deletes them.
	cutoff := formatTime(time.Now().UTC().Add(-sessionLifetime))
	if _, err := db.sql.Exec(`DELETE FROM sessions WHERE created_at <= ?`, cutoff); err != nil {
		return "", err
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	// Only the digest is stored, like api_keys: a database disclosure must not
	// yield a usable session.
	_, err := db.sql.Exec(
		`INSERT INTO sessions (token, user_id, created_at) VALUES (?, ?, ?)`,
		hashKey(token), userID, formatTime(time.Now().UTC()))
	if err != nil {
		return "", err
	}
	return token, nil
}

// SessionUser resolves a session token to its user, rejecting expired sessions
// and disabled accounts.
func (db *DB) SessionUser(token string) (User, error) {
	cutoff := formatTime(time.Now().UTC().Add(-sessionLifetime))
	return scanUser(db.sql.QueryRow(
		`SELECT u.id, u.username, u.password_hash, u.role, u.must_change_password, u.allowed_models, u.disabled
		 FROM sessions s JOIN users u ON u.id = s.user_id
		 WHERE s.token = ? AND s.created_at > ? AND u.disabled = 0`,
		hashKey(token), cutoff))
}

// DeleteUserSessions ends every session of one user, so a password change signs
// out any browser already holding a cookie.
func (db *DB) DeleteUserSessions(userID int64) error {
	_, err := db.sql.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// DeleteSession ends a session.
func (db *DB) DeleteSession(token string) error {
	_, err := db.sql.Exec(`DELETE FROM sessions WHERE token = ?`, hashKey(token))
	return err
}
