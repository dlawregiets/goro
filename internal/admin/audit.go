package admin

import (
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// auditPageSize is how many rows one audit page shows. The 200-row cap it
// replaces left older traffic unreachable on a busy proxy.
const auditPageSize = 50

// auditData is the audit page payload.
type auditData struct {
	Rows   []auditRow
	Users  []storage.User
	Models []string // aliases the filter may name
	Scope  string   // user id filter for admins, "" for all
	Model  string   // alias filter, "" for all

	PageSize int

	// OlderURL and NewerURL carry the filters plus that direction's cursor;
	// empty means there is no page that way.
	OlderURL string
	NewerURL string
}

type auditRow struct {
	storage.Request
	Username string
	CostText string
}

// auditPage lists recent requests page by page; regular users see only their
// own. Paging is keyset: a cursor names the (ts, id) of a row on an adjacent
// page, so requests arriving mid-browse never shift a page already read.
func (a *Admin) auditPage(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r)
	query := r.URL.Query()

	// Regular users cannot widen the scope by passing a user id.
	scope := usageScope(user, query.Get("user"))
	alias := query.Get("model")
	before, beforeID := parseAuditCursor(query.Get("before"))
	after, afterID := parseAuditCursor(query.Get("after"))

	var (
		requests []storage.Request
		hasOlder bool
		hasNewer bool
	)
	if !after.IsZero() {
		// Newer: the page just above the cursor. That read comes back oldest
		// first, so the rows nearest the cursor are the page's own.
		back, err := a.db.ListRequestsNewer(scope, alias, after, afterID, auditPageSize)
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load the audit log."})
			return
		}
		if len(back) > 0 {
			hasNewer = len(back) > auditPageSize
			back = back[:min(len(back), auditPageSize)]
			slices.Reverse(back)
			requests, hasOlder = back, true
		}
	}
	if requests == nil {
		// The newest page, or the page below a cursor. A cursor naming a row
		// that no longer exists, or no row at all, still lands here.
		rows, err := a.db.ListRequests(scope, alias, before, beforeID, auditPageSize)
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load the audit log."})
			return
		}
		hasOlder = len(rows) > auditPageSize
		requests = rows[:min(len(rows), auditPageSize)]
		hasNewer = !before.IsZero() && len(requests) > 0
	}

	// One user read serves both the id-to-name map and the admin's filter list.
	users, err := a.db.ListUsers()
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load users."})
		return
	}
	names := make(map[int64]string, len(users))
	for _, u := range users {
		names[u.ID] = u.Username
	}

	data := auditData{Scope: query.Get("user"), Model: alias, PageSize: auditPageSize}
	if data.Models, err = a.auditModelFilter(user); err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list models."})
		return
	}
	for _, req := range requests {
		row := auditRow{Request: req, Username: names[req.UserID]}
		if req.Cost != nil {
			row.CostText = "$" + strconv.FormatFloat(*req.Cost, 'f', 6, 64)
		}
		data.Rows = append(data.Rows, row)
	}
	if n := len(requests); n > 0 {
		if hasOlder {
			data.OlderURL = auditURL(query, "before", requests[n-1])
		}
		if hasNewer {
			data.NewerURL = auditURL(query, "after", requests[0])
		}
	}
	if user.Role == "admin" {
		data.Users = users
	}

	a.render(w, http.StatusOK, "audit.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "audit",
		Data:   data,
	})
}

// auditModelFilter lists the aliases the model dropdown may offer: every
// exposed alias for an admin, and only the enabled aliases a regular user was
// granted.
func (a *Admin) auditModelFilter(user storage.User) ([]string, error) {
	models, err := a.db.ListModels(user.Role != "admin")
	if err != nil {
		return nil, err
	}
	aliases := make([]string, 0, len(models))
	for _, m := range models {
		if user.Role != "admin" && user.AllowedModels != nil && !slices.Contains(user.AllowedModels, m.Alias) {
			continue
		}
		aliases = append(aliases, m.Alias)
	}
	return aliases, nil
}

