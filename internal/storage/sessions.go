package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

// sessionLifetime is how long a UI session stays valid.
const sessionLifetime = 30 * 24 * time.Hour

// CreateSession starts a UI session and returns its opaque token.
func (db *DB) CreateSession(userID int64) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := base64.RawURLEncoding.EncodeToString(buf)
	_, err := db.sql.Exec(
		`INSERT INTO sessions (token, user_id, created_at) VALUES (?, ?, ?)`,
		token, userID, formatTime(time.Now().UTC()))
	if err != nil {
		return "", err
	}
	return token, nil
}

// SessionUser resolves a session token to its user, rejecting expired sessions.
func (db *DB) SessionUser(token string) (User, error) {
	var u User
	cutoff := formatTime(time.Now().UTC().Add(-sessionLifetime))
	err := db.sql.QueryRow(
		`SELECT u.id, u.username, u.password_hash, u.role, u.must_change_password FROM sessions s
		 JOIN users u ON u.id = s.user_id WHERE s.token = ? AND s.created_at > ?`, token, cutoff).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// DeleteUserSessions ends every session of one user, so a password change signs
// out any browser already holding a cookie.
func (db *DB) DeleteUserSessions(userID int64) error {
	_, err := db.sql.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// DeleteSession ends a session.
func (db *DB) DeleteSession(token string) error {
	_, err := db.sql.Exec(`DELETE FROM sessions WHERE token = ?`, token)
	return err
}
