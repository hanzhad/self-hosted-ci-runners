package profiles

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
)

// DefaultMaxSamples is the default rolling sample cap per job profile.
const DefaultMaxSamples = 20

// JobKey identifies a unique workflow job within a repository.
type JobKey struct {
	Repo    string
	JobName string
}

// Sample captures peak memory and elapsed duration for one completed job execution.
type Sample struct {
	PeakMemoryMiB   int       `json:"peak_memory_mib"`
	DurationSeconds int       `json:"duration_seconds"`
	RecordedAt      time.Time `json:"recorded_at"`
}

// JobProfile stores the latest workflow SHA and rolling samples for a job.
type JobProfile struct {
	WorkflowSHA string   `json:"workflow_sha"`
	Samples     []Sample `json:"samples"`
}

// Summary holds nearest-rank p95 estimates derived from stored job samples.
type Summary struct {
	WorkflowSHA        string
	SampleCount        int
	P95MemoryMiB       int
	P95DurationSeconds int
}

type diskProfileEntry struct {
	Repo    string     `json:"repo"`
	JobName string     `json:"job_name"`
	Profile JobProfile `json:"profile"`
}

type diskPayload struct {
	Version  int                `json:"version"`
	Profiles []diskProfileEntry `json:"profiles"`
}

// Store persists per-job peak memory and duration profiles in a JSON file.
type Store struct {
	path       string
	maxSamples int

	mu       sync.RWMutex
	profiles map[JobKey]JobProfile
}

// NewStore creates a profile Store backed by path.
// Values of maxSamples <= 0 default to DefaultMaxSamples.
func NewStore(path string, maxSamples int) *Store {
	if maxSamples <= 0 {
		maxSamples = DefaultMaxSamples
	}
	return &Store{
		path:       strings.TrimSpace(path),
		maxSamples: maxSamples,
		profiles:   make(map[JobKey]JobProfile),
	}
}

func normalizeKey(repo, jobName string) JobKey {
	return JobKey{
		Repo:    strings.TrimSpace(repo),
		JobName: strings.TrimSpace(jobName),
	}
}

