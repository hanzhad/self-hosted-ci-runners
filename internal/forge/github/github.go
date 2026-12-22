package github

import (
	"bytes"
	"container/list"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
)

const (
	// DefaultGitHubAPIURL is the default GitHub REST API base URL.
	DefaultGitHubAPIURL = "https://api.github.com"
	// DefaultMaxETagEntriesPerOwner caps cached ETag entries per owner.
	DefaultMaxETagEntriesPerOwner = 1024
	// DefaultMaxPaginationPages caps pagination depth across Link rel="next".
	DefaultMaxPaginationPages = 50
	// DefaultMaxBreakerPause caps the circuit-breaker pause duration.
	DefaultMaxBreakerPause = 300 * time.Second
	// DefaultMinBreakerPause sets the minimum circuit-breaker pause duration.
	DefaultMinBreakerPause = 1 * time.Second
	// DefaultResetSlack adds a buffer past X-RateLimit-Reset before probing.
	DefaultResetSlack = 5 * time.Second
	// DefaultLowRemainingThreshold trips the circuit breaker preemptively when remaining drops below 50.
	DefaultLowRemainingThreshold = 50

	maxResponseBodyBytes = 16 << 20
	maxErrorBodyBytes    = 64 * 1024
)

// Compile-time check that GitHubAdapter implements Client.
var _ forge.Client = (*GitHubAdapter)(nil)

// GitHubOption configures a GitHubAdapter.
type GitHubOption func(*GitHubAdapter)

// WithBaseURL overrides the GitHub REST API base URL (primarily for tests or GHES).
func WithBaseURL(rawURL string) GitHubOption {
	return func(a *GitHubAdapter) {
		a.rawBaseURL = strings.TrimRight(strings.TrimSpace(rawURL), "/")
	}
}

// WithHTTPClient provides a base http.Client; redirects are always blocked.
func WithHTTPClient(hc *http.Client) GitHubOption {
	return func(a *GitHubAdapter) {
		if hc != nil {
			a.httpClient = cloneClientWithNoRedirect(hc)
		}
	}
}

// WithClock overrides the time source (intended for deterministic tests).
func WithClock(now func() time.Time) GitHubOption {
	return func(a *GitHubAdapter) {
		if now != nil {
			a.now = now
		}
	}
}

// WithMaxETagEntries overrides the per-owner ETag cache capacity.
func WithMaxETagEntries(n int) GitHubOption {
	return func(a *GitHubAdapter) {
		if n > 0 {
			a.maxETagEntries = n
		}
	}
}

// WithMaxPages overrides the maximum pagination depth for Link rel="next".
func WithMaxPages(n int) GitHubOption {
	return func(a *GitHubAdapter) {
		if n > 0 {
			a.maxPages = n
		}
	}
}

type breakerMode int

const (
	breakerClosed breakerMode = iota
	breakerOpen
	breakerHalfOpen
)

type breakerState struct {
	mode          breakerMode
	pauseUntil    time.Time
	probeInFlight bool
}

type ownerState struct {
	tokenHash [32]byte
	cache     *etagCache
	breaker   breakerState
	rateLimit forge.RateLimitState
}

type etagEntry struct {
	key        string
	etag       string
	body       []byte
	linkHeader string
}

type etagCache struct {
	cap   int
	order *list.List
	items map[string]*list.Element
}

func newETagCache(capacity int) *etagCache {
	if capacity <= 0 {
		capacity = DefaultMaxETagEntriesPerOwner
	}
	return &etagCache{
		cap:   capacity,
		order: list.New(),
		items: make(map[string]*list.Element),
	}
}

func (c *etagCache) get(key string) (etagEntry, bool) {
	el, ok := c.items[key]
	if !ok {
		return etagEntry{}, false
	}
	c.order.MoveToFront(el)
	return el.Value.(etagEntry), true
}

func (c *etagCache) put(entry etagEntry) {
	if el, ok := c.items[entry.key]; ok {
		el.Value = entry
		c.order.MoveToFront(el)
		return
	}
	if c.order.Len() >= c.cap {
		oldest := c.order.Back()
		if oldest != nil {
			evicted := oldest.Value.(etagEntry)
			delete(c.items, evicted.key)
			c.order.Remove(oldest)
		}
	}
	el := c.order.PushFront(entry)
	c.items[entry.key] = el
}

func (c *etagCache) delete(key string) {
	if el, ok := c.items[key]; ok {
		delete(c.items, key)
		c.order.Remove(el)
	}
}

func (c *etagCache) clear() {
	c.order.Init()
	clear(c.items)
}

