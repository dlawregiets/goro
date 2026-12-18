// Package catalog serves the models.dev snapshot, reads a manual provider's
// /models endpoint, and queries OpenRouter's per-model endpoints.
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
// these fetches go to fixed public endpoints only. Manual provider /models
// fetches use catalogAllowPrivateClient when the operator allows private
// providers.
var catalogClient = &http.Client{
	Transport:     catalogTransport(false),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// catalogAllowPrivateClient is catalogClient for a manual provider whose base
// URL may be on a private network, when the operator enabled that.
var catalogAllowPrivateClient = &http.Client{
	Transport:     catalogTransport(true),
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

func catalogTransport(allowPrivate bool) *http.Transport {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	transport.DialContext = netguard.DialContext(allowPrivate)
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

// costPerMillion mirrors the pricing block gateways such as OpenCode publish.
// Its prices are in dollars per million tokens, unlike OpenRouter's per-token
// strings.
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
		Prompt:         c.Text.Input.Price / million,
		Completion:     c.Text.Output.Price / million,
		CacheRead:      c.Text.Input.Cache.Read / million,
		CacheReadKnown: c.Text.Input.Cache.Read != 0,
		// A cost block being present means the prices are published.
		Known: true,
		// shortcut: a gateway that publishes a 0 cache-read price means "not
		// published" here, because the block has no marker that distinguishes it
		// from a free one; such a provider bills cached tokens at the prompt
		// price. Switch if a gateway ever distinguishes free cache reads.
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

// ListModels fetches the model catalog from a manual provider's /models
// endpoint with its API key. Limits come under different names per vendor:
// OpenRouter uses context_length and top_provider.max_completion_tokens,
// DeepSeek context_window and max_output_tokens, models.dev-shaped gateways
// (OpenCode) limit.context and limit.output.
func ListModels(ctx context.Context, baseURL, apiKey string, allowPrivate ...bool) ([]DevModel, error) {
	client := catalogClient
	if len(allowPrivate) > 0 && allowPrivate[0] {
		client = catalogAllowPrivateClient
	}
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
	if err := getJSONWithClient(ctx, client, strings.TrimSuffix(baseURL, "/")+"/models", apiKey, &payload); err != nil {
		return nil, err
	}

	models := make([]DevModel, 0, len(payload.Data))
	for _, m := range payload.Data {
		// OpenRouter publishes per-token strings under pricing; models.dev-shaped
		// gateways publish per-million numbers under cost.
		prices := m.Pricing.prices()
		if m.Cost != nil && prices == (storage.Prices{}) {
			prices = m.Cost.prices()
		}
		models = append(models, DevModel{
			ID:              m.ID,
			Prices:          prices,
			ContextLength:   firstNonZero(m.ContextLength, m.ContextWindow, m.Limit.Context),
			MaxOutputTokens: firstNonZero(m.MaxOutputTokens, m.MaxCompletion, m.TopProvider.MaxCompletionTokens, m.Limit.Output, m.MaxTokens),
		})
	}
	return models, nil
}

// getJSON performs a GET and decodes a 2xx JSON response into out.
func getJSON(ctx context.Context, url, apiKey string, out any) error {
	return getJSONWithClient(ctx, catalogClient, url, apiKey, out)
}

// getJSONWithClient performs a GET with client and decodes a 2xx JSON response
// into out.
func getJSONWithClient(ctx context.Context, client *http.Client, url, apiKey string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	resp, err := client.Do(req)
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
