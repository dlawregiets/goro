package storage

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Prices are USD per token.
type Prices struct {
	Prompt     float64
	Completion float64
	CacheRead  float64
	CacheWrite float64
	// Known reports whether the upstream published any pricing at all: a
	// known all-zero price is a real $0, an unknown one is a blank cost.
	Known bool
	// CacheReadKnown reports whether the cache-read price specifically was
	// published, so an explicit free cache is not mistaken for a missing one.
	CacheReadKnown bool
	// CacheWriteKnown reports whether the cache-write price specifically was
	// published, so an explicit free cache write is not mistaken for a missing
	// one.
	CacheWriteKnown bool
}

// Model is an upstream model exposed to clients under an alias.
type Model struct {
	ID         int64
	ProviderID int64
	UpstreamID string
	Alias      string
	Enabled    bool
	Allowlist  []string // nil means every upstream provider is allowed

	// ContextLength is the upstream's advertised context window in tokens, 0
	// when the upstream does not report one.
	ContextLength int

	// MaxOutputTokens is the upstream's completion cap in tokens, 0 when it
	// does not report one.
	MaxOutputTokens int

	// Reasoning reports whether the model exposes a reasoning mode.
	Reasoning bool
	// ReasoningEffort lists the effort level names the model accepts, nil when
	// it has none.
	ReasoningEffort []string

	// ExtraHeaders are static headers sent on every upstream request for this
	// model, on top of its provider's. The model's value wins on a shared name.
	ExtraHeaders map[string]string

	// Temperature is the default sampling temperature Goro sends when a client
	// request has none. Nil means Goro sends none of its own.
	Temperature *float64
}

// CreateModel exposes an upstream model under a client-facing alias.
func (db *DB) CreateModel(providerID int64, upstreamID, alias string, allowlist []string) (Model, error) {
	encoded, err := encodeStrings(allowlist)
	if err != nil {
		return Model{}, err
	}
	res, err := db.sql.Exec(
		`INSERT INTO models (provider_id, upstream_id, alias, enabled, allowlist) VALUES (?, ?, ?, 1, ?)`,
		providerID, upstreamID, alias, encoded)
	if err != nil {
		return Model{}, fmt.Errorf("create model %q: %w", alias, asConflict(err))
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Model{}, err
	}
	return Model{ID: id, ProviderID: providerID, UpstreamID: upstreamID, Alias: alias, Enabled: true, Allowlist: allowlist}, nil
}

// ModelByAlias resolves a client-facing alias.
func (db *DB) ModelByAlias(alias string) (Model, error) {
	return scanModel(db.sql.QueryRow(
		`SELECT id, provider_id, upstream_id, alias, enabled, allowlist, context_length, max_output_tokens, reasoning, reasoning_effort, extra_headers, temperature FROM models WHERE alias = ?`,
		alias))
}

// ModelByID looks a model up by id.
func (db *DB) ModelByID(id int64) (Model, error) {
	return scanModel(db.sql.QueryRow(
		`SELECT id, provider_id, upstream_id, alias, enabled, allowlist, context_length, max_output_tokens, reasoning, reasoning_effort, extra_headers, temperature FROM models WHERE id = ?`, id))
}

