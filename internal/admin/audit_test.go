package admin

import (
	"strings"
	"testing"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// seedRequests inserts audit rows for a user.
func (f *fixture) seedRequests(t *testing.T, user storage.User, m storage.Model, n int, cost *float64) {
	t.Helper()
	for i := range n {
		if err := f.db.InsertRequest(storage.Request{
			TS:              time.Now().UTC().Add(-time.Duration(i) * time.Minute),
			UserID:          user.ID,
			APIKeyID:        1,
			ModelID:         m.ID,
			Alias:           m.Alias,
			UpstreamModel:   m.UpstreamID,
			TokensIn:        10,
			TokensOut:       5,
			TokensCacheRead: 2,
			Cost:            cost,
			LatencyMS:       100,
			Status:          200,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}
}

func TestAuditScopesRowsByUser(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	bob := f.addUser(t, "bob", "pw", "user")

	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	cost := 0.001
	f.seedRequests(t, admin, m, 2, &cost)
	f.seedRequests(t, bob, m, 3, nil)

	// bob sees only his own rows.
	bobSession := f.login(t, "bob", "pw")
	bobPage := f.body(t, f.get(t, "/audit", bobSession))
	if got := strings.Count(bobPage, "up/model-a"); got != 3 {
		t.Fatalf("bob's audit rows = %d, want 3", got)
	}
	if !strings.Contains(bobPage, "bob") {
		t.Fatalf("bob's audit page lacks the user column: %s", bobPage)
	}

	adminSession := f.login(t, "admin", "pw")
	adminPage := f.body(t, f.get(t, "/audit", adminSession))
	if got := strings.Count(adminPage, "up/model-a"); got != 5 {
		t.Fatalf("admin audit rows = %d, want 5 (all users)", got)
	}
	if !strings.Contains(adminPage, "bob") {
		t.Fatalf("admin audit page lacks other users: %s", adminPage)
	}
}

func TestAuditCostColumnBlankWhenUnknown(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, _ := f.db.UserByUsername("admin")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, m, 1, nil)

	page := f.body(t, f.get(t, "/audit", f.login(t, "admin", "pw")))
	if strings.Contains(page, "$") {
		t.Fatalf("audit page shows a cost for a row with unknown pricing: %s", page)
	}
}

func TestDashboardRendersCharts(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, _ := f.db.UserByUsername("admin")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, m, 2, nil)

	session := f.login(t, "admin", "pw")
	page := f.body(t, f.get(t, "/", session))
	if !strings.Contains(page, "<svg") {
		t.Fatalf("dashboard has no chart: %s", page)
	}
	// Tokens per day: 2 requests * 10 in = 20.
	if !strings.Contains(page, "20") {
		t.Fatalf("dashboard lacks token totals: %s", page)
	}
}

// TestDashboardAbbreviatesThousands keeps long token totals readable.
func TestDashboardAbbreviatesThousands(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, _ := f.db.UserByUsername("admin")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	// seedRequests writes 15 tokens each, so 67 requests make 1005.
	f.seedRequests(t, admin, m, 67, nil)

	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw")))
	if !strings.Contains(page, "<strong>1K</strong>") {
		t.Fatalf("dashboard token total is not abbreviated: %s", page)
	}
}

// TestAuditGroupsThousands covers the usage table's token columns.
func TestAuditGroupsThousands(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, _ := f.db.UserByUsername("admin")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	if err := f.db.InsertRequest(storage.Request{
		TS: time.Now().UTC(), UserID: admin.ID, APIKeyID: 1, ModelID: m.ID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID,
		TokensIn: 1234567, TokensOut: 8901, TokensCacheRead: 234, LatencyMS: 12345, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}

	page := f.body(t, f.get(t, "/audit", f.login(t, "admin", "pw")))
	// Fresh input, then the cache reads inside the prompt total, then output.
	if !strings.Contains(page, "1,234,333 / 234 / 8,901") {
		t.Fatalf("audit token columns are not grouped: %s", page)
	}
	if !strings.Contains(page, "12,345") {
		t.Fatalf("audit latency is not grouped: %s", page)
	}
}

func TestAbbr(t *testing.T) {
	for n, want := range map[any]string{0: "0", 7: "7", 999: "999", 1000: "1K",
		1005: "1K", 1234: "1.2K", 6300000000: "6.3B", 6300000000.0: "6.3B",
		int64(9876543210): "9.9B", -1234: "-1.2K", 0.0042: "0.0042"} {
		if got := abbr(n); got != want {
			t.Errorf("abbr(%v) = %q, want %q", n, got, want)
		}
	}
}

func TestComma(t *testing.T) {
	for n, want := range map[any]string{0: "0", 7: "7", 999: "999", 1000: "1,000",
		1234567: "1,234,567", -1234: "-1,234", int64(9876543210): "9,876,543,210"} {
		if got := comma(n); got != want {
			t.Errorf("comma(%v) = %q, want %q", n, got, want)
		}
	}
}

func TestDashboardEmptyState(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")

	// With no traffic the dashboard explains what to do instead of drawing
	// three flat charts.
	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw")))
	if !strings.Contains(page, "No traffic yet") {
		t.Fatalf("dashboard with no traffic lacks guidance: %s", page)
	}
	if strings.Contains(page, "<svg") {
		t.Fatalf("dashboard with no traffic still draws empty charts: %s", page)
	}
}

// TestDashboardShowsPerModelTokens covers the per-model summary: one row per
// alias with its token split for the window, biggest first.
func TestDashboardShowsPerModelTokens(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw")
	admin, _ := f.db.UserByUsername("admin")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	big, err := f.db.CreateModel(p.ID, "big", "up/big", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	small, err := f.db.CreateModel(p.ID, "small", "up/small", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, big, 3, nil)   // 3 * 10 in, 3 * 5 out, 3 * 2 cache
	f.seedRequests(t, admin, small, 1, nil) // 1 * 10/5/2

	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw")))
	for _, want := range []string{"up/big", "up/small", "Tokens by model"} {
		if !strings.Contains(page, want) {
			t.Fatalf("dashboard lacks %q: %s", want, page)
		}
	}
	// The biggest model's row splits its prompt total: 30 in with 6 of it
	// cached, so 24 fresh, then 6 cache, then 15 out.
	if !strings.Contains(page, "24 / 6 / 15") {
		t.Fatalf("per-model row lacks up/big's totals: %s", page)
	}
	// Biggest first.
	if strings.Index(page, "up/big") > strings.Index(page, "up/small") {
		t.Fatal("models not ordered by size")
	}
}
