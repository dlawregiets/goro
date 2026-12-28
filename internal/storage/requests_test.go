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
		ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID, TokensIn: 100, TokensOut: 50,
		TokensCacheRead: 10, TokensCacheWrite: 7,
		Cost: &withCost, LatencyMS: 1234, Status: 200,
	}
	if err := db.InsertRequest(want); err != nil {
		t.Fatalf("InsertRequest: %v", err)
	}
	if err := db.InsertRequest(Request{TS: time.Now().UTC(), UserID: other.ID, APIKeyID: 99, ModelID: m.ID,
		Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 500, Error: "boom"}); err != nil {
		t.Fatalf("InsertRequest other: %v", err)
	}

	got, err := db.ListRequests(u.ID, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("ListRequests(user) len = %d, want 1 (must exclude other users)", len(got))
	}
	r := got[0]
	if r.ID == 0 || !r.TS.Equal(want.TS) || r.TokensIn != 100 || r.TokensOut != 50 ||
		r.TokensCacheRead != 10 || r.TokensCacheWrite != 7 || r.LatencyMS != 1234 || r.Status != 200 {
		t.Fatalf("round-trip mismatch: %+v", r)
	}
	if r.ProviderID != m.ProviderID {
		t.Fatalf("ProviderID = %d, want %d", r.ProviderID, m.ProviderID)
	}
	if r.Cost == nil || *r.Cost != withCost {
		t.Fatalf("Cost = %v, want %v", r.Cost, withCost)
	}

	all, err := db.ListRequests(0, "", time.Time{}, 0, 10)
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
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 5, TokensCacheWrite: 2, Cost: &cost, Status: 200},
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
	if today.Bucket != now.Format("2006-01-02") {
		t.Fatalf("last day = %q, want today %q", today.Bucket, now.Format("2006-01-02"))
	}
	if today.Requests != 2 || today.TokensIn != 30 || today.TokensOut != 3 ||
		today.TokensCacheRead != 5 || today.TokensCacheWrite != 2 {
		t.Fatalf("today = %+v, want 2 requests / 30 in / 3 out / 5 cache read / 2 cache write", today)
	}
	if today.Cost != 0.5 {
		t.Fatalf("today.Cost = %v, want 0.5 (NULL costs skipped)", today.Cost)
	}

	prev := days[1]
	if prev.Bucket != yesterday.Format("2006-01-02") || prev.Requests != 1 || prev.TokensIn != 5 {
		t.Fatalf("yesterday = %+v", prev)
	}
	if days[0].Requests != 0 {
		t.Fatalf("oldest day should be empty, got %+v", days[0])
	}
}

func TestTodayUsage(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	other := mustUser(t, db, "bob")
	m := mustModel(t, db)
	now := time.Now().UTC()
	cost := 0.25

	rows := []Request{
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 2, TokensCacheWrite: 3, Cost: &cost, Status: 200},
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 20, TokensOut: 2, Cost: &cost, Status: 200},
		{TS: now.AddDate(0, 0, -1), UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 99, Status: 200},
		{TS: now.AddDate(0, 0, 1), UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 99, Status: 200},
		{TS: now, UserID: other.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 99, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	today, err := db.TodayUsage(u.ID)
	if err != nil {
		t.Fatalf("TodayUsage: %v", err)
	}
	if today.Bucket != now.Format("2006-01-02") {
		t.Fatalf("Bucket = %q, want today %q", today.Bucket, now.Format("2006-01-02"))
	}
	if today.Requests != 2 || today.TokensIn != 30 || today.TokensOut != 3 ||
		today.TokensCacheRead != 2 || today.TokensCacheWrite != 3 || today.Cost != 0.5 {
		t.Fatalf("today = %+v, want only alice's 2 requests from today", today)
	}

	empty, err := db.TodayUsage(other.ID + 100)
	if err != nil {
		t.Fatalf("TodayUsage empty: %v", err)
	}
	if empty.Bucket != now.Format("2006-01-02") || empty.Requests != 0 || empty.Cost != 0 {
		t.Fatalf("empty = %+v, want a zero bucket labelled today", empty)
	}
}

