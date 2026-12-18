package admin

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/dlawregiets/goro/internal/catalog"
)

const (
	// manualTTL is how long a manual provider's /models list is served before a
	// background refresh. Every model action redirects back to the models page,
	// so fetching on each view would hammer the provider and stall the page on
	// a slow one.
	manualTTL = 5 * time.Minute
	// manualRetry is the floor between failed fetches, so an unreachable
	// provider is not hit on every page view.
	manualRetry = time.Minute
)

// manualList caches a manually entered provider's /models list by provider id.
// The zero value is ready to use.
type manualList struct {
	mu      sync.Mutex
	entries map[int64]*manualEntry
}

type manualEntry struct {
	models      []catalog.DevModel
	err         error
	fetchedAt   time.Time // last successful fetch
	attemptedAt time.Time // last attempt, successful or not
}

// entry returns the provider's entry, creating it on first use. The caller holds
// m.mu.
func (m *manualList) entry(providerID int64) *manualEntry {
	if m.entries == nil {
		m.entries = make(map[int64]*manualEntry)
	}
	e, ok := m.entries[providerID]
	if !ok {
		e = &manualEntry{}
		m.entries[providerID] = e
	}
	return e
}

// get returns the last fetched list, the error of the last fetch, and whether
// anything was recorded for the provider yet.
func (m *manualList) get(providerID int64) ([]catalog.DevModel, error, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e, ok := m.entries[providerID]
	if !ok {
		return nil, nil, false
	}
	return e.models, e.err, true
}

// forget drops a provider's entry, for a provider deleted while cached.
func (m *manualList) forget(providerID int64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.entries, providerID)
}

// refresh fetches the provider's /models list when the cached one has expired,
// returning once per manualRetry. A failed fetch keeps the old list.
func (m *manualList) refresh(ctx context.Context, providerID int64, baseURL, apiKey string, allowPrivate bool) error {
	m.mu.Lock()
	e := m.entry(providerID)
	if e.err == nil && time.Since(e.fetchedAt) < manualTTL {
		m.mu.Unlock()
		return nil
	}
	// The attempt is recorded before the fetch so a burst of page views cannot
	// each start their own request to the provider.
	if time.Since(e.attemptedAt) < manualRetry {
		err := e.err
		m.mu.Unlock()
		return err
	}
	e.attemptedAt = time.Now()
	m.mu.Unlock()

	models, err := catalog.ListModels(ctx, baseURL, apiKey, allowPrivate)

	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil {
		// The caller's own cancellation is not the provider's failure: recording
		// it would show "context canceled" on the next view and block the retry.
		if ctx.Err() != nil {
			e.attemptedAt = time.Time{}
		} else {
			e.err = err
		}
		return fmt.Errorf("list provider models: %w", err)
	}
	e.models, e.err, e.fetchedAt = models, nil, time.Now()
	return nil
}

// refreshInBackground refreshes without blocking the caller: the page renders
// the cached list and the error is stored for the next view. ListModels bounds
// the fetch with its own timeout.
func (m *manualList) refreshInBackground(providerID int64, baseURL, apiKey string, allowPrivate bool) {
	go func() { _ = m.refresh(context.Background(), providerID, baseURL, apiKey, allowPrivate) }()
}
