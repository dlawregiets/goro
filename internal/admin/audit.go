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

	const days = 14
	scope := user.ID
	if user.Role == "admin" {
		scope = 0
	}

	usage, err := a.db.DailyUsage(scope, days)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
		return
	}
	byModel, err := a.db.ModelUsage(scope, days)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot load usage."})
		return
	}

	a.render(w, http.StatusOK, "dashboard.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "dashboard",
		Data: dashboardData{
			Requests: svgBarChart(usage, "Requests per day", func(d storage.DayUsage) float64 {
				return float64(d.Requests)
			}),
			Tokens: svgBarChart(usage, "Tokens per day", func(d storage.DayUsage) float64 {
				return float64(d.TokensIn + d.TokensOut)
			}),
			Cost: svgBarChart(usage, "Cost per day", func(d storage.DayUsage) float64 {
				return d.Cost
			}),
			Days:    len(usage),
			Totals:  totals(usage),
			ByModel: byModel,
			IsAdmin: user.Role == "admin",
		},
	})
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
