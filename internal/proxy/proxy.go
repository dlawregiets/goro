// Package proxy serves the OpenAI-compatible client API.
package proxy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

// Proxy forwards OpenAI-compatible requests to upstream providers.
type Proxy struct {
	db     *storage.DB
	cipher *crypto.Cipher
	client *http.Client
}

// New builds a Proxy.
func New(db *storage.DB, c *crypto.Cipher) *Proxy {
	// No client-wide timeout: a streamed generation may legitimately run long.
	// Non-streaming calls bound themselves with upstreamTimeout instead.
	// The default transport keeps only 2 idle connections per host; parallel
	// harness calls would pay a TLS handshake per request beyond that.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	// Bound the wait for the upstream's first response bytes: a provider that
	// accepts the connection but never answers cannot hold requests and
	// connections open indefinitely. The stream itself stays unbounded.
	transport.ResponseHeaderTimeout = 60 * time.Second
	// Redirects stay unfollowed: a redirecting upstream must not be able to
	// aim Goro at loopback, private-network, or attacker-controlled servers,
	// with Go forwarding Authorization to selected targets. The 3xx passes
	// through to the client instead.
	return &Proxy{db: db, cipher: c, client: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Handler returns the client-facing API routes.
func (p *Proxy) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /v1/models", p.auth(http.HandlerFunc(p.listModels)))
	mux.Handle("POST /v1/chat/completions", p.auth(http.HandlerFunc(p.chatCompletions)))
	return mux
}

// ctxKey is the private context key type for request-scoped values.
type ctxKey int

const (
	ctxAPIKey ctxKey = iota
)

// auth resolves the bearer key and stashes it in the request context.
func (p *Proxy) auth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || token == "" {
			writeError(w, http.StatusUnauthorized, "missing API key", "invalid_request_error", "invalid_api_key")
			return
		}
		key, err := p.db.LookupAPIKey(token)
		if errors.Is(err, storage.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "invalid API key", "invalid_request_error", "invalid_api_key")
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxAPIKey, key)))
	})
}

// upstreamURL joins a provider base URL with an API path.
func upstreamURL(baseURL, path string) string {
	return strings.TrimSuffix(baseURL, "/") + "/" + path
}

// apiKeyFrom returns the authenticated key stashed by auth.
func apiKeyFrom(r *http.Request) storage.APIKey {
	return r.Context().Value(ctxAPIKey).(storage.APIKey)
}

// modelAllowed reports whether an alias is within a user's grant. A nil grant
// allows every model; an empty one allows none.
func modelAllowed(alias string, allowed []string) bool {
	return allowed == nil || slices.Contains(allowed, alias)
}

// keyUser resolves the owner of the authenticated key.
func (p *Proxy) keyUser(r *http.Request) (storage.User, error) {
	return p.db.UserByID(apiKeyFrom(r).UserID)
}

// listModels returns the enabled aliases the key owner may use in OpenAI list
// shape.
func (p *Proxy) listModels(w http.ResponseWriter, r *http.Request) {
	user, err := p.keyUser(r)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	models, err := p.db.ListModels(true)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}

	type model struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		OwnedBy string `json:"owned_by"`
		// ContextLength and MaxTokens are 0 when the upstream advertises
		// none; omitting them lets clients fall back to their own default.
		ContextLength int `json:"context_length,omitzero"`
		MaxTokens     int `json:"max_tokens,omitzero"`
		// Reasoning reports that the model reasons, and ReasoningEfforts the
		// effort names its upstream accepts, so a harness can offer exactly
		// those and nothing else.
		Reasoning        bool     `json:"reasoning,omitzero"`
		ReasoningEfforts []string `json:"reasoning_efforts,omitzero"`
	}
	out := struct {
		Object string  `json:"object"`
		Data   []model `json:"data"`
	}{Object: "list", Data: make([]model, 0, len(models))}
	for _, m := range models {
		if !modelAllowed(m.Alias, user.AllowedModels) {
			continue
		}
		out.Data = append(out.Data, model{ID: m.Alias, Object: "model", OwnedBy: "goro",
			ContextLength: m.ContextLength, MaxTokens: m.MaxOutputTokens,
			Reasoning: m.Reasoning, ReasoningEfforts: m.ReasoningEffort})
	}
	writeJSON(w, http.StatusOK, out)
}

// errorBody is the OpenAI error envelope.
type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string `json:"message"`
	Type    string `json:"type"`
	Code    string `json:"code,omitempty"`
}

// writeError writes an OpenAI-shaped error response.
func writeError(w http.ResponseWriter, status int, msg, typ, code string) {
	writeJSON(w, status, errorBody{Error: errorDetail{Message: msg, Type: typ, Code: code}})
}

// writeJSON encodes v as JSON with the given status.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.MarshalWrite(w, v)
}
