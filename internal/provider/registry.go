package provider

import (
	"context"
	"fmt"
	"sort"
	"sync"

	"github.com/tyk-swe/xocode/internal/domain"
)

// Registry manages registered ProviderAdapter instances and passive health probing.
type Registry struct {
	mu       sync.RWMutex
	adapters map[domain.ProviderInstanceID]ProviderAdapter
}

// NewRegistry creates an empty provider adapter registry.
func NewRegistry() *Registry {
	return &Registry{
		adapters: make(map[domain.ProviderInstanceID]ProviderAdapter),
	}
}

// Register registers or replaces a ProviderAdapter under its InstanceID.
func (r *Registry) Register(adapter ProviderAdapter) error {
	if adapter == nil {
		return fmt.Errorf("cannot register nil provider adapter")
	}
	id := adapter.InstanceID()
	if id == "" {
		return fmt.Errorf("provider adapter must declare a non-empty instance id")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.adapters[id] = adapter
	return nil
}

// Unregister removes a provider adapter by instance ID.
func (r *Registry) Unregister(id domain.ProviderInstanceID) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.adapters, id)
}

// Get returns the ProviderAdapter registered for instanceID.
func (r *Registry) Get(instanceID domain.ProviderInstanceID) (ProviderAdapter, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	a, ok := r.adapters[instanceID]
	return a, ok
}

// MustGet returns the ProviderAdapter registered for instanceID or an error if missing.
func (r *Registry) MustGet(instanceID domain.ProviderInstanceID) (ProviderAdapter, error) {
	a, ok := r.Get(instanceID)
	if !ok {
		return nil, fmt.Errorf("provider instance %q is not registered", instanceID)
	}
	return a, nil
}

// List returns all registered adapters sorted deterministically by InstanceID.
func (r *Registry) List() []ProviderAdapter {
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := make([]ProviderAdapter, 0, len(r.adapters))
	for _, a := range r.adapters {
		out = append(out, a)
	}
	sort.Slice(out, func(i, j int) bool {
		return out[i].InstanceID() < out[j].InstanceID()
	})
	return out
}

// Capabilities returns the declared capabilities for instanceID.
func (r *Registry) Capabilities(instanceID domain.ProviderInstanceID) (domain.ProviderCapabilities, error) {
	a, err := r.MustGet(instanceID)
	if err != nil {
		return domain.ProviderCapabilities{}, err
	}
	return a.Capabilities(), nil
}

// Probe runs a passive probe on a single registered provider instance.
func (r *Registry) Probe(ctx context.Context, instanceID domain.ProviderInstanceID) (ProbeResult, error) {
	a, err := r.MustGet(instanceID)
	if err != nil {
		return ProbeResult{}, err
	}
	return a.Probe(ctx), nil
}

// ProbeAll runs passive probes concurrently for all registered providers and returns results sorted by InstanceID.
func (r *Registry) ProbeAll(ctx context.Context) []ProbeResult {
	adapters := r.List()
	results := make([]ProbeResult, len(adapters))
	var wg sync.WaitGroup
	for i, adapter := range adapters {
		wg.Add(1)
		go func(idx int, a ProviderAdapter) {
			defer wg.Done()
			results[idx] = a.Probe(ctx)
		}(i, adapter)
	}
	wg.Wait()
	return results
}
