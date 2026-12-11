package storage

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// User is a Goro account.
type User struct {
	ID           int64
	Username     string
	PasswordHash string
	Role         string
	// Disabled keeps the account and its request history, but blocks sign-in.
	Disabled bool
	// MustChangePassword forces the user to pick a new password before using
	// anything else. Set for bootstrapped and admin-reset accounts.
	MustChangePassword bool
	// AllowedModels restricts which model aliases this user may use. nil means
	// every model; an empty non-nil slice means none.
	AllowedModels []string
}

// CreateUser inserts a user. The caller supplies the already-hashed password.
// Usernames are unique case-insensitively: "Admin" must not shadow "admin",
// which SQLite's binary collation would otherwise happily allow.
func (db *DB) CreateUser(username, passwordHash, role string) (User, error) {
	username = strings.TrimSpace(username)
	existing, err := db.ListUsers()
	if err != nil {
		return User{}, err
	}
	for _, u := range existing {
		if strings.EqualFold(u.Username, username) {
			return User{}, fmt.Errorf("create user %q: %w", username, ErrConflict)
		}
	}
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
const userColumns = `id, username, password_hash, role, must_change_password, allowed_models, disabled`

// scanUser reads one user row.
func scanUser(s rowScanner) (User, error) {
	var (
		u       User
		allowed sql.NullString
	)
	err := s.Scan(&u.ID, &u.Username, &u.PasswordHash, &u.Role, &u.MustChangePassword, &allowed, &u.Disabled)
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

// SetUserDisabled blocks an account without erasing its audit history.
// Disabling also revokes its keys and signs it out in the same transaction;
// re-enabling does not restore either.
func (db *DB) SetUserDisabled(id int64, disabled bool) error {
	return db.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(`UPDATE users SET disabled = ? WHERE id = ?`, disabled, id)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		if !disabled {
			return nil
		}
		if _, err := tx.Exec(
			`UPDATE api_keys SET revoked_at = ?, key_hash = NULL WHERE user_id = ? AND revoked_at IS NULL`,
			formatTime(time.Now().UTC()), id); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, id)
		return err
	})
}

// withTx runs fn inside one transaction, rolling back on any error so callers
// get all-or-nothing writes.
func (db *DB) withTx(fn func(tx *sql.Tx) error) error {
	tx, err := db.sql.Begin()
	if err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

// ChangePassword replaces a user's password hash and forced-change flag and
// revokes their sessions in one transaction, conditional on the current hash:
// a concurrent change that already applied leaves nothing for this call to
// write, and ErrNotFound reports that. A failure mid-change therefore never
// leaves a new password with old sessions alive.
func (db *DB) ChangePassword(userID int64, oldHash, newHash string, mustChange bool) error {
	return db.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE users SET password_hash = ?, must_change_password = ? WHERE id = ? AND password_hash = ?`,
			newHash, mustChange, userID, oldHash)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
		return err
	})
}

// ResetPassword replaces a user's password hash, sets the forced-change flag
// and revokes every session in one transaction: an admin reset or a recovery
// must never leave stale sessions behind a half-applied write. It also revokes
// the user's API keys: a reset usually happens because a credential leaked,
// and a leaked key must not outlive the password that was reset over it.
func (db *DB) ResetPassword(userID int64, newHash string, mustChange bool) error {
	return db.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE users SET password_hash = ?, must_change_password = ? WHERE id = ?`,
			newHash, mustChange, userID)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		if err := revokeUserKeysTx(tx, userID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
		return err
	})
}

// revokeUserKeysTx revokes every live key of a user inside tx, deleting the
// digests so a revoked key can never be revived by a later write.
func revokeUserKeysTx(tx *sql.Tx, userID int64) error {
	_, err := tx.Exec(
		`UPDATE api_keys SET revoked_at = ?, key_hash = NULL WHERE user_id = ? AND revoked_at IS NULL`,
		formatTime(time.Now().UTC()), userID)
	return err
}

