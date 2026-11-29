// Package catalog queries upstream providers for their model lists and pricing.
package catalog

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// timeout bounds a catalog lookup; these are UI-triggered, not hot path.
const timeout = 15 * time.Second

// catalogClient does not follow redirects: a provider base URL must not be able
// to aim goro's model listing (or the standing price refresh) at another
// server.
var catalogClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// UpstreamModel is one model offered by an upstream provider.
type UpstreamModel struct {
	ID              string
	Prices          storage.Prices
	ContextLength   int
	MaxOutputTokens int
}

// Endpoint is one upstream serving a specific OpenRouter model.
type Endpoint struct {
	ProviderSlug  string
	ProviderName  string
	Prices        storage.Prices
	Throughput    *float64
	ContextLength int
}

// priceStrings mirrors the string-encoded per-token prices upstreams return.
type priceStrings struct {
	Prompt     string `json:"prompt"`
	Completion string `json:"completion"`
	CacheRead  string `json:"input_cache_read"`
}

// prices converts the string-encoded prices to float64, reporting which
// prices the upstream actually published: an explicit "0" is a known free
// price, an empty or unparseable field is an unknown one.
func (p priceStrings) prices() storage.Prices {
	prompt, promptKnown := parsePriceKnown(p.Prompt)
	completion, completionKnown := parsePriceKnown(p.Completion)
	cacheRead, cacheKnown := parsePriceKnown(p.CacheRead)
	return storage.Prices{
		Prompt:         prompt,
		Completion:     completion,
		CacheRead:      cacheRead,
		Known:          promptKnown || completionKnown || cacheKnown,
		CacheReadKnown: cacheKnown,
	}
}

// parsePriceKnown parses a per-token price, reporting whether the upstream
// published one.
func parsePriceKnown(s string) (float64, bool) {
	if s == "" {
		return 0, false
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil || f < 0 {
		return 0, false
	}
	return f, true
}

// costPerMillion mirrors the models.dev pricing block that gateways such as
// OpenCode publish. Its prices are in dollars per million tokens, unlike
// OpenRouter's per-token strings.
type costPerMillion struct {
	Text struct {
		Input struct {
			Price float64 `json:"price"`
			Cache struct {
				Read float64 `json:"read"`
			} `json:"cache"`
		} `json:"input"`
		Output struct {
			Price float64 `json:"price"`
		} `json:"output"`
	} `json:"text"`
}

func (c costPerMillion) prices() storage.Prices {
	const million = 1e6
	return storage.Prices{
		Prompt:     c.Text.Input.Price / million,
		Completion: c.Text.Output.Price / million,
		CacheRead:  c.Text.Input.Cache.Read / million,
		// A cost block being present means the prices are published.
		Known: true,
		// shortcut: models.dev's cache.read has no "published" marker, so a 0
		// there keeps the prompt-price fallback; switch if a gateway ever
		// distinguishes free cache reads.
	}
}

// firstNonZero returns the first positive count, so an upstream may report its
// limits under any of the names in use in the wild.
func firstNonZero(counts ...int) int {
	for _, n := range counts {
		if n > 0 {
			return n
		}
	}
	return 0
}

// ListModels fetches the model catalog from an upstream's /models endpoint.
// Limits come under different names per vendor: OpenRouter uses context_length
// and top_provider.max_completion_tokens, DeepSeek context_window and
// max_output_tokens, models.dev-shaped gateways (OpenCode) limit.context and
// limit.output.
func ListModels(ctx context.Context, baseURL, apiKey string) ([]UpstreamModel, error) {
	var payload struct {
		Data []struct {
			ID              string          `json:"id"`
			ContextLength   int             `json:"context_length"`
			ContextWindow   int             `json:"context_window"`
			MaxOutputTokens int             `json:"max_output_tokens"`
			MaxCompletion   int             `json:"max_completion_tokens"`
			MaxTokens       int             `json:"max_tokens"`
			Pricing         priceStrings    `json:"pricing"`
			Cost            *costPerMillion `json:"cost"`
			Limit           struct {
				Context int `json:"context"`
				Output  int `json:"output"`
			} `json:"limit"`
			// OpenRouter puts the completion cap on the top provider.
			TopProvider struct {
				MaxCompletionTokens int `json:"max_completion_tokens"`
			} `json:"top_provider"`
		} `json:"data"`
	}
	if err := getJSON(ctx, strings.TrimSuffix(baseURL, "/")+"/models", apiKey, &payload); err != nil {
		return nil, err
	}

	models := make([]UpstreamModel, 0, len(payload.Data))
	for _, m := range payload.Data {
		// OpenRouter publishes per-token strings under pricing; models.dev-shaped
		// gateways publish per-million numbers under cost.
		prices := m.Pricing.prices()
		if m.Cost != nil && prices == (storage.Prices{}) {
			prices = m.Cost.prices()
		}
		models = append(models, UpstreamModel{
			ID:              m.ID,
			Prices:          prices,
			ContextLength:   firstNonZero(m.ContextLength, m.ContextWindow, m.Limit.Context),
			MaxOutputTokens: firstNonZero(m.MaxOutputTokens, m.MaxCompletion, m.TopProvider.MaxCompletionTokens, m.Limit.Output, m.MaxTokens),
		})
	}
	return models, nil
}

// OpenRouterEndpointsAt lists the providers serving an OpenRouter model, against
// an explicit API root.
func OpenRouterEndpointsAt(ctx context.Context, baseURL, modelID string) ([]Endpoint, error) {
	var payload struct {
		Data struct {
			Endpoints []struct {
				ProviderName      string       `json:"provider_name"`
				Tag               string       `json:"tag"`
				ContextLength     int          `json:"context_length"`
				Pricing           priceStrings `json:"pricing"`
				ThroughputLast30m *float64     `json:"throughput_last_30m"`
			} `json:"endpoints"`
		} `json:"data"`
	}
	url := strings.TrimSuffix(baseURL, "/") + "/models/" + modelID + "/endpoints"
	if err := getJSON(ctx, url, "", &payload); err != nil {
		return nil, err
	}

	endpoints := make([]Endpoint, 0, len(payload.Data.Endpoints))
	for _, e := range payload.Data.Endpoints {
		slug, _, _ := strings.Cut(e.Tag, "/")
		endpoints = append(endpoints, Endpoint{
			ProviderSlug:  slug,
			ProviderName:  e.ProviderName,
			Prices:        e.Pricing.prices(),
			Throughput:    e.ThroughputLast30m,
			ContextLength: e.ContextLength,
		})
	}
	return endpoints, nil
}

// getJSON performs a GET and decodes a 2xx JSON response into out.
func getJSON(ctx context.Context, url, apiKey string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := catalogClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("GET %s: %s: %s", url, resp.Status, snippet(body))
	}
	return json.Unmarshal(body, out)
}

// snippet trims an error body for the message, dropping a rune the cut split.
func snippet(body []byte) string {
	const limit = 200
	if len(body) > limit {
		return strings.ToValidUTF8(string(body[:limit]), "")
	}
	return string(body)
}
