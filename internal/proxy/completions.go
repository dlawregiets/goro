package proxy

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"uuid"

	"github.com/dlawregiets/goro/internal/storage"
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

	body, err := readCapped(r.Body, maxRequestBody)
	if errors.Is(err, errResponseTooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "request body too large", "invalid_request_error", "")
		return
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "cannot read request body", "invalid_request_error", "")
		return
	}
	var req chatRequest
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		writeError(w, http.StatusBadRequest, "invalid JSON request body", "invalid_request_error", "")
		return
	}

	user, err := p.keyUser(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	model, provider, err := p.route(req.Model, user)
	if errors.Is(err, storage.ErrNotFound) {
		writeError(w, http.StatusNotFound, "model "+req.Model+" not found", "invalid_request_error", "model_not_found")
		return
	}
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}

	upstreamBody, injected, err := p.rewriteBody(body, model, provider, req.Stream)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}

	if req.Stream {
		// Only an explicit include_usage counts as the client asking for the
		// usage-only stream event; the original start is passed so streaming
		// prices and times from the same moment non-streaming would.
		p.stream(w, r, model, provider, upstreamBody, injected,
			req.StreamOptions != nil && req.StreamOptions.IncludeUsage, start)
		return
	}

	status, respBody, err := p.forward(r.Context(), model, provider, upstreamBody, r.Header, key.UserID)
	if err != nil {
		writeError(w, http.StatusBadGateway, "upstream request failed", "server_error", "")
		p.audit(key, model, usage{}, nil, start, http.StatusBadGateway, err.Error())
		return
	}

	u, usageFound := extractUsage(respBody)
	errMsg := ""
	if status >= 400 {
		errMsg = truncateError(respBody)
	}
	// No reported usage means an unknown cost, never a confident $0.
	var cost *float64
	if usageFound {
		cost = p.priceAt(model.ID, start, u)
	}
	p.audit(key, model, u, cost, start, status, errMsg)

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(respBody)
}

// maxRequestBody bounds how much of a client request is buffered.
const maxRequestBody = 32 << 20

// errResponseTooLarge reports a body bigger than Goro will buffer, in either
// direction.
var errResponseTooLarge = errors.New("upstream response too large")

// readCapped reads at most limit bytes, failing rather than truncating.
func readCapped(r io.Reader, limit int64) ([]byte, error) {
	body, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > limit {
		return nil, errResponseTooLarge
	}
	return body, nil
}

// route resolves an alias to its model and provider, rejecting disabled models,
// disabled providers and aliases outside the user's grant.
func (p *Proxy) route(alias string, user storage.User) (storage.Model, storage.Provider, error) {
	model, err := p.db.ModelByAlias(alias)
	if err != nil {
		return storage.Model{}, storage.Provider{}, err
	}
	if !model.Enabled || !modelAllowed(model.Alias, user.AllowedModels) {
		return storage.Model{}, storage.Provider{}, storage.ErrNotFound
	}
	provider, err := p.db.ProviderByID(model.ProviderID)
	if err != nil {
		return storage.Model{}, storage.Provider{}, err
	}
	if !provider.Enabled {
		return storage.Model{}, storage.Provider{}, storage.ErrNotFound
	}
	return model, provider, nil
}

// rewriteBody swaps the alias for the upstream model id and applies
// provider-specific routing fields.
// injected reports whether Goro added stream_options itself.
func (p *Proxy) rewriteBody(body []byte, model storage.Model, provider storage.Provider, stream bool) (out []byte, injected bool, err error) {
	// Raw values, not any: fields Goro does not touch keep their exact bytes, so
	// numbers are not re-encoded as float64 (which rounds big integers).
	var payload map[string]jsontext.Value
	if err := json.Unmarshal(body, &payload); err != nil {
		return nil, false, err
	}
	for key := range payload {
		switch strings.ToLower(key) {
		case "model", "models", "fallbacks":
			delete(payload, key)
		case "provider":
			if key != "provider" && provider.Kind == "openrouter" {
				delete(payload, key)
			}
		}
	}
	if payload["model"], err = json.Marshal(model.UpstreamID); err != nil {
		return nil, false, err
	}

	// A model's configured temperature is a default: a client that sends its
	// own keeps control.
	if _, ok := payload["temperature"]; !ok && model.Temperature != nil {
		if payload["temperature"], err = json.Marshal(*model.Temperature); err != nil {
			return nil, false, err
		}
	}

	// Ask for usage on streams so the audit has token counts. A client that set
	// stream_options itself keeps full control of the field.
	if stream {
		if _, ok := payload["stream_options"]; !ok {
			payload["stream_options"] = jsontext.Value(`{"include_usage":true}`)
			injected = true
		}
	}

	if provider.Kind == "openrouter" && len(model.Allowlist) > 0 {
		if payload["provider"], err = json.Marshal(map[string]any{
			"only":            model.Allowlist,
			"allow_fallbacks": false,
		}); err != nil {
			return nil, false, err
		}
	}

	out, err = json.Marshal(payload)
	return out, injected, err
}

// forward performs a non-streaming upstream request and returns status and body.
func (p *Proxy) forward(ctx context.Context, model storage.Model, provider storage.Provider, body []byte, in http.Header, userID int64) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, upstreamTimeout)
	defer cancel()

	resp, err := p.openUpstream(ctx, model, provider, body, in, userID)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()

	respBody, err := readCapped(resp.Body, maxRequestBody)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, respBody, nil
}

