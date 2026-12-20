package admin

import (
	"net/http"
	"net/url"
	"regexp"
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
			ProviderID:      m.ProviderID,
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
	f.bootstrapAdmin(t, "pw-long-enough")
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	bob := f.addUser(t, "bob", "pw-long-enough", "user")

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
	bobSession := f.login(t, "bob", "pw-long-enough")
	bobPage := f.body(t, f.get(t, "/audit", bobSession))
	if got := strings.Count(bobPage, "<td><code>up/model-a</code></td>"); got != 3 {
		t.Fatalf("bob's audit rows = %d, want 3", got)
	}
	if !strings.Contains(bobPage, "bob") {
		t.Fatalf("bob's audit page lacks the user column: %s", bobPage)
	}

	adminSession := f.login(t, "admin", "pw-long-enough")
	adminPage := f.body(t, f.get(t, "/audit", adminSession))
	if got := strings.Count(adminPage, "<td><code>up/model-a</code></td>"); got != 5 {
		t.Fatalf("admin audit rows = %d, want 5 (all users)", got)
	}
	if !strings.Contains(adminPage, "bob") {
		t.Fatalf("admin audit page lacks other users: %s", adminPage)
	}
}

func TestAuditCostColumnBlankWhenUnknown(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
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

	page := f.body(t, f.get(t, "/audit", f.login(t, "admin", "pw-long-enough")))
	if strings.Contains(page, "$") {
		t.Fatalf("audit page shows a cost for a row with unknown pricing: %s", page)
	}
}

func TestDashboardRendersCharts(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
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

	session := f.login(t, "admin", "pw-long-enough")
	page := f.body(t, f.get(t, "/", session))
	if !strings.Contains(page, "<svg") {
		t.Fatalf("dashboard has no chart: %s", page)
	}
	if !strings.Contains(page, "Last 30 days") {
		t.Fatalf("dashboard does not default to 30 days: %s", page)
	}
	// Tokens per day: 2 requests * 10 in = 20.
	if !strings.Contains(page, "20") {
		t.Fatalf("dashboard lacks token totals: %s", page)
	}
	// Cache rate: 2 * 2 cached of 2 * 10 in. The headline is that average.
	for _, want := range []string{"Cache rate per day", ">average<", ">20.0%<"} {
		if !strings.Contains(page, want) {
			t.Fatalf("dashboard lacks %q: %s", want, page)
		}
	}
	// All four graphs live in the two-per-row grid. Without this the CSS could
	// go dead while the stylesheet test stayed green.
	assertChartGrid(t, page)
}

// assertChartGrid pins the layout's markup contract: the four graphs are in the
// .charts grid, so the two-per-row CSS has something to lay out.
func assertChartGrid(t *testing.T, page string) {
	t.Helper()
	if !strings.Contains(page, `<div class="charts">`) {
		t.Fatalf("page has no .charts grid: %s", page)
	}
	if got := strings.Count(page, `class="card chart"`); got != 4 {
		t.Fatalf("charts on the page = %d, want 4: %s", got, page)
	}
}

