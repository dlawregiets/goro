package admin

import (
	"html/template"
	"net/http"
	"strconv"

	"github.com/dlawregiets/goro/internal/storage"
)

// auditLimit caps how many rows the audit page returns.
const auditLimit = 200

// auditData is the audit page payload.
type auditData struct {
	Rows  []auditRow
	Users []storage.User
	Scope string // user id filter for admins, "" for all
}

type auditRow struct {
	storage.Request
	Username string
	CostText string
}

// auditPage lists recent requests; regular users see only their own.
func (a *Admin) auditPage(w http.ResponseWriter, r *http.Request) {
	user, _ := userFrom(r)

	// Regular users cannot widen the scope by passing a user id.
	scope := user.ID
	if user.Role == "admin" {
		scope = 0
		if v := r.URL.Query().Get("user"); v != "" {
			if id, err := strconv.ParseInt(v, 10, 64); err == nil {
				scope = id
			}
		}
	}

	requests, err := a.db.ListRequests(scope, auditLimit)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load the audit log."})
		return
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

	data := auditData{Scope: r.URL.Query().Get("user")}
	for _, req := range requests {
		row := auditRow{Request: req, Username: names[req.UserID]}
		if req.Cost != nil {
			row.CostText = "$" + strconv.FormatFloat(*req.Cost, 'f', 6, 64)
		}
		data.Rows = append(data.Rows, row)
	}
	if user.Role == "admin" {
		data.Users = users
	}

	a.render(w, http.StatusOK, "audit.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "audit",
		Data:   data,
	})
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
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "dashboard",
		Data:   dashboardFor(usage, byModel, user.Role == "admin"),
	})
}

// usageDays is the window every dashboard covers.
const usageDays = 14

// tokenSeries splits a day's prompt volume the way it is billed: fresh input at
// the prompt price, cached input at the cache price, and output.
var tokenSeries = []chartSeries{
	{"in", func(d storage.DayUsage) float64 { return float64(uncached(d.TokensIn, d.TokensCacheRead)) }},
	{"out", func(d storage.DayUsage) float64 { return float64(d.TokensOut) }},
	{"cache", func(d storage.DayUsage) float64 { return float64(d.TokensCacheRead) }},
}

// dashboardFor turns a usage window into the charts and figures both the
// dashboard and a provider's page show.
func dashboardFor(days []storage.DayUsage, byModel []storage.ModelUsage, isAdmin bool) dashboardData {
	return dashboardData{
		Requests: svgBarChart(days, "Requests per day", chartSeries{"requests", func(d storage.DayUsage) float64 {
			return float64(d.Requests)
		}}),
		Tokens: svgBarChart(days, "Tokens per day", tokenSeries...),
		Cost: svgBarChart(days, "Cost per day", chartSeries{"cost", func(d storage.DayUsage) float64 {
			return d.Cost
		}}),
		Days:    len(days),
		Totals:  totals(days),
		ByModel: byModel,
		IsAdmin: isAdmin,
	}
}

// dashboardData is the dashboard payload.
type dashboardData struct {
	Requests template.HTML
	Tokens   template.HTML
	Cost     template.HTML
	Days     int
	Totals   dayTotals
	ByModel  []storage.ModelUsage
	IsAdmin  bool
}

// dayTotals sums the window for the headline figures.
type dayTotals struct {
	Requests int
	Tokens   int
	Cost     float64
}

// uncached returns the prompt tokens billed at the full prompt rate. Upstreams
// report the prompt total with the cache reads inside it.
func uncached(in, cached int) int { return max(in-cached, 0) }

// totals sums a usage window.
func totals(days []storage.DayUsage) dayTotals {
	var t dayTotals
	for _, d := range days {
		t.Requests += d.Requests
		t.Tokens += d.TokensIn + d.TokensOut
		t.Cost += d.Cost
	}
	return t
}
