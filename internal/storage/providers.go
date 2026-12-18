package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// Provider is an upstream OpenAI-compatible endpoint.
type Provider struct {
	ID        int64
	Name      string
	Slug      string
	BaseURL   string
	Kind      string // "openai" or "openrouter"
	Enabled   bool
	APIKeyEnc []byte
	// SessionHeader is the header name the proxy copies the conversation
	// session id into, for providers that require one (for example
	// "x-opencode-session" or "CommandCode-Session-Id"). Empty means none.
	SessionHeader string
	// ExtraHeaders are static headers sent on every upstream request.
	ExtraHeaders map[string]string
	// DevID is the provider's models.dev id, recorded at creation only.
	DevID string
}

// extraHeaders encodes the headers for storage; an empty set is NULL.
func extraHeaders(h map[string]string) (sql.NullString, error) {
	if len(h) == 0 {
		return sql.NullString{}, nil
	}
	b, err := json.Marshal(h)
	if err != nil {
		return sql.NullString{}, fmt.Errorf("encode extra headers: %w", err)
	}
	return sql.NullString{String: string(b), Valid: true}, nil
}

// decodeExtraHeaders reads the stored headers back.
func decodeExtraHeaders(s sql.NullString) (map[string]string, error) {
	if !s.Valid || s.String == "" {
		return nil, nil
	}
	var h map[string]string
	if err := json.Unmarshal([]byte(s.String), &h); err != nil {
		return nil, fmt.Errorf("decode extra headers: %w", err)
	}
	return h, nil
}

// CreateProvider inserts a provider with its sealed API key and returns it with
// its new id.
func (db *DB) CreateProvider(p Provider) (Provider, error) {
	// No dev id means the models.dev snapshot does not know this provider, which
	// is a NULL link, not an empty one.
	devID := sql.NullString{String: p.DevID, Valid: p.DevID != ""}
	headers, err := extraHeaders(p.ExtraHeaders)
	if err != nil {
		return Provider{}, err
	}
	res, err := db.sql.Exec(
		`INSERT INTO providers (name, slug, base_url, api_key_enc, kind, enabled, session_header, dev_id, extra_headers)
		 VALUES (?, ?, ?, ?, ?, 1, ?, ?, ?)`,
		p.Name, p.Slug, p.BaseURL, p.APIKeyEnc, p.Kind, p.SessionHeader, devID, headers)
	if err != nil {
		return Provider{}, fmt.Errorf("create provider %q: %w", p.Slug, asConflict(err))
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Provider{}, err
	}
	p.ID = id
	p.Enabled = true
	return p, nil
}

// UpdateProvider rewrites a provider's mutable fields. A nil APIKeyEnc means
// "no new key supplied": COALESCE leaves the stored key column untouched, so a
// save from a stale tab cannot write an old ciphertext back over a newer
// rotation. dev_id is deliberately not written: the models.dev link is set at
// creation only, so a later save cannot orphan it.
func (db *DB) UpdateProvider(p Provider) error {
	headers, err := extraHeaders(p.ExtraHeaders)
	if err != nil {
		return err
	}
	res, err := db.sql.Exec(
		`UPDATE providers SET name = ?, slug = ?, base_url = ?,
			api_key_enc = COALESCE(?, api_key_enc), kind = ?, session_header = ?, extra_headers = ? WHERE id = ?`,
		p.Name, p.Slug, p.BaseURL, p.APIKeyEnc, p.Kind, p.SessionHeader, headers, p.ID)
	if err != nil {
		return asConflict(err)
	}
	return requireAffected(res)
}

// SetProviderEnabled turns a provider on or off. Its models stay configured
// but unreachable until it is re-enabled.
func (db *DB) SetProviderEnabled(id int64, enabled bool) error {
	res, err := db.sql.Exec(`UPDATE providers SET enabled = ? WHERE id = ?`, enabled, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// ToggleProviderEnabled flips a provider's enabled flag in one statement, so two
// clicks in flight cannot both act on the same old value and cancel out.
func (db *DB) ToggleProviderEnabled(id int64) error {
	res, err := db.sql.Exec(`UPDATE providers SET enabled = NOT enabled WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// DeleteProvider removes a provider and its models.
func (db *DB) DeleteProvider(id int64) error {
	res, err := db.sql.Exec(`DELETE FROM providers WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// ListProviders returns every provider ordered by slug.
func (db *DB) ListProviders() ([]Provider, error) {
	rows, err := db.sql.Query(
		`SELECT id, name, slug, base_url, kind, enabled, api_key_enc, session_header, dev_id, extra_headers
		 FROM providers ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var providers []Provider
	for rows.Next() {
		var (
			p       Provider
			devID   sql.NullString
			headers sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.Enabled, &p.APIKeyEnc,
			&p.SessionHeader, &devID, &headers); err != nil {
			return nil, err
		}
		p.DevID = devID.String
		if p.ExtraHeaders, err = decodeExtraHeaders(headers); err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	return providers, rows.Err()
}

// ProviderByID looks a provider up by id.
func (db *DB) ProviderByID(id int64) (Provider, error) {
	var (
		p       Provider
		devID   sql.NullString
		headers sql.NullString
	)
	err := db.sql.QueryRow(
		`SELECT id, name, slug, base_url, kind, enabled, api_key_enc, session_header, dev_id, extra_headers
		 FROM providers WHERE id = ?`,
		id).Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.Enabled, &p.APIKeyEnc, &p.SessionHeader, &devID, &headers)
	if errors.Is(err, sql.ErrNoRows) {
		return Provider{}, ErrNotFound
	}
	if err != nil {
		return Provider{}, err
	}
	p.DevID = devID.String
	if p.ExtraHeaders, err = decodeExtraHeaders(headers); err != nil {
		return Provider{}, err
	}
	return p, nil
}

// requireAffected maps a zero-row result to ErrNotFound.
func requireAffected(res sql.Result) error {
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return ErrNotFound
	}
	return nil
}
