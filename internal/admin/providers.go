package admin

import (
	"errors"
	"log"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"goro/internal/catalog"
	"goro/internal/storage"
)

// providersData is the providers page payload.
type providersData struct {
	Providers []providerRow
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

	rows := make([]providerRow, 0, len(providers))
	for _, p := range providers {
		models, err := a.db.ListModels(false)
		if err != nil {
			a.render(w, http.StatusInternalServerError, "error.html", viewData{User: user, Error: "Cannot list models."})
			return
		}
		count := 0
		for _, m := range models {
			if m.ProviderID == p.ID {
				count++
			}
		}
		rows = append(rows, providerRow{Provider: p, Models: count})
	}

	a.render(w, status, "providers.html", viewData{
		User:   user,
		CSRF:   a.csrfToken(sessionToken(r)),
		Active: "providers",
		Error:  errMsg,
		Data:   providersData{Providers: rows},
	})
}

// validateProvider checks the create form.
func validateProvider(name, slug, baseURL, kind, apiKey string) string {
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
	if apiKey == "" {
		return "An API key is required."
	}
	return ""
}

// createProvider seals the key and stores the provider.
func (a *Admin) createProvider(w http.ResponseWriter, r *http.Request) {
	name := formValue(r, "name")
	slug := formValue(r, "slug")
	baseURL := formValue(r, "base_url")
	kind := formValue(r, "kind")
	apiKey := formValue(r, "api_key")

	if msg := validateProvider(name, slug, baseURL, kind, apiKey); msg != "" {
		a.renderProviders(w, http.StatusBadRequest, r, msg)
		return
	}

	sealed, err := a.cipher.Seal([]byte(apiKey))
	if err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot encrypt the API key.")
		return
	}
	if _, err := a.db.CreateProvider(name, slug, strings.TrimSuffix(baseURL, "/"), kind, sealed); err != nil {
		a.renderProviders(w, http.StatusBadRequest, r, "That slug is already in use.")
		return
	}
	http.Redirect(w, r, "/admin/providers", http.StatusSeeOther)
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
	http.Redirect(w, r, "/admin/providers", http.StatusSeeOther)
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
		Error:  data.Err,
		Data:   data,
	})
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
	allowlist := r.PostForm["allowlist"]

	model, err := a.db.CreateModel(provider.ID, upstreamID, alias, allowlist)
	if err != nil {
		a.renderModels(w, http.StatusBadRequest, r, provider, "That alias is already in use.", "")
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
			}
		}
	}

	http.Redirect(w, r, "/admin/providers/"+itoa(provider.ID)+"/models", http.StatusSeeOther)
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
	if err := a.db.SetModelEnabled(id, !model.Enabled); err != nil {
		a.renderProviders(w, http.StatusInternalServerError, r, "Cannot change that model.")
		return
	}
	http.Redirect(w, r, "/admin/providers/"+itoa(model.ProviderID)+"/models", http.StatusSeeOther)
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
	http.Redirect(w, r, "/admin/providers/"+itoa(model.ProviderID)+"/models", http.StatusSeeOther)
}
