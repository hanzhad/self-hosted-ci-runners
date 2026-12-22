package profiles

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestStoreRecordAndLookup(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	s := NewStore(path, 0)
	s.Record("org/app", "test", "sha-aaa", 512, 90*time.Second, now)
	s.Record("org/app", "lint", "sha-bbb", 256, 30*time.Second, now.Add(time.Minute))

	got, ok := s.Lookup("org/app", "test", "sha-aaa")
	if !ok {
		t.Fatalf("Lookup(org/app, test, sha-aaa) returned ok=false, want true")
	}
	if got.WorkflowSHA != "sha-aaa" {
		t.Errorf("WorkflowSHA = %q, want %q", got.WorkflowSHA, "sha-aaa")
	}
	if got.SampleCount != 1 {
		t.Errorf("SampleCount = %d, want 1", got.SampleCount)
	}
	if got.P95MemoryMiB != 512 {
		t.Errorf("P95MemoryMiB = %d, want 512", got.P95MemoryMiB)
	}
	if got.P95DurationSeconds != 90 {
		t.Errorf("P95DurationSeconds = %d, want 90", got.P95DurationSeconds)
	}

	if _, ok := s.Lookup("org/app", "missing", "sha-aaa"); ok {
		t.Errorf("Lookup(missing) returned ok=true, want false")
	}
	if _, ok := s.Lookup("org/other", "test", "sha-aaa"); ok {
		t.Errorf("Lookup(org/other) returned ok=true, want false")
	}
	if _, ok := s.Lookup("org/app", "test", ""); !ok {
		t.Errorf("Lookup with empty workflowSHA returned ok=false, want true")
	}
}

func TestStoreIgnoresInvalidSamples(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "profiles.json"), 5)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	s.Record("", "test", "sha-1", 512, 10*time.Second, now)
	s.Record("org/app", "", "sha-1", 512, 10*time.Second, now)
	s.Record("org/app", "test", "sha-1", 512, 0, now)
	s.Record("org/app", "test", "sha-1", 512, -5*time.Second, now)

	if _, ok := s.Lookup("org/app", "test", "sha-1"); ok {
		t.Fatalf("expected invalid samples to be ignored")
	}
	if _, ok := s.Lookup("", "test", "sha-1"); ok {
		t.Fatalf("expected empty repo sample to be ignored")
	}
	if _, ok := s.Lookup("org/app", "", "sha-1"); ok {
		t.Fatalf("expected empty jobName sample to be ignored")
	}
}

func TestStoreSaveAndLoadPersistence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "profiles.json")
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	emptyStore := NewStore(path, DefaultMaxSamples)
	if err := emptyStore.Load(); err != nil {
		t.Fatalf("Load() on missing file returned error = %v, want nil", err)
	}

	s := NewStore(path, DefaultMaxSamples)
	s.Record("org/app", "build", "sha-123", 1024, 120*time.Second, now)
	s.Record("org/app", "build", "sha-123", 2048, 180*time.Second, now.Add(time.Minute))
	if err := s.Save(); err != nil {
		t.Fatalf("Save() error = %v", err)
	}

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("os.Stat(%s) error = %v", path, err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("saved file perms = %o, want 0600", info.Mode().Perm())
	}

	reloaded := NewStore(path, DefaultMaxSamples)
	if err := reloaded.Load(); err != nil {
		t.Fatalf("Load() error = %v", err)
	}

	got, ok := reloaded.Lookup("org/app", "build", "sha-123")
	if !ok {
		t.Fatalf("Lookup after Load() returned ok=false, want true")
	}
	if got.SampleCount != 2 {
		t.Errorf("SampleCount = %d, want 2", got.SampleCount)
	}
	if got.P95MemoryMiB != 2048 {
		t.Errorf("P95MemoryMiB = %d, want 2048", got.P95MemoryMiB)
	}
	if got.P95DurationSeconds != 180 {
		t.Errorf("P95DurationSeconds = %d, want 180", got.P95DurationSeconds)
	}
}

func TestStoreRejectsSymlink(t *testing.T) {
	if runtime.GOOS == "windows" {
		return
	}

	dir := t.TempDir()
	target := filepath.Join(dir, "target.json")
	if err := os.WriteFile(target, []byte("{}"), 0o600); err != nil {
		t.Fatalf("write target: %v", err)
	}
	link := filepath.Join(dir, "profiles.json")
	if err := os.Symlink(target, link); err != nil {
		t.Fatalf("symlink: %v", err)
	}

	s := NewStore(link, DefaultMaxSamples)
	if err := s.Load(); err == nil {
		t.Errorf("Load() on symlink returned nil error, want error")
	}

	s.Record("org/app", "build", "sha-1", 512, 30*time.Second, time.Now().UTC())
	if err := s.Save(); err == nil {
		t.Errorf("Save() on symlink returned nil error, want error")
	}
}

