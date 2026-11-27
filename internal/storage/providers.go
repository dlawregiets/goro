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
}

// CreateProvider inserts a provider with its sealed API key.
func (db *DB) CreateProvider(name, slug, baseURL, kind string, apiKeyEnc []byte) (Provider, error) {
	res, err := db.sql.Exec(
		`INSERT INTO providers (name, slug, base_url, api_key_enc, kind, opencode_session)
		 VALUES (?, ?, ?, ?, ?, ?)`,
		name, slug, baseURL, apiKeyEnc, kind, false)
	if err != nil {
		return Provider{}, fmt.Errorf("create provider %q: %w", slug, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Provider{}, err
	}
	return Provider{ID: id, Name: name, Slug: slug, BaseURL: baseURL, Kind: kind, APIKeyEnc: apiKeyEnc}, nil
}

// UpdateProvider rewrites a provider's mutable fields.
func (db *DB) UpdateProvider(p Provider) error {
	res, err := db.sql.Exec(
		`UPDATE providers SET name = ?, slug = ?, base_url = ?, api_key_enc = ?, kind = ?,
			opencode_session = ? WHERE id = ?`,
		p.Name, p.Slug, p.BaseURL, p.APIKeyEnc, p.Kind, p.OpenCodeSession, p.ID)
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
		`SELECT id, name, slug, base_url, kind, api_key_enc, opencode_session
		 FROM providers ORDER BY slug`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var providers []Provider
	for rows.Next() {
		var p Provider
		if err := rows.Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.APIKeyEnc,
			&p.OpenCodeSession); err != nil {
			return nil, err
		}
		providers = append(providers, p)
	}
	return providers, rows.Err()
}

// ProviderByID looks a provider up by id.
func (db *DB) ProviderByID(id int64) (Provider, error) {
	var p Provider
	err := db.sql.QueryRow(
		`SELECT id, name, slug, base_url, kind, api_key_enc, opencode_session
		 FROM providers WHERE id = ?`,
		id).Scan(&p.ID, &p.Name, &p.Slug, &p.BaseURL, &p.Kind, &p.APIKeyEnc, &p.OpenCodeSession)
	if errors.Is(err, sql.ErrNoRows) {
		return Provider{}, ErrNotFound
	}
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
