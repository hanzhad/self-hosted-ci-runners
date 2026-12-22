package scheduler_test

import (
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
	"github.com/hanzhad/self-hosted-ci-runners/internal/forge"
	"github.com/hanzhad/self-hosted-ci-runners/internal/scheduler"
)

func acceptanceConfig(hostTag string) config.Config {
	cfg := config.DefaultConfig()
	cfg.HostTag = hostTag
	cfg.Repos = []string{"org/app"}
	cfg.Slots.Little = config.SlotSpec{Count: 2, CPUs: 2, MemoryMiB: 2048, MaxBusySeconds: 1800}
	cfg.Slots.Big = config.SlotSpec{Count: 2, CPUs: 4, MemoryMiB: 4096, MaxBusySeconds: 2700, StealAfterSeconds: 30}
	cfg.Slots.Mega = config.SlotSpec{Count: 1, CPUs: 8, MemoryMiB: 8192, MaxBusySeconds: 7200}
	cfg.MemoryFloorMiB = 1024
	cfg.MaxLoadAvg = 8.0
	return cfg
}

func planSingleJob(t *testing.T, cfg config.Config, now time.Time, job forge.WorkflowJob) scheduler.TickPlan {
	t.Helper()
	mem := 65536
	load := 0.5
	p := scheduler.NewPlanner()
	return p.PlanTick(scheduler.TickInput{
		Now:           now,
		Config:        cfg,
		MemoryAvailMB: &mem,
		LoadAvg1m:     &load,
		RepoSnapshots: map[string]scheduler.RepoSnapshot{
			"org/app": {
				PollOK:     true,
				QueuedJobs: []forge.WorkflowJob{job},
			},
		},
	})
}

func runtimeArchPair() (matchArch, mismatchArch string, ok bool) {
	switch runtime.GOARCH {
	case "amd64":
		return "X64", "ARM64", true
	case "arm64":
		return "ARM64", "X64", true
	default:
		return "", "", false
	}
}