func TestStoreRollingWindowCap(t *testing.T) {
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	t.Run("default cap is 20", func(t *testing.T) {
		if DefaultMaxSamples != 20 {
			t.Fatalf("DefaultMaxSamples = %d, want 20", DefaultMaxSamples)
		}
		s := NewStore(filepath.Join(t.TempDir(), "profiles.json"), 0)
		// First 5 samples have large values that must be evicted.
		for i := 0; i < 5; i++ {
			s.Record("org/app", "test", "sha-1", 9000, 900*time.Second, now.Add(time.Duration(i)*time.Second))
		}
		// Next 20 samples are the newest and must fill the window.
		for i := 1; i <= DefaultMaxSamples; i++ {
			s.Record("org/app", "test", "sha-1", i*100, time.Duration(i*10)*time.Second, now.Add(time.Duration(10+i)*time.Second))
		}
		got, ok := s.Lookup("org/app", "test", "sha-1")
		if !ok {
			t.Fatalf("Lookup returned ok=false, want true")
		}
		if got.SampleCount != DefaultMaxSamples {
			t.Errorf("SampleCount = %d, want %d", got.SampleCount, DefaultMaxSamples)
		}
		// Nearest-rank p95 for n=20 is index ceil(0.95*20)-1 = 18 (19th value).
		if got.P95MemoryMiB != 1900 {
			t.Errorf("P95MemoryMiB = %d, want 1900", got.P95MemoryMiB)
		}
		if got.P95DurationSeconds != 190 {
			t.Errorf("P95DurationSeconds = %d, want 190", got.P95DurationSeconds)
		}
	})

	t.Run("custom cap keeps newest samples", func(t *testing.T) {
		s := NewStore(filepath.Join(t.TempDir(), "profiles.json"), 3)
		s.Record("org/app", "test", "sha-1", 5000, 500*time.Second, now)
		s.Record("org/app", "test", "sha-1", 100, 10*time.Second, now.Add(time.Second))
		s.Record("org/app", "test", "sha-1", 200, 20*time.Second, now.Add(2*time.Second))
		s.Record("org/app", "test", "sha-1", 300, 30*time.Second, now.Add(3*time.Second))

		got, ok := s.Lookup("org/app", "test", "sha-1")
		if !ok {
			t.Fatalf("Lookup returned ok=false, want true")
		}
		if got.SampleCount != 3 {
			t.Errorf("SampleCount = %d, want 3", got.SampleCount)
		}
		if got.P95MemoryMiB != 300 {
			t.Errorf("P95MemoryMiB = %d, want 300", got.P95MemoryMiB)
		}
		if got.P95DurationSeconds != 30 {
			t.Errorf("P95DurationSeconds = %d, want 30", got.P95DurationSeconds)
		}
	})
}

func TestStoreSHAInvalidation(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "profiles.json"), DefaultMaxSamples)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	s.Record("org/app", "test", "sha-old", 4096, 300*time.Second, now)
	if _, ok := s.Lookup("org/app", "test", "sha-new"); ok {
		t.Fatalf("Lookup with mismatched SHA returned ok=true, want false")
	}

	s.Record("org/app", "test", "sha-new", 256, 45*time.Second, now.Add(time.Minute))
	if _, ok := s.Lookup("org/app", "test", "sha-old"); ok {
		t.Fatalf("Lookup with old SHA after invalidation returned ok=true, want false")
	}

	got, ok := s.Lookup("org/app", "test", "sha-new")
	if !ok {
		t.Fatalf("Lookup with new SHA returned ok=false, want true")
	}
	if got.SampleCount != 1 {
		t.Errorf("SampleCount = %d, want 1 after SHA reset", got.SampleCount)
	}
	if got.P95MemoryMiB != 256 {
		t.Errorf("P95MemoryMiB = %d, want 256", got.P95MemoryMiB)
	}
	if got.P95DurationSeconds != 45 {
		t.Errorf("P95DurationSeconds = %d, want 45", got.P95DurationSeconds)
	}
}

func TestStoreP95IgnoresNonPositiveMemory(t *testing.T) {
	s := NewStore(filepath.Join(t.TempDir(), "profiles.json"), DefaultMaxSamples)
	now := time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)

	s.Record("org/app", "test", "sha-1", 0, 10*time.Second, now)
	s.Record("org/app", "test", "sha-1", -1, 20*time.Second, now.Add(time.Second))
	s.Record("org/app", "test", "sha-1", 256, 30*time.Second, now.Add(2*time.Second))
	s.Record("org/app", "test", "sha-1", 512, 40*time.Second, now.Add(3*time.Second))

	got, ok := s.Lookup("org/app", "test", "sha-1")
	if !ok {
		t.Fatalf("Lookup returned ok=false, want true")
	}
	if got.SampleCount != 4 {
		t.Errorf("SampleCount = %d, want 4", got.SampleCount)
	}
	if got.P95MemoryMiB != 512 {
		t.Errorf("P95MemoryMiB = %d, want 512", got.P95MemoryMiB)
	}
	if got.P95DurationSeconds != 40 {
		t.Errorf("P95DurationSeconds = %d, want 40", got.P95DurationSeconds)
	}

	s.Record("org/app", "memless", "sha-1", 0, 15*time.Second, now)
	s.Record("org/app", "memless", "sha-1", -10, 25*time.Second, now.Add(time.Second))
	memless, ok := s.Lookup("org/app", "memless", "sha-1")
	if !ok {
		t.Fatalf("Lookup(memless) returned ok=false, want true")
	}
	if memless.P95MemoryMiB != 0 {
		t.Errorf("memless P95MemoryMiB = %d, want 0", memless.P95MemoryMiB)
	}
	if memless.P95DurationSeconds != 25 {
		t.Errorf("memless P95DurationSeconds = %d, want 25", memless.P95DurationSeconds)
	}
}
