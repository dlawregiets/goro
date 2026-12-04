package storage

import (
	"slices"
	"time"
)

// Request is one audited proxy call.
type Request struct {
	ID              int64
	TS              time.Time
	UserID          int64
	APIKeyID        int64
	ModelID         int64
	Alias           string
	UpstreamModel   string
	TokensIn        int
	TokensOut       int
	TokensCacheRead int
	Cost            *float64
	LatencyMS       int64
	Status          int
	Error           string
}

// InsertRequest appends an audit row.
func (db *DB) InsertRequest(r Request) error {
	_, err := db.sql.Exec(
		`INSERT INTO requests (ts, user_id, api_key_id, model_id, alias, upstream_model,
			tokens_in, tokens_out, tokens_cache_read, cost, latency_ms, status, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTime(r.TS), r.UserID, r.APIKeyID, r.ModelID, r.Alias, r.UpstreamModel,
		r.TokensIn, r.TokensOut, r.TokensCacheRead, r.Cost, r.LatencyMS, r.Status, r.Error)
	return err
}

// ListRequests returns audit rows newest first, filtered by user unless userID
// is 0.
func (db *DB) ListRequests(userID int64, limit int) ([]Request, error) {
	query := `SELECT id, ts, user_id, api_key_id, model_id, alias, upstream_model,
		tokens_in, tokens_out, tokens_cache_read, cost, latency_ms, status, error
		FROM requests`
	args := []any{}
	if userID != 0 {
		query += ` WHERE user_id = ?`
		args = append(args, userID)
	}
	query += ` ORDER BY ts DESC, id DESC LIMIT ?`
	args = append(args, limit)

	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var requests []Request
	for rows.Next() {
		var (
			r  Request
			ts string
		)
		if err := rows.Scan(&r.ID, &ts, &r.UserID, &r.APIKeyID, &r.ModelID, &r.Alias, &r.UpstreamModel,
			&r.TokensIn, &r.TokensOut, &r.TokensCacheRead, &r.Cost, &r.LatencyMS, &r.Status, &r.Error); err != nil {
			return nil, err
		}
		if r.TS, err = parseTime(ts); err != nil {
			return nil, err
		}
		requests = append(requests, r)
	}
	return requests, rows.Err()
}

// DayUsage is one UTC day of traffic.
type DayUsage struct {
	Day             string
	Requests        int
	TokensIn        int
	TokensOut       int
	TokensCacheRead int
	Cost            float64
}

// ModelUsage is one alias's traffic over the window.
type ModelUsage struct {
	Alias           string
	Requests        int
	TokensIn        int
	TokensOut       int
	TokensCacheRead int
}

// ModelUsage returns per-alias totals for the last days days, biggest first.
// userID 0 means every user.
func (db *DB) ModelUsage(userID int64, days int) ([]ModelUsage, error) {
	return db.modelUsage(userID, 0, days)
}

// ModelUsageForProvider returns per-alias totals for one provider's models.
func (db *DB) ModelUsageForProvider(providerID int64, days int) ([]ModelUsage, error) {
	return db.modelUsage(0, providerID, days)
}

func (db *DB) modelUsage(userID, providerID int64, days int) ([]ModelUsage, error) {
	start := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)

	query := `SELECT requests.alias, COUNT(*), COALESCE(SUM(tokens_in), 0), COALESCE(SUM(tokens_out), 0),
		COALESCE(SUM(tokens_cache_read), 0)
		FROM requests`
	if providerID != 0 {
		query += ` JOIN models ON models.id = requests.model_id`
	}
	query += ` WHERE ts >= ?`
	args := []any{formatTime(start)}
	if userID != 0 {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if providerID != 0 {
		query += ` AND models.provider_id = ?`
		args = append(args, providerID)
	}
	query += ` GROUP BY requests.alias ORDER BY SUM(tokens_in + tokens_out) DESC, requests.alias`

	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var out []ModelUsage
	for rows.Next() {
		var u ModelUsage
		if err := rows.Scan(&u.Alias, &u.Requests, &u.TokensIn, &u.TokensOut, &u.TokensCacheRead); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DailyUsage returns per-day totals for the last days days, oldest first, with
// days that saw no traffic included as zero rows.
func (db *DB) DailyUsage(userID int64, days int) ([]DayUsage, error) {
	return db.dailyUsage(userID, 0, days)
}

// DailyUsageForProvider returns per-day totals for one provider's models.
func (db *DB) DailyUsageForProvider(providerID int64, days int) ([]DayUsage, error) {
	return db.dailyUsage(0, providerID, days)
}

func (db *DB) dailyUsage(userID, providerID int64, days int) ([]DayUsage, error) {
	now := time.Now().UTC()
	start := now.AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)

	query := `SELECT DATE(requests.ts) AS day, COUNT(*), COALESCE(SUM(tokens_in), 0),
		COALESCE(SUM(tokens_out), 0), COALESCE(SUM(tokens_cache_read), 0), COALESCE(SUM(cost), 0)
		FROM requests`
	if providerID != 0 {
		query += ` JOIN models ON models.id = requests.model_id`
	}
	query += ` WHERE ts >= ?`
	args := []any{formatTime(start)}
	if userID != 0 {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if providerID != 0 {
		query += ` AND models.provider_id = ?`
		args = append(args, providerID)
	}
	query += ` GROUP BY day`

	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byDay := make(map[string]DayUsage, days)
	for rows.Next() {
		var d DayUsage
		if err := rows.Scan(&d.Day, &d.Requests, &d.TokensIn, &d.TokensOut, &d.TokensCacheRead, &d.Cost); err != nil {
			return nil, err
		}
		byDay[d.Day] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]DayUsage, 0, days)
	for i := range days {
		day := start.AddDate(0, 0, i).Format("2006-01-02")
		d, ok := byDay[day]
		if !ok {
			d = DayUsage{Day: day}
		}
		out = append(out, d)
	}
	return slices.Clip(out), nil
}