// Record appends a completed job sample to the rolling window for (repo, jobName).
// Empty repo/jobName values and non-positive durations are ignored.
// When both existing and incoming workflowSHAs are non-empty and differ, existing samples reset.
func (s *Store) Record(repo, jobName, workflowSHA string, peakMemMiB int, duration time.Duration, now time.Time) {
	key := normalizeKey(repo, jobName)
	sha := strings.TrimSpace(workflowSHA)
	if key.Repo == "" || key.JobName == "" || duration <= 0 {
		return
	}

	durSec := int(duration.Seconds())
	if durSec <= 0 {
		durSec = 1
	}
	if now.IsZero() {
		now = time.Now().UTC()
	} else {
		now = now.UTC()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	prof := s.profiles[key]
	if sha != "" {
		if prof.WorkflowSHA != "" && prof.WorkflowSHA != sha {
			prof.Samples = nil
		}
		prof.WorkflowSHA = sha
	}

	prof.Samples = append(prof.Samples, Sample{
		PeakMemoryMiB:   peakMemMiB,
		DurationSeconds: durSec,
		RecordedAt:      now,
	})
	if len(prof.Samples) > s.maxSamples {
		trimmed := make([]Sample, s.maxSamples)
		copy(trimmed, prof.Samples[len(prof.Samples)-s.maxSamples:])
		prof.Samples = trimmed
	}
	s.profiles[key] = prof
}

// Lookup returns nearest-rank p95 estimates for (repo, jobName).
// It returns false when no samples exist or when a non-empty workflowSHA does not match.
func (s *Store) Lookup(repo, jobName, workflowSHA string) (Summary, bool) {
	key := normalizeKey(repo, jobName)
	sha := strings.TrimSpace(workflowSHA)
	if key.Repo == "" || key.JobName == "" {
		return Summary{}, false
	}

	s.mu.RLock()
	prof, ok := s.profiles[key]
	if !ok || len(prof.Samples) == 0 {
		s.mu.RUnlock()
		return Summary{}, false
	}
	if sha != "" && prof.WorkflowSHA != sha {
		s.mu.RUnlock()
		return Summary{}, false
	}
	samples := make([]Sample, len(prof.Samples))
	copy(samples, prof.Samples)
	profSHA := prof.WorkflowSHA
	s.mu.RUnlock()

	memValues := make([]int, 0, len(samples))
	durValues := make([]int, 0, len(samples))
	for _, sample := range samples {
		if sample.PeakMemoryMiB > 0 {
			memValues = append(memValues, sample.PeakMemoryMiB)
		}
		durValues = append(durValues, sample.DurationSeconds)
	}

	return Summary{
		WorkflowSHA:        profSHA,
		SampleCount:        len(samples),
		P95MemoryMiB:       nearestRankP95(memValues),
		P95DurationSeconds: nearestRankP95(durValues),
	}, true
}

func nearestRankP95(values []int) int {
	if len(values) == 0 {
		return 0
	}
	slices.Sort(values)
	idx := int(math.Ceil(0.95*float64(len(values)))) - 1
	if idx < 0 {
		idx = 0
	} else if idx >= len(values) {
		idx = len(values) - 1
	}
	return values[idx]
}

// Load reads persisted job profiles from disk.
// A missing file is treated as a no-op; symlink paths are rejected.
func (s *Store) Load() error {
	if s.path == "" {
		return nil
	}
	info, err := os.Lstat(s.path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("profile store path %q must not be a symlink", s.path)
	}

	data, err := os.ReadFile(s.path)
	if err != nil {
		return err
	}

	var payload diskPayload
	if err := json.Unmarshal(data, &payload); err != nil {
		return fmt.Errorf("decode profile store %q: %w", s.path, err)
	}

	loaded := make(map[JobKey]JobProfile, len(payload.Profiles))
	for _, entry := range payload.Profiles {
		key := normalizeKey(entry.Repo, entry.JobName)
		if key.Repo == "" || key.JobName == "" || len(entry.Profile.Samples) == 0 {
			continue
		}
		samples := make([]Sample, len(entry.Profile.Samples))
		copy(samples, entry.Profile.Samples)
		if len(samples) > s.maxSamples {
			samples = samples[len(samples)-s.maxSamples:]
		}
		loaded[key] = JobProfile{
			WorkflowSHA: strings.TrimSpace(entry.Profile.WorkflowSHA),
			Samples:     samples,
		}
	}

	s.mu.Lock()
	s.profiles = loaded
	s.mu.Unlock()
	return nil
}

// Save atomically persists job profiles to disk with 0600 permissions.
// Symlink destination paths are rejected.
func (s *Store) Save() error {
	if s.path == "" {
		return nil
	}
	if info, err := os.Lstat(s.path); err == nil {
		if info.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("profile store path %q must not be a symlink", s.path)
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}

	s.mu.RLock()
	entries := make([]diskProfileEntry, 0, len(s.profiles))
	for key, prof := range s.profiles {
		samples := make([]Sample, len(prof.Samples))
		copy(samples, prof.Samples)
		entries = append(entries, diskProfileEntry{
			Repo:    key.Repo,
			JobName: key.JobName,
			Profile: JobProfile{
				WorkflowSHA: prof.WorkflowSHA,
				Samples:     samples,
			},
		})
	}
	s.mu.RUnlock()

	slices.SortFunc(entries, func(a, b diskProfileEntry) int {
		if c := strings.Compare(a.Repo, b.Repo); c != 0 {
			return c
		}
		return strings.Compare(a.JobName, b.JobName)
	})

	data, err := json.MarshalIndent(diskPayload{
		Version:  1,
		Profiles: entries,
	}, "", "  ")
	if err != nil {
		return fmt.Errorf("encode profile store: %w", err)
	}
	data = append(data, '\n')

	dir := filepath.Dir(s.path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".job-profiles-*.tmp")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, s.path); err != nil {
		return err
	}
	cleanup = false
	return nil
}