func TestAcceptanceRoutingAndHostLabels(t *testing.T) {
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		hostTag   string
		labels    []string
		wantSpawn bool
		wantClass config.SlotClass
	}{
		{name: "R1 bare self-hosted routes to big", hostTag: "vps", labels: []string{"self-hosted"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R1 ubuntu-latest ignored", hostTag: "vps", labels: []string{"ubuntu-latest"}, wantSpawn: false},
		{name: "R1 macos-latest ignored", hostTag: "vps", labels: []string{"macos-latest"}, wantSpawn: false},
		{name: "R1 unknown label ignored", hostTag: "vps", labels: []string{"self-hosted", "gpu"}, wantSpawn: false},
		{name: "R2 host_tag targets matching host", hostTag: "vps", labels: []string{"self-hosted", "vps"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R2 host_tag matches case-insensitively", hostTag: "vps", labels: []string{"self-hosted", "VPS"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R2 host_tag skips non-matching host", hostTag: "pc", labels: []string{"self-hosted", "vps"}, wantSpawn: false},
		{name: "R3 standalone little", hostTag: "vps", labels: []string{"little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 standalone big", hostTag: "vps", labels: []string{"big"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "R3 standalone mega", hostTag: "vps", labels: []string{"mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "R3 self-hosted little", hostTag: "vps", labels: []string{"self-hosted", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 self-hosted vps mega on vps", hostTag: "vps", labels: []string{"self-hosted", "vps", "mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "R3 self-hosted vps mega skipped on pc", hostTag: "pc", labels: []string{"self-hosted", "vps", "mega"}, wantSpawn: false},
		{name: "R3 self-hosted pc little on pc", hostTag: "pc", labels: []string{"self-hosted", "pc", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "R3 self-hosted pc little skipped on vps", hostTag: "vps", labels: []string{"self-hosted", "pc", "little"}, wantSpawn: false},
	}

	if matchArch, mismatchArch, ok := runtimeArchPair(); ok {
		cases = append(cases,
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 OS and runtime arch exact case", hostTag: "vps", labels: []string{"self-hosted", "Linux", matchArch}, wantSpawn: true, wantClass: config.SlotBig},
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 OS and runtime arch lowercase", hostTag: "vps", labels: []string{"self-hosted", "linux", string([]byte(matchArch))}, wantSpawn: true, wantClass: config.SlotBig},
			struct {
				name      string
				hostTag   string
				labels    []string
				wantSpawn bool
				wantClass config.SlotClass
			}{name: "R4 mismatched arch rejected", hostTag: "vps", labels: []string{"self-hosted", "linux", mismatchArch}, wantSpawn: false},
		)
		// Normalize lowercase test case label so amd64 tests "x64" and arm64 tests "arm64".
		lowerIdx := len(cases) - 2
		if matchArch == "X64" {
			cases[lowerIdx].labels[2] = "x64"
		} else {
			cases[lowerIdx].labels[2] = "arm64"
		}
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := acceptanceConfig(tc.hostTag)
			job := forge.WorkflowJob{
				ID:        int64(100 + i),
				RunID:     int64(1000 + i),
				Repo:      "org/app",
				Status:    "queued",
				Labels:    tc.labels,
				CreatedAt: now,
			}
			plan := planSingleJob(t, cfg, now, job)
			if tc.wantSpawn {
				if len(plan.Spawns) != 1 {
					t.Fatalf("len(Spawns) = %d, want 1 (waiting=%q)", len(plan.Spawns), plan.Waiting)
				}
				sp := plan.Spawns[0]
				if sp.SlotClass != tc.wantClass || sp.JobClass != tc.wantClass {
					t.Fatalf("spawn classes = (%s, %s), want (%s, %s)", sp.SlotClass, sp.JobClass, tc.wantClass, tc.wantClass)
				}
				if !slices.Equal(sp.JobLabels, tc.labels) {
					t.Fatalf("JobLabels = %v, want %v", sp.JobLabels, tc.labels)
				}
				if plan.NonLocalQueued != 0 {
					t.Fatalf("NonLocalQueued = %d, want 0", plan.NonLocalQueued)
				}
			} else {
				if len(plan.Spawns) != 0 {
					t.Fatalf("len(Spawns) = %d, want 0 (%+v)", len(plan.Spawns), plan.Spawns)
				}
				if plan.NonLocalQueued != 1 {
					t.Fatalf("NonLocalQueued = %d, want 1", plan.NonLocalQueued)
				}
			}
		})
	}
}

func TestAcceptanceClaimDelaySeconds(t *testing.T) {
	t0 := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)

	t.Run("zero delay claims immediately", func(t *testing.T) {
		cfg := acceptanceConfig("vps")
		cfg.ClaimDelaySeconds = 0
		job := forge.WorkflowJob{ID: 1, RunID: 10, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted"}, CreatedAt: t0}
		plan := planSingleJob(t, cfg, t0, job)
		if len(plan.Spawns) != 1 {
			t.Fatalf("len(Spawns) = %d, want 1 (waiting=%q)", len(plan.Spawns), plan.Waiting)
		}
	})

	t.Run("positive delay uses job.CreatedAt and blocks mega drain while waiting", func(t *testing.T) {
		cfg := acceptanceConfig("pc")
		cfg.ClaimDelaySeconds = 60
		mem := 65536
		load := 0.5
		p := scheduler.NewPlanner()
		job := forge.WorkflowJob{ID: 2, RunID: 20, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "mega"}, CreatedAt: t0}
		active := []scheduler.PodState{{Name: "busy-big", Repo: "org/app", RunnerName: "pc-busy", JobID: 99, SlotClass: config.SlotBig, CreatedAt: t0}}

		tick := func(now time.Time) scheduler.TickPlan {
			return p.PlanTick(scheduler.TickInput{
				Now:           now,
				Config:        cfg,
				MemoryAvailMB: &mem,
				LoadAvg1m:     &load,
				ActivePods:    active,
				RepoSnapshots: map[string]scheduler.RepoSnapshot{
					"org/app": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
				},
			})
		}

		// Hold before 60s and avoid triggering mega drain barrier.
		before := tick(t0.Add(59 * time.Second))
		if len(before.Spawns) != 0 || before.Waiting != "claim_delay" || before.Draining != nil {
			t.Fatalf("at 59s: spawns=%d waiting=%q draining=%+v, want 0/claim_delay/nil", len(before.Spawns), before.Waiting, before.Draining)
		}
		if len(before.EligibleQueue) != 1 {
			t.Fatalf("at 59s: len(EligibleQueue) = %d, want 1", len(before.EligibleQueue))
		}

		// Clear active pods and advance to exact boundary 60s; mega job spawns.
		active = nil
		atBoundary := tick(t0.Add(60 * time.Second))
		if len(atBoundary.Spawns) != 1 || atBoundary.Spawns[0].SlotClass != config.SlotMega {
			t.Fatalf("at 60s: spawns = %+v, want 1 mega spawn (waiting=%q)", atBoundary.Spawns, atBoundary.Waiting)
		}
	})

	t.Run("positive delay falls back to FirstSeenQueuedAt when CreatedAt is zero", func(t *testing.T) {
		cfg := acceptanceConfig("pc")
		cfg.ClaimDelaySeconds = 30
		mem := 65536
		load := 0.5
		p := scheduler.NewPlanner()
		job := forge.WorkflowJob{ID: 3, RunID: 30, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted"}}

		tick := func(now time.Time) scheduler.TickPlan {
			return p.PlanTick(scheduler.TickInput{
				Now:           now,
				Config:        cfg,
				MemoryAvailMB: &mem,
				LoadAvg1m:     &load,
				RepoSnapshots: map[string]scheduler.RepoSnapshot{
					"org/app": {PollOK: true, QueuedJobs: []forge.WorkflowJob{job}},
				},
			})
		}

		if plan := tick(t0); len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
			t.Fatalf("at t0: spawns=%d waiting=%q, want 0/claim_delay", len(plan.Spawns), plan.Waiting)
		}
		if plan := tick(t0.Add(29 * time.Second)); len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
			t.Fatalf("at t0+29s: spawns=%d waiting=%q, want 0/claim_delay", len(plan.Spawns), plan.Waiting)
		}
		if plan := tick(t0.Add(30 * time.Second)); len(plan.Spawns) != 1 || plan.Spawns[0].SlotClass != config.SlotBig {
			t.Fatalf("at t0+30s: spawns=%+v, want 1 big spawn (waiting=%q)", plan.Spawns, plan.Waiting)
		}
	})
}

func TestAcceptanceVMProfileRoutingAndIsolation(t *testing.T) {
	now := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		profile   config.RuntimeProfile
		hostTag   string
		labels    []string
		wantSpawn bool
		wantClass config.SlotClass
	}{
		// tart -> macOS routing & cross-OS isolation
		{name: "tart self-hosted macOS defaults to big", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "macOS"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "tart little slot", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "macOS", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "tart mega slot", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "macOS", "mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "tart host_tag and alias", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "macos", "MACNODE", "fast-vm"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "tart host_tag mismatch rejected", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "macOS", "other"}, wantSpawn: false},
		{name: "tart rejects Linux", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "Linux"}, wantSpawn: false},
		{name: "tart rejects Windows", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted", "Windows"}, wantSpawn: false},
		{name: "tart out-of-scope bare self-hosted routes to big", profile: config.RuntimeTart, hostTag: "macnode", labels: []string{"self-hosted"}, wantSpawn: true, wantClass: config.SlotBig},

		// qemu -> Windows routing & cross-OS isolation
		{name: "qemu self-hosted Windows defaults to big", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "Windows"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "qemu little slot", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "Windows", "little"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "qemu mega slot", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "Windows", "mega"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "qemu host_tag and alias", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "windows", "winbox", "xl-vm"}, wantSpawn: true, wantClass: config.SlotMega},
		{name: "qemu rejects Linux", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "Linux"}, wantSpawn: false},
		{name: "qemu rejects macOS", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted", "macOS"}, wantSpawn: false},
		{name: "qemu out-of-scope bare self-hosted routes to big", profile: config.RuntimeQEMU, hostTag: "winbox", labels: []string{"self-hosted"}, wantSpawn: true, wantClass: config.SlotBig},

		// hyperv -> Windows routing & cross-OS isolation
		{name: "hyperv self-hosted Windows defaults to big", profile: config.RuntimeHyperV, hostTag: "hv01", labels: []string{"self-hosted", "Windows"}, wantSpawn: true, wantClass: config.SlotBig},
		{name: "hyperv host_tag and alias", profile: config.RuntimeHyperV, hostTag: "hv01", labels: []string{"self-hosted", "Windows", "HV01", "fast-vm"}, wantSpawn: true, wantClass: config.SlotLittle},
		{name: "hyperv rejects Linux", profile: config.RuntimeHyperV, hostTag: "hv01", labels: []string{"self-hosted", "Linux"}, wantSpawn: false},
		{name: "hyperv rejects macOS", profile: config.RuntimeHyperV, hostTag: "hv01", labels: []string{"self-hosted", "macOS"}, wantSpawn: false},

		// Container profiles reject macOS and Windows while preserving bare self-hosted -> big
		{name: "kata-dragonball rejects macOS", profile: config.RuntimeKataDragonball, hostTag: "vps", labels: []string{"self-hosted", "macOS"}, wantSpawn: false},
		{name: "kata-dragonball rejects Windows", profile: config.RuntimeKataDragonball, hostTag: "vps", labels: []string{"self-hosted", "Windows"}, wantSpawn: false},
		{name: "kata-vz rejects macOS", profile: config.RuntimeKataVZ, hostTag: "vps", labels: []string{"self-hosted", "macOS"}, wantSpawn: false},
		{name: "sysbox rejects Windows", profile: config.RuntimeSysbox, hostTag: "vps", labels: []string{"self-hosted", "Windows"}, wantSpawn: false},
		{name: "kata-dragonball bare self-hosted routes to big", profile: config.RuntimeKataDragonball, hostTag: "vps", labels: []string{"self-hosted"}, wantSpawn: true, wantClass: config.SlotBig},
	}

	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := acceptanceConfig(tc.hostTag)
			cfg.RuntimeProfile = tc.profile
			cfg.LabelAliases = map[string]config.SlotClass{
				"fast-vm": config.SlotLittle,
				"xl-vm":   config.SlotMega,
			}
			job := forge.WorkflowJob{
				ID:        int64(500 + i),
				RunID:     int64(5000 + i),
				Repo:      "org/app",
				Status:    "queued",
				Labels:    tc.labels,
				CreatedAt: now,
			}
			plan := planSingleJob(t, cfg, now, job)
			if tc.wantSpawn {
				if len(plan.Spawns) != 1 || plan.Spawns[0].SlotClass != tc.wantClass || plan.Spawns[0].JobClass != tc.wantClass {
					t.Fatalf("spawns = %+v, want 1 spawn of class %s (waiting=%q)", plan.Spawns, tc.wantClass, plan.Waiting)
				}
				if !slices.Equal(plan.Spawns[0].JobLabels, tc.labels) {
					t.Fatalf("JobLabels = %v, want %v", plan.Spawns[0].JobLabels, tc.labels)
				}
				if plan.NonLocalQueued != 0 {
					t.Fatalf("NonLocalQueued = %d, want 0", plan.NonLocalQueued)
				}
			} else {
				if len(plan.Spawns) != 0 || plan.NonLocalQueued != 1 {
					t.Fatalf("spawns=%d NonLocalQueued=%d, want 0 and 1", len(plan.Spawns), plan.NonLocalQueued)
				}
			}
		})
	}

	t.Run("claim_delay_seconds and steal_after_seconds compose on VM profiles", func(t *testing.T) {
		for _, tc := range []struct {
			profile config.RuntimeProfile
			osLabel string
		}{
			{config.RuntimeTart, "macOS"},
			{config.RuntimeQEMU, "Windows"},
			{config.RuntimeHyperV, "Windows"},
		} {
			t.Run(string(tc.profile), func(t *testing.T) {
				cfg := acceptanceConfig("vmhost")
				cfg.RuntimeProfile = tc.profile
				cfg.Slots.Little.Count = 1
				cfg.Slots.Big.Count = 1
				cfg.Slots.Big.StealAfterSeconds = 30
				cfg.ClaimDelaySeconds = 45

				mem := 65536
				load := 0.5
				p := scheduler.NewPlanner()
				activeLittle := []scheduler.PodState{{
					Name:       "busy-little",
					RunnerName: "busy-little",
					Repo:       "org/app",
					JobID:      10,
					SlotClass:  config.SlotLittle,
					JobClass:   config.SlotLittle,
					CreatedAt:  now,
				}}
				labels := []string{"self-hosted", tc.osLabel, "little"}
				queued := forge.WorkflowJob{ID: 11, RunID: 110, Repo: "org/app", Status: "queued", Labels: labels, CreatedAt: now}

				tick := func(at time.Time) scheduler.TickPlan {
					return p.PlanTick(scheduler.TickInput{
						Now:           at,
						Config:        cfg,
						MemoryAvailMB: &mem,
						LoadAvg1m:     &load,
						ActivePods:    activeLittle,
						RepoSnapshots: map[string]scheduler.RepoSnapshot{
							"org/app": {PollOK: true, QueuedJobs: []forge.WorkflowJob{queued}},
						},
					})
				}

				if plan := tick(now.Add(35 * time.Second)); len(plan.Spawns) != 0 || plan.Waiting != "claim_delay" {
					t.Fatalf("at 35s: spawns=%d waiting=%q, want 0/claim_delay", len(plan.Spawns), plan.Waiting)
				}
				planSteal := tick(now.Add(45 * time.Second))
				if len(planSteal.Spawns) != 1 || planSteal.Spawns[0].SlotClass != config.SlotBig || planSteal.Spawns[0].JobClass != config.SlotLittle {
					t.Fatalf("at 45s: spawns = %+v, want big stealing little", planSteal.Spawns)
				}
				if !slices.Equal(planSteal.Spawns[0].JobLabels, labels) {
					t.Fatalf("at 45s: JobLabels = %v, want %v", planSteal.Spawns[0].JobLabels, labels)
				}
			})
		}
	})
}