// parseAuditCursor decodes a "<RFC3339Nano>,<id>" cursor. A malformed one is
// ignored, so a stale or hand-edited link still lands on a page.
func parseAuditCursor(s string) (time.Time, int64) {
	ts, idText, ok := strings.Cut(s, ",")
	if !ok {
		return time.Time{}, 0
	}
	t, err := time.Parse(time.RFC3339Nano, ts)
	if err != nil {
		return time.Time{}, 0
	}
	id, err := strconv.ParseInt(idText, 10, 64)
	if err != nil {
		return time.Time{}, 0
	}
	return t, id
}

// auditURL rebuilds the audit page URL from its filters, replacing the cursor
// with the one row that starts the adjacent page in that direction.
func auditURL(query url.Values, key string, row storage.Request) string {
	q := url.Values{}
	for _, name := range []string{"user", "model"} {
		if v := query.Get(name); v != "" {
			q.Set(name, v)
		}
	}
	q.Set(key, row.TS.UTC().Format(time.RFC3339Nano)+","+strconv.FormatInt(row.ID, 10))
	return "/audit?" + q.Encode()
}

// parseID reads a positive id, reporting whether the text held one.
func parseID(s string) (int64, bool) {
	id, err := strconv.ParseInt(s, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// usageScope returns the user id a page may read: the signed-in user's own id
// for regular users; for admins, 0 for all users, the parsed id, or -1 when
// the filter is unparseable so it matches no row and never widens.
func usageScope(user storage.User, raw string) int64 {
	if user.Role != "admin" {
		return user.ID
	}
	if raw == "" {
		return 0
	}
	if id, ok := parseID(raw); ok {
		return id
	}
	return -1
}

// statsPage shows the dashboard charts over a window the reader picks.
func (a *Admin) statsPage(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r)
	rng := usageRangeFor(r.URL.Query().Get("range"))

	isAdmin := user.Role == "admin"
	rawUser := ""
	if isAdmin {
		rawUser = r.URL.Query().Get("user")
	}
	scope := usageScope(user, rawUser)

	data := statsData{Range: rng, Ranges: usageRanges, IsAdmin: isAdmin, UserFilter: rawUser}
	if isAdmin {
		users, err := a.db.ListUsers()
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load users."})
			return
		}
		data.Users = users
		if rawUser != "" {
			data.UserLabel = "unknown user"
			if id, ok := parseID(rawUser); ok {
				for _, u := range users {
					if u.ID == id {
						data.UserLabel = u.Username
						break
					}
				}
			}
		}
	}
	if rng.All {
		// Forever shows the headline totals only, so no charts are built.
		total, err := a.db.TotalUsage(scope)
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
			return
		}
		data.Totals = totals([]storage.UsageBucket{total})
	} else {
		var usage []storage.UsageBucket
		var err error
		if rng.Hourly {
			usage, err = a.db.HourlyUsage(scope, rng.Count)
		} else {
			usage, err = a.db.DailyUsage(scope, rng.Count)
		}
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
			return
		}
		data.dashboardData = dashboardFor(usage, nil, user.Role == "admin", rng.Unit)
	}

	a.render(w, http.StatusOK, "stats.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "stats",
		Data:   data,
	})
}

// usageRange is one stats window: count hourly or daily buckets. All marks
// the forever window, which has no buckets and shows totals only.
type usageRange struct {
	Slug   string
	Label  string // "3 hours", for the page lede
	Unit   string // chart title unit: "hour" or "day"; empty when All
	Count  int
	Hourly bool
	All    bool
}

// usageRanges are the windows the stats page offers.
var usageRanges = []usageRange{
	{"14h", "14 hours", "hour", 14, true, false},
	{"14d", "14 days", "day", 14, false, false},
	{"30d", "30 days", "day", 30, false, false},
	{"forever", "all time", "", 0, false, true},
}

// usageRangeFor returns the range the query names, or 14 days for a missing
// or hand-edited one. Forever is the longest window but shows no charts, so
// it is not the landing view.
func usageRangeFor(slug string) usageRange {
	for _, r := range usageRanges {
		if r.Slug == slug {
			return r
		}
	}
	return usageRanges[1] // 14d
}

