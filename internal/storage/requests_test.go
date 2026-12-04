package storage

import (
	"sync"
	"testing"
	"time"
)

func mustModel(t *testing.T, db *DB) Model {
	t.Helper()
	p := mustProvider(t, db)
	m, err := db.CreateModel(p.ID, "deepseek/deepseek-chat", "openrouter/deepseek", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	return m
}

func TestInsertAndList(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	other := mustUser(t, db, "bob")
	key, _, err := db.CreateAPIKey(u.ID, "k")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	m := mustModel(t, db)

	withCost := 0.25
	want := Request{
		TS: time.Now().UTC().Truncate(time.Millisecond), UserID: u.ID, APIKeyID: key.ID, ModelID: m.ID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID, TokensIn: 100, TokensOut: 50, TokensCacheRead: 10,
		Cost: &withCost, LatencyMS: 1234, Status: 200,
	}
	if err := db.InsertRequest(want); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	if err := db.InsertRequest(Request{TS: time.Now().UTC(), UserID: other.ID, APIKeyID: 99, ModelID: m.ID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 500, Error: "boom"}); err != nil {
		t.Fatalf("InsertRequest other: %v", err)
	}

	got, err := db.ListRequests(u.ID, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListRequests(user) len = %d, want 1 (must exclude other users)", len(got))
	}
	r := got[0]
	if r.ID == 0 || !r.TS.Equal(want.TS) || r.TokensIn != 100 || r.TokensOut != 50 ||
		r.TokensCacheRead != 10 || r.LatencyMS != 1234 || r.Status != 200 {
		t.Fatalf("round-trip mismatch: %+v", r)
	}
	if r.Cost == nil || *r.Cost != withCost {
		t.Fatalf("Cost = %v, want %v", r.Cost, withCost)
	}

	all, err := db.ListRequests(0, 10)
	if err != nil || len(all) != 2 {
		t.Fatalf("ListRequests(0) = %v, %v; want 2", all, err)
	}
	if all[0].ID < all[1].ID {
		t.Fatal("ListRequests is not newest first")
	}
	if all[0].Cost != nil {
		t.Fatalf("NULL cost round-tripped as %v, want nil", *all[0].Cost)
	}
	if all[0].Error != "boom" {
		t.Fatalf("Error = %q, want boom", all[0].Error)
	}
}

func TestDailyUsage(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)
	now := time.Now().UTC()
	yesterday := now.AddDate(0, 0, -1)

	cost := 0.5
	rows := []Request{
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 5, Cost: &cost, Status: 200},
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 20, TokensOut: 2, Status: 200},
		{TS: yesterday, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 5, TokensOut: 7, Cost: &cost, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	days, err := db.DailyUsage(u.ID, 3)
	if err != nil {
		t.Fatalf("DailyUsage: %v", err)
	}
	if len(days) != 3 {
		t.Fatalf("DailyUsage len = %d, want 3 (zero-filled)", len(days))
	}

	today := days[2]
	if today.Day != now.Format("2006-01-02") {
		t.Fatalf("last day = %q, want today %q", today.Day, now.Format("2006-01-02"))
	}
	if today.Requests != 2 || today.TokensIn != 30 || today.TokensOut != 3 || today.TokensCacheRead != 5 {
		t.Fatalf("today = %+v, want 2 requests / 30 in / 3 out / 5 cache read", today)
	}
	if today.Cost != 0.5 {
		t.Fatalf("today.Cost = %v, want 0.5 (NULL costs skipped)", today.Cost)
	}

	prev := days[1]
	if prev.Day != yesterday.Format("2006-01-02") || prev.Requests != 1 || prev.TokensIn != 5 {
		t.Fatalf("yesterday = %+v", prev)
	}
	if days[0].Requests != 0 {
		t.Fatalf("oldest day should be empty, got %+v", days[0])
	}
}

func TestConcurrentInserts(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)

	const workers, perWorker = 8, 25
	var wg sync.WaitGroup
	errs := make([]error, workers)
	for i := range workers {
		wg.Go(func() {
			for range perWorker {
				errs[i] = db.InsertRequest(Request{
					TS: time.Now().UTC(), UserID: u.ID, ModelID: m.ID,
					Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200,
				})
				if errs[i] != nil {
					return
				}
			}
		})
	}
	wg.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("worker %d: %v", i, err)
		}
	}

	got, err := db.ListRequests(0, workers*perWorker+10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != workers*perWorker {
		t.Fatalf("rows = %d, want %d", len(got), workers*perWorker)
	}
}

func mustUser(t *testing.T, db *DB, name string) User {
	t.Helper()
	u, err := db.CreateUser(name, "hash", "user")
	if err != nil {
		t.Fatalf("CreateUser %s: %v", name, err)
	}
	return u
}

