package admin

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/dlawregiets/goro/internal/catalog"
	"github.com/dlawregiets/goro/internal/netguard"
	"github.com/dlawregiets/goro/internal/storage"
)

// providersData is the providers page payload.
type providersData struct {
	Providers []providerRow
	Dev       []catalog.DevProvider
	DevErr    string
}

type providerRow struct {
	storage.Provider
	Models int
}

// providerData is the read-only provider page payload.
type providerData struct {
	storage.Provider
	Models []storage.Model
	KeySet bool
	// Usage is this provider's traffic over the dashboard window.
	Usage dashboardData
}

// modelsData is the per-provider model page payload.
type modelsData struct {
	Provider    storage.Provider
	Models      []storage.Model
	Upstream    []catalog.DevModel
	Endpoints   []catalog.Endpoint
	EndpointFor string
	// Manual marks exposed models no catalog entry describes, so nothing
	// overwrites their reasoning or token limits: unlinked providers, and
	// IDs the snapshot lacks. Only those offer reasoning and limits forms.
	Manual map[int64]bool
	// TempSupport is the models.dev temperature support of each exposed model,
	// by model id: "supported", "not supported", or absent for a model the
	// snapshot cannot describe, where the admin decides.
	TempSupport map[int64]string
	// Notice explains a normal empty catalog (unlinked provider, cold
	// snapshot, or a manual provider's /models list that is still loading).
	// It is not an error and renders without the error style.
	Notice string
	// Loading marks a manual provider's list as still fetching, so the page
	// shows the loading notice instead of claiming the list is empty.
	Loading bool
	Err     string
}

// notLinkedMsg explains an empty model list for a provider the snapshot cannot
// describe, without blaming the API key.
const notLinkedMsg = "This provider is not linked to models.dev, so its model list is unavailable. Expose an upstream model by its ID below."

// notLoadedMsg explains an empty snapshot on the first visit after a start. A
// failed fetch is retried at most once per devRetry, so the wait is not always
// a few seconds.
const notLoadedMsg = "The models.dev catalog is not loaded yet. Reload in a few seconds; if the fetch failed, goro waits five minutes before retrying."

// loadingMsg explains an empty upstream list on the models page of a manual
// provider whose /models fetch is still running. A failed fetch is retried at
// most once per manualRetry, so the wait is not always short either.
const loadingMsg = "The provider's model list is loading. Reload in a few seconds; if the provider is unreachable, goro waits a minute before retrying."

// providersPage lists providers and offers the create form.
func (a *Admin) providersPage(w http.ResponseWriter, r *http.Request) {
	a.renderProviders(w, http.StatusOK, r, "")
}

// renderProviders renders the providers page.
func (a *Admin) renderProviders(w http.ResponseWriter, status int, r *http.Request, errMsg string) {
	user, _ := userFrom(r)
	providers, err := a.db.ListProviders()
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list providers."})
		return
	}

	counts := make(map[int64]int, len(providers))
	models, err := a.db.ListModels(false)
	if err != nil {
		a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list models."})
		return
	}
	for _, m := range models {
		counts[m.ProviderID]++
	}

	rows := make([]providerRow, 0, len(providers))
	for _, p := range providers {
		rows = append(rows, providerRow{Provider: p, Models: counts[p.ID]})
	}

	// The source rate-limits itself — the TTL while the snapshot is fresh, the
	// retry floor after a failed fetch — so asking on every view is a mutex.
	a.dev.RefreshInBackground()
	dev, devErr := a.dev.Providers(), ""
	if a.dev.Empty() {
		devErr = notLoadedMsg
	}

	a.render(w, status, "providers.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "providers",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   providersData{Providers: rows, Dev: dev, DevErr: devErr},
	})
}

