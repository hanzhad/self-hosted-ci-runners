package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/auth"
	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/profiles"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

var _ PodMemorySampler = (*CLIDockerClient)(nil)

type fakeDockerWithSampler struct {
	*fakeDocker
	mu          sync.Mutex
	sampleCalls [][]string
	sampleFn    func(ctx context.Context, podNames []string) (map[string]int, error)
}

func (f *fakeDockerWithSampler) SamplePodMemoryMiB(ctx context.Context, podNames []string) (map[string]int, error) {
	f.mu.Lock()
	f.sampleCalls = append(f.sampleCalls, slices.Clone(podNames))
	fn := f.sampleFn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, podNames)
	}
	return nil, nil
}

type diskJobProfiles struct {
	Version  int `json:"version"`
	Profiles []struct {
		Repo    string `json:"repo"`
		JobName string `json:"job_name"`
		Profile struct {
			WorkflowSHA string `json:"workflow_sha"`
			Samples     []struct {
				PeakMemoryMiB   int `json:"peak_memory_mib"`
				DurationSeconds int `json:"duration_seconds"`
			} `json:"samples"`
		} `json:"profile"`
	} `json:"profiles"`
}

func readJobProfilesDisk(t *testing.T, path string) diskJobProfiles {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("os.ReadFile(%q) error = %v", path, err)
	}
	var doc diskJobProfiles
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("json.Unmarshal(%q) error = %v\nraw: %s", path, err, string(raw))
	}
	if doc.Version != 1 {
		t.Fatalf("job-profiles.json version = %d, want 1", doc.Version)
	}
	return doc
}

