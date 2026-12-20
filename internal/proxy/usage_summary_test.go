package proxy

import (
	"encoding/json/v2"
	"math"
	"net/http"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

type usageBody struct {
	Date     string  `json:"date"`
	Requests int     `json:"requests"`
	Cost     float64 `json:"cost"`
	Tokens   struct {
		Input      int `json:"input"`
		Output     int `json:"output"`
		CacheRead  int `json:"cache_read"`
		CacheWrite int `json:"cache_write"`
	} `json:"tokens"`
}

func TestUsageSummaryEmpty(t *testing.T) {
	f := newFixture(t)
	resp, err := f.get(t, "/v1/usage", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body usageBody
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Date != time.Now().UTC().Format("2006-01-02") {
		t.Fatalf("date = %q, want today UTC", body.Date)
	}
	if body.Requests != 0 || body.Cost != 0 || body.Tokens.Input != 0 || body.Tokens.Output != 0 ||
		body.Tokens.CacheRead != 0 || body.Tokens.CacheWrite != 0 {
		t.Fatalf("empty usage = %+v, want all zero", body)
	}
}

func TestUsageSummarySumsOwnRequestsToday(t *testing.T) {
	f := newFixture(t)
	m := f.addModel(t, "openrouter/deepseek", true)
	now := time.Now().UTC()
	costA, costB := 0.25, 0.5
	reqs := []storage.Request{
		{TS: now, UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 100, TokensOut: 50, TokensCacheRead: 10, TokensCacheWrite: 7, Cost: &costA, Status: 200},
		{TS: now, UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 200, TokensOut: 25, Cost: &costB, Status: 200},
		// Yesterday: outside the one-day window.
		{TS: now.AddDate(0, 0, -1), UserID: 1, APIKeyID: 1, ModelID: m.ID, ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
			TokensIn: 777, Cost: &costA, Status: 200},
	}
	bob, err := f.db.CreateUser("bob", "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	// Another user's traffic must not show up under alice's key.
	reqs = append(reqs, storage.Request{TS: now, UserID: bob.ID, APIKeyID: 99, ModelID: m.ID, ProviderID: m.ProviderID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID, TokensIn: 9999, Cost: &costB, Status: 200})
	for i, r := range reqs {
		if err := f.db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
	}

	resp, err := f.get(t, "/v1/usage", f.key)
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	var body usageBody
	if err := json.UnmarshalRead(resp.Body, &body); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if body.Requests != 2 {
		t.Fatalf("requests = %d, want 2", body.Requests)
	}
	if math.Abs(body.Cost-0.75) > 1e-9 {
		t.Fatalf("cost = %v, want 0.75", body.Cost)
	}
	if body.Tokens.Input != 283 || body.Tokens.Output != 75 || body.Tokens.CacheRead != 10 || body.Tokens.CacheWrite != 7 {
		t.Fatalf("tokens = %+v, want input 283 output 75 cache_read 10 cache_write 7", body.Tokens)
	}

	unauth, err := f.get(t, "/v1/usage", "")
	if err != nil {
		t.Fatalf("get unauth: %v", err)
	}
	defer unauth.Body.Close()
	if unauth.StatusCode != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", unauth.StatusCode)
	}
}
