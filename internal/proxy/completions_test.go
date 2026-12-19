package proxy

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"uuid"

	"github.com/dlawregiets/goro/internal/crypto"
	"github.com/dlawregiets/goro/internal/storage"
)

// upstream is a fake OpenAI-compatible server that records what it received.
type upstream struct {
	*httptest.Server
	mu        sync.Mutex
	gotBody   []byte
	gotAuth   string
	gotModel  string
	headers   http.Header
	status    int
	respBody  string
	callCount int
}

// gotHeader returns a header recorded from the last upstream request.
func (u *upstream) gotHeader(name string) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.headers.Get(name)
}

func newUpstream(t *testing.T, status int, respBody string) *upstream {
	t.Helper()
	u := &upstream{status: status, respBody: respBody}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.mu.Lock()
		u.callCount++
		u.headers = r.Header.Clone()
		u.mu.Unlock()
		body, _ := io.ReadAll(r.Body)
		u.gotBody = body
		u.gotAuth = r.Header.Get("Authorization")
		var req struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &req)
		u.gotModel = req.Model
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(u.status)
		_, _ = io.WriteString(w, u.respBody)
	}))
	t.Cleanup(u.Close)
	return u
}

// addProvider registers an upstream provider with a sealed key.
func (f *fixture) addProvider(t *testing.T, u *upstream) storage.Provider {
	t.Helper()
	sealed, err := f.p.cipher.Seal([]byte("sk-upstream"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{Name: "Upstream", Slug: "up", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	return p
}

func (f *fixture) post(t *testing.T, path, body string) (*http.Response, error) {
	t.Helper()
	return f.postAs(t, path, body, f.key)
}

// postAs sends a completion request as an arbitrary key.
func (f *fixture) postAs(t *testing.T, path, body, bearer string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	return http.DefaultClient.Do(req)
}

// postHeader sends a completion request as an arbitrary key with extra request
// headers, so a test can act as two users.
func (f *fixture) postHeader(t *testing.T, path, body, bearer string, header http.Header) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+path, strings.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Content-Type", "application/json")
	for name, values := range header {
		req.Header[http.CanonicalHeaderKey(name)] = values
	}
	return http.DefaultClient.Do(req)
}

const completionBody = `{"model":"up/m","messages":[{"role":"user","content":"hi"}]}`

const upstreamOK = `{"id":"chatcmpl-1","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"hello"},"finish_reason":"stop"}],"usage":{"prompt_tokens":100,"completion_tokens":40,"prompt_tokens_details":{"cached_tokens":25,"cache_write_tokens":10}}}`

// TestChatCompletionsRejectsNonGrantedAlias keeps a restricted user out of an
// alias they were not granted, without revealing that it exists.
func TestChatCompletionsRejectsNonGrantedAlias(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"up/other"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404; body %s", resp.StatusCode, body)
	}
	if !strings.Contains(string(body), "model_not_found") {
		t.Fatalf("body = %s, want model_not_found", body)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times for a non-granted model", u.callCount)
	}
}

// TestModelGrantIsPerUser pins the feature's core claim: two users, one key
// each, the same alias, different answers.
func TestModelGrantIsPerUser(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	if err := f.db.SetUserAllowedModels(alice.ID, []string{"up/other"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}
	bob, err := f.db.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, bobKey, err := f.db.CreateAPIKey(bob.ID, "bob")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}

	denied, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post as alice: %v", err)
	}
	denied.Body.Close()
	if denied.StatusCode != http.StatusNotFound {
		t.Fatalf("restricted alice: status = %d, want 404", denied.StatusCode)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times for a restricted user", u.callCount)
	}

	allowed, err := f.postAs(t, "/v1/chat/completions", completionBody, bobKey)
	if err != nil {
		t.Fatalf("post as bob: %v", err)
	}
	allowed.Body.Close()
	if allowed.StatusCode != http.StatusOK {
		t.Fatalf("unrestricted bob: status = %d, want 200", allowed.StatusCode)
	}
}