// validateProvider checks the fields both provider forms share. The API key is
// not one of them: it is required on create and optional on edit. httpsOnly
// rejects cleartext base URLs, which the manual form may need for a local
// gateway but a third-party snapshot entry must not supply. Only http/https
// are accepted, with no userinfo or fragment. A literal private or reserved
// IP is refused unless allowPrivate (GORO_ALLOW_PRIVATE_PROVIDERS) is set;
// DNS names are re-checked at dial time by netguard. Loopback always passes:
// a provider on this host is a supported setup.
func validateProvider(name, slug, baseURL, kind string, httpsOnly, allowPrivate bool) string {
	switch {
	case name == "":
		return "A name is required."
	case slug == "":
		return "A slug is required."
	case strings.ContainsAny(slug, "/ "):
		return "The slug cannot contain spaces or slashes."
	case baseURL == "":
		return "A base URL is required."
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "The base URL must be absolute, for example https://api.example.com/v1."
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return "The base URL must use http or https."
	}
	if u.User != nil {
		return "The base URL cannot contain credentials; use the API key field."
	}
	if u.Fragment != "" {
		return "The base URL cannot contain a fragment."
	}
	if httpsOnly && u.Scheme != "https" {
		return "The base URL must use https."
	}
	if netguard.LiteralBlocked(u.Hostname(), allowPrivate) {
		return "The base URL is a private or reserved address. Set GORO_ALLOW_PRIVATE_PROVIDERS=1 to allow local-network providers."
	}
	if kind != "openai" && kind != "openrouter" {
		return "Kind must be openai or openrouter."
	}
	return ""
}

// providerPage shows one provider and what it exposes, read-only. Editing and
// model changes stay on their own pages; this one answers "what is configured
// for this provider?" without opening a form.
func (a *Admin) providerPage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	provider, err := a.db.ProviderByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	models, err := a.db.ListModels(false)
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot list models.")
		return
	}
	data := providerData{Provider: provider, KeySet: len(provider.APIKeyEnc) > 0}
	for _, m := range models {
		if m.ProviderID == provider.ID {
			data.Models = append(data.Models, m)
		}
	}

	days, err := a.db.DailyUsageForProvider(provider.ID, usageDays)
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot load usage.")
		return
	}
	byModel, err := a.db.ModelUsageForProvider(provider.ID, usageDays)
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot load usage.")
		return
	}
	data.Usage = dashboardFor(days, byModel, false, "day")

	user, _ := userFrom(r)
	a.render(w, http.StatusOK, "provider.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "providers",
		Flash:  a.flash(r),
		Data:   data,
	})
}

// editProviderPage renders the edit form for one provider.
func (a *Admin) editProviderPage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	provider, err := a.db.ProviderByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	user, _ := userFrom(r)
	a.render(w, http.StatusOK, "provider-edit.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "providers",
		Data:   provider,
	})
}

// updateProvider rewrites a provider, re-sealing its key only when a new one was
// supplied. Models and price snapshots are untouched.
func (a *Admin) updateProvider(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	provider, err := a.db.ProviderByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}

	// The cached /models list only goes stale when the connection changes.
	oldBaseURL, oldKind := provider.BaseURL, provider.Kind

	name := formValue(r, "name")
	slug := formValue(r, "slug")
	baseURL := formValue(r, "base_url")
	kind := formValue(r, "kind")
	apiKey := formValue(r, "api_key")

	if msg := validateProvider(name, slug, baseURL, kind, false, a.allowPrivateProviders); msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}

	provider.Name = name
	provider.Slug = slug
	provider.BaseURL = strings.TrimSuffix(baseURL, "/")
	provider.Kind = kind
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	sessionHeader, msg := parseSessionHeader(r)
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	provider.SessionHeader = sessionHeader
	headers, msg := parseExtraHeaders(r.PostForm["header_name"], r.PostForm["header_value"], sessionHeader)
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	provider.ExtraHeaders = headers
	// A blank key field means "keep the stored key". The loaded ciphertext is
	// dropped, not written back: a save from a stale tab must not resurrect an
	// old key over a newer rotation done elsewhere.
	provider.APIKeyEnc = nil
	if apiKey != "" {
		sealed, err := a.cipher.Seal([]byte(apiKey))
		if err != nil {
			a.renderProviders(w, http.StatusInternalServerError, r, "Cannot encrypt the API key.")
			return
		}
		provider.APIKeyEnc = sealed
	}

	if err := a.db.UpdateProvider(provider); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, saveError(err, "That slug is already in use."))
		return
	}
	actor, _ := userFrom(r)
	if provider.BaseURL != oldBaseURL || provider.Kind != oldKind || apiKey != "" {
		// A failed fetch keeps the old list, so a stale one after an edit that
		// cannot change it would be served instead of the real one.
		a.manual.forget(provider.ID)
	}
	log.Printf("goro: admin %q updated provider %q", actor.Username, slug)
	http.Redirect(w, r, okWith("/admin/providers", "provider-updated"), http.StatusSeeOther)
}

