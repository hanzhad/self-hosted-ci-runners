package daemon

import (
	"slices"
	"strings"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

// StatusSchemaVersion is the JSON schema version for status responses.
const StatusSchemaVersion = 1

// SlotStatus describes capacity, usage, and limits for one runner slot class.
type SlotStatus struct {
	Count          int `json:"count"`
	Used           int `json:"used"`
	CPUs           int `json:"cpus"`
	MemoryMiB      int `json:"memory_mib"`
	MaxBusySeconds int `json:"max_busy_seconds"`
}

// SlotsStatus holds per-class slot telemetry.
type SlotsStatus struct {
	Little SlotStatus `json:"little"`
	Big    SlotStatus `json:"big"`
	Mega   SlotStatus `json:"mega"`
}

// PoolStatus describes aggregate host memory and CPU usage against configured pool limits.
type PoolStatus struct {
	MemoryUsedMiB  int `json:"memory_used_mib"`
	MemoryLimitMiB int `json:"memory_limit_mib"`
	CPUsUsed       int `json:"cpus_used"`
	CPUsLimit      int `json:"cpus_limit"`
}

// PodStatus describes one active runner container in StatusSnapshot.
type PodStatus struct {
	Name           string           `json:"name"`
	Repo           string           `json:"repo"`
	SlotClass      config.SlotClass `json:"slot_class"`
	JobClass       config.SlotClass `json:"job_class"`
	Busy           bool             `json:"busy"`
	BusySeconds    int              `json:"busy_seconds"`
	MaxBusySeconds int              `json:"max_busy_seconds"`
	CreatedAt      time.Time        `json:"created_at"`
}

// QueueItemStatus describes one locally queued workflow job in admission order.
type QueueItemStatus struct {
	Repo   string           `json:"repo"`
	Class  config.SlotClass `json:"class"`
	Since  time.Time        `json:"since"`
	RunID  int64            `json:"run_id"`
	JobID  int64            `json:"job_id"`
	Name   *string          `json:"name"`
	Branch *string          `json:"branch"`
}

// RepoStatus reports the last visibility and poll outcome for one configured repository.
type RepoStatus struct {
	Repo    string `json:"repo"`
	Private bool   `json:"private"`
	PollOK  bool   `json:"poll_ok"`
}

// StatusSnapshot is the daemon status payload served by internal/control.
type StatusSnapshot struct {
	Schema            int                             `json:"schema"`
	TS                time.Time                       `json:"ts"`
	Locked            bool                            `json:"locked"`
	Paused            bool                            `json:"paused"`
	Commit            string                          `json:"commit"`
	Version           string                          `json:"version"`
	OwnerTokens       []auth.OwnerTokenMeta           `json:"owner_tokens"`
	Slots             SlotsStatus                     `json:"slots"`
	Pool              *PoolStatus                     `json:"pool,omitempty"`
	Pods              []PodStatus                     `json:"pods"`
	Queue             []QueueItemStatus               `json:"queue"`
	NonLocalQueued    int                             `json:"non_local_queued"`
	RateLimit         map[string]forge.RateLimitState `json:"rate_limit"`
	Draining          *scheduler.DrainState           `json:"draining"`
	MemoryAvailableMB *int                            `json:"memory_available_mb"`
	MemoryFloorMB     int                             `json:"memory_floor_mb"`
	Load              *float64                        `json:"load"`
	LoadCeiling       float64                         `json:"load_ceiling"`
	CacheBytes        int64                           `json:"cache_bytes"`
	CacheMaxBytes     int64                           `json:"cache_max_bytes"`
	Waiting           *string                         `json:"waiting"`
	Repos             []RepoStatus                    `json:"repos"`
}

func newEmptyStatusSnapshot(cfg config.Config, now time.Time, paused bool, version, commit string) StatusSnapshot {
	return StatusSnapshot{
		Schema:         StatusSchemaVersion,
		TS:             now.UTC(),
		Locked:         true,
		Paused:         paused,
		Commit:         commit,
		Version:        version,
		OwnerTokens:    make([]auth.OwnerTokenMeta, 0),
		Slots:          buildSlotsStatus(cfg, nil),
		Pool:           buildPoolStatus(cfg, 0, 0),
		Pods:           make([]PodStatus, 0),
		Queue:          make([]QueueItemStatus, 0),
		NonLocalQueued: 0,
		RateLimit:      make(map[string]forge.RateLimitState),
		MemoryFloorMB:  cfg.MemoryFloorMiB,
		LoadCeiling:    cfg.MaxLoadAvg,
		CacheBytes:     0,
		CacheMaxBytes:  cfg.CacheMaxBytes(),
		Repos:          make([]RepoStatus, 0),
	}
}

func buildSlotsStatus(cfg config.Config, used map[config.SlotClass]int) SlotsStatus {
	return SlotsStatus{
		Little: SlotStatus{
			Count:          cfg.Slots.Little.Count,
			Used:           used[config.SlotLittle],
			CPUs:           cfg.Slots.Little.CPUs,
			MemoryMiB:      cfg.Slots.Little.MemoryMiB,
			MaxBusySeconds: int(cfg.MaxBusyFor(config.SlotLittle).Seconds()),
		},
		Big: SlotStatus{
			Count:          cfg.Slots.Big.Count,
			Used:           used[config.SlotBig],
			CPUs:           cfg.Slots.Big.CPUs,
			MemoryMiB:      cfg.Slots.Big.MemoryMiB,
			MaxBusySeconds: int(cfg.MaxBusyFor(config.SlotBig).Seconds()),
		},
		Mega: SlotStatus{
			Count:          cfg.Slots.Mega.Count,
			Used:           used[config.SlotMega],
			CPUs:           cfg.Slots.Mega.CPUs,
			MemoryMiB:      cfg.Slots.Mega.MemoryMiB,
			MaxBusySeconds: int(cfg.MaxBusyFor(config.SlotMega).Seconds()),
		},
	}
}

// buildPoolStatus returns nil when both pool limits are zero.
// Otherwise it reports committed memory and CPU usage across surviving active pods,
// clamping negative inputs to zero.
func buildPoolStatus(cfg config.Config, memUsedMiB, cpusUsed int) *PoolStatus {
	if cfg.PoolMemoryMiB == 0 && cfg.PoolCPUs == 0 {
		return nil
	}
	if memUsedMiB < 0 {
		memUsedMiB = 0
	}
	if cpusUsed < 0 {
		cpusUsed = 0
	}
	return &PoolStatus{
		MemoryUsedMiB:  memUsedMiB,
		MemoryLimitMiB: cfg.PoolMemoryMiB,
		CPUsUsed:       cpusUsed,
		CPUsLimit:      cfg.PoolCPUs,
	}
}

// Clone returns a deep copy of StatusSnapshot with all slices and maps guaranteed non-nil.
func (s StatusSnapshot) Clone() StatusSnapshot {
	out := s
	out.Schema = StatusSchemaVersion

	out.OwnerTokens = make([]auth.OwnerTokenMeta, len(s.OwnerTokens))
	for i, tok := range s.OwnerTokens {
		out.OwnerTokens[i] = auth.OwnerTokenMeta{
			Owner:   tok.Owner,
			Expires: cloneStrPtr(tok.Expires),
		}
	}

	out.Pods = slices.Clone(s.Pods)
	if out.Pods == nil {
		out.Pods = make([]PodStatus, 0)
	}

	out.Queue = make([]QueueItemStatus, len(s.Queue))
	for i, item := range s.Queue {
		item.Name = cloneStrPtr(item.Name)
		item.Branch = cloneStrPtr(item.Branch)
		out.Queue[i] = item
	}

	out.Repos = slices.Clone(s.Repos)
	if out.Repos == nil {
		out.Repos = make([]RepoStatus, 0)
	}

	out.RateLimit = make(map[string]forge.RateLimitState, len(s.RateLimit))
	for owner, rl := range s.RateLimit {
		key := strings.ToLower(owner)
		cloned := forge.RateLimitState{Throttled: rl.Throttled}
		if rl.Remaining != nil {
			v := *rl.Remaining
			cloned.Remaining = &v
		}
		if rl.Limit != nil {
			v := *rl.Limit
			cloned.Limit = &v
		}
		if rl.ResetAt != nil {
			t := *rl.ResetAt
			cloned.ResetAt = &t
		}
		out.RateLimit[key] = cloned
	}

	if s.Pool != nil {
		p := *s.Pool
		out.Pool = &p
	}
	if s.Draining != nil {
		d := *s.Draining
		out.Draining = &d
	}
	if s.MemoryAvailableMB != nil {
		v := *s.MemoryAvailableMB
		out.MemoryAvailableMB = &v
	}
	if s.Load != nil {
		v := *s.Load
		out.Load = &v
	}
	out.Waiting = cloneStrPtr(s.Waiting)
	return out
}

func cloneStrPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
