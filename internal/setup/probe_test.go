package setup

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

func TestProbeSchemaVersionAndJSON(t *testing.T) {
	if ProbeSchemaVersion != 1 {
		t.Fatalf("ProbeSchemaVersion = %d, want 1", ProbeSchemaVersion)
	}
	report := ProbeReport{
		Schema:             ProbeSchemaVersion,
		OS:                 "linux",
		Arch:               "amd64",
		IsWSL:              false,
		HasKVM:             true,
		RecommendedProfile: config.RuntimeSysbox,
		RecommendationNote: "kernel and filesystem satisfy sysbox requirements",
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatalf("json.Marshal(ProbeReport): %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	if schema, ok := decoded["schema"].(float64); !ok || int(schema) != 1 {
		t.Fatalf("JSON schema = %v, want 1 (raw=%s)", decoded["schema"], string(raw))
	}
	for _, key := range []string{"os", "arch", "is_wsl", "container", "kernel", "docker_fs", "docker", "has_kvm", "recommended_profile", "recommendation_note", "profiles", "next_actions"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("JSON missing key %q in %s", key, string(raw))
		}
	}
}

func TestProbeKernel(t *testing.T) {
	t.Run("osrelease_6_6", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{
				DefaultKernelReleasePath: "6.6.10-amd64\n",
			},
		}
		k := ProbeKernel(context.Background(), fsys, readyRunner, DefaultKernelReleasePath)
		if !k.MeetsSysbox {
			t.Fatalf("expected MeetsSysbox=true for 6.6.10, got %+v", k)
		}
	})

	t.Run("osrelease_5_15", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{
				DefaultKernelReleasePath: "5.15.0-100-generic\n",
			},
		}
		k := ProbeKernel(context.Background(), fsys, readyRunner, DefaultKernelReleasePath)
		if k.MeetsSysbox {
			t.Fatalf("expected MeetsSysbox=false for 5.15.0, got %+v", k)
		}
	})

	t.Run("uname_fallback", func(t *testing.T) {
		fsys := &fakeFS{files: map[string]string{}}
		runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
			if name == "uname" && len(args) == 1 && args[0] == "-r" {
				return []byte("6.8.0-generic\n"), nil
			}
			return nil, errors.New("unexpected command")
		}
		k := ProbeKernel(context.Background(), fsys, runner, DefaultKernelReleasePath)
		if !k.MeetsSysbox {
			t.Fatalf("expected MeetsSysbox=true from uname -r fallback, got %+v", k)
		}
	})
}

func TestProbeDockerFS(t *testing.T) {
	cases := []struct {
		name     string
		statFS   string
		xfsInfo  string
		wantType string
		wantOK   bool
	}{
		{name: "ext2_maps_to_ext4", statFS: "ext2/ext3", wantType: "ext4", wantOK: true},
		{name: "ext4_supported", statFS: "ext4", wantType: "ext4", wantOK: true},
		{name: "xfs_ftype1_supported", statFS: "xfs", xfsInfo: "naming =version 2 ftype=1\n", wantType: "xfs", wantOK: true},
		{name: "xfs_ftype0_unsupported", statFS: "xfs", xfsInfo: "naming =version 2 ftype=0\n", wantType: "xfs", wantOK: false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fsys := &fakeFS{
				files: map[string]string{},
				stats: map[string]os.FileInfo{
					"/var/lib/docker": fakeFileInfo{name: "docker", dir: true},
				},
			}
			runner := func(_ context.Context, name string, args ...string) ([]byte, error) {
				switch name {
				case "docker":
					return []byte("/var/lib/docker\n"), nil
				case "stat":
					return []byte(tc.statFS + "\n"), nil
				case "xfs_info":
					return []byte(tc.xfsInfo), nil
				default:
					return nil, errors.New("unexpected command: " + name)
				}
			}
			got := ProbeDockerFS(context.Background(), fsys, runner, DefaultDockerDaemonJSONPath, "/var/lib/docker")
			if got.FSType != tc.wantType || got.Supported != tc.wantOK {
				t.Fatalf("got %+v, want FSType=%q Supported=%v", got, tc.wantType, tc.wantOK)
			}
		})
	}
}

func TestRecommendLinuxProfile(t *testing.T) {
	okKernel := KernelProbe{Raw: "6.6.0", Major: 6, Minor: 6, MeetsSysbox: true}
	oldKernel := KernelProbe{Raw: "5.15.0", Major: 5, Minor: 15, MeetsSysbox: false}
	okFS := DockerFSProbe{FSType: "ext4", Supported: true}
	badFS := DockerFSProbe{FSType: "xfs", Supported: false}

	cases := []struct {
		name   string
		kernel KernelProbe
		fs     DockerFSProbe
		isWSL  bool
		want   config.RuntimeProfile
	}{
		{name: "linux_meets_reqs", kernel: okKernel, fs: okFS, isWSL: false, want: config.RuntimeSysbox},
		{name: "wsl_meets_reqs", kernel: okKernel, fs: okFS, isWSL: true, want: config.RuntimeSysbox},
		{name: "linux_old_kernel_still_sysbox", kernel: oldKernel, fs: okFS, isWSL: false, want: config.RuntimeSysbox},
		{name: "linux_bad_fs_still_sysbox", kernel: okKernel, fs: badFS, isWSL: false, want: config.RuntimeSysbox},
		{name: "wsl_old_kernel_kata_dragonball", kernel: oldKernel, fs: okFS, isWSL: true, want: config.RuntimeKataDragonball},
		{name: "wsl_bad_fs_kata_dragonball", kernel: okKernel, fs: badFS, isWSL: true, want: config.RuntimeKataDragonball},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, note := RecommendLinuxProfile(tc.kernel, tc.fs, tc.isWSL)
			if got != tc.want {
				t.Fatalf("RecommendLinuxProfile() = %q, want %q (note=%q)", got, tc.want, note)
			}
			if note == "" {
				t.Fatalf("expected non-empty recommendation note for %s", tc.name)
			}
		})
	}
}
