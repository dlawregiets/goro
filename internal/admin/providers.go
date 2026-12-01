package admin

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/dlawregiets/goro/internal/catalog"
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

// modelsData is the per-provider model page payload.
type modelsData struct {
	Provider    storage.Provider
	Models      []storage.Model
	Upstream    []catalog.UpstreamModel
	Endpoints   []catalog.Endpoint
	EndpointFor string
	Err         string
}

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

	// The picker is a cached snapshot, so the first visit after a start shows it
	// empty and asks for a reload instead of waiting on the download.
	dev, devErr := a.dev.Providers(), ""
	if a.dev.Empty() {
		a.dev.RefreshInBackground()
		devErr = "The models.dev catalog is not loaded yet. Reload in a few seconds."
	}

	a.render(w, status, "providers.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "providers",
		Flash:  a.flash(r),
		Error:  errMsg,
		Data:   providersData{Providers: rows, Dev: dev, DevErr: devErr},
	})
}

// validateProvider checks the fields both provider forms share. The API key is
// not one of them: it is required on create and optional on edit.
func validateProvider(name, slug, baseURL, kind string) string {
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
	if kind != "openai" && kind != "openrouter" {
		return "Kind must be openai or openrouter."
	}
	return ""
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
		CSRF:   a.csrfToken(sessionToken(r)),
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

	name := formValue(r, "name")
	slug := formValue(r, "slug")
	baseURL := formValue(r, "base_url")
	kind := formValue(r, "kind")
	apiKey := formValue(r, "api_key")

	if msg := validateProvider(name, slug, baseURL, kind); msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}

	provider.Name = name
	provider.Slug = slug
	provider.BaseURL = strings.TrimSuffix(baseURL, "/")
	provider.Kind = kind
	provider.OpenCodeSession = wantsOpenCodeSession(r)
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
	http.Redirect(w, r, okWith("/admin/providers", "provider-updated"), http.StatusSeeOther)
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
	if err := a.db.SetModelAllowlist(id, parseAllowlist(r.PostForm["allowlist"])); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot update the allowlist.")
		return
	}
	http.Redirect(w, r, okWith("/admin/providers/"+itoa(model.ProviderID)+"/models", "allowlist-saved"), http.StatusSeeOther)
}

// wantsOpenCodeSession reports whether the form asked for the OpenCode header.
func wantsOpenCodeSession(r *http.Request) bool {
	return r.PostFormValue("opencode_session") != ""
}

// parseAllowlist accepts both repeated form values (checkboxes) and one
// comma-separated field (the edit form), trimming blanks.
func parseAllowlist(values []string) []string {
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
	if msg := validateProvider(name, slug, baseURL, kind); msg != "" {
		// The snapshot filter only checks api and npm, so the fields it supplies
		// are validated like typed ones.
		if devID != "" {
			msg = "That models.dev entry cannot be used. " + msg
		}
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
		Name:            name,
		Slug:            slug,
		BaseURL:         strings.TrimSuffix(baseURL, "/"),
		Kind:            kind,
		DevID:           devID,
		APIKeyEnc:       sealed,
		OpenCodeSession: wantsOpenCodeSession(r),
	}); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, saveError(err, "That slug is already in use."))
		return
	}
	http.Redirect(w, r, okWith("/admin/providers", "provider-added"), http.StatusSeeOther)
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
	data := modelsData{Provider: provider, Err: errMsg, EndpointFor: endpointFor}

	if models, err := a.db.ListModels(false); err == nil {
		for _, m := range models {
			if m.ProviderID == provider.ID {
				data.Models = append(data.Models, m)
			}
		}
	}

	apiKey, err := a.cipher.Open(provider.APIKeyEnc)
	if err != nil {
		data.Err = "Cannot decrypt the provider API key."
		a.render(w, http.StatusInternalServerError, "models.html", viewData{
			User: user, CSRF: a.csrfToken(sessionToken(r)), Active: "providers", Data: data,
		})
		return
	}

	if models, err := catalog.ListModels(r.Context(), provider.BaseURL, string(apiKey)); err == nil {
		data.Upstream = models
		a.refreshCatalog(data.Models, models)
	} else if data.Err == "" {
		data.Err = "Cannot reach the provider's model list: " + err.Error()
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
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "providers",
		Flash:  a.flash(r),
		Error:  data.Err,
		Data:   data,
	})
}

// refreshCatalog records the upstream pricing and token limits of every exposed
// model. SavePrices is a no-op when nothing changed, so this keeps the audit
// trail current without writing duplicates. The limits ride along here because
// this is the only place goro sees the upstream's model list.
//
// shortcut: these are the model-level figures, which can exceed what a pinned
// allowlist endpoint accepts (endpoints differ); go per-endpoint if a harness
// ever needs an exact number.
func (a *Admin) refreshCatalog(exposed []storage.Model, upstream []catalog.UpstreamModel) {
	for _, m := range exposed {
		for _, u := range upstream {
			if u.ID != m.UpstreamID {
				continue
			}
			if err := a.db.SavePrices(m.ID, u.Prices); err != nil {
				log.Printf("goro: refresh prices for %s: %v", m.Alias, err)
			}
			if m.ContextLength != u.ContextLength || m.MaxOutputTokens != u.MaxOutputTokens {
				if err := a.db.SetModelLimits(m.ID, u.ContextLength, u.MaxOutputTokens); err != nil {
					log.Printf("goro: refresh limits for %s: %v", m.Alias, err)
				}
			}
			break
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
	allowlist := parseAllowlist(r.PostForm["allowlist"])

	model, err := a.db.CreateModel(provider.ID, upstreamID, alias, allowlist)
	if err != nil {
		a.renderModels(w, http.StatusBadRequest, r, provider, saveError(err, "That alias is already in use."), "")
		return
	}

	// Snapshot the pricing the catalog reports, so historical cost stays
	// correct after the upstream changes prices.
	if apiKey, err := a.cipher.Open(provider.APIKeyEnc); err == nil {
		if models, err := catalog.ListModels(r.Context(), provider.BaseURL, string(apiKey)); err == nil {
			if i := slices.IndexFunc(models, func(m catalog.UpstreamModel) bool { return m.ID == upstreamID }); i >= 0 {
				if err := a.db.SavePrices(model.ID, models[i].Prices); err != nil {
					log.Printf("goro: save prices for %s: %v", alias, err)
				}
				if err := a.db.SetModelLimits(model.ID, models[i].ContextLength, models[i].MaxOutputTokens); err != nil {
					log.Printf("goro: save limits for %s: %v", alias, err)
				}
			}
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

// RefreshPrices re-reads every provider's catalog and updates the exposed
// models' price snapshots and token limits. The models page triggers it on
// demand; main also runs it periodically, so prices cannot silently go stale
// because nobody opened that page.
func (a *Admin) RefreshPrices(ctx context.Context) {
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
		var exposed []storage.Model
		for _, m := range models {
			if m.ProviderID == p.ID {
				exposed = append(exposed, m)
			}
		}
		if len(exposed) == 0 {
			continue
		}
		apiKey, err := a.cipher.Open(p.APIKeyEnc)
		if err != nil {
			log.Printf("goro: refresh prices for %s: %v", p.Slug, err)
			continue
		}
		upstream, err := catalog.ListModels(ctx, p.BaseURL, string(apiKey))
		if err != nil {
			log.Printf("goro: refresh prices for %s: %v", p.Slug, err)
			continue
		}
		a.refreshCatalog(exposed, upstream)
	}
}
