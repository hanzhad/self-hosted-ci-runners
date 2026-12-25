package upgrade

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hanzhad/self-hosted-ci-runners/internal/daemon"
)

func TestControlClientUsesActualRoutesAndLoopbackHost(t *testing.T) {
	pausedAt := time.Date(2026, 12, 23, 12, 0, 0, 123456789, time.UTC)
	var seenPaths []string
	var seenHosts []string
	var seenAuths []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.Method+" "+r.URL.Path)
		seenHosts = append(seenHosts, r.Host)
		seenAuths = append(seenAuths, r.Header.Get("Authorization"))

		if strings.HasPrefix(r.URL.Path, "/v2/") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/healthz":
			_, _ = w.Write([]byte(`{"ok":true}`))
		case "/status":
			_ = json.NewEncoder(w).Encode(daemon.StatusSnapshot{
				Schema: daemon.StatusSchemaVersion,
				TS:     pausedAt.Add(time.Second),
				Paused: true,
			})
		case "/pause":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"paused":    true,
				"paused_at": pausedAt.Format(time.RFC3339Nano),
			})
		case "/resume":
			_, _ = w.Write([]byte(`{"paused":false}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	wantHost := ControlHostHeader(47291)
	if wantHost != "127.0.0.1:47291" {
		t.Fatalf("ControlHostHeader(47291) = %q, want 127.0.0.1:47291", wantHost)
	}

	client := NewControlClient(srv.URL, wantHost, "secret-token", srv.Client())
	ctx := context.Background()

	if err := client.Health(ctx); err != nil {
		t.Fatalf("Health failed: %v", err)
	}
	snap, err := client.Status(ctx)
	if err != nil {
		t.Fatalf("Status failed: %v", err)
	}
	if !snap.Paused {
		t.Errorf("Status snap.Paused = false, want true")
	}
	pauseResp, err := client.Pause(ctx)
	if err != nil {
		t.Fatalf("Pause failed: %v", err)
	}
	if !pauseResp.Paused || !pauseResp.PausedAt.Equal(pausedAt) {
		t.Errorf("Pause response = %+v, want Paused=true PausedAt=%v", pauseResp, pausedAt)
	}
	if err := client.Resume(ctx); err != nil {
		t.Fatalf("Resume failed: %v", err)
	}

	wantPaths := []string{"GET /healthz", "GET /status", "POST /pause", "POST /resume"}
	if strings.Join(seenPaths, ",") != strings.Join(wantPaths, ",") {
		t.Errorf("paths = %v, want %v", seenPaths, wantPaths)
	}
	for i, h := range seenHosts {
		if h != wantHost {
			t.Errorf("request %d Host = %q, want %q", i, h, wantHost)
		}
	}
	for i := 1; i < len(seenAuths); i++ {
		if seenAuths[i] != "Bearer secret-token" {
			t.Errorf("request %d Authorization = %q, want Bearer secret-token", i, seenAuths[i])
		}
	}
}

func TestIsDrained(t *testing.T) {
	t0 := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Second)
	t2 := t0.Add(2 * time.Second)
	starting := "starting"
	dockerWait := "docker"
	idle := "idle"

	cases := []struct {
		name      string
		snap      daemon.StatusSnapshot
		pausedAt  time.Time
		preSnapTS time.Time
		want      bool
	}{
		{
			name:     "drained with paused_at",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t2, Pods: nil, Waiting: nil},
			pausedAt: t1,
			want:     true,
		},
		{
			name:     "drained with non-blocking waiting",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t2, Pods: nil, Waiting: &idle},
			pausedAt: t1,
			want:     true,
		},
		{
			name:     "not paused",
			snap:     daemon.StatusSnapshot{Paused: false, TS: t2},
			pausedAt: t1,
			want:     false,
		},
		{
			name:     "snapshot not after paused_at",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t1},
			pausedAt: t1,
			want:     false,
		},
		{
			name:     "active pods remaining",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t2, Pods: []daemon.PodStatus{{Name: "pod-1"}}},
			pausedAt: t1,
			want:     false,
		},
		{
			name:     "waiting starting",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t2, Waiting: &starting},
			pausedAt: t1,
			want:     false,
		},
		{
			name:     "waiting docker",
			snap:     daemon.StatusSnapshot{Paused: true, TS: t2, Waiting: &dockerWait},
			pausedAt: t1,
			want:     false,
		},
		{
			name:      "legacy fallback without paused_at drained",
			snap:      daemon.StatusSnapshot{Paused: true, TS: t2},
			preSnapTS: t1,
			want:      true,
		},
		{
			name:      "legacy fallback without paused_at stale",
			snap:      daemon.StatusSnapshot{Paused: true, TS: t1},
			preSnapTS: t1,
			want:      false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsDrained(tc.snap, tc.pausedAt, tc.preSnapTS); got != tc.want {
				t.Errorf("IsDrained() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestCheckEgressTCP(t *testing.T) {
	var dialed []string
	dialOK := func(ctx context.Context, network, address string) (net.Conn, error) {
		dialed = append(dialed, address)
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	if err := CheckEgressTCP(context.Background(), "ci-egress", []int{3128, 5000}, dialOK); err != nil {
		t.Fatalf("CheckEgressTCP failed: %v", err)
	}
	if strings.Join(dialed, ",") != "ci-egress:3128,ci-egress:5000" {
		t.Errorf("dialed = %v, want [ci-egress:3128 ci-egress:5000]", dialed)
	}

	wantErr := errors.New("connection refused")
	dialFail := func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasSuffix(address, ":5000") {
			return nil, wantErr
		}
		c1, c2 := net.Pipe()
		_ = c2.Close()
		return c1, nil
	}
	if err := CheckEgressTCP(context.Background(), "ci-egress", []int{3128, 5000}, dialFail); !errors.Is(err, wantErr) {
		t.Errorf("expected error wrapping %v, got: %v", wantErr, err)
	}

	var dialedFail3128 []string
	dialFail3128 := func(ctx context.Context, network, address string) (net.Conn, error) {
		dialedFail3128 = append(dialedFail3128, address)
		return nil, wantErr
	}
	if err := CheckEgressTCP(context.Background(), "ci-egress", []int{3128, 5000}, dialFail3128); !errors.Is(err, wantErr) {
		t.Errorf("expected error wrapping %v when port 3128 fails, got: %v", wantErr, err)
	}
	if strings.Join(dialedFail3128, ",") != "ci-egress:3128" {
		t.Errorf("dialed on 3128 failure = %v, want [ci-egress:3128]", dialedFail3128)
	}
}

func TestAcquireLockDoesNotUnlink(t *testing.T) {
	lockPath := filepath.Join(t.TempDir(), "upgrade.lock")

	lock, err := AcquireLock(lockPath)
	if err != nil {
		t.Fatalf("AcquireLock failed: %v", err)
	}
	// A second concurrent acquire on the same file must fail while held.
	if second, err := AcquireLock(lockPath); err == nil {
		_ = second.Release()
		t.Fatal("expected second AcquireLock to fail while lock is held")
	}
	if err := lock.Release(); err != nil {
		t.Fatalf("Release failed: %v", err)
	}
	// Lock file must still exist after Release (never unlink a flock file).
	if _, err := os.Stat(lockPath); err != nil {
		t.Fatalf("lock file must remain on disk after Release: %v", err)
	}
}
