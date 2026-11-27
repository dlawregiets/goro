package proxy

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"time"

	"goro/internal/storage"
)

// upstreamTimeout bounds a whole non-streaming call.
const upstreamTimeout = 60 * time.Second

// chatRequest is the subset of the request body the proxy rewrites.
type chatRequest struct {
	Model         string `json:"model"`
	Stream        bool   `json:"stream"`
	StreamOptions *struct {
		IncludeUsage bool `json:"include_usage"`
	} `json:"stream_options"`
}

// chatCompletions resolves the alias, forwards the call upstream and audits it.
func (p *Proxy) chatCompletions(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	key := apiKeyFrom(r)

	body, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody))
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read request body", "invalid_request_error", "")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid JSON request body", "invalid_request_error", "")
		return
	}

	model, provider, err := p.route(req.Model)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "model "+req.Model+" not found", "invalid_request_error", "model_not_found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}

	upstreamBody, err := p.rewriteBody(body, model, provider)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}

	status, respBody, err := p.forward(r.Context(), model, provider, upstreamBody)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream request failed", "server_error", "")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}

	u, _ := extractUsage(respBody)
	prices, err := p.db.PricesAt(model.ID, start)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	p.audit(key, model, u, costOf(u, prices), start, status, "")

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// maxRequestBody bounds how much of a client request is buffered.
const maxRequestBody = 32 << 20

// route resolves an alias to its model and provider, rejecting disabled models.
func (p *Proxy) route(alias string) (storage.Model, storage.Provider, error) {
	model, err := p.db.ModelByAlias(alias)
	if err != nil {
		return storage.Model{}, storage.Provider{}, err
	}
	if !model.Enabled {
		return storage.Model{}, storage.Provider{}, storage.ErrNotFound
	}
	provider, err := p.db.ProviderByID(model.ProviderID)
	if err != nil {
		return storage.Model{}, storage.Provider{}, err
	}
	return model, provider, nil
}

// rewriteBody swaps the alias for the upstream model id and applies
// provider-specific routing fields.
func (p *Proxy) rewriteBody(body []byte, model storage.Model, provider storage.Provider) ([]byte, error) {
	var payload map[string]any
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, err
	}
	payload["model"] = model.UpstreamID

	if provider.Kind == "openrouter" && len(model.Allowlist) > 0 {
		payload["provider"] = map[string]any{
			"only":            model.Allowlist,
			"allow_fallbacks": false,
		}
	}
	return json.Marshal(payload)
}

// forward performs the upstream request and returns its status and body.
func (p *Proxy) forward(ctx context.Context, model storage.Model, provider storage.Provider, body []byte) (int, []byte, error) {
	apiKey, err := p.cipher.Open(provider.APIKeyEnc)
	if err != nil {
		return 0, nil, err
	}

	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL(provider.BaseURL, "chat/completions"), bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(apiKey))

	resp, err := p.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, respBody, nil
}

// audit records one request, swallowing write errors: auditing must never
// change the client-visible outcome.
func (p *Proxy) audit(key storage.APIKey, model storage.Model, u usage, cost *float64, start time.Time, status int, errMsg string) {
	_ = p.db.InsertRequest(storage.Request{
		TS:              start,
		UserID:          key.UserID,
		APIKeyID:        key.ID,
		ModelID:         model.ID,
		Alias:           model.Alias,
		UpstreamModel:   model.UpstreamID,
		TokensIn:        u.In,
		TokensOut:       u.Out,
		TokensCacheRead: u.CacheRead,
		Cost:            cost,
		LatencyMS:       time.Since(start).Milliseconds(),
		Status:          status,
		Error:           errMsg,
	})
}
