package setup

import (
	"context"
	"fmt"
	"os"
	"runtime"
	"strings"
	"unicode"

	"github.com/hanzhad/self-hosted-ci-runners/internal/config"
)

// ProbeSchemaVersion is the schema version for ProbeReport JSON output.
const ProbeSchemaVersion = 1

// KernelProbe captures Linux kernel version detection results.
type KernelProbe struct {
	Raw         string `json:"raw"`
	Major       int    `json:"major"`
	Minor       int    `json:"minor"`
	MeetsSysbox bool   `json:"meets_sysbox"`
	Err         string `json:"err,omitempty"`
}

// DockerFSProbe captures backing filesystem detection for the Docker data-root.
type DockerFSProbe struct {
	DataRoot    string `json:"data_root"`
	ExistingDir string `json:"existing_dir"`
	FSType      string `json:"fs_type"`
	Supported   bool   `json:"supported"`
	Ftype       *int   `json:"ftype,omitempty"`
	Detail      string `json:"detail,omitempty"`
	Err         string `json:"err,omitempty"`
}

// DockerProbe captures Docker socket accessibility.
type DockerProbe struct {
	SocketPath string `json:"socket_path"`
	SocketOK   bool   `json:"socket_ok"`
	Err        string `json:"err,omitempty"`
}

// ProfileCandidate describes one runtime profile option and its availability.
type ProfileCandidate struct {
	Profile   config.RuntimeProfile `json:"profile"`
	Available bool                  `json:"available"`
	Reason    string                `json:"reason,omitempty"`
}

// ProbeReport captures structured host capability probes for Linux/WSL2.
type ProbeReport struct {
	Schema             int                   `json:"schema"`
	OS                 string                `json:"os"`
	Arch               string                `json:"arch"`
	IsWSL              bool                  `json:"is_wsl"`
	Container          ContainerInfo         `json:"container"`
	Kernel             KernelProbe           `json:"kernel"`
	DockerFS           DockerFSProbe         `json:"docker_fs"`
	Docker             DockerProbe           `json:"docker"`
	HasKVM             bool                  `json:"has_kvm"`
	RecommendedProfile config.RuntimeProfile `json:"recommended_profile"`
	RecommendationNote string                `json:"recommendation_note"`
	Profiles           []ProfileCandidate    `json:"profiles"`
	NextActions        []string              `json:"next_actions"`
}

// ProbeKernel reads the Linux kernel release from releasePath or falls back to uname -r.
func ProbeKernel(ctx context.Context, fsys FS, runCmd CommandRunner, releasePath string) KernelProbe {
	if fsys == nil {
		fsys = osFS{}
	}
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	if strings.TrimSpace(releasePath) == "" {
		releasePath = DefaultKernelReleasePath
	}

	raw := ""
	if data, err := fsys.ReadFile(releasePath); err == nil {
		raw = strings.TrimSpace(string(data))
	}
	if raw == "" {
		out, err := runCmd(ctx, "uname", "-r")
		if err != nil {
			return KernelProbe{
				Err: fmt.Sprintf("read %s and uname -r failed: %v", releasePath, err),
			}
		}
		raw = strings.TrimSpace(string(out))
	}

	major, minor, ok := parseKernelMajorMinor(raw)
	if !ok {
		return KernelProbe{
			Raw: raw,
			Err: fmt.Sprintf("cannot parse kernel release %q", raw),
		}
	}

	return KernelProbe{
		Raw:         raw,
		Major:       major,
		Minor:       minor,
		MeetsSysbox: major > 6 || (major == 6 && minor >= 3),
	}
}

// ProbeDockerFS detects the backing filesystem and XFS ftype for Docker's data-root.
func ProbeDockerFS(ctx context.Context, fsys FS, runCmd CommandRunner, daemonJSONPath, overrideRoot string) DockerFSProbe {
	if fsys == nil {
		fsys = osFS{}
	}
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	if strings.TrimSpace(daemonJSONPath) == "" {
		daemonJSONPath = DefaultDockerDaemonJSONPath
	}

	root := resolveDockerDataRoot(ctx, fsys, runCmd, daemonJSONPath, overrideRoot)
	existingDir, err := nearestExistingDir(fsys, root)
	if err != nil {
		return DockerFSProbe{
			DataRoot: root,
			Err:      fmt.Sprintf("locate existing ancestor for %s: %v", root, err),
		}
	}

	fsType, err := detectFilesystemType(ctx, runCmd, existingDir)
	if err != nil {
		return DockerFSProbe{
			DataRoot:    root,
			ExistingDir: existingDir,
			Err:         fmt.Sprintf("detect filesystem type for %s: %v", existingDir, err),
		}
	}

	res := DockerFSProbe{
		DataRoot:    root,
		ExistingDir: existingDir,
		FSType:      fsType,
	}

	switch fsType {
	case "ext4", "btrfs", "zfs":
		res.Supported = true
		res.Detail = fmt.Sprintf("%s uses %s filesystem", existingDir, fsType)
	case "xfs":
		out, err := runCmd(ctx, "xfs_info", existingDir)
		if err != nil {
			res.Err = fmt.Sprintf("xfs_info %s failed: %v", existingDir, err)
			return res
		}
		if hasXFSFtype1(string(out)) {
			ftype := 1
			res.Ftype = &ftype
			res.Supported = true
			res.Detail = fmt.Sprintf("%s uses xfs with ftype=1", existingDir)
		} else {
			if hasXFSFtype0(string(out)) {
				ftype := 0
				res.Ftype = &ftype
			}
			res.Detail = fmt.Sprintf("%s uses xfs without ftype=1", existingDir)
		}
	default:
		res.Detail = fmt.Sprintf("%s uses unsupported overlay2 backing filesystem %q", existingDir, fsType)
	}
	return res
}