// RecoverPassword resets a user's password from the command line, outside the
// UI: the new hash, the forced change and the sign-out apply together, and a
// disabled account is enabled again, because a reset the account cannot sign in
// with would defeat the point of recovering it. API keys are revoked too, as
// in ResetPassword.
func (db *DB) RecoverPassword(userID int64, newHash string) error {
	return db.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE users SET password_hash = ?, must_change_password = 1, disabled = 0 WHERE id = ?`,
			newHash, userID)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		if err := revokeUserKeysTx(tx, userID); err != nil {
			return err
		}
		_, err = tx.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
		return err
	})
}

// loginAttemptKey digests a submitted username into the fixed-size key the
// login_attempts table is keyed by. Login input is attacker-controlled and
// unbounded in length; storing it raw would let a guessing spray bloat the
// table one huge row at a time.
func loginAttemptKey(username string) string {
	sum := sha256.Sum256([]byte(username))
	return hex.EncodeToString(sum[:])
}

// LoginFailures returns the consecutive failed sign-in count recorded for a
// username (0 when none) and when the last failure happened.
func (db *DB) LoginFailures(username string) (int, time.Time, error) {
	var (
		fails   int
		lastStr string
	)
	err := db.sql.QueryRow(
		`SELECT fails, last_at FROM login_attempts WHERE username = ?`, loginAttemptKey(username)).Scan(&fails, &lastStr)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, time.Time{}, nil
	}
	if err != nil {
		return 0, time.Time{}, err
	}
	last, err := parseTime(lastStr)
	return fails, last, err
}

// loginAttemptsMaxRows caps the table: a spray of unique usernames must not
// grow it without bound inside the 30-day prune window either. Oldest rows
// (by last_at, served by the index) are dropped past the cap.
const loginAttemptsMaxRows = 10000

// loginFailureDecay is how long a failure count survives without a new
// failure: older than this, the next failure restarts the count at 1 instead
// of incrementing a stale one.
const loginFailureDecay = 15 * time.Minute

// RecordLoginFailure counts one more consecutive failure for a username.
// A failure arriving after loginFailureDecay restarts the count at 1 instead
// of incrementing a stale streak.
//
// Housekeeping stays off the per-attempt path: the 30-day prune (idx on
// last_at keeps it an index range delete) and the loginAttemptsMaxRows cap
// run only every 256th write, so a login flood costs one upsert per attempt
// rather than three writes against the same file the audit log appends to.
// Between runs the table can exceed the cap by at most that many rows.
func (db *DB) RecordLoginFailure(username string) error {
	now := time.Now().UTC()
	_, err := db.sql.Exec(
		`INSERT INTO login_attempts (username, fails, last_at) VALUES (?, 1, ?)
		 ON CONFLICT(username) DO UPDATE SET
		   fails = CASE WHEN login_attempts.last_at < ? THEN 1 ELSE login_attempts.fails + 1 END,
		   last_at = excluded.last_at`,
		loginAttemptKey(username), formatTime(now), formatTime(now.Add(-loginFailureDecay)))
	if err != nil {
		return err
	}
	if db.loginPrunes.Add(1)%256 != 1 {
		return nil
	}
	if _, err := db.sql.Exec(`DELETE FROM login_attempts WHERE last_at < ?`, formatTime(now.Add(-30*24*time.Hour))); err != nil {
		return err
	}
	_, err = db.sql.Exec(fmt.Sprintf(
		`DELETE FROM login_attempts WHERE username IN
		 (SELECT username FROM login_attempts ORDER BY last_at ASC LIMIT -1 OFFSET %d)`,
		loginAttemptsMaxRows))
	return err
}

// ClearLoginFailures forgets a username's failure count after a sign-in.
func (db *DB) ClearLoginFailures(username string) error {
	_, err := db.sql.Exec(`DELETE FROM login_attempts WHERE username = ?`, loginAttemptKey(username))
	return err
}
