package auth

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
)

// ErrTokenNotFound indicates a TokenProvider has no credential configured for the requested owner.
var ErrTokenNotFound = errors.New("token not found")

// ErrGitReadPermissionMissing indicates a credential lacks repository read permission for git-seed.
var ErrGitReadPermissionMissing = errors.New("credential lacks repository read permission for git-seed")

// GitReadTokenProvider supplies tokens verified to have repository read permission for git-seed.
type GitReadTokenProvider interface {
	GetGitReadToken(owner, repo string) (string, error)
}

var (
	_ TokenProvider        = (*CompositeTokenProvider)(nil)
	_ GitReadTokenProvider = (*CompositeTokenProvider)(nil)
)

// CompositeTokenProvider chains multiple TokenProvider implementations in priority order.
type CompositeTokenProvider struct{ providers []TokenProvider }

// NewCompositeTokenProvider returns a CompositeTokenProvider querying non-nil providers in order.
func NewCompositeTokenProvider(providers ...TokenProvider) *CompositeTokenProvider {
	filtered := make([]TokenProvider, 0, len(providers))
	for _, p := range providers {
		if p != nil {
			filtered = append(filtered, p)
		}
	}
	return &CompositeTokenProvider{providers: filtered}
}

// GetToken returns the first non-empty token supplied by configured providers.
// Fatal security and validation errors stop fallback immediately.
func (c *CompositeTokenProvider) GetToken(owner string) (string, error) {
	if len(c.providers) == 0 {
		return "", fmt.Errorf("no token providers configured for owner %q", owner)
	}
	var errs []error
	for _, p := range c.providers {
		tok, err := p.GetToken(owner)
		if err == nil && strings.TrimSpace(tok) != "" {
			return tok, nil
		}
		if err == nil {
			errs = append(errs, ErrTokenNotFound)
		} else if isFatalTokenProviderError(err) {
			return "", err
		} else {
			errs = append(errs, err)
		}
	}
	return "", fmt.Errorf("no token provider supplied a token for owner %q: %w", owner, errors.Join(errs...))
}

// GetGitReadToken returns the first non-empty token authorized for git read operations.
// It prefers providers implementing GitReadTokenProvider and falls through on missing
// git-read permissions or non-fatal missing-token errors while stopping on fatal errors.
func (c *CompositeTokenProvider) GetGitReadToken(owner, repo string) (string, error) {
	if len(c.providers) == 0 {
		return "", fmt.Errorf("no token providers configured for %s/%s", owner, repo)
	}
	var errs []error
	for _, p := range c.providers {
		var tok string
		var err error
		if gp, ok := p.(GitReadTokenProvider); ok {
			tok, err = gp.GetGitReadToken(owner, repo)
		} else {
			tok, err = p.GetToken(owner)
		}
		if err == nil && strings.TrimSpace(tok) != "" {
			return tok, nil
		}
		if err == nil {
			errs = append(errs, ErrTokenNotFound)
		} else if isFatalTokenProviderError(err) {
			return "", err
		} else {
			errs = append(errs, err)
		}
	}
	return "", fmt.Errorf("no token provider supplied a git-read token for %s/%s: %w", owner, repo, errors.Join(errs...))
}

// ListOwners merges owner metadata across providers, keeping the first entry on duplicates.
func (c *CompositeTokenProvider) ListOwners() ([]OwnerTokenMeta, error) {
	byOwner := make(map[string]OwnerTokenMeta)
	var errs []error
	succeeded := false
	for _, p := range c.providers {
		owners, err := p.ListOwners()
		if err != nil {
			if isFatalTokenProviderError(err) {
				return nil, err
			}
			if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, ErrSecretNotFound) && !errors.Is(err, ErrTokenNotFound) {
				errs = append(errs, err)
			}
			continue
		}
		succeeded = true
		for _, meta := range owners {
			if key := strings.ToLower(strings.TrimSpace(meta.Owner)); key != "" {
				if _, exists := byOwner[key]; !exists {
					byOwner[key] = meta
				}
			}
		}
	}
	if !succeeded && len(errs) > 0 {
		return nil, fmt.Errorf("list owners across token providers: %w", errors.Join(errs...))
	}
	result := make([]OwnerTokenMeta, 0, len(byOwner))
	for _, meta := range byOwner {
		result = append(result, meta)
	}
	sort.Slice(result, func(i, j int) bool { return result[i].Owner < result[j].Owner })
	return result, nil
}

func isFatalTokenProviderError(err error) bool {
	return errors.Is(err, ErrInvalidOwner) || errors.Is(err, ErrNotTmpfs) ||
		errors.Is(err, ErrSymlink) || errors.Is(err, ErrBadPermissions) ||
		errors.Is(err, ErrBadOwnership)
}