func hasXFSFtype0(out string) bool {
	tokens := strings.FieldsFunc(out, func(r rune) bool {
		return unicode.IsSpace(r) || r == ','
	})
	for _, tok := range tokens {
		if tok == "ftype=0" {
			return true
		}
	}
	return false
}

// RecommendLinuxProfile selects the recommended runtime profile for Linux/WSL2 hosts.
func RecommendLinuxProfile(kernel KernelProbe, dockerFS DockerFSProbe, isWSL bool) (config.RuntimeProfile, string) {
	if kernel.MeetsSysbox && dockerFS.Supported {
		return config.RuntimeSysbox, "kernel and filesystem satisfy sysbox requirements"
	}
	if !isWSL {
		return config.RuntimeSysbox, fmt.Sprintf("defaulting to sysbox on non-WSL Linux (kernel>=6.3: %t, docker_fs_supported: %t)", kernel.MeetsSysbox, dockerFS.Supported)
	}
	return config.RuntimeKataDragonball, fmt.Sprintf("WSL2 host does not meet sysbox requirements (kernel>=6.3: %t, docker_fs_supported: %t); falling back to kata-dragonball", kernel.MeetsSysbox, dockerFS.Supported)
}

// Probe collects Linux/WSL2 host capability information.
func Probe(ctx context.Context, opts Options) ProbeReport {
	fsys := opts.FS
	if fsys == nil {
		fsys = osFS{}
	}
	runCmd := opts.RunCmd
	if runCmd == nil {
		runCmd = defaultCommandRunner
	}
	lookupEnv := opts.LookupEnv
	if lookupEnv == nil {
		lookupEnv = os.LookupEnv
	}
	isWSL := opts.IsWSL
	if isWSL == nil {
		isWSL = func() bool { return defaultIsWSL(fsys, lookupEnv) }
	}
	isContainer := opts.IsContainer
	if isContainer == nil {
		isContainer = func() ContainerInfo { return DetectContainer(fsys, lookupEnv) }
	}

	goos := strings.TrimSpace(opts.GOOS)
	if goos == "" {
		goos = runtime.GOOS
	}
	goarch := strings.TrimSpace(opts.GOARCH)
	if goarch == "" {
		goarch = runtime.GOARCH
	}
	kernelReleasePath := strings.TrimSpace(opts.KernelReleasePath)
	if kernelReleasePath == "" {
		kernelReleasePath = DefaultKernelReleasePath
	}
	daemonJSONPath := strings.TrimSpace(opts.DockerDaemonJSONPath)
	if daemonJSONPath == "" {
		daemonJSONPath = DefaultDockerDaemonJSONPath
	}
	kvmPath := strings.TrimSpace(opts.KVMPath)
	if kvmPath == "" {
		kvmPath = DefaultKVMPath
	}

	wslActive := isWSL()
	container := isContainer()
	kernel := ProbeKernel(ctx, fsys, runCmd, kernelReleasePath)
	dockerFS := ProbeDockerFS(ctx, fsys, runCmd, daemonJSONPath, opts.DockerDataRoot)
	hasKVM := fsys.OpenRW(kvmPath) == nil

	const dockerSock = "/var/run/docker.sock"
	dockerProbe := DockerProbe{SocketPath: dockerSock}
	if err := probeUnixSocket(fsys, dockerSock); err != nil {
		dockerProbe.Err = err.Error()
	} else {
		dockerProbe.SocketOK = true
	}

	recProfile, recNote := RecommendLinuxProfile(kernel, dockerFS, wslActive)
	profiles := []ProfileCandidate{
		{
			Profile:   config.RuntimeSysbox,
			Available: kernel.MeetsSysbox && dockerFS.Supported,
			Reason:    fmt.Sprintf("kernel>=6.3: %t, docker_fs_supported: %t", kernel.MeetsSysbox, dockerFS.Supported),
		},
		{
			Profile:   config.RuntimeKataDragonball,
			Available: hasKVM,
			Reason:    fmt.Sprintf("kvm_rw: %t", hasKVM),
		},
	}

	return ProbeReport{
		Schema:             ProbeSchemaVersion,
		OS:                 goos,
		Arch:               goarch,
		IsWSL:              wslActive,
		Container:          container,
		Kernel:             kernel,
		DockerFS:           dockerFS,
		Docker:             dockerProbe,
		HasKVM:             hasKVM,
		RecommendedProfile: recProfile,
		RecommendationNote: recNote,
		Profiles:           profiles,
		NextActions:        []string{},
	}
}