const (
	// sessionHeader is the client header Goro forwards for upstream cache
	// affinity. Only this name is unambiguously client-owned; a provider may
	// treat session-id or session_id as a value it issued.
	sessionHeader = "x-session-affinity"
	// openRouterSessionHeader is OpenRouter's client-side session header; the
	// other OpenAI-compatible names do not mean the same thing there.
	openRouterSessionHeader = "x-session-id"
)

// clientSessionID returns the conversation id the client named, preferring the
// provider's own session header so a client that sends both gets the session it
// named there, or "" when it named none.
func clientSessionID(in http.Header, providerHeader string) string {
	for _, name := range []string{providerHeader, "x-opencode-session", sessionHeader, openRouterSessionHeader} {
		if name == "" {
			continue
		}
		if v := in.Get(name); v != "" {
			return v
		}
	}
	return ""
}

// scopedSessionID derives the id Goro sends upstream from the authenticated
// user, the provider and the client's id. Mixing in the user and provider ids
// keeps users off each other's provider-side sessions and stops two upstreams
// from linking one user's traffic; keying the digest with the install's master
// key stops two Goro installs that share an upstream from deriving the same id
// for the same client value. The id is stable but opaque. The version bits say
// 4 because that is the shape upstreams already received, and some validate it.
func (p *Proxy) scopedSessionID(userID, providerID int64, clientID string) string {
	sum := p.cipher.MAC([]byte(strconv.FormatInt(userID, 10) + "\x00" +
		strconv.FormatInt(providerID, 10) + "\x00" + clientID))
	var id uuid.UUID
	copy(id[:], sum[:16])
	id[6] = id[6]&0x0f | 0x40 // version 4 shape; the value is derived, not random
	id[8] = id[8]&0x3f | 0x80 // RFC 9562 variant
	return id.String()
}

// openUpstream sends the request and returns the open response for the caller
// to read or stream.
func (p *Proxy) openUpstream(ctx context.Context, model storage.Model, provider storage.Provider, body []byte, in http.Header, userID int64) (*http.Response, error) {
	apiKey, err := p.cipher.Open(provider.APIKeyEnc)
	if err != nil {
		return nil, err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, upstreamURL(provider.BaseURL, "chat/completions"), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// The client's session header goes first, so a stored extra header can pin
	// a provider-issued value instead of the client's.
	if v := in.Get(sessionHeader); v != "" {
		req.Header.Set(sessionHeader, p.scopedSessionID(userID, provider.ID, v))
	}
	if provider.Kind == "openrouter" {
		// OpenRouter routes on x-session-id, so a client that only knows the
		// generic affinity name still gets one.
		value := in.Get(openRouterSessionHeader)
		if value == "" {
			value = in.Get(sessionHeader)
		}
		if value != "" {
			req.Header.Set(openRouterSessionHeader, p.scopedSessionID(userID, provider.ID, value))
		}
	}
	// Extra headers go next so a stored name cannot override the content type
	// or the key. The model's headers go after the provider's, so a model can
	// narrow a provider-wide header.
	for name, value := range provider.ExtraHeaders {
		req.Header.Set(name, value)
	}
	for name, value := range model.ExtraHeaders {
		req.Header.Set(name, value)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(apiKey))
	if provider.SessionHeader != "" {
		// Some providers require a session id under a header name of their own
		// (OpenCode's x-opencode-session, Command Code's CommandCode-Session-Id).
		// A client that sends its id under that name gets it back; one that
		// sends none gets its own.
		id := clientSessionID(in, provider.SessionHeader)
		if id == "" {
			req.Header.Set(provider.SessionHeader, uuid.New().String())
		} else {
			req.Header.Set(provider.SessionHeader, p.scopedSessionID(userID, provider.ID, id))
		}
	}

	return p.client.Do(req)
}

// priceAt returns the cost of a request using the price snapshot in effect at
// start.
func (p *Proxy) priceAt(modelID int64, start time.Time, u usage) *float64 {
	prices, err := p.db.PricesAt(modelID, start)
	if err != nil {
		return nil
	}
	return costOf(u, prices)
}

// audit records one request. A write error is logged, never returned: auditing
// must not change the client-visible outcome.
func (p *Proxy) audit(key storage.APIKey, model storage.Model, u usage, cost *float64, start time.Time, status int, errMsg string) {
	err := p.db.InsertRequest(storage.Request{
		TS:               start,
		UserID:           key.UserID,
		APIKeyID:         key.ID,
		ModelID:          model.ID,
		ProviderID:       model.ProviderID,
		Alias:            model.Alias,
		UpstreamModel:    model.UpstreamID,
		TokensIn:         u.In,
		TokensOut:        u.Out,
		TokensCacheRead:  u.CacheRead,
		TokensCacheWrite: u.CacheWrite,
		Cost:             cost,
		LatencyMS:        time.Since(start).Milliseconds(),
		Status:           status,
		Error:            errMsg,
	})
	if err != nil {
		// Data loss worth a log line: usage history now has a hole.
		log.Printf("goro: audit insert: %v", err)
	}
}
