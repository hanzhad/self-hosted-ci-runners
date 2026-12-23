package setup

import (
	"os"
	"strings"
	"testing"
)

func mapLookupEnv(env map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		v, ok := env[key]
		return v, ok
	}
}

func TestDetectContainerPrecedence(t *testing.T) {
	t.Run("env_override_true_beats_empty_host", func(t *testing.T) {
		for _, val := range []string{"1", "true", "TRUE", "yes", " Yes "} {
			fsys := &fakeFS{files: map[string]string{}, stats: map[string]os.FileInfo{}}
			info := DetectContainer(fsys, mapLookupEnv(map[string]string{
				"CI_RUNNERS_IN_CONTAINER": val,
			}))
			if !info.InContainer {
				t.Errorf("CI_RUNNERS_IN_CONTAINER=%q: got InContainer=false, want true", val)
			}
			if !strings.Contains(info.Signal, "CI_RUNNERS_IN_CONTAINER") {
				t.Errorf("CI_RUNNERS_IN_CONTAINER=%q: signal %q should reference CI_RUNNERS_IN_CONTAINER", val, info.Signal)
			}
		}
	})

	t.Run("env_override_false_beats_dockerenv_and_cgroup", func(t *testing.T) {
		for _, val := range []string{"0", "false", "FALSE", "no", " No "} {
			fsys := &fakeFS{
				files: map[string]string{
					"/proc/1/cgroup": "0::/docker/abcdef123456\n",
				},
				stats: map[string]os.FileInfo{
					"/.dockerenv":        fakeFileInfo{name: ".dockerenv"},
					"/run/.containerenv": fakeFileInfo{name: ".containerenv"},
				},
			}
			info := DetectContainer(fsys, mapLookupEnv(map[string]string{
				"CI_RUNNERS_IN_CONTAINER": val,
				"container":               "docker",
				"KUBERNETES_SERVICE_HOST": "10.96.0.1",
			}))
			if info.InContainer {
				t.Errorf("CI_RUNNERS_IN_CONTAINER=%q: got InContainer=true (%+v), want false", val, info)
			}
		}
	})

	t.Run("dockerenv_beats_containerenv_and_env", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{},
			stats: map[string]os.FileInfo{
				"/.dockerenv":        fakeFileInfo{name: ".dockerenv"},
				"/run/.containerenv": fakeFileInfo{name: ".containerenv"},
			},
		}
		info := DetectContainer(fsys, mapLookupEnv(map[string]string{
			"container":               "podman",
			"KUBERNETES_SERVICE_HOST": "10.96.0.1",
		}))
		if !info.InContainer || info.Runtime != "docker" || !strings.Contains(info.Signal, ".dockerenv") {
			t.Fatalf("got %+v, want InContainer=true Runtime=docker Signal=/.dockerenv", info)
		}
	})

	t.Run("containerenv_beats_env_container", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{},
			stats: map[string]os.FileInfo{
				"/run/.containerenv": fakeFileInfo{name: ".containerenv"},
			},
		}
		info := DetectContainer(fsys, mapLookupEnv(map[string]string{
			"container":               "lxc",
			"KUBERNETES_SERVICE_HOST": "10.96.0.1",
		}))
		if !info.InContainer || !strings.Contains(info.Signal, ".containerenv") {
			t.Fatalf("got %+v, want InContainer=true Signal=/run/.containerenv", info)
		}
	})

	t.Run("env_container_beats_kubernetes_service_host", func(t *testing.T) {
		fsys := &fakeFS{files: map[string]string{}, stats: map[string]os.FileInfo{}}
		info := DetectContainer(fsys, mapLookupEnv(map[string]string{
			"container":               "podman",
			"KUBERNETES_SERVICE_HOST": "10.96.0.1",
		}))
		if !info.InContainer || info.Runtime != "podman" || !strings.Contains(info.Signal, "container") {
			t.Fatalf("got %+v, want InContainer=true Runtime=podman Signal containing container", info)
		}
	})

	t.Run("kubernetes_service_host_detected", func(t *testing.T) {
		fsys := &fakeFS{files: map[string]string{}, stats: map[string]os.FileInfo{}}
		info := DetectContainer(fsys, mapLookupEnv(map[string]string{
			"KUBERNETES_SERVICE_HOST": "10.96.0.1",
		}))
		if !info.InContainer || !strings.Contains(info.Signal, "KUBERNETES_SERVICE_HOST") {
			t.Fatalf("got %+v, want InContainer=true Signal containing KUBERNETES_SERVICE_HOST", info)
		}
	})
}

func TestDetectContainerCgroupMarkers(t *testing.T) {
	markers := []string{
		"0::/system.slice/docker/123456\n",
		"0::/system.slice/docker-123456.scope\n",
		"0::/system.slice/containerd/123456\n",
		"0::/kubepods/burstable/pod123\n",
		"0::/machine.slice/libpod-123456.scope\n",
		"0::/user.slice/podman/123456\n",
		"0::/system.slice/crio-123456.scope\n",
		"0::/lxc/container1\n",
		"0::/sysbox/container1\n",
	}
	for _, cgroup := range markers {
		fsys := &fakeFS{
			files: map[string]string{
				"/proc/1/cgroup": cgroup,
			},
			stats: map[string]os.FileInfo{},
		}
		info := DetectContainer(fsys, mapLookupEnv(nil))
		if !info.InContainer {
			t.Errorf("cgroup %q: got InContainer=false, want true", strings.TrimSpace(cgroup))
		}
	}
}

func TestDetectContainerWSL2HostVsContainer(t *testing.T) {
	t.Run("wsl2_host_is_not_container", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{
				"/proc/version":  "Linux version 6.6.87.2-microsoft-standard-WSL2\n",
				"/proc/1/cgroup": "0::/init.scope\n",
			},
			stats: map[string]os.FileInfo{},
		}
		info := DetectContainer(fsys, mapLookupEnv(nil))
		if info.InContainer {
			t.Fatalf("expected WSL2 host InContainer=false, got %+v", info)
		}
	})

	t.Run("container_on_wsl2_is_container", func(t *testing.T) {
		fsys := &fakeFS{
			files: map[string]string{
				"/proc/version":  "Linux version 6.6.87.2-microsoft-standard-WSL2\n",
				"/proc/1/cgroup": "0::/docker/abcdef\n",
			},
			stats: map[string]os.FileInfo{
				"/.dockerenv": fakeFileInfo{name: ".dockerenv"},
			},
		}
		info := DetectContainer(fsys, mapLookupEnv(nil))
		if !info.InContainer {
			t.Fatalf("expected container on WSL2 InContainer=true, got %+v", info)
		}
	})
}