// setModelUpstream points an exposed alias at a different upstream model. The
// alias, its grants and its usage history stay as they are; new requests go to
// the new model.
func (a *Admin) setModelUpstream(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	upstreamID := strings.TrimSpace(r.PostFormValue("upstream_id"))
	if upstreamID == "" {
		a.renderProviders(w, http.StatusBadRequest, r, "An upstream model ID is required.")
		return
	}
	if upstreamID == model.UpstreamID {
		// The form is prefilled with the current ID: re-submitting it is a
		// no-op, not a reason to rebuild prices and metadata from scratch.
		http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "upstream-saved"), http.StatusSeeOther)
		return
	}
	provider, err := a.db.ProviderByID(model.ProviderID)
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot load the provider.")
		return
	}
	if err := a.applyUpstreamMetadata(model, provider, upstreamID); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the upstream model.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "upstream-saved"), http.StatusSeeOther)
}

// applyUpstreamMetadata points the model at upstreamID and records that
// upstream's prices, limits and reasoning in the same transaction. A catalog
// provider takes every figure from the snapshot and clears them for an ID it
// does not list. A manual provider keeps the admin's reasoning and any
// non-zero limits, following refreshManualPrices' rule, and clears the old
// prices even when its /models list has not loaded yet, so the new upstream
// never bills at the old model's prices.
func (a *Admin) applyUpstreamMetadata(model storage.Model, provider storage.Provider, upstreamID string) error {
	contextLength, maxOutputTokens := model.ContextLength, model.MaxOutputTokens
	reasoning, effort := model.Reasoning, model.ReasoningEffort
	var prices storage.Prices

	if provider.DevID == "" {
		if upstream, _, ok := a.manual.get(provider.ID); ok {
			if i := slices.IndexFunc(upstream, func(m catalog.DevModel) bool { return m.ID == upstreamID }); i >= 0 {
				u := upstream[i]
				prices = u.Prices
				if contextLength == 0 {
					contextLength = u.ContextLength
				}
				if maxOutputTokens == 0 {
					maxOutputTokens = u.MaxOutputTokens
				}
			}
		}
		return a.db.SetModelUpstream(model.ID, upstreamID, prices, contextLength, maxOutputTokens, reasoning, effort)
	}

	contextLength, maxOutputTokens = 0, 0
	reasoning, effort = false, nil
	if dev, ok := a.dev.Provider(provider.DevID); ok {
		if i := slices.IndexFunc(dev.Models, func(m catalog.DevModel) bool { return m.ID == upstreamID }); i >= 0 {
			u := dev.Models[i]
			prices = u.Prices
			contextLength, maxOutputTokens = u.ContextLength, u.MaxOutputTokens
			reasoning, effort = u.Reasoning, u.Effort
		}
	}
	return a.db.SetModelUpstream(model.ID, upstreamID, prices, contextLength, maxOutputTokens, reasoning, effort)
}

// setModelAllowlist replaces an exposed model's upstream provider allowlist.
func (a *Admin) setModelAllowlist(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	if err := a.db.SetModelAllowlist(id, parseCommaList(r.PostForm["allowlist"])); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the allowlist.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "allowlist-saved"), http.StatusSeeOther)
}

// setModelExtraHeaders replaces an exposed model's static upstream headers.
// They are sent on top of the provider's, so a model can narrow one.
func (a *Admin) setModelExtraHeaders(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	var sessionHeader string
	if provider, err := a.db.ProviderByID(model.ProviderID); err == nil {
		sessionHeader = provider.SessionHeader
	}
	headers, msg := parseExtraHeaders(r.PostForm["header_name"], r.PostForm["header_value"], sessionHeader)
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	if err := a.db.SetModelExtraHeaders(id, headers); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the headers.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "headers-saved"), http.StatusSeeOther)
}

// setModelReasoning replaces a manually added model's reasoning flag and
// effort levels. Catalog models get no form: refreshCatalog would overwrite
// the edit on the next page view.
func (a *Admin) setModelReasoning(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	reasoning, efforts, msg := parseModelReasoning(r.PostFormValue("reasoning") != "", r.PostForm["reasoning_effort"])
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	if err := a.db.SetModelReasoning(id, reasoning, efforts); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the reasoning.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "reasoning-saved"), http.StatusSeeOther)
}

// setModelLimits replaces a manually added model's context window and
// output cap. Catalog models get no form: refreshCatalog would overwrite
// the edit on the next page view.
func (a *Admin) setModelLimits(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	contextLength, maxOutputTokens, msg := parseModelLimits(r.PostFormValue("context_length"), r.PostFormValue("max_output_tokens"))
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	if err := a.db.SetModelLimits(id, contextLength, maxOutputTokens); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the limits.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "limits-saved"), http.StatusSeeOther)
}

