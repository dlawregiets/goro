package storage

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Request is one audited proxy call.
type Request struct {
	ID               int64
	TS               time.Time
	UserID           int64
	APIKeyID         int64
	ModelID          int64
	ProviderID       int64
	Alias            string
	UpstreamModel    string
	TokensIn         int
	TokensOut        int
	TokensCacheRead  int
	TokensCacheWrite int
	Cost             *float64
	LatencyMS        int64
	Status           int
	Error            string
}

// InsertRequest appends an audit row.
func (db *DB) InsertRequest(r Request) error {
	_, err := db.sql.Exec(
		`INSERT INTO requests (ts, user_id, api_key_id, model_id, provider_id, alias, upstream_model,
			tokens_in, tokens_out, tokens_cache_read, tokens_cache_write, cost, latency_ms, status, error)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTime(r.TS), r.UserID, r.APIKeyID, r.ModelID, r.ProviderID, r.Alias, r.UpstreamModel,
		r.TokensIn, r.TokensOut, r.TokensCacheRead, r.TokensCacheWrite, r.Cost, r.LatencyMS, r.Status, r.Error)
	return err
}

// DeleteRequestsBefore deletes audit rows older than cutoff and returns how
// many were removed. Rows go in batches so a large cleanup does not hold the
// write lock long enough to block the proxy's inserts.
func (db *DB) DeleteRequestsBefore(cutoff time.Time) (int64, error) {
	const batch = 1000
	ts := formatTime(cutoff)
	var total int64
	for {
		res, err := db.sql.Exec(
			`DELETE FROM requests WHERE id IN (SELECT id FROM requests WHERE ts < ? LIMIT ?)`,
			ts, batch)
		if err != nil {
			return total, fmt.Errorf("delete requests before %s: %w", ts, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return total, fmt.Errorf("delete requests before %s: %w", ts, err)
		}
		total += n
		if n < batch {
			return total, nil
		}
	}
}

// ListRequests returns audit rows newest first: all users when userID is 0,
// all models when alias is empty, and only rows older than the (before,
// beforeID) cursor when before is nonzero. At most limit+1 rows are returned
// so the caller can tell an older page exists without a count query.
func (db *DB) ListRequests(userID int64, alias string, before time.Time, beforeID int64, limit int) ([]Request, error) {
	return db.listRequests(userID, alias, `(ts, id) < (?, ?)`, before, beforeID, `DESC`, limit)
}

// ListRequestsNewer returns the page of rows just above the (after, afterID)
// cursor, oldest first, so a caller walking back to newer pages gets the page
// it came from rather than the newest one. Like ListRequests it returns at
// most limit+1 rows, the extra one meaning another newer page exists.
func (db *DB) ListRequestsNewer(userID int64, alias string, after time.Time, afterID int64, limit int) ([]Request, error) {
	if after.IsZero() {
		return nil, errors.New("ListRequestsNewer needs a cursor")
	}
	return db.listRequests(userID, alias, `(ts, id) > (?, ?)`, after, afterID, `ASC`, limit)
}

// listRequests runs one audit page: the cursor comparison and its argument
// pair, plus the sort direction the two callers differ on.
func (db *DB) listRequests(userID int64, alias, cursor string, cursorTS time.Time, cursorID int64, order string, limit int) ([]Request, error) {
	query := `SELECT id, ts, user_id, api_key_id, model_id, provider_id, alias, upstream_model,
		tokens_in, tokens_out, tokens_cache_read, tokens_cache_write, cost, latency_ms, status, error
		FROM requests`
	conds := []string{}
	args := []any{}
	if userID != 0 {
		conds = append(conds, `user_id = ?`)
		args = append(args, userID)
	}
	if alias != "" {
		conds = append(conds, `alias = ?`)
		args = append(args, alias)
	}
	if !cursorTS.IsZero() {
		conds = append(conds, cursor)
		args = append(args, formatTime(cursorTS), cursorID)
	}
	if len(conds) > 0 {
		query += ` WHERE ` + strings.Join(conds, ` AND `)
	}
	query += ` ORDER BY ts ` + order + `, id ` + order + ` LIMIT ?`
	args = append(args, limit+1)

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
		if err := rows.Scan(&r.ID, &ts, &r.UserID, &r.APIKeyID, &r.ModelID, &r.ProviderID, &r.Alias, &r.UpstreamModel,
			&r.TokensIn, &r.TokensOut, &r.TokensCacheRead, &r.TokensCacheWrite, &r.Cost, &r.LatencyMS, &r.Status, &r.Error); err != nil {
			return nil, err
		}
		if r.TS, err = parseTime(ts); err != nil {
			return nil, err
		}
		requests = append(requests, r)
	}
	return requests, rows.Err()
}

// UsageBucket is one UTC bucket of traffic: a day, or an hour on a short
// range.
type UsageBucket struct {
	Bucket           string
	Requests         int
	TokensIn         int
	TokensOut        int
	TokensCacheRead  int
	TokensCacheWrite int
	Cost             float64
}

// ModelUsage is one alias's traffic over the window.
type ModelUsage struct {
	Alias            string
	Requests         int
	TokensIn         int
	TokensOut        int
	TokensCacheRead  int
	TokensCacheWrite int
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
		COALESCE(SUM(tokens_cache_read), 0), COALESCE(SUM(tokens_cache_write), 0)
		FROM requests WHERE ts >= ?`
	args := []any{formatTime(start)}
	if userID != 0 {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if providerID != 0 {
		query += ` AND requests.provider_id = ?`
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
		if err := rows.Scan(&u.Alias, &u.Requests, &u.TokensIn, &u.TokensOut, &u.TokensCacheRead, &u.TokensCacheWrite); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return out, rows.Err()
}

// DailyUsage returns per-day totals for the last days days, oldest first, with
// days that saw no traffic included as zero rows.
func (db *DB) DailyUsage(userID int64, days int) ([]UsageBucket, error) {
	start := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)
	return db.usageBuckets(userID, 0, start, days, 24*time.Hour, "DATE(requests.ts)", "2006-01-02")
}

// TodayUsage returns one bucket with a single user's totals for the current
// UTC day, labelled with the day. Unlike DailyUsage it reads one bounded index
// range with no grouping, which keeps the frequently polled /v1/usage cheap.
func (db *DB) TodayUsage(userID int64) (UsageBucket, error) {
	start := time.Now().UTC().Truncate(24 * time.Hour)
	u := UsageBucket{Bucket: start.Format("2006-01-02")}
	err := db.sql.QueryRow(`SELECT COUNT(*), COALESCE(SUM(tokens_in), 0),
		COALESCE(SUM(tokens_out), 0), COALESCE(SUM(tokens_cache_read), 0),
		COALESCE(SUM(tokens_cache_write), 0), COALESCE(SUM(cost), 0)
		FROM requests WHERE user_id = ? AND ts >= ? AND ts < ?`,
		userID, formatTime(start), formatTime(start.Add(24*time.Hour))).
		Scan(&u.Requests, &u.TokensIn, &u.TokensOut, &u.TokensCacheRead, &u.TokensCacheWrite, &u.Cost)
	return u, err
}

// DailyUsageForProvider returns per-day totals for one provider's models.
func (db *DB) DailyUsageForProvider(providerID int64, days int) ([]UsageBucket, error) {
	start := time.Now().UTC().AddDate(0, 0, -(days - 1)).Truncate(24 * time.Hour)
	return db.usageBuckets(0, providerID, start, days, 24*time.Hour, "DATE(requests.ts)", "2006-01-02")
}

// TotalUsage returns one bucket summing all traffic, with no window.
// userID 0 means every user. The bucket label is empty: there is no period
// to name.
func (db *DB) TotalUsage(userID int64) (UsageBucket, error) {
	query := `SELECT COUNT(*), COALESCE(SUM(tokens_in), 0),
		COALESCE(SUM(tokens_out), 0), COALESCE(SUM(tokens_cache_read), 0),
		COALESCE(SUM(tokens_cache_write), 0), COALESCE(SUM(cost), 0)
		FROM requests`
	args := []any{}
	if userID != 0 {
		query += ` WHERE user_id = ?`
		args = append(args, userID)
	}

	var u UsageBucket
	err := db.sql.QueryRow(query, args...).Scan(&u.Requests, &u.TokensIn, &u.TokensOut,
		&u.TokensCacheRead, &u.TokensCacheWrite, &u.Cost)
	return u, err
}

// HourlyUsage returns per-hour totals for the last hours hours, oldest first,
// with hours that saw no traffic included as zero rows.
func (db *DB) HourlyUsage(userID int64, hours int) ([]UsageBucket, error) {
	start := time.Now().UTC().Truncate(time.Hour).Add(-time.Duration(hours-1) * time.Hour)
	return db.usageBuckets(userID, 0, start, hours, time.Hour, "strftime('%Y-%m-%dT%H:00', requests.ts)", "2006-01-02T15:00")
}

// usageBuckets aggregates traffic from start into count buckets of step, each
// labeled by bucketExpr, and pads buckets that saw no traffic as zero rows.
func (db *DB) usageBuckets(userID, providerID int64, start time.Time, count int, step time.Duration, bucketExpr, layout string) ([]UsageBucket, error) {
	query := `SELECT ` + bucketExpr + ` AS bucket, COUNT(*), COALESCE(SUM(tokens_in), 0),
		COALESCE(SUM(tokens_out), 0), COALESCE(SUM(tokens_cache_read), 0),
		COALESCE(SUM(tokens_cache_write), 0), COALESCE(SUM(cost), 0)
		FROM requests WHERE ts >= ?`
	args := []any{formatTime(start)}
	if userID != 0 {
		query += ` AND user_id = ?`
		args = append(args, userID)
	}
	if providerID != 0 {
		query += ` AND requests.provider_id = ?`
		args = append(args, providerID)
	}
	query += ` GROUP BY bucket`

	rows, err := db.sql.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	byBucket := make(map[string]UsageBucket, count)
	for rows.Next() {
		var d UsageBucket
		if err := rows.Scan(&d.Bucket, &d.Requests, &d.TokensIn, &d.TokensOut,
			&d.TokensCacheRead, &d.TokensCacheWrite, &d.Cost); err != nil {
			return nil, err
		}
		byBucket[d.Bucket] = d
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := make([]UsageBucket, 0, count)
	for i := range count {
		bucket := start.Add(time.Duration(i) * step).Format(layout)
		d, ok := byBucket[bucket]
		if !ok {
			d = UsageBucket{Bucket: bucket}
		}
		out = append(out, d)
	}
	return slices.Clip(out), nil
}