// GitHubAdapter implements Client against the GitHub Actions REST API.
type GitHubAdapter struct {
	tokens         forge.TokenSource
	rawBaseURL     string
	baseURL        *url.URL
	initErr        error
	httpClient     *http.Client
	now            func() time.Time
	maxETagEntries int
	maxPages       int

	mu     sync.Mutex
	owners map[string]*ownerState
}

// NewGitHubAdapter creates a GitHubAdapter backed by tokens.
func NewGitHubAdapter(tokens forge.TokenSource, opts ...GitHubOption) *GitHubAdapter {
	a := &GitHubAdapter{
		tokens:     tokens,
		rawBaseURL: DefaultGitHubAPIURL,
		httpClient: cloneClientWithNoRedirect(&http.Client{
			Timeout: 30 * time.Second,
		}),
		now:            func() time.Time { return time.Now().UTC() },
		maxETagEntries: DefaultMaxETagEntriesPerOwner,
		maxPages:       DefaultMaxPaginationPages,
		owners:         make(map[string]*ownerState),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(a)
		}
	}
	if a.rawBaseURL == "" {
		a.rawBaseURL = DefaultGitHubAPIURL
	}
	parsed, err := url.Parse(a.rawBaseURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		a.initErr = fmt.Errorf("invalid github base URL %q", a.rawBaseURL)
	} else {
		parsed.Path = strings.TrimRight(parsed.Path, "/")
		a.baseURL = parsed
		a.rawBaseURL = parsed.String()
	}
	return a
}

func cloneClientWithNoRedirect(hc *http.Client) *http.Client {
	clone := *hc
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &clone
}

// CheckPrivate verifies that repo exists and has Private == true (fail-closed).
func (a *GitHubAdapter) CheckPrivate(ctx context.Context, repo string) error {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return err
	}
	if a.initErr != nil {
		return a.initErr
	}

	reqURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s", owner, repoName))
	res, err := a.doCachedGet(ctx, ownerKey, reqURL, true)
	if err != nil {
		return err
	}
	if res.statusCode != http.StatusOK && res.statusCode != http.StatusNotModified {
		return fmt.Errorf("%w: GET %s returned HTTP %d", forge.ErrUnexpectedStatus, reqURL, res.statusCode)
	}

	var payload struct {
		Private *bool `json:"private"`
	}
	if err := json.Unmarshal(res.body, &payload); err != nil {
		a.dropETag(ownerKey, reqURL)
		return fmt.Errorf("%w: decode repo response: %v", forge.ErrRepoNotPrivate, err)
	}
	if payload.Private == nil || !*payload.Private {
		a.dropETag(ownerKey, reqURL)
		return fmt.Errorf("%w: %s", forge.ErrRepoNotPrivate, repo)
	}
	return nil
}

