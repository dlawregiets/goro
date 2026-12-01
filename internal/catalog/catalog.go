// Package catalog serves the models.dev snapshot and queries OpenRouter's
// per-model endpoints.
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

// timeout bounds a catalog fetch; the snapshot and endpoint lookups it covers
// are not hot path.
const timeout = 15 * time.Second

// catalogClient does not follow redirects: an upstream must not be able to aim
// goro's snapshot fetch or endpoint lookup at another server.
var catalogClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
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