// setModelTemperature replaces a model's default sampling temperature.
func (a *Admin) setModelTemperature(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := r.ParseForm(); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "Malformed form submission.")
		return
	}
	temperature, msg := parseModelTemperature(r.PostFormValue("temperature"))
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	if err := a.db.SetModelTemperature(id, temperature); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the temperature.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "temperature-saved"), http.StatusSeeOther)
}

// parseModelTemperature reads the model's default sampling temperature. Blank
// clears it; a number must be within the range OpenAI-compatible providers
// accept.
func parseModelTemperature(value string) (*float64, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, ""
	}
	temperature, err := strconv.ParseFloat(value, 64)
	if err != nil || math.IsNaN(temperature) || math.IsInf(temperature, 0) || temperature < 0 || temperature > 2 {
		return nil, "Temperature must be a number from 0 to 2, or blank for no default."
	}
	return &temperature, ""
}

// parseModelLimits reads the context and output-cap fields shared by the
// typed-ID expose form and the limits edit form. Blank means unknown (0), the
// value goro already stores and omits from /v1/models; a manual provider's own
// /models list fills a blank one on the next models view.
func parseModelLimits(contextValue, outputValue string) (int, int, string) {
	contextLength, msg := parseTokenLimit(contextValue, "Context")
	if msg != "" {
		return 0, 0, msg
	}
	maxOutputTokens, msg := parseTokenLimit(outputValue, "Output cap")
	if msg != "" {
		return 0, 0, msg
	}
	return contextLength, maxOutputTokens, ""
}

func parseTokenLimit(value, label string) (int, string) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, ""
	}
	n, err := strconv.Atoi(value)
	if err != nil || n < 0 {
		return 0, label + " must be a whole number of tokens, or blank if unknown."
	}
	return n, ""
}

// parseModelReasoning reads the reasoning checkbox and levels text shared by
// the typed-ID expose form and the reasoning edit form. Naming levels implies
// reasoning, so a form that fills them in needs no second gesture; levels are
// deduplicated in order and must be single tokens a harness can send back.
func parseModelReasoning(checked bool, values []string) (bool, []string, string) {
	var efforts []string
	for _, level := range parseCommaList(values) {
		if !validHeaderValue(level) || strings.ContainsAny(level, " \t\r\n\v\f") {
			return false, nil, "A reasoning level cannot contain spaces."
		}
		if !slices.Contains(efforts, level) {
			efforts = append(efforts, level)
		}
	}
	return checked || len(efforts) > 0, efforts, ""
}

// parseSessionHeader reads the provider form's session header name: the header
// the proxy copies the conversation session id into. Blank means the provider
// needs none; a name Goro sets itself cannot be chosen.
func parseSessionHeader(r *http.Request) (string, string) {
	name := strings.TrimSpace(r.PostFormValue("session_header"))
	if name == "" {
		return "", ""
	}
	if !validHeaderName(name) {
		return "", "The session header needs a valid header name."
	}
	switch http.CanonicalHeaderKey(name) {
	case "Authorization", "Content-Type":
		return "", name + " is set by Goro and cannot be used as the session header."
	}
	return name, ""
}

// parseExtraHeaders reads the edit form's name/value row pairs. A row with both
// fields blank is an untouched row, not a header, so it is dropped. Only
// literal values are accepted: a value generated per request needs code.
// sessionHeader is the provider's session header, which Goro generates itself.
func parseExtraHeaders(names, values []string, sessionHeader string) (map[string]string, string) {
	if len(names) != len(values) {
		return nil, "Malformed header rows."
	}
	var headers map[string]string
	seen := make(map[string]bool, len(names))
	for i, name := range names {
		name, value := strings.TrimSpace(name), strings.TrimSpace(values[i])
		if name == "" && value == "" {
			continue
		}
		if !validHeaderName(name) {
			return nil, fmt.Sprintf("Header row %d needs a valid name.", i+1)
		}
		canonical := http.CanonicalHeaderKey(name)
		if seen[canonical] {
			return nil, name + " appears more than once."
		}
		seen[canonical] = true
		switch canonical {
		case "Authorization", "Content-Type":
			return nil, name + " is set by Goro and cannot be overridden."
		}
		if sessionHeader != "" && canonical == http.CanonicalHeaderKey(sessionHeader) {
			return nil, name + " is set by Goro and cannot be overridden."
		}
		if !validHeaderValue(value) {
			return nil, "The value of " + name + " contains a control character."
		}
		if headers == nil {
			headers = make(map[string]string)
		}
		headers[name] = value
	}
	return headers, ""
}