// TestModelUsage covers the per-model summary: one row per alias over the
// window, split by user scope, ordered by size so the biggest spender is first.
func TestModelUsage(t *testing.T) {
	db := newTestDB(t)
	alice := mustUser(t, db, "alice")
	bob := mustUser(t, db, "bob")
	provider, err := db.CreateProvider(Provider{Name: "Up", Slug: "up", BaseURL: "http://x",
		Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	cheap, err := db.CreateModel(provider.ID, "cheap", "up/cheap", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	dear, err := db.CreateModel(provider.ID, "dear", "up/dear", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	now := time.Now().UTC()
	rows := []Request{
		{TS: now, UserID: alice.ID, ModelID: cheap.ID, Alias: cheap.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 2, Status: 200},
		{TS: now, UserID: alice.ID, ModelID: cheap.ID, Alias: cheap.Alias, TokensIn: 5, TokensOut: 1, Status: 200},
		{TS: now, UserID: bob.ID, ModelID: dear.ID, Alias: dear.Alias, TokensIn: 100, TokensOut: 50, Status: 200},
		// Outside the window: must not count.
		{TS: now.AddDate(0, 0, -30), UserID: alice.ID, ModelID: dear.ID, Alias: dear.Alias, TokensIn: 9999, TokensOut: 9999, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	all, err := db.ModelUsage(0, 14)
	if err != nil {
		t.Fatalf("ModelUsage: %v", err)
	}
	if len(all) != 2 {
		t.Fatalf("all users: %d rows, want 2: %+v", len(all), all)
	}
	if all[0].Alias != dear.Alias || all[0].TokensIn != 100 || all[0].TokensOut != 50 {
		t.Fatalf("biggest model first = %+v, want %s 100/50", all[0], dear.Alias)
	}
	if all[1].Alias != cheap.Alias || all[1].Requests != 2 ||
		all[1].TokensIn != 15 || all[1].TokensOut != 2 || all[1].TokensCacheRead != 2 {
		t.Fatalf("cheap model summed wrong: %+v", all[1])
	}

	mine, err := db.ModelUsage(alice.ID, 14)
	if err != nil {
		t.Fatalf("ModelUsage(alice): %v", err)
	}
	if len(mine) != 1 || mine[0].Alias != cheap.Alias {
		t.Fatalf("alice's rows = %+v, want only %s", mine, cheap.Alias)
	}
}

// TestUsageForProvider covers the provider dashboards: one provider's models
// are counted, another provider's rows stay out.
func TestUsageForProvider(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	first, err := db.CreateProvider(Provider{Name: "First", Slug: "first", BaseURL: "http://x",
		Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	second, err := db.CreateProvider(Provider{Name: "Second", Slug: "second", BaseURL: "http://y",
		Kind: "openai", APIKeyEnc: []byte{1}})
	if err != nil {
		t.Fatalf("CreateProvider: %v", err)
	}
	mine, err := db.CreateModel(first.ID, "mine", "first/mine", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}
	theirs, err := db.CreateModel(second.ID, "theirs", "second/theirs", nil)
	if err != nil {
		t.Fatalf("CreateModel: %v", err)
	}

	now := time.Now().UTC()
	cost := 0.5
	rows := []Request{
		{TS: now, UserID: u.ID, ModelID: mine.ID, Alias: mine.Alias, TokensIn: 10, TokensOut: 1, Cost: &cost, Status: 200},
		{TS: now, UserID: u.ID, ModelID: theirs.ID, Alias: theirs.Alias, TokensIn: 100, TokensOut: 50, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	days, err := db.DailyUsageForProvider(first.ID, 3)
	if err != nil {
		t.Fatalf("DailyUsageForProvider: %v", err)
	}
	today := days[len(days)-1]
	if today.Requests != 1 || today.TokensIn != 10 || today.TokensOut != 1 || today.Cost != 0.5 {
		t.Fatalf("today = %+v, want only the first provider's request", today)
	}

	byModel, err := db.ModelUsageForProvider(first.ID, 14)
	if err != nil {
		t.Fatalf("ModelUsageForProvider: %v", err)
	}
	if len(byModel) != 1 || byModel[0].Alias != mine.Alias || byModel[0].TokensIn != 10 {
		t.Fatalf("byModel = %+v, want only %s", byModel, mine.Alias)
	}

	none, err := db.ModelUsageForProvider(9999, 14)
	if err != nil {
		t.Fatalf("ModelUsageForProvider empty: %v", err)
	}
	if len(none) != 0 {
		t.Fatalf("unknown provider rows = %+v, want none", none)
	}
}