// ListModels returns all models, or only enabled ones on enabled providers.
func (db *DB) ListModels(enabledOnly bool) ([]Model, error) {
	query := `SELECT m.id, m.provider_id, m.upstream_id, m.alias, m.enabled, m.allowlist, m.context_length, m.max_output_tokens, m.reasoning, m.reasoning_effort, m.extra_headers, m.temperature FROM models m`
	if enabledOnly {
		query += ` JOIN providers p ON p.id = m.provider_id WHERE m.enabled = 1 AND p.enabled = 1`
	}
	query += ` ORDER BY m.alias`

	rows, err := db.sql.Query(query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var models []Model
	for rows.Next() {
		m, err := scanModel(rows)
		if err != nil {
			return nil, err
		}
		models = append(models, m)
	}
	return models, rows.Err()
}

// SetModelLimits records the context window and completion cap the upstream
// advertises. Both are best-effort metadata for clients, not routing inputs.
func (db *DB) SetModelLimits(id int64, contextLength, maxOutputTokens int) error {
	res, err := db.sql.Exec(`UPDATE models SET context_length = ?, max_output_tokens = ? WHERE id = ?`,
		contextLength, maxOutputTokens, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SetModelReasoning records whether a model reasons and the effort levels the
// upstream accepts.
func (db *DB) SetModelReasoning(id int64, reasoning bool, effort []string) error {
	encoded, err := encodeStrings(effort)
	if err != nil {
		return err
	}
	res, err := db.sql.Exec(`UPDATE models SET reasoning = ?, reasoning_effort = ? WHERE id = ?`,
		reasoning, encoded, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SetModelUpstream points an exposed alias at a different upstream model and
// records that upstream's metadata in the same transaction, keeping the alias,
// its grants and its usage history. A nil prices leaves the price snapshot
// alone, for a manual provider whose model list has not loaded yet.
func (db *DB) SetModelUpstream(id int64, upstreamID string, prices *Prices, contextLength, maxOutputTokens int, reasoning bool, effort []string) error {
	encoded, err := encodeStrings(effort)
	if err != nil {
		return err
	}
	return db.withTx(func(tx *sql.Tx) error {
		res, err := tx.Exec(
			`UPDATE models SET upstream_id = ?, context_length = ?, max_output_tokens = ?, reasoning = ?, reasoning_effort = ? WHERE id = ?`,
			upstreamID, contextLength, maxOutputTokens, reasoning, encoded, id)
		if err != nil {
			return err
		}
		if err := requireAffected(res); err != nil {
			return err
		}
		if prices == nil {
			return nil
		}
		return savePricesTx(tx, id, *prices)
	})
}

// SetModelEnabled turns an alias on or off.
func (db *DB) SetModelEnabled(id int64, enabled bool) error {
	res, err := db.sql.Exec(`UPDATE models SET enabled = ? WHERE id = ?`, enabled, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// ToggleModelEnabled flips a model's enabled flag in one statement, so two
// clicks in flight cannot both act on the same old value and cancel out.
func (db *DB) ToggleModelEnabled(id int64) error {
	res, err := db.sql.Exec(`UPDATE models SET enabled = NOT enabled WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SetModelAllowlist replaces the upstream provider allowlist.
func (db *DB) SetModelAllowlist(id int64, allowlist []string) error {
	encoded, err := encodeStrings(allowlist)
	if err != nil {
		return err
	}
	res, err := db.sql.Exec(`UPDATE models SET allowlist = ? WHERE id = ?`, encoded, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SetModelExtraHeaders replaces the static headers sent for this model.
func (db *DB) SetModelExtraHeaders(id int64, headers map[string]string) error {
	encoded, err := extraHeaders(headers)
	if err != nil {
		return err
	}
	res, err := db.sql.Exec(`UPDATE models SET extra_headers = ? WHERE id = ?`, encoded, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SetModelTemperature sets or clears the default sampling temperature Goro
// sends when a client request has none.
func (db *DB) SetModelTemperature(id int64, temperature *float64) error {
	var value sql.NullFloat64
	if temperature != nil {
		value = sql.NullFloat64{Float64: *temperature, Valid: true}
	}
	res, err := db.sql.Exec(`UPDATE models SET temperature = ? WHERE id = ?`, value, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// DeleteModel removes an alias.
func (db *DB) DeleteModel(id int64) error {
	res, err := db.sql.Exec(`DELETE FROM models WHERE id = ?`, id)
	if err != nil {
		return err
	}
	return requireAffected(res)
}

// SavePrices records a price snapshot, skipping the insert when the pricing
// has not changed since the latest snapshot. Unknown pricing records no row on
// a model that never had one, but does record a marker when earlier prices were
// known, so a model moved to an unknown upstream stops being billed at its old
// prices. The compare-and-insert runs in one transaction so two concurrent
// catalog refreshes cannot both decide they are the latest and both write.
func (db *DB) SavePrices(modelID int64, p Prices) error {
	return db.withTx(func(tx *sql.Tx) error {
		return savePricesTx(tx, modelID, p)
	})
}

// savePricesTx is SavePrices inside an existing transaction.
func savePricesTx(tx *sql.Tx, modelID int64, p Prices) error {
	var (
		prompt, completion, cacheRead, cacheWrite float64
		known, cacheReadKnown, cacheWriteKnown    int
	)
	err := tx.QueryRow(
		`SELECT prompt, completion, cache_read, cache_write, known, cache_read_known, cache_write_known
			 FROM price_snapshots WHERE model_id = ? ORDER BY ts DESC LIMIT 1`, modelID).
		Scan(&prompt, &completion, &cacheRead, &cacheWrite, &known, &cacheReadKnown, &cacheWriteKnown)
	if errors.Is(err, sql.ErrNoRows) && !p.Known {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if err == nil && prompt == p.Prompt && completion == p.Completion &&
		cacheRead == p.CacheRead && cacheWrite == p.CacheWrite &&
		(known == 1) == p.Known && (cacheReadKnown == 1) == p.CacheReadKnown &&
		(cacheWriteKnown == 1) == p.CacheWriteKnown {
		return nil
	}
	_, err = tx.Exec(
		`INSERT INTO price_snapshots (model_id, ts, prompt, completion, cache_read, cache_write,
				known, cache_read_known, cache_write_known)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		modelID, formatTime(time.Now().UTC()), p.Prompt, p.Completion, p.CacheRead, p.CacheWrite,
		p.Known, p.CacheReadKnown, p.CacheWriteKnown)
	return err
}

// PricesAt returns the pricing in effect at ts, or the zero Prices if none.
func (db *DB) PricesAt(modelID int64, ts time.Time) (Prices, error) {
	var (
		p                                      Prices
		known, cacheReadKnown, cacheWriteKnown int
	)
	err := db.sql.QueryRow(
		`SELECT prompt, completion, cache_read, cache_write, known, cache_read_known, cache_write_known
		 FROM price_snapshots WHERE model_id = ? AND ts <= ? ORDER BY ts DESC LIMIT 1`,
		modelID, formatTime(ts)).Scan(&p.Prompt, &p.Completion, &p.CacheRead, &p.CacheWrite,
		&known, &cacheReadKnown, &cacheWriteKnown)
	if errors.Is(err, sql.ErrNoRows) {
		return Prices{}, nil
	}
	if err != nil {
		return Prices{}, err
	}
	p.Known = known != 0
	p.CacheReadKnown = cacheReadKnown != 0
	p.CacheWriteKnown = cacheWriteKnown != 0
	return p, nil
}

// rowScanner is satisfied by both *sql.Row and *sql.Rows.
type rowScanner interface {
	Scan(dest ...any) error
}

func scanModel(s rowScanner) (Model, error) {
	var (
		m           Model
		allowlist   sql.NullString
		effort      sql.NullString
		headers     sql.NullString
		reasoning   int
		temperature sql.NullFloat64
	)
	err := s.Scan(&m.ID, &m.ProviderID, &m.UpstreamID, &m.Alias, &m.Enabled, &allowlist,
		&m.ContextLength, &m.MaxOutputTokens, &reasoning, &effort, &headers, &temperature)
	if errors.Is(err, sql.ErrNoRows) {
		return Model{}, ErrNotFound
	}
	if err != nil {
		return Model{}, err
	}
	m.Reasoning = reasoning != 0
	if temperature.Valid {
		m.Temperature = &temperature.Float64
	}
	if allowlist.Valid && allowlist.String != "" {
		if err := json.Unmarshal([]byte(allowlist.String), &m.Allowlist); err != nil {
			return Model{}, fmt.Errorf("decode allowlist: %w", err)
		}
	}
	if effort.Valid && effort.String != "" {
		if err := json.Unmarshal([]byte(effort.String), &m.ReasoningEffort); err != nil {
			return Model{}, fmt.Errorf("decode reasoning effort: %w", err)
		}
	}
	if m.ExtraHeaders, err = decodeExtraHeaders(headers); err != nil {
		return Model{}, err
	}
	return m, nil
}

func encodeStrings(values []string) (sql.NullString, error) {
	if len(values) == 0 {
		return sql.NullString{}, nil
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return sql.NullString{}, err
	}
	return sql.NullString{String: string(encoded), Valid: true}, nil
}