// validHeaderName reports whether name is an RFC 7230 token.
func validHeaderName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		if 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z' || '0' <= c && c <= '9' ||
			strings.ContainsRune("!#$%&'*+-.^_`|~", rune(c)) {
			continue
		}
		return false
	}
	return name != ""
}

// validHeaderValue rejects the bytes that would split a header on the wire.
func validHeaderValue(value string) bool {
	for i := 0; i < len(value); i++ {
		c := value[i]
		if (c < 0x20 && c != '\t') || c == 0x7f {
			return false
		}
	}
	return true
}

// parseCommaList accepts both repeated form values (checkboxes) and one
// comma-separated field (the edit forms), trimming blanks.
func parseCommaList(values []string) []string {
	var out []string
	for _, value := range values {
		for slug := range strings.SplitSeq(value, ",") {
			if slug = strings.TrimSpace(slug); slug != "" {
				out = append(out, slug)
			}
		}
	}
	return out
}

// createProvider seals the key and stores the provider. A posted dev_id takes
// name, slug, base URL and kind from the models.dev snapshot.
func (a *Admin) createProvider(w http.ResponseWriter, r *http.Request) {
	devID := formValue(r, "dev_id")
	name := formValue(r, "name")
	slug := formValue(r, "slug")
	baseURL := formValue(r, "base_url")
	kind := formValue(r, "kind")
	apiKey := formValue(r, "api_key")

	if devID != "" {
		dev, ok := a.dev.Provider(devID)
		if !ok {
			a.renderProviders(w, http.StatusBadRequest, r, "Unknown models.dev provider.")
			return
		}
		name, slug, baseURL, kind = dev.Name, dev.ID, dev.API, dev.Kind()
	}
	if msg := validateProvider(name, slug, baseURL, kind, devID != "", a.allowPrivateProviders); msg != "" {
		// The snapshot filter only checks api and npm, so the fields it supplies
		// are validated like typed ones.
		if devID != "" {
			msg = "That models.dev entry cannot be used. " + msg
		}
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	sessionHeader, msg := parseSessionHeader(r)
	if msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}
	if apiKey == "" {
		a.renderProviders(w, http.StatusBadRequest, r, "An API key is required.")
		return
	}

	sealed, err := a.cipher.Seal([]byte(apiKey))
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot encrypt the API key.")
		return
	}
	// One INSERT, flag included: a follow-up UPDATE could fail and leave a
	// provider the page reported as unsaved.
	if _, err := a.db.CreateProvider(storage.Provider{
		Name:          name,
		Slug:          slug,
		BaseURL:       strings.TrimSuffix(baseURL, "/"),
		Kind:          kind,
		DevID:         devID,
		APIKeyEnc:     sealed,
		SessionHeader: sessionHeader,
	}); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, saveError(err, "That slug is already in use."))
		return
	}
	actor, _ := userFrom(r)
	log.Printf("goro: admin %q created provider %q", actor.Username, slug)
	http.Redirect(w, r, okWith("/admin/providers", "provider-added"), http.StatusSeeOther)
}

// toggleProvider flips a provider's enabled flag. Its models stay configured
// but vanish from /v1/models and fail routing until re-enabled.
func (a *Admin) toggleProvider(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	if err := a.db.ToggleProviderEnabled(id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
			return
		}
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot change that provider.")
		return
	}
	actor, _ := userFrom(r)
	log.Printf("goro: admin %q toggled provider id=%d", actor.Username, id)
	http.Redirect(w, r, okWith("/admin/providers", "provider-toggled"), http.StatusSeeOther)
}

// deleteProvider removes a provider and its models.
func (a *Admin) deleteProvider(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	if err := a.db.DeleteProvider(id); err != nil {
		if errors.Is(err, storage.ErrNotFound) {
			a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
			return
		}
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot delete that provider.")
		return
	}
	actor, _ := userFrom(r)
	a.manual.forget(id)
	log.Printf("goro: admin %q deleted provider id=%d", actor.Username, id)
	http.Redirect(w, r, okWith("/admin/providers", "provider-deleted"), http.StatusSeeOther)
}

// providerModelsPage shows the upstream catalog for a provider.
func (a *Admin) providerModelsPage(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	provider, err := a.db.ProviderByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	a.renderModels(w, http.StatusOK, r, provider, "", r.URL.Query().Get("ep"))
}

