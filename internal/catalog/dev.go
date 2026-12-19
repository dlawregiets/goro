package catalog

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/dlawregiets/goro/internal/storage"
)

// DefaultURL is models.dev's whole-catalog snapshot: one document with every
// provider and model it knows, refreshed upstream frequently.
const DefaultURL = "https://models.dev/api.json"

const (
	// devTTL is how long a fetched snapshot is served before a refresh.
	devTTL = 12 * time.Hour
	// devRetry is the floor between failed snapshot fetches, so a broken
	// upstream is not hit on every admin page view.
	devRetry = 5 * time.Minute
)

// devNPM lists the npm packages whose providers speak a wire protocol goro
// proxies; the snapshot's other providers are native SDKs with no usable base
// URL.
var devNPM = []string{
	"@ai-sdk/openai-compatible",
	"@ai-sdk/openai",
	"@openrouter/ai-sdk-provider",
}

// DevModel is one model in the models.dev snapshot.
type DevModel struct {
	ID              string
	Prices          storage.Prices
	ContextLength   int
	MaxOutputTokens int
	Reasoning       bool
	Effort          []string
	// Temperature reports whether the model accepts a sampling temperature;
	// nil when the snapshot does not say.
	Temperature *bool
}

// TemperatureSupport names the snapshot's temperature support: "supported" or
// "not supported", or "" when the snapshot does not say.
func (m DevModel) TemperatureSupport() string {
	switch {
	case m.Temperature == nil:
		return ""
	case *m.Temperature:
		return "supported"
	default:
		return "not supported"
	}
}

// DevProvider is one provider in the models.dev snapshot.
type DevProvider struct {
	ID     string
	Name   string
	API    string
	NPM    string
	Models []DevModel
}

// Kind is the wire protocol goro proxies this provider with, derived from the
// snapshot's npm package so the picker never asks for it.
func (p DevProvider) Kind() string {
	if p.NPM == "@openrouter/ai-sdk-provider" {
		return "openrouter"
	}
	return "openai"
}

// devCost mirrors models.dev's cost block, in dollars per million tokens.
type devCost struct {
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cache_read"`
	CacheWrite *float64 `json:"cache_write"`
}

// prices converts the per-million costs to the per-token storage form. An
// absent cost block stays unknown, as does an absent cache_read or cache_write.
func (c *devCost) prices() storage.Prices {
	// shortcut: the snapshot also publishes tiers, context_over_200k and
	// per-reasoning-token prices; goro bills none of those, so they stay
	// undecoded. Upgrade when cost accuracy for them is wanted.
	const million = 1e6
	if c == nil {
		return storage.Prices{}
	}
	p := storage.Prices{
		Prompt:     c.Input / million,
		Completion: c.Output / million,
		Known:      true,
	}
	if c.CacheRead != nil {
		p.CacheRead = *c.CacheRead / million
		p.CacheReadKnown = true
	}
	if c.CacheWrite != nil {
		p.CacheWrite = *c.CacheWrite / million
		p.CacheWriteKnown = true
	}
	return p
}

// devModel mirrors one entry of a provider's models object.
type devModel struct {
	ID               string `json:"id"`
	Reasoning        bool   `json:"reasoning"`
	Temperature      *bool  `json:"temperature"`
	ReasoningOptions []struct {
		Type   string   `json:"type"`
		Values []string `json:"values"`
	} `json:"reasoning_options"`
	Limit struct {
		Context int `json:"context"`
		Output  int `json:"output"`
	} `json:"limit"`
	Cost *devCost `json:"cost"`
}

// model converts the wire shape to the snapshot shape. Only the effort
// reasoning style maps to a level list; a toggle contributes nothing.
func (m devModel) model() DevModel {
	var effort []string
	for _, opt := range m.ReasoningOptions {
		if opt.Type == "effort" {
			effort = append(effort, opt.Values...)
		}
	}
	return DevModel{
		ID:              m.ID,
		Prices:          m.Cost.prices(),
		ContextLength:   m.Limit.Context,
		MaxOutputTokens: m.Limit.Output,
		Reasoning:       m.Reasoning,
		Effort:          effort,
		Temperature:     m.Temperature,
	}
}

