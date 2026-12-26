package upgrade

import (
	"context"
	"net"
	"time"
)

const (
	RuntimeMountPath                    = "/run/ci-runners"
	StateMountPath                      = "/var/lib/ci-runners"
	RuntimeUID                   uint32 = 65532
	RuntimeGID                   uint32 = 65532
	DefaultOrchestratorContainer        = "ci-runners"
	DefaultEgressContainer              = "ci-egress"
	DefaultDrainTimeout                 = 30 * time.Minute
	DefaultHealthTimeout                = 60 * time.Second
	DefaultPollInterval                 = time.Second
	ExitOK                              = 0
	ExitFailed                          = 1
	ExitUsage                           = 2
	ExitPartialRollbackFailed           = 3
)

type Component string

const (
	ComponentRunner       Component = "runner"
	ComponentEgress       Component = "egress"
	ComponentOrchestrator Component = "orchestrator"
)

type CommandRunner interface {
	Run(ctx context.Context, name string, args ...string) (stdout, stderr []byte, err error)
}
type VerifyTmpfsFunc func(path string, uid, gid uint32) error
type DialFunc func(ctx context.Context, network, address string) (net.Conn, error)
type MountSpec struct {
	Type, Name, Source, Destination, Mode string
	RW                                    bool
}
type PortBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}
type NetworkSpec struct {
	Name, IPv4Address, StaticIPv4 string
	Aliases                       []string
}
type ContainerSpec struct {
	ID, Name, Image, ConfigImage, User, RestartPolicy     string
	Entrypoint, Cmd, Env, CapAdd, CapDrop                 []string
	SecurityOpt, GroupAdd, ExtraHosts                     []string
	Labels, Tmpfs                                         map[string]string
	Privileged, ReadonlyRootfs, Init, Running, Restarting bool
	PortBindings                                          map[string][]PortBinding
	Mounts                                                []MountSpec
	Networks                                              []NetworkSpec
	ControlPort                                           int
}
type RunnerImageResolution struct {
	Image, Source string
	Warnings      []string
}
type HelperSpec struct {
	Name, Image, User, Network, PlanJSON string
	GroupAdd                             []string
	Mounts                               []MountSpec
	Labels                               map[string]string
}
type PauseResponse struct {
	Paused   bool
	PausedAt time.Time
}
type Options struct {
	Runner                                         CommandRunner
	Control                                        *ControlClient
	VerifyTmpfs                                    VerifyTmpfsFunc
	DialEgress                                     DialFunc
	Components                                     []Component
	ExplicitEgress, InContainer, AllowPATWipe      bool
	SkipRuntimeTmpfsStat                           bool
	NoRollback, DryRun, NoPrune                    bool
	OrchestratorContainer, EgressContainer         string
	DefaultRunnerImage, ConfigRunnerImage, Version string
	DrainTimeout, HealthTimeout, PollInterval      time.Duration
}
type Result struct {
	ExitCode                   int
	Err                        error
	SkippedComponents          []Component
	Warnings                   []string
	PrunedImages               []string
	WouldPruneImages           []string
	RolledBack, RollbackFailed bool
}