// renderModels renders the catalog page for one provider.
func (a *Admin) renderModels(w http.ResponseWriter, status int, r *http.Request, provider storage.Provider, errMsg, endpointFor string) {
	user, _ := userFrom(r)
	data := modelsData{Provider: provider, Err: errMsg, EndpointFor: endpointFor, Manual: map[int64]bool{}, TempSupport: map[int64]string{}}

	if models, err := a.db.ListModels(false); err == nil {
		for _, m := range models {
			if m.ProviderID == provider.ID {
				data.Models = append(data.Models, m)
			}
		}
	}

	if provider.DevID == "" {
		// A manually entered provider has no models.dev entry, so read its own
		// /models endpoint with its stored API key. Its models stay editable:
		// no snapshot entry overwrites their reasoning or token limits.
		for _, m := range data.Models {
			data.Manual[m.ID] = true
		}
		if apiKey, err := a.cipher.Open(provider.APIKeyEnc); err != nil {
			if data.Err == "" {
				data.Err = "Cannot decrypt the provider API key."
				status = http.StatusInternalServerError
			}
		} else {
			// Never wait on the provider: a slow or hung one would stall the page.
			cached, cachedErr, ok := a.manual.get(provider.ID)
			if !ok {
				data.Notice = loadingMsg
				data.Loading = true
			}
			// The first view starts the fetch; later views render the cached
			// list and refresh it out of the way. The TTL and the retry floor
			// keep the provider off every request.
			a.manual.refreshInBackground(provider.ID, provider.BaseURL, string(apiKey), a.allowPrivateProviders)
			data.Upstream = cached
			a.refreshManualPrices(data.Models, cached)
			if cachedErr != nil && data.Err == "" {
				data.Err = "Cannot reach the provider's model list: " + cachedErr.Error()
			}
		}
	} else {
		// The catalog is a cached snapshot; refresh it in the background on every
		// view. The source rate-limits itself, so this only refetches an expired or
		// failed snapshot instead of waiting for the next 12h tick.
		a.dev.RefreshInBackground()
		noCatalog := false
		switch {
		case a.dev.Empty():
			data.Notice = notLoadedMsg
		default:
			if dev, ok := a.dev.Provider(provider.DevID); ok {
				data.Upstream = dev.Models
				a.refreshCatalog(data.Models, dev.Models)
				for _, m := range data.Models {
					i := slices.IndexFunc(dev.Models, func(u catalog.DevModel) bool { return u.ID == m.UpstreamID })
					if i < 0 {
						data.Manual[m.ID] = true
						continue
					}
					if dev.Models[i].Temperature != nil {
						support := "not supported"
						if *dev.Models[i].Temperature {
							support = "supported"
						}
						data.TempSupport[m.ID] = support
					}
				}
			} else {
				data.Notice = notLinkedMsg
				noCatalog = true
			}
		}
		if noCatalog {
			for _, m := range data.Models {
				data.Manual[m.ID] = true
			}
		}
	}

	if endpointFor != "" && provider.Kind == "openrouter" {
		if endpoints, err := catalog.OpenRouterEndpointsAt(r.Context(), a.openRouterBase, endpointFor); err == nil {
			data.Endpoints = endpoints
		} else if data.Err == "" {
			data.Err = "Cannot load upstream providers for " + endpointFor + ": " + err.Error()
		}
	}

	a.render(w, status, "models.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(a.sessionToken(r)),
		Active: "providers",
		Flash:  a.flash(r),
		Error:  data.Err,
		Data:   data,
	})
}

// refreshCatalog records the upstream pricing, token limits and reasoning of
// every exposed model. SavePrices is a no-op when nothing changed, so this
// keeps the audit trail current without writing duplicates. The metadata rides
// along here because this is the only place goro sees the snapshot's models.
//
// shortcut: these are the model-level figures, which can exceed what a pinned
// allowlist endpoint accepts (endpoints differ); go per-endpoint if a harness
// ever needs an exact number.
func (a *Admin) refreshCatalog(exposed []storage.Model, upstream []catalog.DevModel) {
	for _, m := range exposed {
		i := slices.IndexFunc(upstream, func(u catalog.DevModel) bool { return u.ID == m.UpstreamID })
		if i < 0 {
			continue
		}
		u := upstream[i]
		if err := a.db.SavePrices(m.ID, u.Prices); err != nil {
			log.Printf("goro: refresh prices for %s: %v", m.Alias, err)
		}
		// An entry without a limit block reports 0/0, and one with a single
		// figure reports 0 for the other, so only a non-zero snapshot figure
		// may replace a stored one.
		contextLength, maxOutputTokens := m.ContextLength, m.MaxOutputTokens
		if u.ContextLength != 0 {
			contextLength = u.ContextLength
		}
		if u.MaxOutputTokens != 0 {
			maxOutputTokens = u.MaxOutputTokens
		}
		if contextLength != m.ContextLength || maxOutputTokens != m.MaxOutputTokens {
			if err := a.db.SetModelLimits(m.ID, contextLength, maxOutputTokens); err != nil {
				log.Printf("goro: refresh limits for %s: %v", m.Alias, err)
			}
		}
		if m.Reasoning != u.Reasoning || !slices.Equal(m.ReasoningEffort, u.Effort) {
			if err := a.db.SetModelReasoning(m.ID, u.Reasoning, u.Effort); err != nil {
				log.Printf("goro: refresh reasoning for %s: %v", m.Alias, err)
			}
		}
	}
}

