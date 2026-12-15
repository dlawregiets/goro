// Package catalog serves the models.dev snapshot and queries OpenRouter's
// per-model endpoints.
package catalog

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/dlawregiets/goro/internal/netguard"
	"github.com/dlawregiets/goro/internal/storage"
)

// timeout bounds a catalog fetch; the snapshot and endpoint lookups it covers
// are not hot path.
const timeout = 15 * time.Second

// catalogClient does not follow redirects: an upstream must not be able to aim
// goro's snapshot fetch or endpoint lookup at another server. It also refuses
// private/reserved dial targets and ignores HTTP_PROXY from the environment:
// these fetches go to fixed public endpoints only.
var catalogClient = &http.Client{
	Transport:     catalogTransport(),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func catalogTransport() *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = netguard.DialContext(false)
	return transport
}

// escapeModelPath escapes a model id for use as URL path segments. Slashes
// stay (model ids contain them), but "." and ".." segments are encoded so a
// crafted id cannot traverse to a different endpoint on the same host.
func escapeModelPath(modelID string) string {
	parts := strings.Split(modelID, "/")
	for i, part := range parts {
		if part == "." || part == ".." {
			parts[i] = strings.ReplaceAll(part, ".", "%2E")
		} else {
			parts[i] = url.PathEscape(part)
		}
	}
	return strings.Join(parts, "/")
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
	CacheWrite string `json:"input_cache_write"`
}

// prices converts the string-encoded prices to float64, reporting which
// prices the upstream actually published: an explicit "0" is a known free
// price, an empty or unparseable field is an unknown one.
func (p priceStrings) prices() storage.Prices {
	prompt, promptKnown := parsePriceKnown(p.Prompt)
	completion, completionKnown := parsePriceKnown(p.Completion)
	cacheRead, cacheReadKnown := parsePriceKnown(p.CacheRead)
	cacheWrite, cacheWriteKnown := parsePriceKnown(p.CacheWrite)
	return storage.Prices{
		Prompt:          prompt,
		Completion:      completion,
		CacheRead:       cacheRead,
		CacheWrite:      cacheWrite,
		Known:           promptKnown || completionKnown || cacheReadKnown || cacheWriteKnown,
		CacheReadKnown:  cacheReadKnown,
		CacheWriteKnown: cacheWriteKnown,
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
	url := strings.TrimSuffix(baseURL, "/") + "/models/" + escapeModelPath(modelID) + "/endpoints"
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