func TestHourlyUsage(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)
	now := time.Now().UTC()
	lastHour := now.Add(-time.Hour)

	rows := []Request{
		{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 10, TokensOut: 1, Status: 200},
		{TS: lastHour, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 5, TokensOut: 2, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	hours, err := db.HourlyUsage(u.ID, 3)
	if err != nil {
		t.Fatalf("HourlyUsage: %v", err)
	}
	if len(hours) != 3 {
		t.Fatalf("HourlyUsage len = %d, want 3 (zero-filled)", len(hours))
	}

	current := hours[2]
	if current.Bucket != now.Format("2006-01-02T15:00") {
		t.Fatalf("last hour = %q, want this hour", current.Bucket)
	}
	if current.Requests != 1 || current.TokensIn != 10 || current.TokensOut != 1 {
		t.Fatalf("this hour = %+v, want 1 request / 10 in / 1 out", current)
	}

	prev := hours[1]
	if prev.Bucket != lastHour.Format("2006-01-02T15:00") || prev.Requests != 1 || prev.TokensIn != 5 {
		t.Fatalf("last hour = %+v", prev)
	}
	if hours[0].Requests != 0 {
		t.Fatalf("oldest hour should be empty, got %+v", hours[0])
	}
}

func TestTotalUsage(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	other := mustUser(t, db, "bob")
	m := mustModel(t, db)
	cost := 0.5

	rows := []Request{
		// Far outside any windowed range: forever still counts it.
		{TS: time.Now().UTC().AddDate(0, 0, -365), UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 5, TokensCacheWrite: 4, Cost: &cost, Status: 200},
		{TS: time.Now().UTC(), UserID: u.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 20, TokensOut: 2, Status: 200},
		{TS: time.Now().UTC(), UserID: other.ID, ModelID: m.ID, Alias: m.Alias, TokensIn: 7, TokensOut: 3, Status: 200},
	}
	for _, r := range rows {
		if err := db.InsertRequest(r); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	mine, err := db.TotalUsage(u.ID)
	if err != nil {
		t.Fatalf("TotalUsage: %v", err)
	}
	if mine.Requests != 2 || mine.TokensIn != 30 || mine.TokensOut != 3 ||
		mine.TokensCacheRead != 5 || mine.TokensCacheWrite != 4 || mine.Cost != 0.5 {
		t.Fatalf("TotalUsage(alice) = %+v, want 2 requests / 30 in / 3 out / 5 cache / 4 cache write / $0.5", mine)
	}

	all, err := db.TotalUsage(0)
	if err != nil {
		t.Fatalf("TotalUsage: %v", err)
	}
	if all.Requests != 3 || all.TokensIn != 37 || all.TokensOut != 6 {
		t.Fatalf("TotalUsage(all) = %+v, want 3 requests / 37 in / 6 out", all)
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

	got, err := db.ListRequests(0, "", time.Time{}, 0, workers*perWorker+10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != workers*perWorker {
		t.Fatalf("rows = %d, want %d", len(got), workers*perWorker)
	}
}

func TestListRequestsFiltersByAlias(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	p := mustProvider(t, db)
	a, err := db.CreateModel(p.ID, "up/a", "alias-a", nil)
	if err != nil {
		t.Fatalf("CreateModel a: %v", err)
	}
	b, err := db.CreateModel(p.ID, "up/b", "alias-b", nil)
	if err != nil {
		t.Fatalf("CreateModel b: %v", err)
	}
	now := time.Now().UTC()
	for _, m := range []Model{a, b} {
		if err := db.InsertRequest(Request{TS: now, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, Status: 200}); err != nil {
			t.Fatalf("InsertRequest %s: %v", m.Alias, err)
		}
	}

	got, err := db.ListRequests(0, "alias-a", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 1 || got[0].Alias != "alias-a" {
		t.Fatalf("ListRequests(alias-a) = %+v, want only the alias-a row", got)
	}
}

func TestListRequestsKeysetPaging(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)
	base := time.Now().UTC().Truncate(time.Second)
	for i := range 5 {
		if err := db.InsertRequest(Request{
			TS: base.Add(time.Duration(i) * time.Second), UserID: u.ID,
			ModelID: m.ID, Alias: m.Alias, Status: 200,
		}); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
	}

	page1, err := db.ListRequests(0, "", time.Time{}, 0, 2)
	if err != nil {
		t.Fatalf("ListRequests page 1: %v", err)
	}
	if len(page1) != 3 {
		t.Fatalf("page 1 len = %d, want 3 (2 rows plus 1 extra)", len(page1))
	}
	if !page1[0].TS.After(page1[1].TS) || !page1[1].TS.After(page1[2].TS) {
		t.Fatalf("page 1 is not newest first: %+v", page1)
	}

	page2, err := db.ListRequests(0, "", page1[1].TS, page1[1].ID, 2)
	if err != nil {
		t.Fatalf("ListRequests page 2: %v", err)
	}
	if len(page2) != 3 {
		t.Fatalf("page 2 len = %d, want 3 (rows 3-4 plus row 5 as the extra)", len(page2))
	}
	if page2[0].ID != page1[2].ID {
		t.Fatalf("page 2 starts at ID %d, want the extra row %d from page 1", page2[0].ID, page1[2].ID)
	}
}

func TestListRequestsCursorSkipsNewArrivals(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)
	base := time.Now().UTC().Truncate(time.Second)
	for i := range 5 {
		if err := db.InsertRequest(Request{
			TS: base.Add(time.Duration(i) * time.Second), UserID: u.ID,
			ModelID: m.ID, Alias: m.Alias, Status: 200,
		}); err != nil {
			t.Fatalf("InsertRequest %d: %v", i, err)
		}
	}

	page1, err := db.ListRequests(0, "", time.Time{}, 0, 2)
	if err != nil {
		t.Fatalf("ListRequests page 1: %v", err)
	}
	before, err := db.ListRequests(0, "", page1[1].TS, page1[1].ID, 2)
	if err != nil {
		t.Fatalf("ListRequests page 2: %v", err)
	}

	if err := db.InsertRequest(Request{
		TS: base.Add(time.Hour), UserID: u.ID,
		ModelID: m.ID, Alias: m.Alias, Status: 200,
	}); err != nil {
		t.Fatalf("InsertRequest new arrival: %v", err)
	}
	after, err := db.ListRequests(0, "", page1[1].TS, page1[1].ID, 2)
	if err != nil {
		t.Fatalf("ListRequests page 2 after arrival: %v", err)
	}
	if len(after) != len(before) {
		t.Fatalf("page 2 len went %d -> %d after a new arrival, want unchanged", len(before), len(after))
	}
	for i := range before {
		if after[i].ID != before[i].ID {
			t.Fatalf("page 2 row %d changed from ID %d to %d after a new arrival", i, before[i].ID, after[i].ID)
		}
	}
}

func TestListRequestsSameTimestampTiebreak(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	m := mustModel(t, db)
	ts := time.Now().UTC().Truncate(time.Millisecond)
	for range 3 {
		if err := db.InsertRequest(Request{TS: ts, UserID: u.ID, ModelID: m.ID, Alias: m.Alias, Status: 200}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	page1, err := db.ListRequests(0, "", time.Time{}, 0, 1)
	if err != nil {
		t.Fatalf("ListRequests page 1: %v", err)
	}
	if len(page1) != 2 {
		t.Fatalf("page 1 len = %d, want 2 (1 row plus 1 extra)", len(page1))
	}
	page2, err := db.ListRequests(0, "", page1[0].TS, page1[0].ID, 1)
	if err != nil {
		t.Fatalf("ListRequests page 2: %v", err)
	}
	if len(page2) != 2 {
		t.Fatalf("page 2 len = %d, want 2", len(page2))
	}

	seen := map[int64]bool{page1[0].ID: true, page2[0].ID: true, page2[1].ID: true}
	if len(seen) != 3 {
		t.Fatalf("IDs across two pages = %d unique, want all 3 rows exactly once", len(seen))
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
		{TS: now, UserID: alice.ID, ModelID: cheap.ID, Alias: cheap.Alias, TokensIn: 10, TokensOut: 1, TokensCacheRead: 2, TokensCacheWrite: 1, Status: 200},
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
		all[1].TokensIn != 15 || all[1].TokensOut != 2 || all[1].TokensCacheRead != 2 || all[1].TokensCacheWrite != 1 {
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
		{TS: now, UserID: u.ID, ModelID: mine.ID, ProviderID: first.ID, Alias: mine.Alias, TokensIn: 10, TokensOut: 1, Cost: &cost, Status: 200},
		{TS: now, UserID: u.ID, ModelID: theirs.ID, ProviderID: second.ID, Alias: theirs.Alias, TokensIn: 100, TokensOut: 50, Status: 200},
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

	// Deleting the model row must not hide its traffic from the provider's
	// graphs: the snapshot on the request carries the provider.
	if err := db.DeleteModel(mine.ID); err != nil {
		t.Fatalf("DeleteModel: %v", err)
	}
	byModel, err = db.ModelUsageForProvider(first.ID, 14)
	if err != nil {
		t.Fatalf("ModelUsageForProvider after delete: %v", err)
	}
	if len(byModel) != 1 || byModel[0].Alias != mine.Alias || byModel[0].TokensIn != 10 {
		t.Fatalf("byModel after delete = %+v, want the deleted model's traffic kept", byModel)
	}
	days, err = db.DailyUsageForProvider(first.ID, 3)
	if err != nil {
		t.Fatalf("DailyUsageForProvider after delete: %v", err)
	}
	if today := days[len(days)-1]; today.Requests != 1 || today.TokensIn != 10 {
		t.Fatalf("today after delete = %+v, want the deleted model's traffic kept", today)
	}
}

func TestDeleteRequestsBefore(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	key, _, err := db.CreateAPIKey(u.ID, "k")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	m := mustModel(t, db)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	cutoff := base.Add(30 * 24 * time.Hour)
	for _, ts := range []time.Time{cutoff.Add(-time.Second), cutoff, cutoff.Add(time.Second)} {
		if err := db.InsertRequest(Request{TS: ts, UserID: u.ID, APIKeyID: key.ID, ModelID: m.ID,
			ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}

	n, err := db.DeleteRequestsBefore(cutoff)
	if err != nil {
		t.Fatalf("DeleteRequestsBefore: %v", err)
	}
	if n != 1 {
		t.Fatalf("deleted %d rows, want 1 (only the row older than the cutoff)", n)
	}
	got, err := db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("remaining rows = %d, want 2", len(got))
	}
	for _, r := range got {
		if r.TS.Before(cutoff) {
			t.Fatalf("row at %s survived a cutoff of %s", r.TS, cutoff)
		}
	}

	n, err = db.DeleteRequestsBefore(cutoff)
	if err != nil || n != 0 {
		t.Fatalf("second delete = %d, %v; want 0, nil", n, err)
	}
}

func TestDeleteRequestsBeforeBatches(t *testing.T) {
	db := newTestDB(t)
	u := mustUser(t, db, "alice")
	key, _, err := db.CreateAPIKey(u.ID, "k")
	if err != nil {
		t.Fatalf("CreateAPIKey: %v", err)
	}
	m := mustModel(t, db)
	old := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fresh := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	const oldRows = 1005 // more than one delete batch
	for range oldRows {
		if err := db.InsertRequest(Request{TS: old, UserID: u.ID, APIKeyID: key.ID, ModelID: m.ID,
			ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200}); err != nil {
			t.Fatalf("InsertRequest: %v", err)
		}
	}
	if err := db.InsertRequest(Request{TS: fresh, UserID: u.ID, APIKeyID: key.ID, ModelID: m.ID,
		ProviderID: m.ProviderID, Alias: m.Alias, UpstreamModel: m.UpstreamID, Status: 200}); err != nil {
		t.Fatalf("InsertRequest fresh: %v", err)
	}

	n, err := db.DeleteRequestsBefore(fresh)
	if err != nil {
		t.Fatalf("DeleteRequestsBefore: %v", err)
	}
	if n != oldRows {
		t.Fatalf("deleted %d rows, want %d", n, oldRows)
	}
	got, err := db.ListRequests(0, "", time.Time{}, 0, 10)
	if err != nil {
		t.Fatalf("ListRequests: %v", err)
	}
	if len(got) != 1 || !got[0].TS.Equal(fresh) {
		t.Fatalf("remaining = %d rows, want only the fresh one", len(got))
	}
}