// refreshManualPrices re-reads a manual provider's /models prices for its
// exposed models, and fills a token limit that is still unknown. Unlike
// refreshCatalog it never replaces a stored figure: a manual model's reasoning
// and limits stay as the admin edited them.
func (a *Admin) refreshManualPrices(exposed []storage.Model, upstream []catalog.DevModel) {
	for _, m := range exposed {
		i := slices.IndexFunc(upstream, func(u catalog.DevModel) bool { return u.ID == m.UpstreamID })
		if i < 0 {
			continue
		}
		u := upstream[i]
		if err := a.db.SavePrices(m.ID, u.Prices); err != nil {
			log.Printf("goro: refresh prices for %s: %v", m.Alias, err)
		}
		// An unset limit is "unknown", not an edit, so the list may fill it.
		contextLength, maxOutputTokens := m.ContextLength, m.MaxOutputTokens
		if contextLength == 0 {
			contextLength = u.ContextLength
		}
		if maxOutputTokens == 0 {
			maxOutputTokens = u.MaxOutputTokens
		}
		if contextLength != m.ContextLength || maxOutputTokens != m.MaxOutputTokens {
			if err := a.db.SetModelLimits(m.ID, contextLength, maxOutputTokens); err != nil {
				log.Printf("goro: refresh limits for %s: %v", m.Alias, err)
			}
		}
	}
}