func TestAcceptanceTart2VMCapAndMegaDrain(t *testing.T) {
	now := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
	mem := 65536
	load := 0.5

	cfg := acceptanceConfig("mac-mini")
	cfg.RuntimeProfile = config.RuntimeTart
	cfg.Slots.Little.Count = 2
	cfg.Slots.Big.Count = 2
	cfg.Slots.Mega.Count = 1

	t.Run("tart never spawns more than 2 VMs even when little=2 and big=2", func(t *testing.T) {
		jobs := []forge.WorkflowJob{
			{ID: 1, RunID: 101, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: now},
			{ID: 2, RunID: 102, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "big"}, CreatedAt: now.Add(time.Second)},
			{ID: 3, RunID: 103, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: now.Add(2 * time.Second)},
			{ID: 4, RunID: 104, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "big"}, CreatedAt: now.Add(3 * time.Second)},
		}
		plan := scheduler.NewPlanner().PlanTick(scheduler.TickInput{
			Now:           now,
			Config:        cfg,
			MemoryAvailMB: &mem,
			LoadAvg1m:     &load,
			RepoSnapshots: map[string]scheduler.RepoSnapshot{
				"org/app": {PollOK: true, QueuedJobs: jobs},
			},
		})
		if len(plan.Spawns) != 2 || plan.Spawns[0].JobID != 2 || plan.Spawns[1].JobID != 4 {
			t.Fatalf("spawns = %+v, want jobs 2 and 4 only", plan.Spawns)
		}
		if plan.Waiting != "slots" {
			t.Fatalf("Waiting = %q, want slots", plan.Waiting)
		}
	})

	t.Run("mega drain evaluated before 2-VM cap when 2 VMs active", func(t *testing.T) {
		activeTwo := []scheduler.PodState{
			{Name: "tart-1", RunnerName: "tart-1", Repo: "org/app", JobID: 10, SlotClass: config.SlotLittle, JobClass: config.SlotLittle, CreatedAt: now},
			{Name: "tart-2", RunnerName: "tart-2", Repo: "org/app", JobID: 11, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: now},
		}
		p := scheduler.NewPlanner()
		drainPlan := p.PlanTick(scheduler.TickInput{
			Now:           now.Add(5 * time.Second),
			Config:        cfg,
			MemoryAvailMB: &mem,
			LoadAvg1m:     &load,
			ActivePods:    activeTwo,
			RepoSnapshots: map[string]scheduler.RepoSnapshot{
				"org/app": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 20, RunID: 200, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "little"}, CreatedAt: now},
						{ID: 21, RunID: 201, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "mega"}, CreatedAt: now.Add(time.Second)},
					},
				},
			},
		})
		if len(drainPlan.Spawns) != 0 || drainPlan.Draining == nil || drainPlan.Waiting != "draining" {
			t.Fatalf("drain with 2 active VMs: spawns=%d draining=%+v waiting=%q, want 0/non-nil/draining",
				len(drainPlan.Spawns), drainPlan.Draining, drainPlan.Waiting)
		}

		// Once active VMs exit, mega spawns and drain clears.
		spawnPlan := p.PlanTick(scheduler.TickInput{
			Now:           now.Add(30 * time.Second),
			Config:        cfg,
			MemoryAvailMB: &mem,
			LoadAvg1m:     &load,
			ActivePods:    nil,
			RepoSnapshots: map[string]scheduler.RepoSnapshot{
				"org/app": {
					PollOK: true,
					QueuedJobs: []forge.WorkflowJob{
						{ID: 21, RunID: 201, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "macOS", "mega"}, CreatedAt: now.Add(time.Second)},
					},
				},
			},
		})
		if len(spawnPlan.Spawns) != 1 || spawnPlan.Spawns[0].JobID != 21 || spawnPlan.Spawns[0].SlotClass != config.SlotMega || spawnPlan.Draining != nil {
			t.Fatalf("after drain: spawns=%+v draining=%+v, want mega job 21 and nil draining", spawnPlan.Spawns, spawnPlan.Draining)
		}
	})

	t.Run("qemu and hyperv are not capped at 2 VMs", func(t *testing.T) {
		activeTwo := []scheduler.PodState{
			{Name: "win-1", RunnerName: "win-1", Repo: "org/app", JobID: 30, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: now},
			{Name: "win-2", RunnerName: "win-2", Repo: "org/app", JobID: 31, SlotClass: config.SlotBig, JobClass: config.SlotBig, CreatedAt: now},
		}
		for _, profile := range []config.RuntimeProfile{config.RuntimeQEMU, config.RuntimeHyperV} {
			winCfg := cfg
			winCfg.RuntimeProfile = profile
			winCfg.Slots.Big.Count = 3
			plan := scheduler.NewPlanner().PlanTick(scheduler.TickInput{
				Now:           now,
				Config:        winCfg,
				MemoryAvailMB: &mem,
				LoadAvg1m:     &load,
				ActivePods:    activeTwo,
				RepoSnapshots: map[string]scheduler.RepoSnapshot{
					"org/app": {
						PollOK: true,
						QueuedJobs: []forge.WorkflowJob{
							{ID: 32, RunID: 302, Repo: "org/app", Status: "queued", Labels: []string{"self-hosted", "Windows", "big"}, CreatedAt: now},
						},
					},
				},
			})
			if len(plan.Spawns) != 1 || plan.Spawns[0].JobID != 32 {
				t.Fatalf("%s with 2 active VMs: spawns = %+v, want 3rd VM spawn", profile, plan.Spawns)
			}
		}
	})
}