// ListQueuedRuns polls queued and in-progress runs, deduplicates by ID, and sorts CreatedAt ASC, ID ASC.
func (a *GitHubAdapter) ListQueuedRuns(ctx context.Context, repo string) ([]forge.WorkflowRun, error) {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return nil, err
	}
	if a.initErr != nil {
		return nil, a.initErr
	}

	expectedPath := a.expectedAPIPath(fmt.Sprintf("/repos/%s/%s/actions/runs", owner, repoName))
	pageURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s/actions/runs?per_page=30", owner, repoName))
	seen := make(map[int64]forge.WorkflowRun)

	for page := 1; ; page++ {
		if page > a.maxPages {
			return nil, fmt.Errorf("%w: runs exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		res, err := a.doCachedGet(ctx, ownerKey, pageURL, true)
		if err != nil {
			return nil, err
		}
		if res.statusCode != http.StatusOK && res.statusCode != http.StatusNotModified {
			return nil, fmt.Errorf("%w: GET runs returned HTTP %d", forge.ErrUnexpectedStatus, res.statusCode)
		}

		var payload struct {
			WorkflowRuns []wireWorkflowRun `json:"workflow_runs"`
		}
		if err := json.Unmarshal(res.body, &payload); err != nil {
			a.dropETag(ownerKey, pageURL)
			return nil, fmt.Errorf("decode workflow runs: %w", err)
		}
		if len(payload.WorkflowRuns) == 0 {
			break
		}

		allActive := true
		for _, wr := range payload.WorkflowRuns {
			if wr.Status != "queued" && wr.Status != "in_progress" {
				allActive = false
				continue
			}
			run := wr.toDomain()
			seen[run.ID] = run
		}
		if !allActive {
			break
		}

		nextURL, err := a.nextPageURL(res.linkHeader, expectedPath)
		if err != nil {
			return nil, err
		}
		if nextURL == "" {
			break
		}
		if page >= a.maxPages {
			return nil, fmt.Errorf("%w: runs exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		pageURL = nextURL
	}

	runs := make([]forge.WorkflowRun, 0, len(seen))
	for _, run := range seen {
		runs = append(runs, run)
	}
	sort.Slice(runs, func(i, j int) bool {
		if !runs[i].CreatedAt.Equal(runs[j].CreatedAt) {
			return runs[i].CreatedAt.Before(runs[j].CreatedAt)
		}
		return runs[i].ID < runs[j].ID
	})
	return runs, nil
}

// ListRunJobs returns queued jobs for runID across validated paginated responses with per-owner ETag caching.
func (a *GitHubAdapter) ListRunJobs(ctx context.Context, repo string, runID int64) ([]forge.WorkflowJob, error) {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return nil, err
	}
	if runID <= 0 {
		return nil, fmt.Errorf("invalid runID %d", runID)
	}
	if a.initErr != nil {
		return nil, a.initErr
	}

	expectedPath := a.expectedAPIPath(fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs", owner, repoName, runID))
	pageURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s/actions/runs/%d/jobs?per_page=100", owner, repoName, runID))

	queuedJobs := make([]forge.WorkflowJob, 0)
	for page := 1; ; page++ {
		if page > a.maxPages {
			return nil, fmt.Errorf("%w: jobs exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		res, err := a.doCachedGet(ctx, ownerKey, pageURL, true)
		if err != nil {
			return nil, err
		}
		if res.statusCode != http.StatusOK && res.statusCode != http.StatusNotModified {
			return nil, fmt.Errorf("%w: GET run jobs returned HTTP %d", forge.ErrUnexpectedStatus, res.statusCode)
		}

		var payload struct {
			Jobs []wireWorkflowJob `json:"jobs"`
		}
		if err := json.Unmarshal(res.body, &payload); err != nil {
			a.dropETag(ownerKey, pageURL)
			return nil, fmt.Errorf("decode run jobs: %w", err)
		}
		for _, wj := range payload.Jobs {
			if wj.Status != "queued" {
				continue
			}
			queuedJobs = append(queuedJobs, wj.toDomain(repo, runID))
		}

		nextURL, err := a.nextPageURL(res.linkHeader, expectedPath)
		if err != nil {
			return nil, err
		}
		if nextURL == "" {
			break
		}
		if page >= a.maxPages {
			return nil, fmt.Errorf("%w: jobs exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		pageURL = nextURL
	}
	return queuedJobs, nil
}

// CreateJITConfig requests a just-in-time runner configuration, forwarding labels verbatim.
func (a *GitHubAdapter) CreateJITConfig(ctx context.Context, repo, runnerName string, labels []string) (string, error) {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(runnerName) == "" {
		return "", errors.New("runnerName must not be empty")
	}
	if a.initErr != nil {
		return "", a.initErr
	}

	reqLabels := make([]string, len(labels))
	copy(reqLabels, labels)

	bodyBytes, err := json.Marshal(struct {
		Name          string   `json:"name"`
		RunnerGroupID int      `json:"runner_group_id"`
		Labels        []string `json:"labels"`
		WorkFolder    string   `json:"work_folder"`
	}{
		Name:          runnerName,
		RunnerGroupID: 1,
		Labels:        reqLabels,
		WorkFolder:    "_work",
	})
	if err != nil {
		return "", fmt.Errorf("marshal jitconfig request: %w", err)
	}

	reqURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s/actions/runners/generate-jitconfig", owner, repoName))
	res, err := a.doRequest(ctx, ownerKey, http.MethodPost, reqURL, bodyBytes, false)
	if err != nil {
		return "", err
	}
	if res.statusCode != http.StatusCreated && res.statusCode != http.StatusOK {
		return "", fmt.Errorf("%w: POST generate-jitconfig returned HTTP %d", forge.ErrUnexpectedStatus, res.statusCode)
	}

	var payload struct {
		EncodedJITConfig string `json:"encoded_jit_config"`
	}
	if err := json.Unmarshal(res.body, &payload); err != nil {
		return "", fmt.Errorf("decode jitconfig response: %w", err)
	}
	if payload.EncodedJITConfig == "" {
		return "", errors.New("jitconfig response missing encoded_jit_config")
	}
	return payload.EncodedJITConfig, nil
}

// ListRunners returns all repository self-hosted runners.
func (a *GitHubAdapter) ListRunners(ctx context.Context, repo string) ([]forge.Runner, error) {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return nil, err
	}
	if a.initErr != nil {
		return nil, a.initErr
	}

	expectedPath := a.expectedAPIPath(fmt.Sprintf("/repos/%s/%s/actions/runners", owner, repoName))
	pageURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s/actions/runners?per_page=100", owner, repoName))

	runners := make([]forge.Runner, 0)
	for page := 1; ; page++ {
		if page > a.maxPages {
			return nil, fmt.Errorf("%w: runners exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		res, err := a.doCachedGet(ctx, ownerKey, pageURL, true)
		if err != nil {
			return nil, err
		}
		if res.statusCode != http.StatusOK && res.statusCode != http.StatusNotModified {
			return nil, fmt.Errorf("%w: GET runners returned HTTP %d", forge.ErrUnexpectedStatus, res.statusCode)
		}

		var payload struct {
			Runners []wireRunner `json:"runners"`
		}
		if err := json.Unmarshal(res.body, &payload); err != nil {
			a.dropETag(ownerKey, pageURL)
			return nil, fmt.Errorf("decode runners: %w", err)
		}
		for _, wr := range payload.Runners {
			runners = append(runners, wr.toDomain())
		}

		nextURL, err := a.nextPageURL(res.linkHeader, expectedPath)
		if err != nil {
			return nil, err
		}
		if nextURL == "" {
			break
		}
		if page >= a.maxPages {
			return nil, fmt.Errorf("%w: runners exceeded %d pages", forge.ErrPaginationLimit, a.maxPages)
		}
		pageURL = nextURL
	}
	return runners, nil
}

// DeleteRunner deletes a repository runner and maps 204, 404, and 422 outcomes.
func (a *GitHubAdapter) DeleteRunner(ctx context.Context, repo string, runnerID int64) (forge.DeleteResult, error) {
	owner, repoName, ownerKey, err := parseRepo(repo)
	if err != nil {
		return "", err
	}
	if runnerID <= 0 {
		return "", fmt.Errorf("invalid runnerID %d", runnerID)
	}
	if a.initErr != nil {
		return "", a.initErr
	}

	reqURL := a.endpointURL(fmt.Sprintf("/repos/%s/%s/actions/runners/%d", owner, repoName, runnerID))
	res, err := a.doRequest(ctx, ownerKey, http.MethodDelete, reqURL, nil, false)
	if err != nil {
		return "", err
	}

	switch res.statusCode {
	case http.StatusNoContent:
		return forge.Deleted, nil
	case http.StatusNotFound:
		return forge.NotFound, nil
	case http.StatusUnprocessableEntity:
		return forge.BusyConflict, nil
	default:
		return "", fmt.Errorf("%w: DELETE runner returned HTTP %d", forge.ErrUnexpectedStatus, res.statusCode)
	}
}

// RateLimits returns a snapshot of the last observed per-owner rate limit states.
func (a *GitHubAdapter) RateLimits() map[string]forge.RateLimitState {
	a.mu.Lock()
	defer a.mu.Unlock()

	out := make(map[string]forge.RateLimitState, len(a.owners))
	for owner, st := range a.owners {
		out[owner] = cloneRateLimitState(st.rateLimit)
	}
	return out
}

func cloneRateLimitState(in forge.RateLimitState) forge.RateLimitState {
	out := forge.RateLimitState{Throttled: in.Throttled}
	if in.Remaining != nil {
		v := *in.Remaining
		out.Remaining = &v
	}
	if in.Limit != nil {
		v := *in.Limit
		out.Limit = &v
	}
	if in.ResetAt != nil {
		v := *in.ResetAt
		out.ResetAt = &v
	}
	return out
}

type httpResponseData struct {
	statusCode int
	body       []byte
	linkHeader string
}

func (a *GitHubAdapter) doCachedGet(ctx context.Context, ownerKey, reqURL string, useETag bool) (httpResponseData, error) {
	return a.doRequest(ctx, ownerKey, http.MethodGet, reqURL, nil, useETag)
}

func (a *GitHubAdapter) doRequest(ctx context.Context, ownerKey, method, reqURL string, reqBody []byte, useETag bool) (httpResponseData, error) {
	if a.tokens == nil {
		return httpResponseData{}, errors.New("token provider is nil")
	}
	token, err := a.tokens.GetToken(ownerKey)
	if err != nil {
		return httpResponseData{}, fmt.Errorf("get token for owner %q: %w", ownerKey, err)
	}
	if strings.TrimSpace(token) == "" {
		return httpResponseData{}, fmt.Errorf("empty token for owner %q", ownerKey)
	}
	fp := sha256.Sum256([]byte(token))

	now := a.now()
	var cachedEntry etagEntry
	var hasCached bool
	var isProbe bool

	a.mu.Lock()
	st := a.ensureOwnerLocked(ownerKey, fp)
	switch st.breaker.mode {
	case breakerOpen:
		if now.Before(st.breaker.pauseUntil) {
			until := st.breaker.pauseUntil
			a.mu.Unlock()
			return httpResponseData{}, fmt.Errorf("%w: owner %q paused until %s", forge.ErrRateLimited, ownerKey, until.Format(time.RFC3339))
		}
		if st.breaker.probeInFlight {
			a.mu.Unlock()
			return httpResponseData{}, fmt.Errorf("%w: owner %q probe in flight", forge.ErrRateLimited, ownerKey)
		}
		st.breaker.mode = breakerHalfOpen
		st.breaker.probeInFlight = true
		isProbe = true
	case breakerHalfOpen:
		if st.breaker.probeInFlight {
			a.mu.Unlock()
			return httpResponseData{}, fmt.Errorf("%w: owner %q probe in flight", forge.ErrRateLimited, ownerKey)
		}
		st.breaker.probeInFlight = true
		isProbe = true
	}
	if useETag {
		cachedEntry, hasCached = st.cache.get(reqURL)
	}
	a.mu.Unlock()

	var bodyReader io.Reader
	if reqBody != nil {
		bodyReader = bytes.NewReader(reqBody)
	}
	req, err := http.NewRequestWithContext(ctx, method, reqURL, bodyReader)
	if err != nil {
		a.abortProbe(ownerKey, fp, isProbe)
		return httpResponseData{}, fmt.Errorf("build request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	req.Header.Set("User-Agent", "self-hosted-ci-runners")
	if reqBody != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if useETag && hasCached && cachedEntry.etag != "" {
		req.Header.Set("If-None-Match", cachedEntry.etag)
	}

	resp, err := a.httpClient.Do(req)
	if err != nil {
		a.abortProbe(ownerKey, fp, isProbe)
		return httpResponseData{}, fmt.Errorf("execute %s %s: %w", method, reqURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 && resp.StatusCode != http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))
		a.abortProbe(ownerKey, fp, isProbe)
		return httpResponseData{}, fmt.Errorf("%w: HTTP %d", forge.ErrRedirectBlocked, resp.StatusCode)
	}

	respNow := a.now()
	parsedRL := parseRateLimitHeaders(resp.Header, respNow)

	if resp.StatusCode == http.StatusNotModified {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxErrorBodyBytes))

		a.mu.Lock()
		defer a.mu.Unlock()
		st := a.owners[ownerKey]
		if st == nil || st.tokenHash != fp {
			return httpResponseData{}, errors.New("owner token changed during request")
		}
		a.updateBreakerLocked(st, resp.StatusCode, parsedRL, respNow, isProbe)

		cached, ok := st.cache.get(reqURL)
		if !ok {
			return httpResponseData{}, fmt.Errorf("received 304 without cached body for %s", reqURL)
		}
		linkHeader := resp.Header.Get("Link")
		if linkHeader == "" {
			linkHeader = cached.linkHeader
		}
		if newETag := strings.TrimSpace(resp.Header.Get("ETag")); newETag != "" && newETag != cached.etag {
			cached.etag = newETag
			cached.linkHeader = linkHeader
			st.cache.put(cached)
		}
		return httpResponseData{
			statusCode: http.StatusNotModified,
			body:       slices.Clone(cached.body),
			linkHeader: linkHeader,
		}, nil
	}

	limit := int64(maxResponseBodyBytes)
	if resp.StatusCode >= 400 {
		limit = maxErrorBodyBytes
	}
	rawBody, readErr := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if readErr != nil {
		a.abortProbe(ownerKey, fp, isProbe)
		return httpResponseData{}, fmt.Errorf("read response body: %w", readErr)
	}
	if int64(len(rawBody)) > limit && resp.StatusCode < 400 {
		a.abortProbe(ownerKey, fp, isProbe)
		return httpResponseData{}, fmt.Errorf("response body exceeded %d bytes", limit)
	}

	linkHeader := resp.Header.Get("Link")
	etag := strings.TrimSpace(resp.Header.Get("ETag"))

	a.mu.Lock()
	st = a.owners[ownerKey]
	if st != nil && st.tokenHash == fp {
		a.updateBreakerLocked(st, resp.StatusCode, parsedRL, respNow, isProbe)
		if useETag && resp.StatusCode == http.StatusOK && etag != "" {
			st.cache.put(etagEntry{
				key:        reqURL,
				etag:       etag,
				body:       slices.Clone(rawBody),
				linkHeader: linkHeader,
			})
		}
	}
	a.mu.Unlock()

	if parsedRL.isRateLimitStatus(resp.StatusCode) {
		return httpResponseData{}, fmt.Errorf("%w: HTTP %d from %s", forge.ErrRateLimited, resp.StatusCode, reqURL)
	}

	return httpResponseData{
		statusCode: resp.StatusCode,
		body:       rawBody,
		linkHeader: linkHeader,
	}, nil
}

func (a *GitHubAdapter) ensureOwnerLocked(ownerKey string, fp [32]byte) *ownerState {
	st, ok := a.owners[ownerKey]
	if !ok {
		st = &ownerState{
			tokenHash: fp,
			cache:     newETagCache(a.maxETagEntries),
		}
		a.owners[ownerKey] = st
		return st
	}
	if st.tokenHash != fp {
		st.tokenHash = fp
		st.cache.clear()
		st.breaker = breakerState{}
		st.rateLimit = forge.RateLimitState{}
	}
	return st
}

func (a *GitHubAdapter) abortProbe(ownerKey string, fp [32]byte, isProbe bool) {
	if !isProbe {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	st := a.owners[ownerKey]
	if st == nil || st.tokenHash != fp {
		return
	}
	st.breaker.probeInFlight = false
	if st.breaker.mode == breakerHalfOpen {
		st.breaker.mode = breakerOpen
	}
}

func (a *GitHubAdapter) dropETag(ownerKey, reqURL string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if st := a.owners[ownerKey]; st != nil {
		st.cache.delete(reqURL)
	}
}

func (a *GitHubAdapter) updateBreakerLocked(st *ownerState, statusCode int, rl parsedRateLimit, now time.Time, isProbe bool) {
	if rl.remaining != nil {
		v := *rl.remaining
		st.rateLimit.Remaining = &v
	}
	if rl.limit != nil {
		v := *rl.limit
		st.rateLimit.Limit = &v
	}
	if rl.resetAt != nil {
		v := *rl.resetAt
		st.rateLimit.ResetAt = &v
	}

	if isProbe {
		st.breaker.probeInFlight = false
	}

	if rl.isRateLimitStatus(statusCode) {
		st.breaker.mode = breakerOpen
		st.breaker.pauseUntil = computePauseUntil(now, rl.resetAt, rl.retryAfter)
		st.rateLimit.Throttled = true
		return
	}

	if isProbe {
		if (statusCode >= 200 && statusCode < 300) || statusCode == http.StatusNotModified {
			st.breaker.mode = breakerClosed
			st.breaker.pauseUntil = time.Time{}
			st.rateLimit.Throttled = false
			return
		}
		st.breaker.mode = breakerOpen
		return
	}

	if st.breaker.mode == breakerClosed && rl.remaining != nil && *rl.remaining < DefaultLowRemainingThreshold {
		st.breaker.mode = breakerOpen
		st.breaker.pauseUntil = computePauseUntil(now, rl.resetAt, rl.retryAfter)
		st.rateLimit.Throttled = true
	}
}

type parsedRateLimit struct {
	remaining     *int
	limit         *int
	resetAt       *time.Time
	retryAfter    time.Duration
	hasRetryAfter bool
}

func (p parsedRateLimit) isRateLimitStatus(statusCode int) bool {
	if statusCode == http.StatusTooManyRequests {
		return true
	}
	if statusCode == http.StatusForbidden {
		if p.hasRetryAfter {
			return true
		}
		if p.remaining != nil && *p.remaining == 0 {
			return true
		}
	}
	return false
}

func parseRateLimitHeaders(h http.Header, now time.Time) parsedRateLimit {
	var out parsedRateLimit

	if raw := strings.TrimSpace(h.Get("X-RateLimit-Remaining")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			out.remaining = &v
		}
	}
	if raw := strings.TrimSpace(h.Get("X-RateLimit-Limit")); raw != "" {
		if v, err := strconv.Atoi(raw); err == nil && v >= 0 {
			out.limit = &v
		}
	}
	if raw := strings.TrimSpace(h.Get("X-RateLimit-Reset")); raw != "" {
		if secs, err := strconv.ParseInt(raw, 10, 64); err == nil && secs >= 0 {
			t := time.Unix(secs, 0).UTC()
			out.resetAt = &t
		}
	}
	if raw := strings.TrimSpace(h.Get("Retry-After")); raw != "" {
		out.hasRetryAfter = true
		if secs, err := strconv.Atoi(raw); err == nil {
			if secs > 0 {
				out.retryAfter = time.Duration(secs) * time.Second
			}
		} else if t, err := http.ParseTime(raw); err == nil {
			if d := t.Sub(now); d > 0 {
				out.retryAfter = d
			}
		}
	}

	return out
}

func computePauseUntil(now time.Time, resetAt *time.Time, retryAfter time.Duration) time.Time {
	candidate := now
	if resetAt != nil {
		if r := resetAt.Add(DefaultResetSlack); r.After(candidate) {
			candidate = r
		}
	}
	if retryAfter > 0 {
		if ra := now.Add(retryAfter); ra.After(candidate) {
			candidate = ra
		}
	}
	minUntil := now.Add(DefaultMinBreakerPause)
	if candidate.Before(minUntil) {
		candidate = minUntil
	}
	maxUntil := now.Add(DefaultMaxBreakerPause)
	if candidate.After(maxUntil) {
		candidate = maxUntil
	}
	return candidate
}

func parseRepo(repo string) (owner, name, ownerKey string, err error) {
	owner, name, ownerKey, err = config.ParseOwnerRepo(repo)
	if err != nil {
		return "", "", "", fmt.Errorf("%w: %q", forge.ErrInvalidRepo, repo)
	}
	return owner, name, ownerKey, nil
}

func (a *GitHubAdapter) endpointURL(apiPathWithQuery string) string {
	return a.rawBaseURL + apiPathWithQuery
}

func (a *GitHubAdapter) expectedAPIPath(apiPath string) string {
	return a.baseURL.Path + apiPath
}

func (a *GitHubAdapter) nextPageURL(linkHeader, expectedPath string) (string, error) {
	if strings.TrimSpace(linkHeader) == "" {
		return "", nil
	}
	rawNext := extractNextLink(linkHeader)
	if rawNext == "" {
		return "", nil
	}
	nextURL, err := url.Parse(rawNext)
	if err != nil {
		return "", fmt.Errorf("%w: parse next link: %v", forge.ErrInvalidNextLink, err)
	}
	if nextURL.Scheme != a.baseURL.Scheme {
		return "", fmt.Errorf("%w: scheme mismatch (%q vs %q)", forge.ErrInvalidNextLink, nextURL.Scheme, a.baseURL.Scheme)
	}
	if nextURL.Host != a.baseURL.Host {
		return "", fmt.Errorf("%w: host mismatch (%q vs %q)", forge.ErrInvalidNextLink, nextURL.Host, a.baseURL.Host)
	}
	if nextURL.User != nil {
		return "", fmt.Errorf("%w: userinfo not allowed", forge.ErrInvalidNextLink)
	}
	if nextURL.RawPath != "" && nextURL.RawPath != nextURL.Path {
		return "", fmt.Errorf("%w: encoded path not allowed (%q)", forge.ErrInvalidNextLink, nextURL.RawPath)
	}
	if !a.isValidNextPath(nextURL.Path, expectedPath) {
		return "", fmt.Errorf("%w: path mismatch (%q vs %q)", forge.ErrInvalidNextLink, nextURL.Path, expectedPath)
	}
	return nextURL.String(), nil
}

func (a *GitHubAdapter) isValidNextPath(nextPath, expectedPath string) bool {
	if hasPathTraversal(nextPath) || hasPathTraversal(expectedPath) {
		return false
	}
	if nextPath == expectedPath {
		return true
	}

	basePrefix := a.baseURL.Path
	expRel, ok := strings.CutPrefix(expectedPath, basePrefix)
	if !ok {
		return false
	}
	nextRel, ok := strings.CutPrefix(nextPath, basePrefix)
	if !ok {
		return false
	}

	// GitHub REST pagination may rewrite /repos/<owner>/<repo>/<suffix> to
	// /repositories/<numeric-id>/<suffix> on page 2+.
	expRest, ok := strings.CutPrefix(expRel, "/repos/")
	if !ok {
		return false
	}
	expParts := strings.SplitN(expRest, "/", 3)
	if len(expParts) != 3 || expParts[0] == "" || expParts[1] == "" || expParts[2] == "" {
		return false
	}

	nextRest, ok := strings.CutPrefix(nextRel, "/repositories/")
	if !ok {
		return false
	}
	repoID, nextSuffix, ok := strings.Cut(nextRest, "/")
	if !ok || !isASCIIDigits(repoID) || nextSuffix == "" {
		return false
	}

	return nextSuffix == expParts[2]
}

func hasPathTraversal(p string) bool {
	if strings.ContainsRune(p, '\\') {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return true
		}
	}
	return false
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

// extractNextLink parses an RFC 8288 Link header and returns the first target URI with rel="next".
func extractNextLink(header string) string {
	i := 0
	n := len(header)
	for i < n {
		for i < n && (header[i] == ' ' || header[i] == '\t' || header[i] == ',') {
			i++
		}
		if i >= n {
			break
		}
		if header[i] != '<' {
			// Malformed segment; skip to next comma outside quotes.
			i = skipToNextLink(header, i)
			continue
		}
		endURI := strings.IndexByte(header[i+1:], '>')
		if endURI < 0 {
			break
		}
		targetURI := header[i+1 : i+1+endURI]
		i = i + 1 + endURI + 1

		// Read parameters until ',' outside quotes or end of header.
		inQuotes := false
		paramStart := i
		for i < n {
			ch := header[i]
			if ch == '"' && (i == 0 || header[i-1] != '\\') {
				inQuotes = !inQuotes
			} else if ch == ',' && !inQuotes {
				break
			}
			i++
		}
		params := header[paramStart:i]
		if hasRelNext(params) {
			return targetURI
		}
		if i < n && header[i] == ',' {
			i++
		}
	}
	return ""
}

func skipToNextLink(s string, idx int) int {
	inQuotes := false
	for idx < len(s) {
		if s[idx] == '"' && (idx == 0 || s[idx-1] != '\\') {
			inQuotes = !inQuotes
		} else if s[idx] == ',' && !inQuotes {
			return idx + 1
		}
		idx++
	}
	return len(s)
}

func hasRelNext(params string) bool {
	for _, part := range strings.Split(params, ";") {
		kv := strings.TrimSpace(part)
		if kv == "" {
			continue
		}
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(key), "rel") {
			continue
		}
		val = strings.TrimSpace(val)
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		for _, tok := range strings.Fields(val) {
			if strings.EqualFold(tok, "next") {
				return true
			}
		}
	}
	return false
}

type wireWorkflowRun struct {
	ID           int64      `json:"id"`
	RunAttempt   int        `json:"run_attempt"`
	Attempt      int        `json:"attempt"`
	Name         string     `json:"name"`
	HeadBranch   string     `json:"head_branch"`
	HeadSHA      string     `json:"head_sha"`
	Status       string     `json:"status"`
	CreatedAt    time.Time  `json:"created_at"`
	RunStartedAt *time.Time `json:"run_started_at"`
}

func (w wireWorkflowRun) toDomain() forge.WorkflowRun {
	attempt := w.RunAttempt
	if attempt == 0 {
		attempt = w.Attempt
	}
	var started time.Time
	if w.RunStartedAt != nil {
		started = *w.RunStartedAt
	}
	return forge.WorkflowRun{
		ID:           w.ID,
		Attempt:      attempt,
		Name:         w.Name,
		HeadBranch:   w.HeadBranch,
		HeadSHA:      w.HeadSHA,
		Status:       w.Status,
		CreatedAt:    w.CreatedAt,
		RunStartedAt: started,
	}
}

type wireWorkflowJob struct {
	ID        int64      `json:"id"`
	RunID     int64      `json:"run_id"`
	Name      string     `json:"name"`
	Status    string     `json:"status"`
	Labels    []string   `json:"labels"`
	CreatedAt time.Time  `json:"created_at"`
	StartedAt *time.Time `json:"started_at"`
}

func (w wireWorkflowJob) toDomain(repo string, fallbackRunID int64) forge.WorkflowJob {
	runID := w.RunID
	if runID == 0 {
		runID = fallbackRunID
	}
	var started time.Time
	if w.StartedAt != nil {
		started = *w.StartedAt
	}
	labels := make([]string, len(w.Labels))
	copy(labels, w.Labels)
	return forge.WorkflowJob{
		ID:        w.ID,
		RunID:     runID,
		Repo:      repo,
		Name:      w.Name,
		Status:    w.Status,
		Labels:    labels,
		CreatedAt: w.CreatedAt,
		StartedAt: started,
	}
}

type wireRunnerLabel string

func (l *wireRunnerLabel) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) > 0 && trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(trimmed, &s); err != nil {
			return err
		}
		*l = wireRunnerLabel(s)
		return nil
	}
	var obj struct {
		Name string `json:"name"`
	}
	if err := json.Unmarshal(trimmed, &obj); err != nil {
		return err
	}
	*l = wireRunnerLabel(obj.Name)
	return nil
}

type wireRunner struct {
	ID     int64             `json:"id"`
	Name   string            `json:"name"`
	Status string            `json:"status"`
	Busy   bool              `json:"busy"`
	Labels []wireRunnerLabel `json:"labels"`
}

func (w wireRunner) toDomain() forge.Runner {
	labels := make([]string, len(w.Labels))
	for i, lbl := range w.Labels {
		labels[i] = string(lbl)
	}
	return forge.Runner{
		ID:     w.ID,
		Name:   w.Name,
		Status: w.Status,
		Busy:   w.Busy,
		Labels: labels,
	}
}