// createModel exposes an upstream model under an alias, snapshotting its prices.
func (a *Admin) createModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}
	provider, err := a.db.ProviderByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown provider.")
		return
	}

	upstreamID := formValue(r, "upstream_id")
	alias := formValue(r, "alias")
	if upstreamID == "" || alias == "" {
		a.renderModels(w, http.StatusBadRequest, r, provider, "Upstream model and alias are required.", "")
		return
	}

	if err := r.ParseForm(); err != nil {
		a.renderModels(w, http.StatusBadRequest, r, provider, "Malformed form submission.", "")
		return
	}
	allowlist := parseCommaList(r.PostForm["allowlist"])
	headers, msg := parseExtraHeaders(r.PostForm["header_name"], r.PostForm["header_value"], provider.SessionHeader)
	if msg != "" {
		a.renderModels(w, http.StatusBadRequest, r, provider, msg, "")
		return
	}
	reasoning, efforts, msg := parseModelReasoning(r.PostFormValue("reasoning") != "", r.PostForm["reasoning_effort"])
	if msg != "" {
		a.renderModels(w, http.StatusBadRequest, r, provider, msg, "")
		return
	}
	contextLength, maxOutputTokens, msg := parseModelLimits(r.PostFormValue("context_length"), r.PostFormValue("max_output_tokens"))
	if msg != "" {
		a.renderModels(w, http.StatusBadRequest, r, provider, msg, "")
		return
	}

	model, err := a.db.CreateModel(provider.ID, upstreamID, alias, allowlist)
	if err != nil {
		a.renderModels(w, http.StatusBadRequest, r, provider, saveError(err, "That alias is already in use."), "")
		return
	}
	if err := a.db.SetModelExtraHeaders(model.ID, headers); err != nil {
		a.renderModels(w, http.StatusInternalServerError, r, provider, "Cannot save the headers.", "")
		return
	}

	// Snapshot the pricing, limits and reasoning the catalog reports, so
	// historical cost stays correct after the upstream changes prices. A typed
	// ID the snapshot lacks saves nothing; a later refresh fills it in if it
	// appears there. For such an ID the typed form's reasoning levels and
	// token limits are the only source, so they are saved instead — and a
	// catalog entry still wins over the form, since the refresh would
	// overwrite the form's values. A manual provider has no snapshot, so its
	// own /models endpoint supplies prices and limits when it lists the model.
	inCatalog := false
	limitsSaved := false
	if provider.DevID != "" {
		if dev, ok := a.dev.Provider(provider.DevID); ok {
			if i := slices.IndexFunc(dev.Models, func(m catalog.DevModel) bool { return m.ID == upstreamID }); i >= 0 {
				inCatalog = true
				u := dev.Models[i]
				if err := a.db.SavePrices(model.ID, u.Prices); err != nil {
					log.Printf("goro: save prices for %s: %v", alias, err)
				}
				if err := a.db.SetModelLimits(model.ID, u.ContextLength, u.MaxOutputTokens); err != nil {
					log.Printf("goro: save limits for %s: %v", alias, err)
				}
				if err := a.db.SetModelReasoning(model.ID, u.Reasoning, u.Effort); err != nil {
					log.Printf("goro: save reasoning for %s: %v", alias, err)
				}
			}
		}
	} else {
		// Match against the list the models page cached. Its first fetch may
		// still be running, so an early add matches nothing and leaves the
		// prices and limits unknown; the next page view, where every add
		// redirects, fills them from the list.
		if upstream, _, ok := a.manual.get(provider.ID); ok {
			if i := slices.IndexFunc(upstream, func(m catalog.DevModel) bool { return m.ID == upstreamID }); i >= 0 {
				u := upstream[i]
				if err := a.db.SavePrices(model.ID, u.Prices); err != nil {
					log.Printf("goro: save prices for %s: %v", alias, err)
				}
				context, output := contextLength, maxOutputTokens
				// A typed figure is the admin's choice and wins over the list,
				// the same rule refreshManualPrices applies later.
				if context == 0 {
					context = u.ContextLength
				}
				if output == 0 {
					output = u.MaxOutputTokens
				}
				if context != 0 || output != 0 {
					if err := a.db.SetModelLimits(model.ID, context, output); err != nil {
						log.Printf("goro: save limits for %s: %v", alias, err)
					}
					limitsSaved = true
				}
			}
		}
	}
	if !inCatalog && reasoning {
		if err := a.db.SetModelReasoning(model.ID, reasoning, efforts); err != nil {
			log.Printf("goro: save reasoning for %s: %v", alias, err)
		}
	}
	if !inCatalog && !limitsSaved && (contextLength != 0 || maxOutputTokens != 0) {
		if err := a.db.SetModelLimits(model.ID, contextLength, maxOutputTokens); err != nil {
			log.Printf("goro: save limits for %s: %v", alias, err)
		}
	}

	http.Redirect(w, r, okWith("/admin/providers/"+itoa(provider.ID)+"/models", "model-added"), http.StatusSeeOther)
}

// toggleModel flips a model's enabled flag.
func (a *Admin) toggleModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := a.db.ToggleModelEnabled(id); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot change that model.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "model-toggled"), http.StatusSeeOther)
}

// deleteModel removes an alias.
func (a *Admin) deleteModel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	model, err := a.db.ModelByID(id)
	if err != nil {
		a.renderProviders(w, http.StatusNotFound, r, "Unknown model.")
		return
	}
	if err := a.db.DeleteModel(id); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot delete that model.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "model-deleted"), http.StatusSeeOther)
}

// RefreshPrices re-reads the models.dev snapshot and updates every linked
// provider's exposed models' price snapshots, token limits and reasoning. main
// runs it at startup and on a ticker, so prices cannot silently go stale.
func (a *Admin) RefreshPrices(ctx context.Context) {
	if err := a.dev.Refresh(ctx); err != nil {
		log.Printf("goro: refresh prices: %v", err)
	}
	providers, err := a.db.ListProviders()
	if err != nil {
		log.Printf("goro: refresh prices: %v", err)
		return
	}
	models, err := a.db.ListModels(false)
	if err != nil {
		log.Printf("goro: refresh prices: %v", err)
		return
	}
	for _, p := range providers {
		if p.DevID == "" {
			continue
		}
		dev, ok := a.dev.Provider(p.DevID)
		if !ok {
			continue
		}
		var exposed []storage.Model
		for _, m := range models {
			if m.ProviderID == p.ID {
				exposed = append(exposed, m)
			}
		}
		if len(exposed) == 0 {
			continue
		}
		a.refreshCatalog(exposed, dev.Models)
	}
}
