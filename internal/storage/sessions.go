package storage

import (
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"errors"
	"time"
)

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

// SessionUser resolves a session token to its user.
func (db *DB) SessionUser(token string) (User, error) {
	var u User
	err := db.sql.QueryRow(
		`SELECT u.id, u.username, u.password_hash, u.role, u.must_change_password FROM sessions s
		 JOIN users u ON u.id = s.user_id WHERE s.token = ?`, token).
		Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	return u, err
}

// DeleteSession ends a session.
func (db *DB) DeleteSession(token string) error {
	_, err := db.sql.Exec(`DELETE FROM sessions WHERE token = ?`, token)
	return err
}