// devProvider mirrors one entry of the snapshot's provider object.
type devProvider struct {
	ID     string              `json:"id"`
	Name   string              `json:"name"`
	API    string              `json:"api"`
	NPM    string              `json:"npm"`
	Models map[string]devModel `json:"models"`
}

// DevSource serves the models.dev snapshot from memory behind a TTL.
type DevSource struct {
	url string

	mu          sync.Mutex
	providers   []DevProvider
	byID        map[string]DevProvider
	fetchedAt   time.Time
	attemptedAt time.Time
}

// NewDevSource returns a source for the snapshot at url, empty until the first
// successful refresh.
func NewDevSource(url string) *DevSource {
	return &DevSource{url: url}
}

// Refresh fetches the snapshot when the cached one has expired. It returns
// before fetching when the snapshot is fresh, and when the previous fetch
// attempt failed less than devRetry ago; a failed attempt keeps the old
// snapshot.
func (d *DevSource) Refresh(ctx context.Context) error {
	d.mu.Lock()
	if len(d.providers) > 0 && time.Since(d.fetchedAt) < devTTL {
		d.mu.Unlock()
		return nil
	}
	// The attempt is recorded before the fetch so a burst of callers cannot
	// each start their own download of the whole snapshot.
	if time.Since(d.attemptedAt) < devRetry {
		d.mu.Unlock()
		return nil
	}
	d.attemptedAt = time.Now()
	d.mu.Unlock()

	providers, byID, err := fetchDevSnapshot(ctx, d.url)
	if err != nil {
		return fmt.Errorf("fetch models.dev snapshot: %w", err)
	}

	d.mu.Lock()
	defer d.mu.Unlock()
	d.providers, d.byID, d.fetchedAt = providers, byID, time.Now()
	// A success clears the failed-attempt floor; the TTL guards from here. A
	// snapshot with no usable provider counts as a failure for that purpose:
	// the TTL needs a non-empty snapshot, so clearing the floor would let every
	// page view re-download it.
	if len(providers) > 0 {
		d.attemptedAt = time.Time{}
	}
	return nil
}

// Providers returns the filtered snapshot, empty until the first successful
// refresh. It is a shallow copy: the per-provider model slices are shared, so
// callers must not modify them.
func (d *DevSource) Providers() []DevProvider {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.providers)
}

// Provider returns one provider of the snapshot by its models.dev id.
func (d *DevSource) Provider(id string) (DevProvider, bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	p, ok := d.byID[id]
	return p, ok
}

// Empty reports whether no snapshot has been fetched yet.
func (d *DevSource) Empty() bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.providers) == 0
}

// RefreshInBackground refreshes without blocking the caller. getJSON's timeout
// bounds the fetch and the error is dropped because the old snapshot stands.
func (d *DevSource) RefreshInBackground() {
	go func() { _ = d.Refresh(context.Background()) }()
}

// fetchDevSnapshot downloads the snapshot and filters it to the providers goro
// can proxy, sorted by name with each provider's models sorted by id.
func fetchDevSnapshot(ctx context.Context, url string) ([]DevProvider, map[string]DevProvider, error) {
	var raw map[string]devProvider
	if err := getJSON(ctx, url, "", &raw); err != nil {
		return nil, nil, err
	}

	providers := make([]DevProvider, 0, len(raw))
	for _, p := range raw {
		if p.API == "" || !slices.Contains(devNPM, p.NPM) {
			continue
		}
		models := make([]DevModel, 0, len(p.Models))
		for _, m := range p.Models {
			models = append(models, m.model())
		}
		slices.SortFunc(models, func(a, b DevModel) int { return strings.Compare(a.ID, b.ID) })
		providers = append(providers, DevProvider{
			ID: p.ID, Name: p.Name, API: p.API, NPM: p.NPM, Models: models,
		})
	}
	slices.SortFunc(providers, func(a, b DevProvider) int { return strings.Compare(a.Name, b.Name) })

	byID := make(map[string]DevProvider, len(providers))
	for _, p := range providers {
		byID[p.ID] = p
	}
	return providers, byID, nil
}
