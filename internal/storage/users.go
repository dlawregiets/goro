package storage

import (
	"database/sql"
	"encoding/json"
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
	// AllowedModels restricts which model aliases this user may use. nil means
	// every model; an empty non-nil slice means none.
	AllowedModels []string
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

// userColumns is the column list scanUser expects, in order.
const userColumns = `id, username, password_hash, role, must_change_password, allowed_models`

// scanUser reads one user row.
func scanUser(s rowScanner) (User, error) {
	var (
		u       User
		allowed sql.NullString
	)
	err := s.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword, &allowed)
	if errors.Is(err, sql.ErrNoRows) {
		return User{}, ErrNotFound
	}
	if err != nil {
		return User{}, err
	}
	if allowed.Valid && allowed.String != "" {
		// "[]" decodes to a non-nil empty slice, which means "no models".
		if err := json.Unmarshal([]byte(allowed.String), &u.AllowedModels); err != nil {
			return User{}, fmt.Errorf("decode allowed models: %w", err)
		}
	}
	return u, nil
}

// encodeAliases stores a grant list. nil means every model and is kept as NULL;
// only a real empty list is written as "[]".
func encodeAliases(aliases []string) (sql.NullString, error) {
	if aliases == nil {
		return sql.NullString{}, nil
	}
	encoded, err := json.Marshal(aliases)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(encoded), Valid: true}, nil
}

// SetUserAllowedModels replaces a user's model grant. nil grants every model.
func (db *DB) SetUserAllowedModels(id int64, aliases []string) error {
	encoded, err := encodeAliases(aliases)
	if err != nil {
		return err
	}
	res, err := db.sql.Exec(`UPDATE users SET allowed_models = ? WHERE id = ?`, encoded, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// UserByUsername looks a user up by name.
func (db *DB) UserByUsername(username string) (User, error) {
	return scanUser(db.sql.QueryRow(`SELECT `+userColumns+` FROM users WHERE username = ?`, username))
}

// UserByID looks a user up by id.
func (db *DB) UserByID(id int64) (User, error) {
	return scanUser(db.sql.QueryRow(`SELECT `+userColumns+` FROM users WHERE id = ?`, id))
}

// ListUsers returns all users ordered by name.
func (db *DB) ListUsers() ([]User, error) {
	rows, err := db.sql.Query(`SELECT ` + userColumns + ` FROM users ORDER BY username`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var users []User
	for rows.Next() {
		u, err := scanUser(rows)
		if err != nil {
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
