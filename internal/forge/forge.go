package forge

import (
	"context"
	"errors"
	"time"
)

var (
	// ErrInvalidRepo indicates a repository argument is not in owner/repo form.
	ErrInvalidRepo = errors.New("invalid repository")
	// ErrRepoNotPrivate indicates a repository is not confirmed private (fail-closed).
	ErrRepoNotPrivate = errors.New("repository is not private")
	// ErrRateLimited indicates requests for an owner are paused by the circuit breaker.
	ErrRateLimited = errors.New("owner rate limit circuit open")
	// ErrRedirectBlocked indicates an HTTP redirect was blocked to protect bearer credentials.
	ErrRedirectBlocked = errors.New("http redirect blocked")
	// ErrInvalidNextLink indicates a Link rel="next" header failed origin or path validation.
	ErrInvalidNextLink = errors.New("invalid pagination next link")
	// ErrPaginationLimit indicates pagination exceeded the maximum allowed page depth.
	ErrPaginationLimit = errors.New("pagination page limit exceeded")
	// ErrUnexpectedStatus indicates an unexpected HTTP status code from the forge API.
	ErrUnexpectedStatus = errors.New("unexpected forge API status")
)

// DefaultMaxBreakerPause caps the circuit-breaker pause duration for forge rate limits.
const DefaultMaxBreakerPause = 300 * time.Second

// DeleteResult describes the outcome of deleting a self-hosted runner.
type DeleteResult string

const (
	Deleted      DeleteResult = "deleted"
	NotFound     DeleteResult = "not_found"
	BusyConflict DeleteResult = "busy_conflict"
)

// WorkflowRun represents a GitHub Actions workflow run returned by polling.
type WorkflowRun struct {
	ID           int64     `json:"id"`
	Attempt      int       `json:"attempt"`
	Name         string    `json:"name"`
	HeadBranch   string    `json:"head_branch"`
	HeadSHA      string    `json:"head_sha"`
	Status       string    `json:"status"`
	CreatedAt    time.Time `json:"created_at"`
	RunStartedAt time.Time `json:"run_started_at"`
}

// WorkflowJob represents a workflow job eligible for scheduling evaluation.
type WorkflowJob struct {
	ID        int64     `json:"id"`
	RunID     int64     `json:"run_id"`
	Repo      string    `json:"repo"`
	Name      string    `json:"name"`
	Status    string    `json:"status"`
	Labels    []string  `json:"labels"`
	CreatedAt time.Time `json:"created_at"`
	StartedAt time.Time `json:"started_at"`
}

// Runner represents a repository-scoped self-hosted runner registered on the forge.
type Runner struct {
	ID     int64    `json:"id"`
	Name   string   `json:"name"`
	Status string   `json:"status"`
	Busy   bool     `json:"busy"`
	Labels []string `json:"labels"`
}

// RateLimitState captures the last observed API rate-limit status for an owner.
type RateLimitState struct {
	Remaining *int       `json:"remaining"`
	Limit     *int       `json:"limit"`
	ResetAt   *time.Time `json:"reset_at"`
	Throttled bool       `json:"throttled"`
}

// Client defines the forge operations required by the ci-runners scheduler and daemon.
type Client interface {
	CheckPrivate(ctx context.Context, repo string) error
	ListQueuedRuns(ctx context.Context, repo string) ([]WorkflowRun, error)
	ListRunJobs(ctx context.Context, repo string, runID int64) ([]WorkflowJob, error)
	CreateJITConfig(ctx context.Context, repo, runnerName string, labels []string) (string, error)
	ListRunners(ctx context.Context, repo string) ([]Runner, error)
	DeleteRunner(ctx context.Context, repo string, runnerID int64) (DeleteResult, error)
	RateLimits() map[string]RateLimitState
}