func TestStatsFilterRanges(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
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
	// One old row: outside every windowed range, inside forever.
	if err := f.db.InsertRequest(storage.Request{
		TS: time.Now().UTC().AddDate(0, 0, -90), UserID: admin.ID, APIKeyID: 1,
		ModelID: m.ID, Alias: m.Alias, UpstreamModel: m.UpstreamID,
		TokensIn: 10, TokensOut: 5, TokensCacheRead: 2, LatencyMS: 100, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	session := f.login(t, "admin", "pw-long-enough")

	page := f.body(t, f.get(t, "/stats?range=14h", session))
	if !strings.Contains(page, "Last 14 hours") {
		t.Fatalf("stats lacks the 14-hour window: %s", page)
	}
	for _, want := range []string{"Requests per hour", "Tokens per hour", "Cache rate per hour"} {
		if !strings.Contains(page, want) {
			t.Fatalf("stats lacks %q: %s", want, page)
		}
	}
	assertChartGrid(t, page)

	// 30 days graphs daily buckets and excludes the 90-day-old row:
	// 2 recent rows * 15 tokens = 30.
	page = f.body(t, f.get(t, "/stats?range=30d", session))
	if !strings.Contains(page, "Last 30 days") || !strings.Contains(page, "Requests per day") {
		t.Fatalf("stats lacks the 30-day window: %s", page)
	}
	if !strings.Contains(page, "<strong>30</strong>") {
		t.Fatalf("30-day stats include the old row: %s", page)
	}
	assertChartGrid(t, page)

	// Forever shows totals only: all 3 rows * 15 tokens = 45, and no graphs.
	page = f.body(t, f.get(t, "/stats?range=forever", session))
	if !strings.Contains(page, "All time") {
		t.Fatalf("stats lacks the all-time window: %s", page)
	}
	if !strings.Contains(page, "<strong>3</strong>") || !strings.Contains(page, "<strong>45</strong>") {
		t.Fatalf("forever totals exclude the old row: %s", page)
	}
	if strings.Contains(page, "<svg") || strings.Contains(page, `class="card chart"`) {
		t.Fatalf("forever stats draw graphs: %s", page)
	}

	// A missing or hand-edited range falls back to 14 days, not forever.
	page = f.body(t, f.get(t, "/stats?range=60d", session))
	if !strings.Contains(page, "Last 14 days") || !strings.Contains(page, "Requests per day") {
		t.Fatalf("stats does not fall back to 14 days: %s", page)
	}
}

// TestStatsScopesRowsByUser keeps a user's stats off other users' traffic.
func TestStatsScopesRowsByUser(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	admin, _ := f.db.UserByUsername("admin")
	f.addUser(t, "bob", "pw-long-enough", "user")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, m, 2, nil)

	// seedRequests writes 15 tokens a row, so bob's page must show no traffic.
	bobPage := f.body(t, f.get(t, "/stats", f.login(t, "bob", "pw-long-enough")))
	if !strings.Contains(bobPage, "No traffic in this window") {
		t.Fatalf("bob's stats show the admin's traffic: %s", bobPage)
	}
	adminPage := f.body(t, f.get(t, "/stats", f.login(t, "admin", "pw-long-enough")))
	if !strings.Contains(adminPage, "<strong>30</strong>") {
		t.Fatalf("admin stats lack the combined token total: %s", adminPage)
	}
}

// TestDashboardAbbreviatesThousands keeps long token totals readable.
func TestDashboardAbbreviatesThousands(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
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

	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw-long-enough")))
	if !strings.Contains(page, "<strong>1K</strong>") {
		t.Fatalf("dashboard token total is not abbreviated: %s", page)
	}
}

// TestAuditGroupsThousands covers the usage table's token columns.
func TestAuditGroupsThousands(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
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
		TokensIn: 1234567, TokensOut: 8901, TokensCacheRead: 234, TokensCacheWrite: 34, LatencyMS: 12345, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}

	page := f.body(t, f.get(t, "/audit", f.login(t, "admin", "pw-long-enough")))
	// Fresh input, then cache reads and writes inside the prompt total, then output.
	if !strings.Contains(page, "1,234,299 / 234 / 34 / 8,901") {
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
	f.bootstrapAdmin(t, "pw-long-enough")

	// With no traffic the dashboard explains what to do instead of drawing
	// three flat charts.
	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw-long-enough")))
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
	f.bootstrapAdmin(t, "pw-long-enough")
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

	page := f.body(t, f.get(t, "/", f.login(t, "admin", "pw-long-enough")))
	for _, want := range []string{"up/big", "up/small", "Tokens by model"} {
		if !strings.Contains(page, want) {
			t.Fatalf("dashboard lacks %q: %s", want, page)
		}
	}
	// The biggest model's row splits its prompt total: 30 in with 6 of it
	// cached, so 24 fresh, then 6 cache read, no cache write, then 15 out.
	if !strings.Contains(page, "24 / 6 / 0 / 15") {
		t.Fatalf("per-model row lacks up/big's totals: %s", page)
	}
	// Biggest first.
	if strings.Index(page, "up/big") > strings.Index(page, "up/small") {
		t.Fatal("models not ordered by size")
	}
}

// auditSetup builds an admin session, a second user and two exposed aliases,
// the shape every filter and paging test below needs.
type auditSetup struct {
	f       *fixture
	session *http.Cookie
	admin   storage.User
	bob     storage.User
	a, b    storage.Model
}

func newAuditSetup(t *testing.T) *auditSetup {
	t.Helper()
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	admin, err := f.db.UserByUsername("admin")
	if err != nil {
		t.Fatalf("UserByUsername: %v", err)
	}
	bob := f.addUser(t, "bob", "pw-long-enough", "user")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	a, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	b, err := f.db.CreateModel(p.ID, "model-b", "up/model-b", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	return &auditSetup{f: f, session: f.login(t, "admin", "pw-long-enough"), admin: admin, bob: bob, a: a, b: b}
}

// seed inserts n rows for user on model, newest minute first, returning the
// timestamps in insert order (index 0 is the newest).
func (s *auditSetup) seed(t *testing.T, user storage.User, m storage.Model, n int) []time.Time {
	t.Helper()
	base := time.Now().UTC().Truncate(time.Second)
	stamps := make([]time.Time, 0, n)
	for i := range n {
		ts := base.Add(-time.Duration(i) * time.Minute)
		if err := s.f.db.InsertRequest(storage.Request{
			TS: ts, UserID: user.ID, APIKeyID: 1, ModelID: m.ID,
			Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
		stamps = append(stamps, ts)
	}
	return stamps
}

func TestAuditFiltersByModel(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.admin, s.a, 2)
	s.seed(t, s.admin, s.b, 3)

	page := s.f.body(t, s.f.get(t, "/audit?model=up/model-a", s.session))
	if got := strings.Count(page, "<td><code>up/model-a</code></td>"); got != 2 {
		t.Fatalf("alias-a rows = %d, want 2: %s", got, page)
	}
	if strings.Contains(page, "<td><code>up/model-b</code></td>") {
		t.Fatal("model filter still shows alias-b rows")
	}
	if !strings.Contains(page, `<option value="up/model-a" selected>`) {
		t.Fatal("model dropdown does not keep the chosen alias selected")
	}
}

func TestAuditCombinesUserAndModelFilters(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.bob, s.a, 2)
	s.seed(t, s.bob, s.b, 1)
	s.seed(t, s.admin, s.b, 2)

	page := s.f.body(t, s.f.get(t, "/audit?user="+itoa(s.bob.ID)+"&model=up/model-b", s.session))
	if got := strings.Count(page, "<td><code>up/model-b</code></td>"); got != 1 {
		t.Fatalf("bob's alias-b rows = %d, want 1: %s", got, page)
	}
	if strings.Contains(page, "<td><code>up/model-a</code></td>") {
		t.Fatal("combined filter still shows alias-a rows")
	}
	if got := strings.Count(page, "<td>bob</td>"); got != 1 {
		t.Fatalf("bob's rows = %d, want 1 (admin's alias-b rows must be excluded)", got)
	}
}

// auditLink pulls the href of the link whose text is label.
func auditLink(t *testing.T, page, label string) string {
	t.Helper()
	re := regexp.MustCompile(`<a class="btn" href="([^"]*)">` + label + `</a>`)
	m := re.FindStringSubmatch(page)
	if len(m) != 2 {
		return ""
	}
	return strings.ReplaceAll(m[1], "&amp;", "&")
}

func TestAuditPagesWithKeyset(t *testing.T) {
	s := newAuditSetup(t)
	stamps := s.seed(t, s.admin, s.a, 55)

	page := s.f.body(t, s.f.get(t, "/audit", s.session))
	if got := strings.Count(page, "<tr>"); got != 51 { // 50 rows + the header row
		t.Fatalf("page 1 rows = %d, want 50 data rows", got-1)
	}
	if auditLink(t, page, "Newer") != "" {
		t.Fatal("page 1 offers a Newer link")
	}
	older := auditLink(t, page, "Older")
	if older == "" {
		t.Fatal("page 1 has no Older link")
	}

	page2 := s.f.body(t, s.f.get(t, older, s.session))
	if got := strings.Count(page2, "<tr>"); got != 6 { // 5 rows + header
		t.Fatalf("page 2 rows = %d, want 5 data rows", got-1)
	}
	if auditLink(t, page2, "Newer") == "" {
		t.Fatal("page 2 has no Newer link")
	}
	if auditLink(t, page2, "Older") != "" {
		t.Fatal("page 2 offers an Older link past the last row")
	}
	if !strings.Contains(page2, stamps[54].Format("2006-01-02 15:04:05")) {
		t.Fatalf("page 2 lacks the oldest row: %s", page2)
	}

	// Newer walks back to the page just above, not to the top of the log.
	back := s.f.body(t, s.f.get(t, auditLink(t, page2, "Newer"), s.session))
	if got := strings.Count(back, "<tr>"); got != 51 {
		t.Fatalf("page back = %d rows, want page 1's 50", got-1)
	}
	if !strings.Contains(back, stamps[0].Format("2006-01-02 15:04:05")) {
		t.Fatal("the Newer link did not land on page 1")
	}

	// A request landing above page 1 must not shift page 2.
	if err := s.f.db.InsertRequest(storage.Request{
		TS: time.Now().UTC().Add(time.Minute), UserID: s.admin.ID, APIKeyID: 1,
		ModelID: s.a.ID, Alias: s.a.Alias, UpstreamModel: s.a.UpstreamID, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	again := s.f.body(t, s.f.get(t, older, s.session))
	if got := strings.Count(again, "<tr>"); got != 6 {
		t.Fatalf("page 2 after a new arrival = %d rows, want 5", got-1)
	}
	if !strings.Contains(again, stamps[54].Format("2006-01-02 15:04:05")) {
		t.Fatal("a new arrival shifted page 2")
	}
}

func TestAuditIgnoresBadCursor(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.admin, s.a, 3)

	page := s.f.body(t, s.f.get(t, "/audit?before=junk", s.session))
	if got := strings.Count(page, "<tr>"); got != 4 {
		t.Fatalf("bad cursor rows = %d, want page 1's 3", got-1)
	}
}

func TestAuditUserCannotEscapeScope(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.admin, s.a, 2)
	s.seed(t, s.bob, s.b, 1)

	bobSession := s.f.login(t, "bob", "pw-long-enough")
	page := s.f.body(t, s.f.get(t, "/audit?user="+itoa(s.admin.ID), bobSession))
	if got := strings.Count(page, "<td>bob</td>"); got != 1 {
		t.Fatalf("bob's rows = %d, want only his own", got)
	}
	if strings.Contains(page, "<td><code>up/model-a</code></td>") {
		t.Fatal("bob's audit shows the admin's rows")
	}
}

// TestAuditTimestampShowsSeconds covers the When column: requests seconds
// apart must render distinct timestamps.
func TestAuditTimestampShowsSeconds(t *testing.T) {
	s := newAuditSetup(t)
	base := time.Date(2026, 12, 4, 10, 30, 5, 0, time.UTC)
	for _, ts := range []time.Time{base, base.Add(40 * time.Second)} {
		if err := s.f.db.InsertRequest(storage.Request{
			TS: ts, UserID: s.admin.ID, APIKeyID: 1, ModelID: s.a.ID,
			Alias: s.a.Alias, UpstreamModel: s.a.UpstreamID, Status: 200,
		}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	page := s.f.body(t, s.f.get(t, "/audit", s.session))
	for _, want := range []string{"2026-12-04 10:30:05", "2026-12-04 10:30:45"} {
		if !strings.Contains(page, want) {
			t.Fatalf("audit page lacks timestamp %q", want)
		}
	}
}

// TestAuditPagingKeepsFilters keeps the Older link carrying the filter, so
// paging never silently widens the view.
func TestAuditPagingKeepsFilters(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.admin, s.a, 51)
	s.seed(t, s.admin, s.b, 1)

	page := s.f.body(t, s.f.get(t, "/audit?model=up/model-a", s.session))
	older := auditLink(t, page, "Older")
	if older == "" {
		t.Fatal("filtered page 1 has no Older link")
	}
	if !strings.Contains(older, "model=up%2Fmodel-a") {
		t.Fatalf("Older link drops the model filter: %s", older)
	}
	page2 := s.f.body(t, s.f.get(t, older, s.session))
	if got := strings.Count(page2, "<tr>"); got != 2 {
		t.Fatalf("filtered page 2 rows = %d, want 1", got-1)
	}
	if strings.Contains(page2, "<td><code>up/model-b</code></td>") {
		t.Fatal("paging past the filter showed another alias")
	}
}

// TestAuditModelFilterFollowsGrant keeps a regular user's dropdown to the
// aliases they may actually use.
func TestAuditModelFilterFollowsGrant(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.bob, s.b, 1)
	if err := s.f.db.SetUserAllowedModels(s.bob.ID, []string{"up/model-a"}); err != nil {
		t.Fatalf("SetUserAllowedModels: %v", err)
	}

	bobSession := s.f.login(t, "bob", "pw-long-enough")
	page := s.f.body(t, s.f.get(t, "/audit", bobSession))
	if !strings.Contains(page, `<option value="up/model-a"`) {
		t.Fatalf("bob's dropdown lacks his granted alias: %s", page)
	}
	if strings.Contains(page, `<option value="up/model-b"`) {
		t.Fatal("bob's dropdown offers an alias outside his grant")
	}
	// History stays visible: the grant governs the dropdown and new calls, not
	// traffic that already happened while the alias was allowed.
	if !strings.Contains(page, "<td><code>up/model-b</code></td>") {
		t.Fatal("bob's own past traffic was hidden by a later grant")
	}
}

// TestAuditUserFilterMustParse keeps a hand-edited user filter from widening an
// admin's view to every user.
func TestAuditUserFilterMustParse(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.admin, s.a, 2)

	page := s.f.body(t, s.f.get(t, "/audit?user=abc", s.session))
	if strings.Contains(page, "<td><code>up/model-a</code></td>") {
		t.Fatal("an unparseable user filter still showed rows")
	}
}

// TestAuditNewerAtOldestRow covers the sentinel the Newer branch relies on:
// asking for newer than the oldest row falls back to page 1 rather than
// rendering an empty page or looping.
func TestAuditNewerAtOldestRow(t *testing.T) {
	s := newAuditSetup(t)
	stamps := s.seed(t, s.admin, s.a, 3)
	oldest := stamps[2]

	page := s.f.body(t, s.f.get(t, "/audit?after="+url.QueryEscape(oldest.Format(time.RFC3339Nano)+",1"), s.session))
	if got := strings.Count(page, "<tr>"); got != 4 {
		t.Fatalf("rows = %d, want page 1's 3", got-1)
	}
	if auditLink(t, page, "Newer") != "" {
		t.Fatal("page 1 offers a Newer link")
	}
}

// TestAuditCursorNamingAMissingRow covers a cursor whose row was purged: the
// comparison is by value, so the following page still renders.
func TestAuditCursorNamingAMissingRow(t *testing.T) {
	s := newAuditSetup(t)
	stamps := s.seed(t, s.admin, s.a, 3)
	between := stamps[1].Add(30 * time.Second) // no row has this timestamp

	page := s.f.body(t, s.f.get(t, "/audit?before="+url.QueryEscape(between.Format(time.RFC3339Nano)+",0"), s.session))
	if got := strings.Count(page, "<tr>"); got != 3 {
		t.Fatalf("rows = %d, want the 2 rows older than the missing cursor", got-1)
	}
	if !strings.Contains(page, stamps[2].Format("2006-01-02 15:04:05")) {
		t.Fatal("the page after a missing cursor skipped a row")
	}
}

// TestAuditFilterEscapes keeps an alias holding markup characters out of the
// HTML unescaped, in the table and in the paging links.
func TestAuditFilterEscapes(t *testing.T) {
	s := newAuditSetup(t)
	providers, err := s.f.db.ListProviders()
	if err != nil {
		t.Fatalf("ListProviders: %v", err)
	}
	odd, err := s.f.db.CreateModel(providers[0].ID, `evil"><script>x</script>`, `evil"><script>x</script>`, nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	s.seed(t, s.admin, odd, 1)

	page := s.f.body(t, s.f.get(t, "/audit?model="+url.QueryEscape(odd.Alias), s.session))
	if strings.Contains(page, "<script>x</script>") {
		t.Fatal("the alias was rendered as markup")
	}
	if !strings.Contains(page, "&lt;script&gt;") {
		t.Fatalf("the alias is not on the page at all: %s", page)
	}
}

// TestDisabledUserStaysInHistory covers the reason accounts are disabled
// instead of deleted: their traffic still names them in the audit log and
// still counts in the graphs.
func TestDisabledUserStaysInHistory(t *testing.T) {
	s := newAuditSetup(t)
	s.seed(t, s.bob, s.a, 1)
	if err := s.f.db.SetUserDisabled(s.bob.ID, true); err != nil {
		t.Fatalf("SetUserDisabled: %v", err)
	}

	audit := s.f.body(t, s.f.get(t, "/audit", s.session))
	// The user filter lists every username, so only the table cell proves the
	// request row survived.
	if !strings.Contains(audit, "<td>bob</td>") {
		t.Fatalf("audit page lost the disabled user's requests: %s", audit)
	}
	dashboard := s.f.body(t, s.f.get(t, "/", s.session))
	if !strings.Contains(dashboard, "<svg") {
		t.Fatalf("dashboard dropped the disabled user's traffic: %s", dashboard)
	}
}

// TestStatsAdminScopesToOneUser pins the admin picker: all users by default,
// one account when picked, and links that keep each other's selection.
func TestStatsAdminScopesToOneUser(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	admin, _ := f.db.UserByUsername("admin")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, m, 2, nil) // 30 tokens
	f.seedRequests(t, bob, m, 3, nil)   // 45 tokens
	session := f.login(t, "admin", "pw-long-enough")

	// Default: all users, 5 rows * 15 tokens = 75.
	page := f.body(t, f.get(t, "/stats", session))
	for _, want := range []string{"across all users", "<strong>75</strong>", `<select id="user" name="user">`, `>bob</option>`, `href="/stats?range=14h"`} {
		if !strings.Contains(page, want) {
			t.Fatalf("default admin stats lack %q: %s", want, page)
		}
	}

	// Picked bob: only bob's 45 tokens, named in the lede.
	page = f.body(t, f.get(t, "/stats?range=30d&user="+itoa(bob.ID), session))
	for _, want := range []string{"for bob", "<strong>45</strong>", `name="range" value="30d"`, `<option value="` + itoa(bob.ID) + `" selected>`} {
		if !strings.Contains(page, want) {
			t.Fatalf("bob-scoped stats lack %q: %s", want, page)
		}
	}
	if strings.Contains(page, "<strong>75</strong>") {
		t.Fatalf("bob-scoped stats include admin traffic: %s", page)
	}
	// Range links keep bob.
	for _, slug := range []string{"14h", "14d", "30d", "forever"} {
		want := `href="/stats?range=` + slug + `&amp;user=` + itoa(bob.ID) + `"`
		if !strings.Contains(page, want) {
			t.Fatalf("range %s link dropped the user filter (%q): %s", slug, want, page)
		}
	}
	// The hourly and forever windows honour the same user scope.
	for _, rng := range []string{"14h", "forever"} {
		page = f.body(t, f.get(t, "/stats?range="+rng+"&user="+itoa(bob.ID), session))
		if !strings.Contains(page, "<strong>45</strong>") || strings.Contains(page, "<strong>75</strong>") {
			t.Fatalf("range %s did not scope to bob: %s", rng, page)
		}
	}
}

// TestStatsUserFilterNeverWidens covers regular users, junk ids and unknown ids.
func TestStatsUserFilterNeverWidens(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	admin, _ := f.db.UserByUsername("admin")
	bob := f.addUser(t, "bob", "pw-long-enough", "user")
	p, err := f.db.CreateProvider(storage.Provider{Name: "Up", Slug: "up", BaseURL: "http://127.0.0.1:1", Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	m, err := f.db.CreateModel(p.ID, "model-a", "up/model-a", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	f.seedRequests(t, admin, m, 2, nil) // 30 tokens
	f.seedRequests(t, bob, m, 3, nil)   // 45 tokens

	// bob asking for the admin's numbers still sees only his own, and no picker.
	bobPage := f.body(t, f.get(t, "/stats?user="+itoa(admin.ID), f.login(t, "bob", "pw-long-enough")))
	if !strings.Contains(bobPage, "<strong>45</strong>") || strings.Contains(bobPage, "<strong>30</strong>") {
		t.Fatalf("bob widened his scope: %s", bobPage)
	}
	if strings.Contains(bobPage, `<select id="user"`) {
		t.Fatalf("regular user got the user picker: %s", bobPage)
	}

	adminSession := f.login(t, "admin", "pw-long-enough")
	for _, raw := range []string{"junk", "999999"} {
		page := f.body(t, f.get(t, "/stats?user="+raw, adminSession))
		if !strings.Contains(page, "No traffic in this window") || !strings.Contains(page, "for unknown user") {
			t.Fatalf("user=%s did not filter to nothing: %s", raw, page)
		}
		if !strings.Contains(page, "No traffic for unknown user") || !strings.Contains(page, "All users to see everyone") {
			t.Fatalf("user=%s empty state does not name the filter: %s", raw, page)
		}
		for _, total := range []string{"<strong>75</strong>", "<strong>30</strong>", "<strong>45</strong>"} {
			if strings.Contains(page, total) {
				t.Fatalf("user=%s leaked other users' totals: %s", raw, page)
			}
		}
	}
}

// TestStatsPickerEscapesUsername keeps markup out of the picker and the lede.
func TestStatsPickerEscapesUsername(t *testing.T) {
	f := newFixture(t)
	f.bootstrapAdmin(t, "pw-long-enough")
	evil := f.addUser(t, "evil<b>x", "pw-long-enough", "user")
	session := f.login(t, "admin", "pw-long-enough")

	page := f.body(t, f.get(t, "/stats?user="+itoa(evil.ID), session))
	if !strings.Contains(page, "evil&lt;b&gt;x") {
		t.Fatalf("username not escaped: %s", page)
	}
	if strings.Contains(page, "<b>x") {
		t.Fatalf("raw markup in stats page: %s", page)
	}
}
