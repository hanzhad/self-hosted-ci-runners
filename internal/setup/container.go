package setup

import (
	"os"
	"strings"
)

// ContainerInfo describes whether ci-runners is running inside a container.
type ContainerInfo struct {
	InContainer bool   `json:"in_container"`
	Runtime     string `json:"runtime,omitempty"`
	Signal      string `json:"signal,omitempty"`
}

var cgroupContainerMarkers = []struct {
	marker  string
	runtime string
}{
	{marker: "/docker/", runtime: "docker"},
	{marker: "/docker-", runtime: "docker"},
	{marker: "/containerd/", runtime: "containerd"},
	{marker: "/kubepods", runtime: "kubernetes"},
	{marker: "/libpod-", runtime: "podman"},
	{marker: "/podman", runtime: "podman"},
	{marker: "/crio-", runtime: "cri-o"},
	{marker: "/lxc/", runtime: "lxc"},
	{marker: "/sysbox", runtime: "sysbox"},
}

// DetectContainer inspects explicit overrides, container marker files,
// environment variables, and /proc/1/cgroup to determine whether the process
// executes inside a container.
func DetectContainer(fsys FS, lookupEnv func(string) (string, bool)) ContainerInfo {
	if fsys == nil {
		fsys = osFS{}
	}
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}

	if raw, ok := lookupEnv("CI_RUNNERS_IN_CONTAINER"); ok {
		switch strings.ToLower(strings.TrimSpace(raw)) {
		case "1", "true", "yes":
			return ContainerInfo{
				InContainer: true,
				Runtime:     "env",
				Signal:      "CI_RUNNERS_IN_CONTAINER=" + strings.TrimSpace(raw),
			}
		case "0", "false", "no":
			return ContainerInfo{
				InContainer: false,
				Signal:      "CI_RUNNERS_IN_CONTAINER=" + strings.TrimSpace(raw),
			}
		}
	}

	if _, err := fsys.Stat("/.dockerenv"); err == nil {
		return ContainerInfo{
			InContainer: true,
			Runtime:     "docker",
			Signal:      "/.dockerenv",
		}
	}

	if _, err := fsys.Stat("/run/.containerenv"); err == nil {
		return ContainerInfo{
			InContainer: true,
			Runtime:     "podman",
			Signal:      "/run/.containerenv",
		}
	}

	if val, ok := lookupEnv("container"); ok {
		if rt := strings.TrimSpace(val); rt != "" {
			return ContainerInfo{
				InContainer: true,
				Runtime:     rt,
				Signal:      "env:container",
			}
		}
	}

	if val, ok := lookupEnv("KUBERNETES_SERVICE_HOST"); ok && strings.TrimSpace(val) != "" {
		return ContainerInfo{
			InContainer: true,
			Runtime:     "kubernetes",
			Signal:      "env:KUBERNETES_SERVICE_HOST",
		}
	}

	if data, err := fsys.ReadFile("/proc/1/cgroup"); err == nil {
		content := string(data)
		for _, entry := range cgroupContainerMarkers {
			if strings.Contains(content, entry.marker) {
				return ContainerInfo{
					InContainer: true,
					Runtime:     entry.runtime,
					Signal:      "/proc/1/cgroup:" + entry.marker,
				}
			}
		}
	}

	return ContainerInfo{InContainer: false}
}
