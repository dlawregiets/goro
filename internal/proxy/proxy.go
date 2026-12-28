// Package proxy serves the OpenAI-compatible client API.
package proxy

import (
	"context"
	"encoding/json/v2"
	"errors"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/netguard"
	"github.com/dlawregiets/goro/internal/storage"
)

// Proxy forwards OpenAI-compatible requests to upstream providers.
type Proxy struct {
	db     *storage.DB
	cipher *crypto.Cipher
	client *http.Client

	// authFails counts presented-but-invalid API keys per source IP, so
	// key guessing is throttled even though the keys themselves are
	// unguessable 256-bit values. In-memory is fine here: a restart resets
	// the count, but the entropy is the real barrier.
	authMu    sync.Mutex
	authFails map[string]authFail
}

type authFail struct {
	first time.Time
	n     int
}

const (
	// authFailLimit invalid keys per IP inside authFailWindow earns a 429.
	authFailLimit  = 30
	authFailWindow = 5 * time.Minute
	// authFailMaxKeys bounds the map: an IPv6 client can present a fresh
	// source address per request, and entries for IPs that never return
	// must not accumulate for the life of the process.
	authFailMaxKeys = 4096
)

// authBlocked reports whether ip has exhausted its invalid-key allowance.
func (p *Proxy) authBlocked(ip string) bool {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	f, ok := p.authFails[ip]
	if !ok {
		return false
	}
	if time.Since(f.first) > authFailWindow {
		delete(p.authFails, ip)
		return false
	}
	return f.n >= authFailLimit
}

func (p *Proxy) recordAuthFail(ip string) {
	p.authMu.Lock()
	defer p.authMu.Unlock()
	if p.authFails == nil {
		p.authFails = make(map[string]authFail)
	}
	now := time.Now()
	// Sweep expired windows, then bound the map by dropping the oldest
	// windows first — same shape as the admin login guard.
	for key, f := range p.authFails {
		if now.Sub(f.first) > authFailWindow {
			delete(p.authFails, key)
		}
	}
	f := p.authFails[ip]
	if f.n == 0 {
		f = authFail{first: now}
	}
	f.n++
	p.authFails[ip] = f
	for len(p.authFails) > authFailMaxKeys {
		oldestKey, oldest := "", time.Time{}
		for key, f := range p.authFails {
			if oldest.IsZero() || f.first.Before(oldest) {
				oldestKey, oldest = key, f.first
			}
		}
		delete(p.authFails, oldestKey)
	}
}

// New builds a Proxy. allowPrivateProviders permits dialing private or
// reserved provider addresses (GORO_ALLOW_PRIVATE_PROVIDERS); loopback is
// always allowed for local gateways. See netguard.
func New(db *storage.DB, c *crypto.Cipher, allowPrivateProviders bool) *Proxy {
	// No client-wide timeout: a streamed generation may legitimately run long.
	// Non-streaming calls bound themselves with upstreamTimeout instead.
	// The default transport keeps only 2 idle connections per host; parallel
	// harness calls would pay a TLS handshake per request beyond that.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 32
	// Upstream requests carry sealed provider keys: never route them through
	// an HTTP_PROXY from the environment, and never dial a private or
	// reserved address the provider name resolves to (SSRF via a hostile
	// or rebound DNS name) unless the operator opted in.
	transport.Proxy = nil
	transport.DialContext = netguard.DialContext(allowPrivateProviders)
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
	mux.Handle("GET /v1/usage", p.auth(http.HandlerFunc(p.usageSummary)))
	mux.Handle("POST /v1/chat/completions", p.auth(http.HandlerFunc(p.chatCompletions)))
	mux.Handle("POST /v1/messages", p.auth(http.HandlerFunc(p.messages)))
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
			// Anthropic SDK clients send the key in x-api-key instead.
			token = r.Header.Get("x-api-key")
		}
		if token == "" {
			writeAuthError(w, r, http.StatusUnauthorized, "missing API key", "invalid_request_error", "invalid_api_key")
			return
		}
		// The lookup runs before the throttle check on purpose: a valid key
		// must never be turned away because someone else (or, behind a
		// loopback TLS proxy, literally anyone) burned this IP's invalid-key
		// allowance. Only invalid keys are throttled, and only once the
		// allowance is exhausted do they get 429 instead of 401.
		ip, _, _ := net.SplitHostPort(r.RemoteAddr)
		key, err := p.db.LookupAPIKey(token)
		if errors.Is(err, storage.ErrNotFound) {
			if p.authBlocked(ip) {
				writeAuthError(w, r, http.StatusTooManyRequests, "too many invalid API key attempts", "rate_limit_error", "rate_limit_exceeded")
				return
			}
			p.recordAuthFail(ip)
			writeAuthError(w, r, http.StatusUnauthorized, "invalid API key", "invalid_request_error", "invalid_api_key")
			return
		}
		if err != nil {
			writeAuthError(w, r, http.StatusInternalServerError, "internal error", "server_error", "")
			return
		}
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), ctxAPIKey, key)))
	})
}

// writeAuthError writes the error in the shape the route's clients expect:
// Anthropic's envelope on /v1/messages, OpenAI's everywhere else.
func writeAuthError(w http.ResponseWriter, r *http.Request, status int, msg, typ, code string) {
	if r.URL.Path == "/v1/messages" {
		writeAnthropicError(w, status, anthropicErrorType(status), msg)
		return
	}
	writeError(w, status, msg, typ, code)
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

type usageSummaryResponse struct {
	Date     string             `json:"date"`
	Requests int                `json:"requests"`
	Cost     float64            `json:"cost"`
	Tokens   usageSummaryTokens `json:"tokens"`
}

type usageSummaryTokens struct {
	Input      int `json:"input"`
	Output     int `json:"output"`
	CacheRead  int `json:"cache_read"`
	CacheWrite int `json:"cache_write"`
}

// usageSummary returns the key owner's usage for the current UTC day.
// apiKeyFrom already carries the validated owner id, so no user lookup is needed.
func (p *Proxy) usageSummary(w http.ResponseWriter, r *http.Request) {
	b, err := p.db.TodayUsage(apiKeyFrom(r).UserID)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal error", "server_error", "")
		return
	}
	writeJSON(w, http.StatusOK, usageSummaryResponse{
		Date:     b.Bucket,
		Requests: b.Requests,
		Cost:     b.Cost,
		Tokens: usageSummaryTokens{
			// Upstreams report the prompt total with cache reads and writes
			// inside it; report the four counts disjoint so callers can sum them.
			Input:      max(b.TokensIn-b.TokensCacheRead-b.TokensCacheWrite, 0),
			Output:     b.TokensOut,
			CacheRead:  b.TokensCacheRead,
			CacheWrite: b.TokensCacheWrite,
		},
	})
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
