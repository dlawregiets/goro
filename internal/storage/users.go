package storage

import (
	"database/sql"
	"errors"
	"fmt"
)

// User is a Goro account.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	Role         string
	// MustChangePassword forces the user to pick a new password before using
	// anything else. Set for bootstrapped and admin-reset accounts.
	MustChangePassword bool
}

// CreateUser inserts a user. The caller supplies the already-hashed password.
func (db *DB) CreateUser(username, passwordHash, role string) (User, error) {
	res, err := db.sql.Exec(
		`INSERT INTO users (username, password_hash, role) VALUES (?, ?, ?)`,
		username, passwordHash, role)
	if err != nil {
		return User{}, fmt.Errorf("create user %q: %w", username, asConflict(err))
	}
	id, err := res.LastInsertId()
	if err != nil {
		return User{}, err
	}
	return User{ID: id, Username: username, PasswordHash: passwordHash, Role: role}, nil
}

// SetMustChangePassword records whether a user must pick a new password.
func (db *DB) SetMustChangePassword(id int64, mustChange bool) error {
	res, err := db.sql.Exec(`UPDATE users SET must_change_password = ? WHERE id = ?`, mustChange, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// UserByUsername looks a user up by name.
func (db *DB) UserByUsername(username string) (User, error) {
	var u User
	err := db.sql.QueryRow(
		`SELECT id, username, password_hash, role, must_change_password FROM users WHERE username = ?`,
		username).Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	return u, nil
}

// ListUsers returns all users ordered by name.
func (db *DB) ListUsers() ([]User, error) {
	rows, err := db.sql.Query(
		`SELECT id, username, password_hash, role, must_change_password FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		var u User
		if err := rows.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword); err != nil {
			return nil, err
		}
		users = append(users, u)
	}
	return users, rows.Err()
}

// SetPasswordHash replaces a user's password hash.
func (db *DB) SetPasswordHash(id int64, hash string) error {
	res, err := db.sql.Exec(`UPDATE users SET password_hash = ? WHERE id = ?`, hash, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// DeleteUser removes a user and, by cascade, their keys, sessions and requests.
func (db *DB) DeleteUser(id int64) error {
	res, err := db.sql.Exec(`DELETE FROM users WHERE id = ?`, id)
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