func TestChatCompletionsForwardsAndAudits(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Completion: 2e-6, CacheRead: 0.1e-6, CacheWrite: 1.25e-6,
		Known: true, CacheReadKnown: true, CacheWriteKnown: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body %s", resp.StatusCode, body)
	}
	if string(body) != upstreamOK {
		t.Fatalf("response body not passed through verbatim: %s", body)
	}
	if u.gotModel != "m" {
		t.Fatalf("upstream model = %q, want m", u.gotModel)
	}
	if u.gotAuth != "Bearer sk-upstream" {
		t.Fatalf("upstream Authorization = %q, want decrypted key", u.gotAuth)
	}

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	r := requests[0]
	if r.Alias != "up/m" || r.UpstreamModel != "m" || r.ModelID != m.ID || r.Status != 200 {
		t.Fatalf("audit row = %+v", r)
	}
	if r.TokensIn != 100 || r.TokensOut != 40 || r.TokensCacheRead != 25 || r.TokensCacheWrite != 10 {
		t.Fatalf("tokens = in %d/out %d/cache read %d/cache write %d, want 100/40/25/10",
			r.TokensIn, r.TokensOut, r.TokensCacheRead, r.TokensCacheWrite)
	}
	wantCost := 65*1e-6 + 25*0.1e-6 + 10*1.25e-6 + 40*2e-6
	if r.Cost == nil {
		t.Fatal("audit Cost = nil, want a value")
	}
	if diff := *r.Cost - wantCost; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("audit Cost = %v, want %v", *r.Cost, wantCost)
	}
	if r.UserID == 0 || r.APIKeyID == 0 {
		t.Fatalf("audit row missing user/key: %+v", r)
	}
}

func TestChatCompletionsUnknownAlias(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	f.addProvider(t, u)

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	var body errorBody
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Error.Code != "model_not_found" {
		t.Fatalf("error code = %q, want model_not_found", body.Error.Code)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times, want 0", u.callCount)
	}
	if requests, _ := f.db.ListRequests(0, "", time.Time{}, 0, 10); len(requests) != 0 {
		t.Fatalf("audit rows = %d, want 0 for an unrouted request", len(requests))
	}
}

// TestChatCompletionsDisabledProvider rejects calls to models on a disabled
// provider without touching the upstream, the same 404 as a disabled alias.
func TestChatCompletionsDisabledProvider(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SetProviderEnabled(p.ID, false); err != nil {
		t.Fatalf("SetProviderEnabled: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times, want 0", u.callCount)
	}
}

func TestChatCompletionsDisabledAlias(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SetModelEnabled(m.ID, false); err != nil {
		t.Fatalf("SetModelEnabled: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", resp.StatusCode)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times, want 0", u.callCount)
	}
}

func TestChatCompletionsUpstreamError(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusInternalServerError, `{"error":{"message":"upstream boom","type":"server_error"}}`)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	if resp.StatusCode != http.StatusInternalServerError {
		t.Fatalf("status = %d, want 500", resp.StatusCode)
	}
	if !bytes.Contains(body, []byte("upstream boom")) {
		t.Fatalf("body = %s, want upstream error passed through", body)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	if requests[0].Status != 500 || requests[0].TokensIn != 0 || requests[0].TokensOut != 0 {
		t.Fatalf("audit row = %+v", requests[0])
	}
	if !strings.Contains(requests[0].Error, "upstream boom") {
		t.Fatalf("audit error = %q, want the upstream message", requests[0].Error)
	}
}

// TestChatCompletionsRejectsOversizedBody pins the request cap to a clear 413:
// silently truncating a big body would blame the client's JSON instead.
func TestChatCompletionsRejectsOversizedBody(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	body := `{"model":"up/m","messages":[{"role":"user","content":"` + strings.Repeat("x", maxRequestBody) + `"}]}`
	resp, err := f.post(t, "/v1/chat/completions", body)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("status = %d, want 413", resp.StatusCode)
	}
	if u.callCount != 0 {
		t.Fatalf("upstream called %d times, want 0", u.callCount)
	}
}