func TestCLIDockerClientSamplePodMemoryMiB(t *testing.T) {
	t.Run("empty and whitespace pod names skip docker command", func(t *testing.T) {
		called := false
		cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			called = true
			return nil, errors.New("unexpected docker invocation")
		}))

		got, err := cli.SamplePodMemoryMiB(context.Background(), []string{"", "   ", "\t"})
		if err != nil {
			t.Fatalf("SamplePodMemoryMiB() error = %v, want nil", err)
		}
		if got != nil {
			t.Fatalf("SamplePodMemoryMiB() = %v, want nil", got)
		}
		if called {
			t.Fatal("expected docker command not to be called for empty pod names")
		}
	})

	t.Run("parses IEC and SI units, trims slashes, deduplicates, skips invalid lines, keeps max", func(t *testing.T) {
		var gotArgs []string
		cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
			gotArgs = append([]string{name}, args...)
			out := strings.Join([]string{
				"WARNING: daemon stderr noise before json",
				"",
				`{"Name":"/pod-mib","Container":"cid-1","MemUsage":"256MiB / 2GiB"}`,
				`{"Name":"/pod-mib","Container":"cid-1","MemUsage":"512MiB / 2GiB"}`,
				`{"Name":"/pod-mib","Container":"cid-1","MemUsage":"128MiB / 2GiB"}`,
				`{"Name":"/pod-gib","Container":"cid-2","MemUsage":"1.5GiB / 4GiB"}`,
				`{"Name":"/pod-kib","Container":"cid-3","MemUsage":"512KiB / 1GiB"}`,
				`{"Name":"/pod-b","Container":"cid-4","MemUsage":"500B / 1GiB"}`,
				`{"Name":"","Container":"/pod-container-fallback","MemUsage":"100MiB / 1GiB"}`,
				`{"Name":"/pod-si-kb","Container":"cid-5","MemUsage":"128kB / 1GB"}`,
				`{"Name":"/pod-si-mb","Container":"cid-6","MemUsage":"256MB / 1GB"}`,
				`{"Name":"/pod-si-gb","Container":"cid-7","MemUsage":"2GB / 8GB"}`,
				`{"Name":"/pod-zero","Container":"cid-8","MemUsage":"0B / 0B"}`,
				`{"Name":"/pod-dash","Container":"cid-9","MemUsage":"-- / --"}`,
				`{"Name":"/pod-na","Container":"cid-10","MemUsage":"N/A / N/A"}`,
				`{"Name":"/pod-empty","Container":"cid-11","MemUsage":""}`,
				"another trailing warning line",
			}, "\n")
			return []byte(out), nil
		}))

		samples, err := cli.SamplePodMemoryMiB(context.Background(), []string{
			" pod-mib ",
			"pod-gib",
			"pod-mib",
			"pod-kib",
			"pod-b",
			"pod-container-fallback",
			"pod-si-kb",
			"pod-si-mb",
			"pod-si-gb",
			"pod-zero",
			"pod-dash",
			"pod-na",
			"pod-empty",
			"",
		})
		if err != nil {
			t.Fatalf("SamplePodMemoryMiB() error = %v", err)
		}

		wantPrefix := []string{"docker", "stats", "--no-stream", "--no-trunc", "--format", "{{json .}}"}
		wantArgs := append(wantPrefix,
			"pod-mib",
			"pod-gib",
			"pod-kib",
			"pod-b",
			"pod-container-fallback",
			"pod-si-kb",
			"pod-si-mb",
			"pod-si-gb",
			"pod-zero",
			"pod-dash",
			"pod-na",
			"pod-empty",
		)
		if !slices.Equal(gotArgs, wantArgs) {
			t.Fatalf("docker args = %v, want %v", gotArgs, wantArgs)
		}

		// Verify IEC exact values and sub-MiB rounding.
		if samples["pod-mib"] != 512 {
			t.Errorf("samples[pod-mib] = %d, want 512", samples["pod-mib"])
		}
		if samples["pod-gib"] != 1536 {
			t.Errorf("samples[pod-gib] = %d, want 1536", samples["pod-gib"])
		}
		if samples["pod-kib"] != 1 {
			t.Errorf("samples[pod-kib] = %d, want 1", samples["pod-kib"])
		}
		if samples["pod-b"] != 1 {
			t.Errorf("samples[pod-b] = %d, want 1", samples["pod-b"])
		}
		if samples["pod-container-fallback"] != 100 {
			t.Errorf("samples[pod-container-fallback] = %d, want 100", samples["pod-container-fallback"])
		}

		// Verify SI units parsed to positive MiB values.
		if samples["pod-si-kb"] != 1 {
			t.Errorf("samples[pod-si-kb] = %d, want 1", samples["pod-si-kb"])
		}
		if samples["pod-si-mb"] <= 0 || samples["pod-si-mb"] > 256 {
			t.Errorf("samples[pod-si-mb] = %d, want in (0, 256]", samples["pod-si-mb"])
		}
		if samples["pod-si-gb"] < 1900 || samples["pod-si-gb"] > 2048 {
			t.Errorf("samples[pod-si-gb] = %d, want in [1900, 2048]", samples["pod-si-gb"])
		}

		for _, skipped := range []string{"pod-zero", "pod-dash", "pod-na", "pod-empty"} {
			if _, ok := samples[skipped]; ok {
				t.Errorf("expected %q to be skipped, got %d", skipped, samples[skipped])
			}
		}
	})

	t.Run("multi-pod batch error falls back to per-pod stats", func(t *testing.T) {
		var calls [][]string
		cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, name string, args ...string) ([]byte, error) {
			calls = append(calls, append([]string{name}, args...))
			// Batch call fails because pod-gone exited.
			if len(args) == 7 {
				return []byte("Error response from daemon: No such container: pod-gone"), errors.New("exit status 1")
			}
			// Per-pod calls: pod-gone fails, pod-live succeeds.
			if len(args) == 6 && args[5] == "pod-gone" {
				return []byte("Error response from daemon: No such container: pod-gone"), errors.New("exit status 1")
			}
			if len(args) == 6 && args[5] == "pod-live" {
				return []byte(`{"Name":"/pod-live","Container":"cid-live","MemUsage":"320MiB / 2GiB"}`), nil
			}
			return nil, fmt.Errorf("unexpected args: %v", args)
		}))

		samples, err := cli.SamplePodMemoryMiB(context.Background(), []string{"pod-gone", "pod-live"})
		if err != nil {
			t.Fatalf("SamplePodMemoryMiB() error = %v, want nil on partial fallback success", err)
		}
		if len(calls) != 3 {
			t.Fatalf("docker call count = %d, want 3 (1 batch + 2 per-pod)", len(calls))
		}
		if samples["pod-live"] != 320 {
			t.Errorf("samples[pod-live] = %d, want 320", samples["pod-live"])
		}
		if _, ok := samples["pod-gone"]; ok {
			t.Errorf("expected pod-gone to be absent, got %d", samples["pod-gone"])
		}
	})

	t.Run("all pods failing returns nil and error", func(t *testing.T) {
		cli := NewCLIDockerClient(WithCommandRunner(func(_ context.Context, _ string, _ ...string) ([]byte, error) {
			return []byte("daemon unavailable"), errors.New("exit status 1")
		}))

		samples, err := cli.SamplePodMemoryMiB(context.Background(), []string{"pod-a", "pod-b"})
		if err == nil {
			t.Fatal("SamplePodMemoryMiB() error = nil, want non-nil")
		}
		if samples != nil {
			t.Fatalf("SamplePodMemoryMiB() = %v, want nil", samples)
		}
	})
}

