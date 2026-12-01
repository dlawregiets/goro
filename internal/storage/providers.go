package storage

import (
	"database/sql"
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
	APIKeyEnc []byte
	// OpenCodeSession makes the proxy send an x-opencode-session header, which
	// OpenCode requires from its clients.
	OpenCodeSession bool
	// DevID is the provider's models.dev id, recorded at creation only.
	DevID string
}

// CreateProvider inserts a provider with its sealed API key and returns it with
// its new id.
func (db *DB) CreateProvider(p Provider) (Provider, error) {
	// No dev id means the models.dev snapshot does not know this provider, which
	// is a NULL link, not an empty one.
	devID := sql.NullString{String: p.DevID, Valid: p.DevID != ""}
	res, err := db.sql.Exec(
		`INSERT INTO providers (name, slug, base_url, api_key_enc, kind, opencode_session, dev_id)
		 VALUES (?, ?, ?, ?, ?, ?, ?)`,
		p.Name, p.Slug, p.BaseURL, p.APIKeyEnc, p.Kind, p.OpenCodeSession, devID)
	if err != nil {
		return Provider{}, fmt.Errorf("create provider %q: %w", p.Slug, asConflict(err))
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Provider{}, err
	}
	p.ID = id
	return p, nil
}

// UpdateProvider rewrites a provider's mutable fields. A nil APIKeyEnc means
// "no new key supplied": COALESCE leaves the stored key column untouched, so a
// save from a stale tab cannot write an old ciphertext back over a newer
// rotation. dev_id is deliberately not written: the models.dev link is set at
// creation only, so a later save cannot orphan it.
func (db *DB) UpdateProvider(p Provider) error {
	res, err := db.sql.Exec(
		`UPDATE providers SET name = ?, slug = ?, base_url = ?,
			api_key_enc = COALESCE(?, api_key_enc), kind = ?, opencode_session = ? WHERE id = ?`,
		p.Name, p.Slug, p.BaseURL, p.APIKeyEnc, p.Kind, p.OpenCodeSession, p.ID)
	if err != nil {
		return asConflict(err)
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
		`SELECT id, name, slug, base_url, kind, api_key_enc, opencode_session, dev_id
		 FROM providers ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var providers []Provider
	for rows.Next() {
		var (
			p     Provider
			devID sql.NullString
		)
		if err := rows.Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.APIKeyEnc,
			&p.OpenCodeSession, &devID); err != nil {
			return nil, err
		}
		p.DevID = devID.String
		providers = append(providers, p)
	}
	return providers, rows.Err()
}

// ProviderByID looks a provider up by id.
func (db *DB) ProviderByID(id int64) (Provider, error) {
	var (
		p     Provider
		devID sql.NullString
	)
	err := db.sql.QueryRow(
		`SELECT id, name, slug, base_url, kind, api_key_enc, opencode_session, dev_id
		 FROM providers WHERE id = ?`,
		id).Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.APIKeyEnc, &p.OpenCodeSession, &devID)
	if errors.Is(err, sql.ErrNoRows) {
		return Provider{}, ErrNotFound
	}
	p.DevID = devID.String
	return p, err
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