// TestProviderSessionHeader covers providers that require a session header of
// their own, such as OpenCode and Command Code.
func TestProviderSessionHeader(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}

	sealed, err := f.p.cipher.Seal([]byte("sk-oc"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	oc, err := f.db.CreateProvider(storage.Provider{Name: "OpenCode", Slug: "opencode", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	oc.SessionHeader = "CommandCode-Session-Id"
	if err := f.db.UpdateProvider(oc); err != nil {
		t.Fatalf("UpdateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(oc.ID, "m", "opencode/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	plain, err := f.db.CreateProvider(storage.Provider{Name: "Plain", Slug: "plain", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider plain: %v", err)
	}
	if _, err := f.db.CreateModel(plain.ID, "m", "plain/m", nil); err != nil {
		t.Fatalf("CreateModel plain: %v", err)
	}

	// A client that names no session gets a fresh UUID per request.
	var session string
	for range 2 {
		resp, err := f.post(t, "/v1/chat/completions", `{"model":"opencode/m","messages":[]}`)
		if err != nil {
			t.Fatalf("post: %v", err)
		}
		resp.Body.Close()
		got := u.gotHeader("CommandCode-Session-Id")
		if _, err := uuid.Parse(got); err != nil {
			t.Fatalf("CommandCode-Session-Id = %q, want a UUID: %v", got, err)
		}
		if session != "" && got == session {
			t.Fatalf("session id reused across requests: %q", got)
		}
		session = got
	}

	// A client that names a session keeps one derived id, not its raw value.
	const clientSession = "client-session-1"
	want := f.p.scopedSessionID(alice.ID, oc.ID, clientSession)
	for range 2 {
		resp, err := f.postHeader(t, "/v1/chat/completions", `{"model":"opencode/m","messages":[]}`, f.key,
			http.Header{"X-Session-Affinity": {clientSession}})
		if err != nil {
			t.Fatalf("session post: %v", err)
		}
		resp.Body.Close()
		if got := u.gotHeader("CommandCode-Session-Id"); got != want {
			t.Fatalf("CommandCode-Session-Id = %q, want the derived %q", got, want)
		}
	}

	// The client's id is read from the provider's own session header first, so a
	// Command Code client keeps one provider-side session per conversation.
	const ownHeaderSession = "own-header-session"
	resp, err := f.postHeader(t, "/v1/chat/completions", `{"model":"opencode/m","messages":[]}`, f.key,
		http.Header{"Commandcode-Session-Id": {ownHeaderSession}})
	if err != nil {
		t.Fatalf("own header post: %v", err)
	}
	resp.Body.Close()
	if got, want := u.gotHeader("CommandCode-Session-Id"), f.p.scopedSessionID(alice.ID, oc.ID, ownHeaderSession); got != want {
		t.Fatalf("CommandCode-Session-Id = %q, want the derived own-header id %q", got, want)
	}

	// The OpenCode header wins over the other names. x-client-request-id is
	// not read at all, so this guard fails if it is added to the session set.
	const openCodeSession = "opencode-client-session"
	resp, err = f.postHeader(t, "/v1/chat/completions", `{"model":"opencode/m","messages":[]}`, f.key,
		http.Header{
			"X-Opencode-Session":  {openCodeSession},
			"X-Session-Affinity":  {"other-session"},
			"X-Client-Request-Id": {"per-request"},
		})
	if err != nil {
		t.Fatalf("opencode session post: %v", err)
	}
	resp.Body.Close()
	if got, want := u.gotHeader("CommandCode-Session-Id"), f.p.scopedSessionID(alice.ID, oc.ID, openCodeSession); got != want {
		t.Fatalf("CommandCode-Session-Id = %q, want the derived id %q", got, want)
	}

	// A plain provider must not receive the header, and a per-request
	// x-client-request-id is never forwarded.
	resp2, err := f.postHeader(t, "/v1/chat/completions", `{"model":"plain/m","messages":[]}`, f.key,
		http.Header{
			"X-Opencode-Session":  {openCodeSession},
			"X-Client-Request-Id": {"per-request"},
		})
	if err != nil {
		t.Fatalf("last post: %v", err)
	}
	resp2.Body.Close()
	if got := u.gotHeader("CommandCode-Session-Id"); got != "" {
		t.Fatalf("plain provider received CommandCode-Session-Id = %q", got)
	}
	if got := u.gotHeader("X-Client-Request-Id"); got != "" {
		t.Fatalf("x-client-request-id forwarded: %q", got)
	}
}

// TestScopedSessionID pins the derived id: a UUIDv4 shape (some upstreams
// validate it), stable for the same input, distinct per user, provider and
// client id, and different on another install that shares the upstream.
func TestScopedSessionID(t *testing.T) {
	f := newFixture(t)
	id := f.p.scopedSessionID(7, 3, "client")
	parsed, err := uuid.Parse(id)
	if err != nil {
		t.Fatalf("scopedSessionID = %q, want a UUID: %v", id, err)
	}
	if version := parsed[6] >> 4; version != 4 {
		t.Fatalf("version = %d, want 4", version)
	}
	if variant := parsed[8] >> 6; variant != 2 {
		t.Fatalf("variant bits = %d, want 2 (RFC 9562)", variant)
	}
	if again := f.p.scopedSessionID(7, 3, "client"); again != id {
		t.Fatalf("same input gave %q then %q", id, again)
	}
	for name, other := range map[string]string{
		"other user":      f.p.scopedSessionID(8, 3, "client"),
		"other provider":  f.p.scopedSessionID(7, 4, "client"),
		"other client id": f.p.scopedSessionID(7, 3, "client-2"),
	} {
		if other == id {
			t.Fatalf("%s: got the same id %q", name, id)
		}
	}

	// Another install with another master key must not derive the same id, or
	// deployments sharing an upstream would merge one client value's traffic.
	other, err := crypto.NewCipher(bytes.Repeat([]byte{0x42}, 32))
	if err != nil {
		t.Fatalf("NewCipher: %v", err)
	}
	if got := (&Proxy{cipher: other}).scopedSessionID(7, 3, "client"); got == id {
		t.Fatalf("another install derived the same id %q", got)
	}
}

// TestSessionHeadersForwarded covers upstream cache affinity: x-session-affinity
// reaches the provider under a per-user, per-provider derived id; the other
// affinity names do not cross except OpenRouter's x-session-id; a stored header
// wins; and nothing else crosses.
func TestSessionHeadersForwarded(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	storedModel, err := f.db.CreateModel(p.ID, "m", "up/stored", nil)
	if err != nil {
		t.Fatalf("CreateModel stored: %v", err)
	}
	if err := f.db.SetModelExtraHeaders(storedModel.ID, map[string]string{"x-session-affinity": "stored"}); err != nil {
		t.Fatalf("SetModelExtraHeaders: %v", err)
	}
	sealed, err := f.p.cipher.Seal([]byte("sk-hdr"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	// A provider-level stored header is a separate loop from the model's.
	withHeaders, err := f.db.CreateProvider(storage.Provider{Name: "Hdr", Slug: "hdr", BaseURL: u.URL,
		Kind: "openai", APIKeyEnc: sealed, ExtraHeaders: map[string]string{"x-session-affinity": "stored"}})
	if err != nil {
		t.Fatalf("CreateProvider hdr: %v", err)
	}
	if _, err := f.db.CreateModel(withHeaders.ID, "m", "hdr/m", nil); err != nil {
		t.Fatalf("CreateModel hdr: %v", err)
	}
	// A second plain provider shows the derivation is per provider.
	q, err := f.db.CreateProvider(storage.Provider{Name: "Q", Slug: "q", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider q: %v", err)
	}
	if _, err := f.db.CreateModel(q.ID, "m", "q/m", nil); err != nil {
		t.Fatalf("CreateModel q: %v", err)
	}
	or, err := f.db.CreateProvider(storage.Provider{Name: "OpenRouter", Slug: "openrouter", BaseURL: u.URL, Kind: "openrouter", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider openrouter: %v", err)
	}
	if _, err := f.db.CreateModel(or.ID, "m", "or/m", nil); err != nil {
		t.Fatalf("CreateModel openrouter: %v", err)
	}
	alice, err := f.db.UserByUsername("alice")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}

	// x-session-affinity is the conversation header forwarded for any provider.
	resp, err := f.postHeader(t, "/v1/chat/completions", completionBody, f.key,
		http.Header{"X-Session-Affinity": {"sess-affinity"}})
	if err != nil {
		t.Fatalf("affinity post: %v", err)
	}
	resp.Body.Close()
	if got, want := u.gotHeader("X-Session-Affinity"), f.p.scopedSessionID(alice.ID, p.ID, "sess-affinity"); got != want {
		t.Fatalf("x-session-affinity = %q, want the derived %q", got, want)
	}

	// The other names are not forwarded: a provider may issue them itself.
	for name, value := range map[string]string{
		"X-Session-Id": "sess-id",
		"Session-Id":   "sess-dash",
		"Session_id":   "sess-underscore",
	} {
		resp, err := f.postHeader(t, "/v1/chat/completions", completionBody, f.key, http.Header{name: {value}})
		if err != nil {
			t.Fatalf("%s: post: %v", name, err)
		}
		resp.Body.Close()
		if got := u.gotHeader(name); got != "" {
			t.Fatalf("%s = %q forwarded to a non-OpenRouter provider", name, got)
		}
	}

	// x-session-id is OpenRouter's client-owned session header.
	resp2, err := f.postHeader(t, "/v1/chat/completions", `{"model":"or/m","messages":[]}`, f.key,
		http.Header{"X-Session-Id": {"or-session"}})
	if err != nil {
		t.Fatalf("openrouter post: %v", err)
	}
	resp2.Body.Close()
	if got, want := u.gotHeader("X-Session-Id"), f.p.scopedSessionID(alice.ID, or.ID, "or-session"); got != want {
		t.Fatalf("x-session-id = %q, want the derived %q", got, want)
	}

	// A client that only sends the generic affinity name still gets an
	// OpenRouter x-session-id, carrying the same derived id.
	resp2, err = f.postHeader(t, "/v1/chat/completions", `{"model":"or/m","messages":[]}`, f.key,
		http.Header{"X-Session-Affinity": {"or-affinity"}})
	if err != nil {
		t.Fatalf("openrouter affinity post: %v", err)
	}
	resp2.Body.Close()
	want := f.p.scopedSessionID(alice.ID, or.ID, "or-affinity")
	if got := u.gotHeader("X-Session-Id"); got != want {
		t.Fatalf("x-session-id = %q, want the derived affinity id %q", got, want)
	}
	if got := u.gotHeader("X-Session-Affinity"); got != want {
		t.Fatalf("x-session-affinity = %q, want %q", got, want)
	}

	// One conversation keeps its upstream id across requests.
	const clientSession = "conversation-1"
	first := ""
	for range 2 {
		resp, err := f.postHeader(t, "/v1/chat/completions", completionBody, f.key,
			http.Header{"X-Session-Affinity": {clientSession}})
		if err != nil {
			t.Fatalf("same conversation post: %v", err)
		}
		resp.Body.Close()
		got := u.gotHeader("X-Session-Affinity")
		if first == "" {
			first = got
		} else if got != first {
			t.Fatalf("same conversation got %q then %q", first, got)
		}
	}

	// Another user who picks the same client id gets a different upstream id.
	bob, err := f.db.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser: %v", err)
	}
	_, bobKey, err := f.db.CreateAPIKey(bob.ID, "bob")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	resp3, err := f.postHeader(t, "/v1/chat/completions", completionBody, bobKey,
		http.Header{"X-Session-Affinity": {clientSession}})
	if err != nil {
		t.Fatalf("bob post: %v", err)
	}
	resp3.Body.Close()
	if got, want := u.gotHeader("X-Session-Affinity"), f.p.scopedSessionID(bob.ID, p.ID, clientSession); got != want {
		t.Fatalf("bob's derived id = %q, want %q", got, want)
	}
	if got := u.gotHeader("X-Session-Affinity"); got == first {
		t.Fatal("two users shared one derived session id")
	}

	// The same user and client id on another provider gets another id, so two
	// upstreams cannot link one user's traffic.
	resp4, err := f.postHeader(t, "/v1/chat/completions", `{"model":"q/m","messages":[]}`, f.key,
		http.Header{"X-Session-Affinity": {clientSession}})
	if err != nil {
		t.Fatalf("second provider post: %v", err)
	}
	resp4.Body.Close()
	if got, want := u.gotHeader("X-Session-Affinity"), f.p.scopedSessionID(alice.ID, q.ID, clientSession); got != want {
		t.Fatalf("second provider derived id = %q, want %q", got, want)
	}
	if got := u.gotHeader("X-Session-Affinity"); got == first {
		t.Fatal("two providers shared one derived session id")
	}

	// A stored header pins its value at model level...
	resp5, err := f.postHeader(t, "/v1/chat/completions", `{"model":"up/stored","messages":[]}`, f.key,
		http.Header{"X-Session-Affinity": {"client-session"}})
	if err != nil {
		t.Fatalf("stored model header post: %v", err)
	}
	resp5.Body.Close()
	if got := u.gotHeader("X-Session-Affinity"); got != "stored" {
		t.Fatalf("model header: x-session-affinity = %q, want the stored value to win", got)
	}

	// ...and at provider level, which is a separate loop.
	resp6, err := f.postHeader(t, "/v1/chat/completions", `{"model":"hdr/m","messages":[]}`, f.key,
		http.Header{"X-Session-Affinity": {"client-session"}})
	if err != nil {
		t.Fatalf("stored provider header post: %v", err)
	}
	resp6.Body.Close()
	if got := u.gotHeader("X-Session-Affinity"); got != "stored" {
		t.Fatalf("provider header: x-session-affinity = %q, want the stored value to win", got)
	}

	// x-client-request-id names no conversation and never crosses; the guard
	// exists so adding it to the forwarded set breaks this test.
	resp7, err := f.postHeader(t, "/v1/chat/completions", completionBody, f.key,
		http.Header{"X-Client-Request-Id": {"per-request"}})
	if err != nil {
		t.Fatalf("per-request post: %v", err)
	}
	resp7.Body.Close()
	if got := u.gotHeader("X-Client-Request-Id"); got != "" {
		t.Fatalf("x-client-request-id forwarded: %q", got)
	}
	for _, name := range []string{"x-session-affinity", "x-session-id", "session-id", "session_id"} {
		if got := u.gotHeader(name); got != "" {
			t.Fatalf("%s = %q sent without a client value", name, got)
		}
	}

	// A client's cookie or key must never be forwarded.
	resp8, err := f.postHeader(t, "/v1/chat/completions", completionBody, f.key,
		http.Header{"Cookie": {"session=leak"}, "X-Api-Key": {"leak"}})
	if err != nil {
		t.Fatalf("plain post: %v", err)
	}
	resp8.Body.Close()
	if got := u.gotHeader("Cookie"); got != "" {
		t.Fatalf("cookie forwarded: %q", got)
	}
	if got := u.gotHeader("X-Api-Key"); got != "" {
		t.Fatalf("client API key forwarded: %q", got)
	}
	if got := u.gotAuth; got != "Bearer sk-upstream" {
		t.Fatalf("authorization = %q, want the provider key", got)
	}
}

// TestChatCompletionsWithoutPrices covers the cheapest case of a price lookup
// that yields nothing: the answer must still reach the client and be audited,
// with cost left blank. A pricing failure must never fail a paid request.
func TestChatCompletionsWithoutPrices(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	p := f.addProvider(t, u)
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != upstreamOK {
		t.Fatalf("status = %d, body = %s; want the upstream answer untouched", resp.StatusCode, body)
	}

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(requests) != 1 {
		t.Fatalf("audit rows = %d, want 1", len(requests))
	}
	if requests[0].Cost != nil {
		t.Fatalf("audit Cost = %v, want nil when no price snapshot exists", *requests[0].Cost)
	}
	if requests[0].TokensIn != 100 || requests[0].TokensOut != 40 {
		t.Fatalf("tokens = %d/%d, want 100/40", requests[0].TokensIn, requests[0].TokensOut)
	}
	if requests[0].ProviderID != p.ID {
		t.Fatalf("audit ProviderID = %d, want %d", requests[0].ProviderID, p.ID)
	}
}

// TestRewriteBodyPreservesNumbers guards the alias swap against re-encoding
// numbers as float64: a 64-bit seed must reach the upstream unchanged.
func TestRewriteBodyPreservesNumbers(t *testing.T) {
	body := []byte(`{"model":"alias","seed":9007199254740993,"max_tokens":1e3,"temperature":0.7000000000000001}`)
	out, _, err := (&Proxy{}).rewriteBody(body, storage.Model{UpstreamID: "m"}, storage.Provider{Kind: "openai"}, false)
	if err != nil {
		t.Fatalf("rewriteBody: %v", err)
	}
	for _, want := range []string{`"seed":9007199254740993`, `"max_tokens":1e3`, `"temperature":0.7000000000000001`} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("rewritten body lost %s: %s", want, out)
		}
	}
	if !strings.Contains(string(out), `"model":"m"`) {
		t.Fatalf("alias not swapped for the upstream id: %s", out)
	}
}

// TestRewriteBodyModelTemperature covers the per-model default temperature: it
// is added when the client sends none, a client's own value wins, and a model
// without one leaves the body alone.
func TestRewriteBodyModelTemperature(t *testing.T) {
	temp := 0.3
	cases := []struct {
		name  string
		body  string
		model storage.Model
		want  string
		notIn string
	}{
		{"absent gets the model's value", `{"model":"alias"}`, storage.Model{UpstreamID: "m", Temperature: &temp},
			`"temperature":0.3`, ""},
		{"client value wins", `{"model":"alias","temperature":0.9}`, storage.Model{UpstreamID: "m", Temperature: &temp},
			`"temperature":0.9`, `"temperature":0.3`},
		{"unset model adds none", `{"model":"alias"}`, storage.Model{UpstreamID: "m"},
			`"model":"m"`, `"temperature"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			out, _, err := (&Proxy{}).rewriteBody([]byte(tc.body), tc.model, storage.Provider{Kind: "openai"}, false)
			if err != nil {
				t.Fatalf("rewriteBody: %v", err)
			}
			if !strings.Contains(string(out), tc.want) {
				t.Fatalf("rewritten body lacks %s: %s", tc.want, out)
			}
			if tc.notIn != "" && strings.Contains(string(out), tc.notIn) {
				t.Fatalf("rewritten body must not contain %s: %s", tc.notIn, out)
			}
		})
	}
}

// TestReadCapped refuses an oversized body instead of silently truncating it: a
// cut-off JSON body would reach the client as a 200 with broken JSON.
func TestReadCapped(t *testing.T) {
	body, err := readCapped(strings.NewReader("12345"), 8)
	if err != nil || string(body) != "12345" {
		t.Fatalf("readCapped = %q, %v; want the body unchanged", body, err)
	}

	if _, err := readCapped(strings.NewReader("123456789"), 8); !errors.Is(err, errResponseTooLarge) {
		t.Fatalf("readCapped err = %v, want errResponseTooLarge", err)
	}
}

// TestAuditCostOnlyWhenUsageReported covers the accounting semantics: prices may
// exist while the upstream reported no token counts, and that combination must
// stay an unknown cost, not a confident $0.00.
func TestAuditCostOnlyWhenUsageReported(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK,
		`{"id":"chatcmpl-1","choices":[{"index":0,"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	p := f.addProvider(t, u)
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Cost != nil {
		t.Fatalf("cost = %v, want nil: the upstream reported no usage", *r.Cost)
	}
}

// TestStreamWithoutUsageLeavesCostBlank is the streaming half of the same rule:
// an upstream that ignores the injected include_usage reports no tokens, and the
// audit row must show an unknown cost rather than $0.00.
func TestStreamWithoutUsageLeavesCostBlank(t *testing.T) {
	f := newFixture(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"hi\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	sealed, err := f.p.cipher.Seal([]byte("sk"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{
		Name: "Up", Slug: "up", BaseURL: srv.URL, Kind: "openai", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "m", "up/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SavePrices(m.ID, storage.Prices{Prompt: 1e-6, Known: true}); err != nil {
		t.Fatalf("SavePrices: %v", err)
	}

	if _, status := f.streamGet(t, streamBody); status != http.StatusOK {
		t.Fatalf("status = %d, want 200", status)
	}
	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if r := requests[0]; r.Cost != nil {
		t.Fatalf("streaming cost = %v, want nil: no usage was ever reported", *r.Cost)
	}
}

// pauseReader delays the first Read once, standing in for a slow upload.
type pauseReader struct {
	delay time.Duration
	done  bool
}

func (p *pauseReader) Read(buf []byte) (int, error) {
	if !p.done {
		p.done = true
		time.Sleep(p.delay)
	}
	return 0, io.EOF
}

// TestStreamLatencyIncludesUpstreamWait covers the start time streaming must
// share with non-streaming calls: measured from the request start, not reset
// after the body is read and rewritten, or the time a slow upload spends in
// flight vanishes from the audit row.
func TestStreamLatencyIncludesUpstreamWait(t *testing.T) {
	f := newFixture(t)
	const wait = 200 * time.Millisecond
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"x\"}}]}\n\n")
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)

	sealed, err := f.p.cipher.Seal([]byte("sk"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{
		Name: "Up", Slug: "up", BaseURL: srv.URL, Kind: "openai", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	// A body that arrives slowly stands in for a large upload: the proxy has
	// read it whole before it first talks to the upstream.
	slow := struct{ io.Reader }{io.MultiReader(
		strings.NewReader(streamBody[:len(streamBody)/2]),
		&pauseReader{delay: wait},
		strings.NewReader(streamBody[len(streamBody)/2:]),
	)}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, f.srv.URL+"/v1/chat/completions", slow)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Authorization", "Bearer "+f.key)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	resp.Body.Close()

	requests, err := f.db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil || len(requests) != 1 {
		t.Fatalf("audit rows = %+v, %v; want one row", requests, err)
	}
	if got := requests[0].LatencyMS; got < 150 {
		t.Fatalf("streaming latency = %dms, want at least the ~%v spent reading the request body", got, wait)
	}
}

// TestUpstreamRedirectNotFollowed pins the egress boundary: a redirecting
// upstream must not be able to aim Goro at another server. The 3xx passes
// through to the client instead, and the redirect target is never contacted.
func TestUpstreamRedirectNotFollowed(t *testing.T) {
	f := newFixture(t)
	target := newUpstream(t, http.StatusOK, upstreamOK)

	redirector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", target.URL+"/v1/chat/completions")
		w.WriteHeader(http.StatusFound)
		_, _ = io.WriteString(w, `{"error":{"message":"moved"}}`)
	}))
	t.Cleanup(redirector.Close)

	sealed, err := f.p.cipher.Seal([]byte("sk"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{
		Name: "Redirector", Slug: "redir", BaseURL: redirector.URL, Kind: "openai", APIKeyEnc: sealed,
	})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(p.ID, "m", "up/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", completionBody)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusFound {
		t.Fatalf("status = %d, want the 3xx passed through, not followed", resp.StatusCode)
	}
	if target.callCount != 0 {
		t.Fatal("the upstream redirect was followed to a second server")
	}
}

// TestProviderExtraHeaders covers static headers configured on a provider: they
// must reach the upstream unchanged on every request, and reach no other
// provider.
func TestProviderExtraHeaders(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	sealed, err := f.p.cipher.Seal([]byte("sk-hdr"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	withHeaders, err := f.db.CreateProvider(storage.Provider{Name: "Hdr", Slug: "hdr", BaseURL: u.URL,
		Kind: "openai", APIKeyEnc: sealed, ExtraHeaders: map[string]string{"x-cmd-zdr": "1"}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	if _, err := f.db.CreateModel(withHeaders.ID, "m", "hdr/m", nil); err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	plain, err := f.db.CreateProvider(storage.Provider{Name: "Plain", Slug: "plain", BaseURL: u.URL, Kind: "openai", APIKeyEnc: sealed})
	if err != nil {
		t.Fatalf("CreateProvider plain: %v", err)
	}
	if _, err := f.db.CreateModel(plain.ID, "m", "plain/m", nil); err != nil {
		t.Fatalf("CreateModel plain: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", `{"model":"hdr/m","messages":[]}`)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if got := u.gotHeader("X-Cmd-Zdr"); got != "1" {
		t.Fatalf("x-cmd-zdr = %q, want 1", got)
	}
	if got := u.gotAuth; got != "Bearer sk-hdr" {
		t.Fatalf("authorization = %q, want the provider key", got)
	}

	resp2, err := f.post(t, "/v1/chat/completions", `{"model":"plain/m","messages":[]}`)
	if err != nil {
		t.Fatalf("second post: %v", err)
	}
	resp2.Body.Close()
	if got := u.gotHeader("X-Cmd-Zdr"); got != "" {
		t.Fatalf("plain provider received x-cmd-zdr = %q", got)
	}
}

// TestModelExtraHeaders covers static headers configured on a model: they reach
// the upstream, the provider's headers still go, and a shared name takes the
// model's value.
func TestModelExtraHeaders(t *testing.T) {
	f := newFixture(t)
	u := newUpstream(t, http.StatusOK, upstreamOK)
	sealed, err := f.p.cipher.Seal([]byte("sk-hdr"))
	if err != nil {
		t.Fatalf("Seal: %v", err)
	}
	p, err := f.db.CreateProvider(storage.Provider{Name: "Hdr", Slug: "hdr", BaseURL: u.URL,
		Kind: "openai", APIKeyEnc: sealed,
		ExtraHeaders: map[string]string{"x-cmd-zdr": "1", "x-tenant": "provider"}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "m", "hdr/m", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.SetModelExtraHeaders(m.ID, map[string]string{"x-model": "yes", "x-tenant": "model"}); err != nil {
		t.Fatalf("SetModelExtraHeaders: %v", err)
	}

	resp, err := f.post(t, "/v1/chat/completions", `{"model":"hdr/m","messages":[]}`)
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	for name, want := range map[string]string{
		"X-Model": "yes", "X-Cmd-Zdr": "1", "X-Tenant": "model",
	} {
		if got := u.gotHeader(name); got != want {
			t.Fatalf("%s = %q, want %q", name, got, want)
		}
	}
	if got := u.gotAuth; got != "Bearer sk-hdr" {
		t.Fatalf("authorization = %q, want the provider key", got)
	}
}

// TestRewriteBodyStripsCaseVariants makes sure a capitalised MODEL field
// cannot ride along to an upstream that matches fields case-insensitively.
func TestRewriteBodyStripsCaseVariants(t *testing.T) {
	body := []byte(`{"model":"alias","MODEL":"evil","Models":["evil"],"FALLBACKS":["evil"],"messages":[]}`)
	out, _, err := (&Proxy{}).rewriteBody(body, storage.Model{UpstreamID: "m"}, storage.Provider{Kind: "openai"}, false)
	if err != nil {
		t.Fatalf("rewriteBody: %v", err)
	}
	for _, banned := range []string{"evil", "MODEL", "Models", "FALLBACKS"} {
		if strings.Contains(string(out), banned) {
			t.Fatalf("rewritten body kept %q: %s", banned, out)
		}
	}
	if !strings.Contains(string(out), `"model":"m"`) {
		t.Fatalf("alias not swapped for the upstream id: %s", out)
	}
}
