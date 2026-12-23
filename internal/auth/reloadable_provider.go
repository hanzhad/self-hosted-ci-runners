package auth

import (
	"os"
	"sync"
)

// ReloadableTokenProvider wraps a TokenProvider so it can be atomically swapped
// at runtime (for example during forge.github config hot-reload).
type ReloadableTokenProvider struct {
	mu       sync.RWMutex
	provider TokenProvider
}

// NewReloadableTokenProvider returns a ReloadableTokenProvider initialized with initial.
func NewReloadableTokenProvider(initial TokenProvider) *ReloadableTokenProvider {
	return &ReloadableTokenProvider{provider: initial}
}

// Replace atomically swaps the underlying TokenProvider.
func (r *ReloadableTokenProvider) Replace(next TokenProvider) {
	r.mu.Lock()
	r.provider = next
	r.mu.Unlock()
}

// Swap atomically replaces the underlying TokenProvider and returns the previous one.
func (r *ReloadableTokenProvider) Swap(next TokenProvider) TokenProvider {
	r.mu.Lock()
	prev := r.provider
	r.provider = next
	r.mu.Unlock()
	return prev
}

// GetToken delegates to the active TokenProvider.
func (r *ReloadableTokenProvider) GetToken(owner string) (string, error) {
	r.mu.RLock()
	p := r.provider
	r.mu.RUnlock()
	if p == nil {
		return "", os.ErrNotExist
	}
	return p.GetToken(owner)
}

// ListOwners delegates to the active TokenProvider.
func (r *ReloadableTokenProvider) ListOwners() ([]OwnerTokenMeta, error) {
	r.mu.RLock()
	p := r.provider
	r.mu.RUnlock()
	if p == nil {
		return nil, nil
	}
	return p.ListOwners()
}