// statsData is the stats page payload: the dashboard charts for the selected
// window, without the per-model table, plus the filter buttons.
type statsData struct {
	dashboardData
	Range      usageRange
	Ranges     []usageRange
	Users      []storage.User // admin picker options; nil for regular users
	UserFilter string         // raw ?user= for admins; empty for all users
	UserLabel  string         // admin lede label; empty for all users
}

// dashboard shows the usage charts.
func (a *Admin) dashboard(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r)

	scope := user.ID
	if user.Role == "admin" {
		scope = 0
	}

	usage, err := a.db.DailyUsage(scope, usageDays)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
		return
	}
	byModel, err := a.db.ModelUsage(scope, usageDays)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
		return
	}

	a.render(w, http.StatusOK, "dashboard.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "dashboard",
		Data:   dashboardFor(usage, byModel, user.Role == "admin", "day"),
	})
}

// usageDays is the window every dashboard covers.
const usageDays = 30

// tokenSeries splits a bucket's prompt volume the way it is billed: fresh
// input at the prompt price, cache reads at the cache-read price, cache writes
// at the cache-write price, and output.
var tokenSeries = []chartSeries{
	{"in", func(d storage.UsageBucket) float64 {
		return float64(uncached(d.TokensIn, d.TokensCacheRead, d.TokensCacheWrite))
	}},
	{"out", func(d storage.UsageBucket) float64 { return float64(d.TokensOut) }},
	{"cache read", func(d storage.UsageBucket) float64 { return float64(d.TokensCacheRead) }},
	{"cache write", func(d storage.UsageBucket) float64 { return float64(d.TokensCacheWrite) }},
}

// dashboardFor turns a usage window into the charts and figures the dashboard,
// a provider's page and the stats page show. unit names the chart's period.
func dashboardFor(days []storage.UsageBucket, byModel []storage.ModelUsage, isAdmin bool, unit string) dashboardData {
	per := " per " + unit
	return dashboardData{
		Requests: svgBarChart(days, "Requests"+per, chartSeries{"requests", func(d storage.UsageBucket) float64 {
			return float64(d.Requests)
		}}),
		Tokens: svgBarChart(days, "Tokens"+per, tokenSeries...),
		Cost: svgBarChart(days, "Cost"+per, chartSeries{"cost", func(d storage.UsageBucket) float64 {
			return d.Cost
		}}),
		CacheRate: svgCacheRateChart(days, unit),
		Days:      len(days),
		Totals:    totals(days),
		ByModel:   byModel,
		IsAdmin:   isAdmin,
	}
}

// dashboardData is the dashboard payload.
type dashboardData struct {
	Requests  template.HTML
	Tokens    template.HTML
	Cost      template.HTML
	CacheRate template.HTML
	Days      int
	Totals    dayTotals
	ByModel   []storage.ModelUsage
	IsAdmin   bool
}

// dayTotals sums the window for the headline figures.
type dayTotals struct {
	Requests int
	Tokens   int
	Cost     float64
}

// uncached returns the prompt tokens billed at the full prompt rate. Upstreams
// report the prompt total with the cache reads and cache writes inside it.
func uncached(in, cachedRead, cachedWrite int) int { return max(in-cachedRead-cachedWrite, 0) }

// cacheRateOf returns the percentage of input tokens served from cache.
// No input reads as zero, and a counter that reports more cached than input or
// a negative count (both a broken upstream) clamps to 0..100%. Passing window
// sums gives the weighted average rate over the window.
func cacheRateOf(cached, in int) float64 {
	if in <= 0 {
		return 0
	}
	return max(0, min(100, float64(cached)/float64(in)*100))
}

// totals sums a usage window.
func totals(days []storage.UsageBucket) dayTotals {
	var t dayTotals
	for _, d := range days {
		t.Requests += d.Requests
		t.Tokens += d.TokensIn + d.TokensOut
		t.Cost += d.Cost
	}
	return t
}