func TestDaemonSamplesActivePodPeakMemory(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	t.Run("tracks running maximum across ticks when peak reader returns false", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Paths.StateDir = t.TempDir()
		storePath := filepath.Join(cfg.Paths.StateDir, "job-profiles.json")
		store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

		now := t0
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-peak", Status: "queued", CreatedAt: t0},
		}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 101, RunID: 10, Repo: "org/app", Name: "unit-tests", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
		}
		dk := &fakeDocker{}

		sampleSeq := []int{256, 768, 412}
		sampleIdx := 0

		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithProfileStore(store),
			WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
				return 0, false
			}),
			WithPodMemorySampler(func(_ context.Context, podNames []string) (map[string]int, error) {
				if len(podNames) == 0 || sampleIdx >= len(sampleSeq) {
					return nil, nil
				}
				v := sampleSeq[sampleIdx]
				sampleIdx++
				return map[string]int{podNames[0]: v}, nil
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		// Tick 1: spawn pod.
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 1 RunOnce() error = %v", err)
		}
		if len(dk.runCalls) != 1 {
			t.Fatalf("runCalls = %d, want 1", len(dk.runCalls))
		}
		spawned := dk.runCalls[0]
		fg.runs["org/app"] = nil
		fg.jobs[10] = nil

		activePods := []scheduler.PodState{
			{
				Name:       spawned.Name,
				RunnerName: spawned.RunnerID,
				Repo:       "org/app",
				JobID:      101,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			},
		}
		fg.runners["org/app"] = []forge.Runner{
			{ID: 500, Name: spawned.RunnerID, Status: "online", Busy: true},
		}

		// Ticks 2-4: active pod sampled at 256, 768, 412 MiB.
		for i := 1; i <= 3; i++ {
			now = t0.Add(time.Duration(i*15) * time.Second)
			dk.pods = activePods
			if _, err := d.RunOnce(context.Background()); err != nil {
				t.Fatalf("tick %d RunOnce() error = %v", i+1, err)
			}
		}

		// Tick 5: pod completes normally.
		now = t0.Add(60 * time.Second)
		dk.pods = nil
		fg.runners["org/app"] = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("tick 5 RunOnce() error = %v", err)
		}

		if sampleIdx != 3 {
			t.Fatalf("sampler called %d times, want 3", sampleIdx)
		}

		doc := readJobProfilesDisk(t, storePath)
		if len(doc.Profiles) != 1 || len(doc.Profiles[0].Profile.Samples) != 1 {
			t.Fatalf("unexpected profiles on disk: %+v", doc)
		}
		sample := doc.Profiles[0].Profile.Samples[0]
		if sample.PeakMemoryMiB != 768 {
			t.Errorf("peak_memory_mib = %d, want 768", sample.PeakMemoryMiB)
		}
		if sample.DurationSeconds != 60 {
			t.Errorf("duration_seconds = %d, want 60", sample.DurationSeconds)
		}
	})

	t.Run("combines sampled peak and reader peak using max", func(t *testing.T) {
		cases := []struct {
			name    string
			sampled int
			reader  int
			want    int
		}{
			{name: "reader higher than sampled", sampled: 512, reader: 768, want: 768},
			{name: "sampled higher than reader", sampled: 896, reader: 640, want: 896},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				cfg := daemonTestConfig(t)
				cfg.Paths.StateDir = t.TempDir()
				storePath := filepath.Join(cfg.Paths.StateDir, "job-profiles.json")
				store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

				now := t0
				fg := newFakeForge()
				fg.runs["org/app"] = []forge.WorkflowRun{
					{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-max", Status: "queued", CreatedAt: t0},
				}
				fg.jobs[10] = []forge.WorkflowJob{
					{ID: 101, RunID: 10, Repo: "org/app", Name: "build", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
				}
				dk := &fakeDocker{}

				d, err := NewDaemon(
					cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
					WithClock(func() time.Time { return now }),
					WithProfileStore(store),
					WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
						return tc.reader, true
					}),
					WithPodMemorySampler(func(_ context.Context, podNames []string) (map[string]int, error) {
						if len(podNames) == 0 {
							return nil, nil
						}
						return map[string]int{podNames[0]: tc.sampled}, nil
					}),
				)
				if err != nil {
					t.Fatalf("NewDaemon() error = %v", err)
				}

				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("spawn tick error = %v", err)
				}
				spawned := dk.runCalls[0]
				fg.runs["org/app"] = nil
				fg.jobs[10] = nil

				now = t0.Add(20 * time.Second)
				dk.pods = []scheduler.PodState{
					{
						Name:       spawned.Name,
						RunnerName: spawned.RunnerID,
						Repo:       "org/app",
						JobID:      101,
						SlotClass:  config.SlotLittle,
						JobClass:   config.SlotLittle,
						CreatedAt:  t0,
					},
				}
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("active tick error = %v", err)
				}

				now = t0.Add(40 * time.Second)
				dk.pods = nil
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("complete tick error = %v", err)
				}

				doc := readJobProfilesDisk(t, storePath)
				if len(doc.Profiles) != 1 || len(doc.Profiles[0].Profile.Samples) != 1 {
					t.Fatalf("unexpected profiles on disk: %+v", doc)
				}
				got := doc.Profiles[0].Profile.Samples[0].PeakMemoryMiB
				if got != tc.want {
					t.Errorf("peak_memory_mib = %d, want %d", got, tc.want)
				}
			})
		}
	})

	t.Run("sampler error does not fail RunOnce or break duration recording", func(t *testing.T) {
		cfg := daemonTestConfig(t)
		cfg.Paths.StateDir = t.TempDir()
		storePath := filepath.Join(cfg.Paths.StateDir, "job-profiles.json")
		store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

		now := t0
		fg := newFakeForge()
		fg.runs["org/app"] = []forge.WorkflowRun{
			{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-err", Status: "queued", CreatedAt: t0},
		}
		fg.jobs[10] = []forge.WorkflowJob{
			{ID: 101, RunID: 10, Repo: "org/app", Name: "lint", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
		}
		dk := &fakeDocker{}

		var logs []string
		d, err := NewDaemon(
			cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
			WithClock(func() time.Time { return now }),
			WithProfileStore(store),
			WithLogger(func(format string, args ...any) {
				logs = append(logs, fmt.Sprintf(format, args...))
			}),
			WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
				return 0, false
			}),
			WithPodMemorySampler(func(_ context.Context, _ []string) (map[string]int, error) {
				return nil, errors.New("docker stats unavailable")
			}),
		)
		if err != nil {
			t.Fatalf("NewDaemon() error = %v", err)
		}

		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("spawn tick error = %v", err)
		}
		spawned := dk.runCalls[0]
		fg.runs["org/app"] = nil
		fg.jobs[10] = nil

		now = t0.Add(15 * time.Second)
		dk.pods = []scheduler.PodState{
			{
				Name:       spawned.Name,
				RunnerName: spawned.RunnerID,
				Repo:       "org/app",
				JobID:      101,
				SlotClass:  config.SlotLittle,
				JobClass:   config.SlotLittle,
				CreatedAt:  t0,
			},
		}
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("active tick should not fail on sampler error, got: %v", err)
		}

		now = t0.Add(30 * time.Second)
		dk.pods = nil
		if _, err := d.RunOnce(context.Background()); err != nil {
			t.Fatalf("complete tick error = %v", err)
		}

		doc := readJobProfilesDisk(t, storePath)
		if len(doc.Profiles) != 1 || len(doc.Profiles[0].Profile.Samples) != 1 {
			t.Fatalf("unexpected profiles on disk: %+v", doc)
		}
		sample := doc.Profiles[0].Profile.Samples[0]
		if sample.PeakMemoryMiB != 0 {
			t.Errorf("peak_memory_mib = %d, want 0", sample.PeakMemoryMiB)
		}
		if sample.DurationSeconds != 30 {
			t.Errorf("duration_seconds = %d, want 30", sample.DurationSeconds)
		}
	})

	t.Run("end-to-end CLIDockerClient across container runtimes", func(t *testing.T) {
		runtimes := []config.RuntimeProfile{
			config.RuntimeKataDragonball,
			config.RuntimeKataVZ,
			config.RuntimeSysbox,
		}

		for _, rt := range runtimes {
			t.Run(string(rt), func(t *testing.T) {
				cfg := daemonTestConfig(t)
				cfg.RuntimeProfile = rt
				cfg.Paths.StateDir = t.TempDir()
				storePath := filepath.Join(cfg.Paths.StateDir, "job-profiles.json")
				store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

				now := t0
				fg := newFakeForge()
				fg.runs["org/app"] = []forge.WorkflowRun{
					{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-e2e", Status: "queued", CreatedAt: t0},
				}
				fg.jobs[10] = []forge.WorkflowJob{
					{ID: 101, RunID: 10, Repo: "org/app", Name: "integration", Status: "queued", Labels: []string{"self-hosted", "linux", "x64", "little"}, CreatedAt: t0},
				}

				var mu sync.Mutex
				var podName string
				podActive := false
				statsCalls := 0
				cli := NewCLIDockerClient(
					WithDockerRuntimeProfile(rt),
					WithCommandRunner(func(_ context.Context, _ string, args ...string) ([]byte, error) {
						if len(args) == 0 {
							return nil, errors.New("empty docker args")
						}
						mu.Lock()
						defer mu.Unlock()
						switch args[0] {
						case "run":
							for i := 0; i < len(args)-1; i++ {
								if args[i] == "--name" {
									podName = args[i+1]
									break
								}
							}
							return []byte("cid-12345"), nil
						case "ps":
							if !podActive || podName == "" {
								return nil, nil
							}
							line := fmt.Sprintf(
								`{"Names":"/%s","State":"running","Status":"Up 20 seconds","CreatedAt":"%s","Labels":"ci-runners.runner-id=%s,ci-runners.slot-class=little,ci-runners.job-class=little,ci-runners.repo=org/app,ci-runners.job-id=101"}`,
								podName,
								t0.Format("2006-01-02 15:04:05 -0700 MST"),
								podName,
							)
							return []byte(line), nil
						case "stats":
							statsCalls++
							usage := "612MiB / 2GiB"
							if statsCalls > 1 {
								usage = "384MiB / 2GiB"
							}
							line := fmt.Sprintf(`{"Name":"/%s","Container":"cid-12345","MemUsage":"%s"}`, podName, usage)
							return []byte(line), nil
						default:
							return nil, nil
						}
					}),
				)

				d, err := NewDaemon(
					cfg, fg, cli, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
					WithClock(func() time.Time { return now }),
					WithRuntimeProfile(rt),
					WithProfileStore(store),
					WithPodMemoryPeakReader(func(_ context.Context, _ string) (int, bool) {
						return 0, false
					}),
				)
				if err != nil {
					t.Fatalf("NewDaemon() error = %v", err)
				}

				// Tick 1: spawn pod via docker run.
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("tick 1 RunOnce() error = %v", err)
				}
				fg.runs["org/app"] = nil
				fg.jobs[10] = nil

				// Tick 2: active pod sampled at 612 MiB.
				mu.Lock()
				podActive = true
				mu.Unlock()
				now = t0.Add(20 * time.Second)
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("tick 2 RunOnce() error = %v", err)
				}

				// Tick 3: active pod sampled at 384 MiB.
				now = t0.Add(35 * time.Second)
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("tick 3 RunOnce() error = %v", err)
				}

				// Tick 4: pod completed.
				mu.Lock()
				podActive = false
				mu.Unlock()
				now = t0.Add(50 * time.Second)
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("tick 4 RunOnce() error = %v", err)
				}

				if statsCalls != 2 {
					t.Fatalf("docker stats calls = %d, want 2", statsCalls)
				}

				doc := readJobProfilesDisk(t, storePath)
				if len(doc.Profiles) != 1 || len(doc.Profiles[0].Profile.Samples) != 1 {
					t.Fatalf("unexpected profiles on disk: %+v", doc)
				}
				sample := doc.Profiles[0].Profile.Samples[0]
				if sample.PeakMemoryMiB != 612 {
					t.Errorf("peak_memory_mib = %d, want 612", sample.PeakMemoryMiB)
				}
				if sample.DurationSeconds != 50 {
					t.Errorf("duration_seconds = %d, want 50", sample.DurationSeconds)
				}
			})
		}
	})

	t.Run("VM runtime profile skips container stats sampling", func(t *testing.T) {
		vmRuntimes := []struct {
			profile config.RuntimeProfile
			labels  []string
		}{
			{profile: config.RuntimeTart, labels: []string{"self-hosted", "macOS"}},
			{profile: config.RuntimeQEMU, labels: []string{"self-hosted", "Windows"}},
		}

		for _, tc := range vmRuntimes {
			rt := tc.profile
			t.Run(string(rt), func(t *testing.T) {
				cfg := daemonTestConfig(t)
				cfg.RuntimeProfile = rt
				cfg.Paths.StateDir = t.TempDir()
				storePath := filepath.Join(cfg.Paths.StateDir, "job-profiles.json")
				store := profiles.NewStore(storePath, profiles.DefaultMaxSamples)

				now := t0
				fg := newFakeForge()
				fg.runs["org/app"] = []forge.WorkflowRun{
					{ID: 10, Name: "CI", HeadBranch: "main", HeadSHA: "sha-vm", Status: "queued", CreatedAt: t0},
				}
				fg.jobs[10] = []forge.WorkflowJob{
					{ID: 101, RunID: 10, Repo: "org/app", Name: "vm-test", Status: "queued", Labels: tc.labels, CreatedAt: t0},
				}
				dk := &fakeDockerWithSampler{
					fakeDocker: &fakeDocker{},
					sampleFn: func(_ context.Context, _ []string) (map[string]int, error) {
						return map[string]int{"should-not-be-called": 999}, nil
					},
				}

				d, err := NewDaemon(
					cfg, fg, dk, fakeTokens{owners: []auth.OwnerTokenMeta{{Owner: "org"}}},
					WithClock(func() time.Time { return now }),
					WithRuntimeProfile(rt),
					WithProfileStore(store),
				)
				if err != nil {
					t.Fatalf("NewDaemon() error = %v", err)
				}

				// Tick 1: spawn pod.
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("spawn tick error = %v", err)
				}
				if len(dk.runCalls) != 1 {
					t.Fatalf("runCalls = %d, want 1", len(dk.runCalls))
				}
				spawned := dk.runCalls[0]
				fg.runs["org/app"] = nil
				fg.jobs[10] = nil

				// Tick 2: active pod.
				now = t0.Add(20 * time.Second)
				dk.pods = []scheduler.PodState{
					{
						Name:       spawned.Name,
						RunnerName: spawned.RunnerID,
						Repo:       "org/app",
						JobID:      101,
						SlotClass:  config.SlotLittle,
						JobClass:   config.SlotLittle,
						CreatedAt:  t0,
					},
				}
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("active tick error = %v", err)
				}

				// Tick 3: complete.
				now = t0.Add(40 * time.Second)
				dk.pods = nil
				if _, err := d.RunOnce(context.Background()); err != nil {
					t.Fatalf("complete tick error = %v", err)
				}

				dk.mu.Lock()
				calls := len(dk.sampleCalls)
				dk.mu.Unlock()
				if calls != 0 {
					t.Fatalf("SamplePodMemoryMiB called %d times on VM runtime %q, want 0", calls, rt)
				}

				doc := readJobProfilesDisk(t, storePath)
				if len(doc.Profiles) != 1 || len(doc.Profiles[0].Profile.Samples) != 1 {
					t.Fatalf("unexpected profiles on disk: %+v", doc)
				}
				sample := doc.Profiles[0].Profile.Samples[0]
				if sample.PeakMemoryMiB != 0 {
					t.Errorf("peak_memory_mib = %d, want 0", sample.PeakMemoryMiB)
				}
				if sample.DurationSeconds != 40 {
					t.Errorf("duration_seconds = %d, want 40", sample.DurationSeconds)
				}
			})
		}
	})
}
