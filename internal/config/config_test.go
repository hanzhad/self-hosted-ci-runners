package config

import (
	"math"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDefaultConfigValues(t *testing.T) {
	cfg := DefaultConfig()

	if err := cfg.Validate(); err != nil {
		t.Fatalf("DefaultConfig().Validate() error = %v", err)
	}

	if cfg.Slots.Little.Count != 2 || cfg.Slots.Little.CPUs != 4 || cfg.Slots.Little.MemoryMiB != 4096 || cfg.Slots.Little.MaxBusySeconds != 2700 {
		t.Fatalf("unexpected little defaults: %+v", cfg.Slots.Little)
	}
	if cfg.Slots.Big.Count != 2 || cfg.Slots.Big.CPUs != 4 || cfg.Slots.Big.MemoryMiB != 8192 || cfg.Slots.Big.MaxBusySeconds != 2700 || cfg.Slots.Big.StealAfterSeconds != 30 {
		t.Fatalf("unexpected big defaults: %+v", cfg.Slots.Big)
	}

	wantMegaCPUs := max(runtime.NumCPU()-2, 1)
	if cfg.Slots.Mega.Count != 0 || cfg.Slots.Mega.CPUs != wantMegaCPUs || cfg.Slots.Mega.MemoryMiB != 16384 || cfg.Slots.Mega.MaxBusySeconds != 21600 {
		t.Fatalf("unexpected mega defaults: %+v", cfg.Slots.Mega)
	}

	if len(cfg.LabelAliases) != 0 {
		t.Fatalf("LabelAliases = %v, want empty", cfg.LabelAliases)
	}

	if cfg.MemoryFloorMiB != 2048 {
		t.Fatalf("MemoryFloorMiB = %d, want 2048", cfg.MemoryFloorMiB)
	}
	if cfg.MaxLoadAvg != float64(runtime.NumCPU()) {
		t.Fatalf("MaxLoadAvg = %v, want %v", cfg.MaxLoadAvg, float64(runtime.NumCPU()))
	}
	if cfg.PollIntervalSeconds != 20 || cfg.IdlePollIntervalSeconds != 30 {
		t.Fatalf("poll intervals = (%d, %d), want (20, 30)", cfg.PollIntervalSeconds, cfg.IdlePollIntervalSeconds)
	}
	if cfg.BootGraceSeconds != 90 || cfg.ClaimDelaySeconds != 0 || cfg.ColdQuietTicks != 3 || cfg.MegaDrainWarnSeconds != 1800 || cfg.MaxBusySeconds != 2700 {
		t.Fatalf("unexpected timing defaults: boot=%d claim_delay=%d cold=%d drain=%d busy=%d",
			cfg.BootGraceSeconds, cfg.ClaimDelaySeconds, cfg.ColdQuietTicks, cfg.MegaDrainWarnSeconds, cfg.MaxBusySeconds)
	}
	if cfg.ControlAddr != "127.0.0.1:47291" || cfg.ControlSocket != "/run/ci-runners/api.sock" {
		t.Fatalf("control endpoints = (%q, %q)", cfg.ControlAddr, cfg.ControlSocket)
	}
	if cfg.CacheMaxGB != DefaultCacheMaxGB || DefaultCacheMaxGB != 20 {
		t.Fatalf("CacheMaxGB = %d (DefaultCacheMaxGB = %d), want 20", cfg.CacheMaxGB, DefaultCacheMaxGB)
	}
	if got := cfg.CacheMaxBytes(); got != int64(20)<<30 {
		t.Fatalf("CacheMaxBytes() = %d, want %d", got, int64(20)<<30)
	}
	if DefaultConfig().ControlSocket != "/run/ci-runners/api.sock" {
		t.Fatalf("DefaultConfig().ControlSocket = %q, want /run/ci-runners/api.sock", DefaultConfig().ControlSocket)
	}
}

func TestResolvePathsXDGAndFallback(t *testing.T) {
	t.Run("explicit XDG env vars", func(t *testing.T) {
		tmp := t.TempDir()
		cfgHome := filepath.Join(tmp, "xdg-cfg")
		stateHome := filepath.Join(tmp, "xdg-state")
		dataHome := filepath.Join(tmp, "xdg-data")
		t.Setenv("XDG_CONFIG_HOME", cfgHome)
		t.Setenv("XDG_STATE_HOME", stateHome)
		t.Setenv("XDG_DATA_HOME", dataHome)

		p := ResolvePaths()
		if p.ConfigFile != filepath.Join(cfgHome, "ci-runners", "config.yaml") {
			t.Fatalf("ConfigFile = %q", p.ConfigFile)
		}
		if p.StateDir != filepath.Join(stateHome, "ci-runners") {
			t.Fatalf("StateDir = %q", p.StateDir)
		}
		if p.APITokenFile != filepath.Join(stateHome, "ci-runners", "api.token") {
			t.Fatalf("APITokenFile = %q", p.APITokenFile)
		}
		if p.DataBinDir != filepath.Join(dataHome, "ci-runners", "bin", "ci-runners") {
			t.Fatalf("DataBinDir = %q", p.DataBinDir)
		}
		if p.MachineLimitsDir != filepath.Join(cfgHome, "machine-limits") {
			t.Fatalf("MachineLimitsDir = %q", p.MachineLimitsDir)
		}
		if p.RunDir != "/run/ci-runners" || p.PATDir != "/run/ci-runners/pat.d" || p.ControlSocket != "/run/ci-runners/api.sock" || p.PauseFile != "/run/ci-runners/paused" {
			t.Fatalf("unexpected runtime paths: %+v", p)
		}
	})

	t.Run("home fallbacks", func(t *testing.T) {
		home := t.TempDir()
		t.Setenv("HOME", home)
		t.Setenv("USERPROFILE", home)
		t.Setenv("XDG_CONFIG_HOME", "")
		t.Setenv("XDG_STATE_HOME", "")
		t.Setenv("XDG_DATA_HOME", "")
		t.Setenv("CI_"+"GATE_STATE_DIR", filepath.Join(home, "legacy-state"))
		t.Setenv("CI_"+"GATE_CONFIG_DIR", filepath.Join(home, "legacy-cfg"))
		t.Setenv("CI_"+"GATE_SOCKET", "/run/"+"gate/legacy.sock")

		p := ResolvePaths()
		if p.ConfigFile != filepath.Join(home, ".config", "ci-runners", "config.yaml") {
			t.Fatalf("ConfigFile = %q", p.ConfigFile)
		}
		if p.StateDir != filepath.Join(home, ".local", "state", "ci-runners") {
			t.Fatalf("StateDir = %q", p.StateDir)
		}
		if p.APITokenFile != filepath.Join(home, ".local", "state", "ci-runners", "api.token") {
			t.Fatalf("APITokenFile = %q", p.APITokenFile)
		}
		if p.DataBinDir != filepath.Join(home, ".local", "share", "ci-runners", "bin", "ci-runners") {
			t.Fatalf("DataBinDir = %q", p.DataBinDir)
		}
		if p.MachineLimitsDir != filepath.Join(home, ".config", "machine-limits") {
			t.Fatalf("MachineLimitsDir = %q", p.MachineLimitsDir)
		}
		for _, field := range []string{
			p.ConfigFile, p.StateDir, p.APITokenFile, p.DataBinDir,
			p.MachineLimitsDir, p.RunDir, p.PATDir, p.ControlSocket, p.PauseFile,
		} {
			for _, old := range []string{"ci-" + "gate", "CI_" + "GATE", "/run/" + "gate"} {
				if strings.Contains(field, old) {
					t.Fatalf("ResolvePaths() field %q unexpectedly contains %q", field, old)
				}
			}
		}
	})
}

func TestParseAndLoadYAMLLayering(t *testing.T) {
	yamlData := `
host_tag: devbox
repos:
  - hanzhad/self-hosted-ci-runners
  - example-org/sample.repo
slots:
  big:
    count: 3
label_aliases:
  custom-light: little
paths:
  machine_limits_dir: /etc/machine-limits
  state_dir: /var/lib/ci-runners
`
	cfg, err := Parse([]byte(yamlData))
	if err != nil {
		t.Fatalf("Parse() error = %v", err)
	}

	if cfg.HostTag != "devbox" {
		t.Fatalf("HostTag = %q, want devbox", cfg.HostTag)
	}
	if !slices.Equal(cfg.Repos, []string{"hanzhad/self-hosted-ci-runners", "example-org/sample.repo"}) {
		t.Fatalf("Repos = %v", cfg.Repos)
	}
	// Overridden field updates while omitted fields keep defaults.
	if cfg.Slots.Big.Count != 3 || cfg.Slots.Big.MemoryMiB != 8192 || cfg.Slots.Big.StealAfterSeconds != 30 {
		t.Fatalf("Slots.Big = %+v", cfg.Slots.Big)
	}
	if cfg.Slots.Little.Count != 2 || cfg.Slots.Mega.Count != 0 {
		t.Fatalf("unexpected non-overridden slots: little=%+v mega=%+v", cfg.Slots.Little, cfg.Slots.Mega)
	}
	// Custom alias is preserved while legacy default aliases are absent.
	if _, hasLegacy := cfg.LabelAliases["local-"+"docker"]; hasLegacy || cfg.LabelAliases["custom-light"] != SlotLittle {
		t.Fatalf("LabelAliases = %v", cfg.LabelAliases)
	}
	if cfg.Paths.MachineLimitsDir != "/etc/machine-limits" {
		t.Fatalf("MachineLimitsDir = %q", cfg.Paths.MachineLimitsDir)
	}
	if cfg.Paths.APITokenFile != filepath.Join("/var/lib/ci-runners", "api.token") {
		t.Fatalf("APITokenFile = %q, want derived from overridden state_dir", cfg.Paths.APITokenFile)
	}

	tmp := t.TempDir()
	cfgPath := filepath.Join(tmp, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte(yamlData), 0o600); err != nil {
		t.Fatalf("WriteFile error = %v", err)
	}
	loaded, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() error = %v", err)
	}
	if loaded.Paths.ConfigFile != cfgPath {
		t.Fatalf("loaded.Paths.ConfigFile = %q, want %q", loaded.Paths.ConfigFile, cfgPath)
	}
}

func TestParseStrictYAMLAndEmptyDocuments(t *testing.T) {
	t.Run("rejects unknown top-level key", func(t *testing.T) {
		if _, err := Parse([]byte("memory_floor_mb: 4096\n")); err == nil {
			t.Fatal("Parse(memory_floor_mb) succeeded, want unknown-field error")
		}
	})

	t.Run("rejects unknown nested key", func(t *testing.T) {
		if _, err := Parse([]byte("slots:\n  big:\n    unknown: 1\n")); err == nil {
			t.Fatal("Parse(slots.big.unknown) succeeded, want unknown-field error")
		}
	})

	t.Run("rejects trailing multi-document YAML", func(t *testing.T) {
		if _, err := Parse([]byte("host_tag: a\n---\nhost_tag: b\n")); err == nil {
			t.Fatal("Parse(multi-doc) succeeded, want error")
		}
	})

	t.Run("empty and comment-only YAML keep defaults", func(t *testing.T) {
		want := DefaultConfig()
		for _, raw := range []string{"", "   \n\n", "# comment only\n# second line\n"} {
			got, err := Parse([]byte(raw))
			if err != nil {
				t.Fatalf("Parse(%q) error = %v", raw, err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("Parse(%q) != DefaultConfig()", raw)
			}
		}
	})
}

func TestOwnerAndRepoHelpers(t *testing.T) {
	ownerCases := []struct {
		in      string
		wantOK  bool
		wantKey string
	}{
		{"a--b", true, "a--b"},
		{"-a", false, ""},
		{"a_b", false, ""},
		{"", false, ""},
		{"Acme", true, "acme"},
		{"a", true, "a"},
		{"a-", false, ""},
	}
	for _, tc := range ownerCases {
		if got := ValidOwner(tc.in); got != tc.wantOK {
			t.Errorf("ValidOwner(%q) = %v, want %v", tc.in, got, tc.wantOK)
		}
		key, err := NormalizeOwner(tc.in)
		if (err == nil) != tc.wantOK {
			t.Errorf("NormalizeOwner(%q) err = %v, wantOK = %v", tc.in, err, tc.wantOK)
		}
		if err == nil && key != tc.wantKey {
			t.Errorf("NormalizeOwner(%q) = %q, want %q", tc.in, key, tc.wantKey)
		}
	}

	repoCases := []struct {
		full      string
		wantOK    bool
		wantOwner string
		wantRepo  string
		wantKey   string
	}{
		{"-a/r", false, "", "", ""},
		{"a_b/r", false, "", "", ""},
		{"a--b/r", true, "a--b", "r", "a--b"},
		{"a/b.", true, "a", "b.", "a"},
		{"a/..", false, "", "", ""},
		{"a/.", false, "", "", ""},
		{"a/.git", true, "a", ".git", "a"},
		{"", false, "", "", ""},
		{"Acme/App", true, "Acme", "App", "acme"},
		{"a/b/c", false, "", "", ""},
	}
	for _, tc := range repoCases {
		if got := ValidOwnerRepo(tc.full); got != tc.wantOK {
			t.Errorf("ValidOwnerRepo(%q) = %v, want %v", tc.full, got, tc.wantOK)
		}
		owner, repo, key, err := ParseOwnerRepo(tc.full)
		if (err == nil) != tc.wantOK {
			t.Errorf("ParseOwnerRepo(%q) err = %v, wantOK = %v", tc.full, err, tc.wantOK)
		}
		if err == nil && (owner != tc.wantOwner || repo != tc.wantRepo || key != tc.wantKey) {
			t.Errorf("ParseOwnerRepo(%q) = (%q, %q, %q), want (%q, %q, %q)",
				tc.full, owner, repo, key, tc.wantOwner, tc.wantRepo, tc.wantKey)
		}
	}
}

func TestNodeLabelsAndResolveLabel(t *testing.T) {
	cfg := DefaultConfig()
	arch := hostArchLabel(runtime.GOARCH)
	base := []string{"self-hosted", "Linux"}
	if arch != "" {
		base = append(base, arch)
	}

	// With mega.count == 0, mega must be omitted.
	labels := cfg.NodeLabels()
	wantNoMega := append(slices.Clone(base), "little", "big")
	if !slices.Equal(labels, wantNoMega) {
		t.Fatalf("NodeLabels() without mega = %v, want %v", labels, wantNoMega)
	}
	if slices.Contains(labels, "mega") {
		t.Fatalf("mega label must be omitted when mega.count == 0: %v", labels)
	}
	for _, forbidden := range []string{"macOS"} {
		if slices.Contains(labels, forbidden) {
			t.Fatalf("forbidden label %q present in %v", forbidden, labels)
		}
	}

	// Enabling mega adds mega.
	cfg.Slots.Mega.Count = 1
	labelsWithMega := cfg.NodeLabels()
	wantWithMega := append(slices.Clone(base), "little", "big", "mega")
	if !slices.Equal(labelsWithMega, wantWithMega) {
		t.Fatalf("NodeLabels() with mega = %v, want %v", labelsWithMega, wantWithMega)
	}

	// Exact-case ResolveLabel checks (legacy default aliases are removed).
	cases := []struct {
		label  string
		want   SlotClass
		wantOK bool
	}{
		{"little", SlotLittle, true},
		{"big", SlotBig, true},
		{"mega", SlotMega, true},
		{"local-" + "docker-light", "", false},
		{"local-" + "docker", "", false},
		{"local-" + "docker-mega", "", false},
		{"Big", "", false},
		{"LOCAL-" + "DOCKER", "", false},
		{"unknown", "", false},
	}
	for _, tc := range cases {
		got, ok := cfg.ResolveLabel(tc.label)
		if got != tc.want || ok != tc.wantOK {
			t.Fatalf("ResolveLabel(%q) = (%q, %v), want (%q, %v)", tc.label, got, ok, tc.want, tc.wantOK)
		}
	}

	// Trimmed host_tag and active label_aliases appear in deterministic order.
	cfg.HostTag = " vps "
	cfg.LabelAliases = map[string]SlotClass{"custom-light": SlotLittle}
	if got, ok := cfg.ResolveLabel("custom-light"); !ok || got != SlotLittle {
		t.Fatalf("ResolveLabel(custom-light) = (%q, %v), want (little, true)", got, ok)
	}
	if got, ok := cfg.ResolveLabel("Custom-Light"); ok || got != "" {
		t.Fatalf("ResolveLabel(Custom-Light) = (%q, %v), want exact-case miss", got, ok)
	}
	wantFull := append(slices.Clone(base), "little", "big", "mega", "vps", "custom-light")
	if got := cfg.NodeLabels(); !slices.Equal(got, wantFull) {
		t.Fatalf("NodeLabels() with host_tag and alias = %v, want %v", got, wantFull)
	}
}

func TestNodeLabelsForArch(t *testing.T) {
	cfg := DefaultConfig()
	cfg.HostTag = " vps "
	cfg.LabelAliases = map[string]SlotClass{
		"zeta":  SlotBig,
		"alpha": SlotLittle,
		"omega": SlotMega, // disabled when Mega.Count == 0
	}

	cases := []struct {
		goarch string
		want   []string
	}{
		{
			goarch: "amd64",
			want:   []string{"self-hosted", "Linux", "X64", "little", "big", "vps", "alpha", "zeta"},
		},
		{
			goarch: "arm64",
			want:   []string{"self-hosted", "Linux", "ARM64", "little", "big", "vps", "alpha", "zeta"},
		},
		{
			goarch: "386",
			want:   []string{"self-hosted", "Linux", "little", "big", "vps", "alpha", "zeta"},
		},
	}
	for _, tc := range cases {
		got := cfg.nodeLabelsForArch(tc.goarch)
		if !slices.Equal(got, tc.want) {
			t.Fatalf("nodeLabelsForArch(%q) = %v, want %v", tc.goarch, got, tc.want)
		}
	}

	// Unvalidated Config must still skip reserved, empty, disabled, and case-duplicate labels.
	unvalidated := DefaultConfig()
	unvalidated.HostTag = "mega" // reserved even when mega slot is disabled
	unvalidated.LabelAliases = map[string]SlotClass{
		"   ":           SlotBig,
		"X64":           SlotBig,
		"ubuntu-latest": SlotBig,
		"Fast":          SlotBig,
		"fast":          SlotLittle,
	}
	gotUnvalidated := unvalidated.nodeLabelsForArch("amd64")
	wantUnvalidated := []string{"self-hosted", "Linux", "X64", "little", "big", "Fast"}
	if !slices.Equal(gotUnvalidated, wantUnvalidated) {
		t.Fatalf("unvalidated nodeLabelsForArch(amd64) = %v, want %v", gotUnvalidated, wantUnvalidated)
	}

	// Preserves original casing of HostTag and skips case-colliding alias.
	cased := DefaultConfig()
	cased.HostTag = "VPS"
	cased.LabelAliases = map[string]SlotClass{"vps": SlotBig, "extra": SlotBig}
	gotCased := cased.nodeLabelsForArch("arm64")
	wantCased := []string{"self-hosted", "Linux", "ARM64", "little", "big", "VPS", "extra"}
	if !slices.Equal(gotCased, wantCased) {
		t.Fatalf("cased nodeLabelsForArch(arm64) = %v, want %v", gotCased, wantCased)
	}
}

func TestClaimDelaySecondsParseAndValidate(t *testing.T) {
	if _, err := Parse([]byte("claim_delay_seconds: 0\n")); err != nil {
		t.Fatalf("Parse(claim_delay_seconds: 0) error = %v", err)
	}

	parsed, err := Parse([]byte("claim_delay_seconds: 120\n"))
	if err != nil {
		t.Fatalf("Parse(claim_delay_seconds: 120) error = %v", err)
	}
	if parsed.ClaimDelaySeconds != 120 {
		t.Fatalf("ClaimDelaySeconds = %d, want 120", parsed.ClaimDelaySeconds)
	}

	if _, err := Parse([]byte("claim_delay_seconds: -1\n")); err == nil || !strings.Contains(err.Error(), "claim_delay_seconds must be >= 0 (got -1)") {
		t.Fatalf("Parse(claim_delay_seconds: -1) error = %v, want claim_delay_seconds >= 0 error", err)
	}

	cfg := DefaultConfig()
	cfg.ClaimDelaySeconds = -5
	if err := cfg.Validate(); err == nil || !strings.Contains(err.Error(), "claim_delay_seconds must be >= 0 (got -5)") {
		t.Fatalf("Validate(ClaimDelaySeconds=-5) error = %v, want claim_delay_seconds >= 0 error", err)
	}
}

func TestValidateHostTagAndLabelAliases(t *testing.T) {
	for _, validTag := range []string{"", "   ", "vps", "pc-01"} {
		cfg := DefaultConfig()
		cfg.HostTag = validTag
		if err := cfg.Validate(); err != nil {
			t.Fatalf("Validate(HostTag=%q) error = %v, want nil", validTag, err)
		}
	}

	reserved := []string{
		"self-hosted", "SELF-HOSTED", " linux ", "X64", "arm64",
		"little", "BIG", "mega", "ubuntu-latest", "macos-latest", "windows-latest",
	}
	for _, badTag := range reserved {
		if !IsReservedLabel(badTag) {
			t.Fatalf("IsReservedLabel(%q) = false, want true", badTag)
		}
		cfg := DefaultConfig()
		cfg.HostTag = badTag
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Validate(HostTag=%q) = nil, want reserved label error", badTag)
		}
	}
	for _, nonReserved := range []string{"", "   ", "vps", "pc-01", "custom-light"} {
		if IsReservedLabel(nonReserved) {
			t.Fatalf("IsReservedLabel(%q) = true, want false", nonReserved)
		}
	}

	aliasCases := []struct {
		name    string
		hostTag string
		aliases map[string]SlotClass
	}{
		{
			name:    "whitespace alias key",
			aliases: map[string]SlotClass{"   ": SlotBig},
		},
		{
			name:    "reserved alias X64",
			aliases: map[string]SlotClass{"X64": SlotBig},
		},
		{
			name:    "reserved alias ubuntu-latest",
			aliases: map[string]SlotClass{"ubuntu-latest": SlotLittle},
		},
		{
			name:    "reserved alias mega",
			aliases: map[string]SlotClass{"Mega": SlotBig},
		},
		{
			name:    "alias collides with host_tag case-insensitively",
			hostTag: "VPS",
			aliases: map[string]SlotClass{" vps ": SlotBig},
		},
		{
			name:    "case-insensitive duplicate aliases",
			aliases: map[string]SlotClass{"Fast": SlotBig, "fast": SlotLittle},
		},
	}
	for _, tc := range aliasCases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.HostTag = tc.hostTag
			cfg.LabelAliases = tc.aliases
			if err := cfg.Validate(); err == nil {
				t.Fatalf("Validate() = nil for %s, want error", tc.name)
			}
		})
	}
}

func TestMaxBusyFor(t *testing.T) {
	cfg := DefaultConfig()
	if got := cfg.MaxBusyFor(SlotLittle); got != 2700*time.Second {
		t.Fatalf("MaxBusyFor(little) = %v, want 2700s", got)
	}
	if got := cfg.MaxBusyFor(SlotMega); got != 21600*time.Second {
		t.Fatalf("MaxBusyFor(mega) = %v, want 21600s", got)
	}

	cfg.Slots.Little.MaxBusySeconds = 0
	cfg.MaxBusySeconds = 1234
	if got := cfg.MaxBusyFor(SlotLittle); got != 1234*time.Second {
		t.Fatalf("MaxBusyFor(little fallback) = %v, want 1234s", got)
	}
	if got := cfg.MaxBusyFor(SlotClass("other")); got != 1234*time.Second {
		t.Fatalf("MaxBusyFor(unknown fallback) = %v, want 1234s", got)
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{
			name:   "big count zero",
			mutate: func(c *Config) { c.Slots.Big.Count = 0 },
		},
		{
			name:   "negative little count",
			mutate: func(c *Config) { c.Slots.Little.Count = -1 },
		},
		{
			name:   "negative mega count",
			mutate: func(c *Config) { c.Slots.Mega.Count = -2 },
		},
		{
			name:   "enabled slot non-positive memory",
			mutate: func(c *Config) { c.Slots.Little.MemoryMiB = 0 },
		},
		{
			name:   "enabled slot non-positive max_busy_seconds",
			mutate: func(c *Config) { c.Slots.Big.MaxBusySeconds = 0 },
		},
		{
			name:   "negative memory floor",
			mutate: func(c *Config) { c.MemoryFloorMiB = -1 },
		},
		{
			name:   "negative steal_after_seconds",
			mutate: func(c *Config) { c.Slots.Big.StealAfterSeconds = -1 },
		},
		{
			name:   "negative boot_grace_seconds",
			mutate: func(c *Config) { c.BootGraceSeconds = -1 },
		},
		{
			name:   "negative mega_drain_warn_seconds",
			mutate: func(c *Config) { c.MegaDrainWarnSeconds = -1 },
		},
		{
			name:   "invalid repo missing slash",
			mutate: func(c *Config) { c.Repos = []string{"noslash"} },
		},
		{
			name:   "invalid repo extra slash",
			mutate: func(c *Config) { c.Repos = []string{"a/b/c"} },
		},
		{
			name:   "invalid repo dot",
			mutate: func(c *Config) { c.Repos = []string{"owner/.."} },
		},
		{
			name:   "unknown alias target",
			mutate: func(c *Config) { c.LabelAliases["weird"] = SlotClass("huge") },
		},
		{
			name:   "empty alias key",
			mutate: func(c *Config) { c.LabelAliases[""] = SlotBig },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tc.mutate(&cfg)
			if err := cfg.Validate(); err == nil {
				t.Fatalf("expected Validate() error for %s, got nil", tc.name)
			}
		})
	}

	// Disabled mega slot with zero memory/max_busy is valid.
	cfg := DefaultConfig()
	cfg.Slots.Mega.Count = 0
	cfg.Slots.Mega.MemoryMiB = 0
	cfg.Slots.Mega.MaxBusySeconds = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("disabled mega slot should not require memory/max_busy, got %v", err)
	}

	// MaxLoadAvg <= 0 disables load check and is valid.
	cfg.MaxLoadAvg = 0
	if err := cfg.Validate(); err != nil {
		t.Fatalf("MaxLoadAvg == 0 should be valid, got %v", err)
	}
	cfg.MaxLoadAvg = -1
	if err := cfg.Validate(); err != nil {
		t.Fatalf("MaxLoadAvg < 0 should be valid, got %v", err)
	}
}

func TestConfigPackageHasNoExcludedTerms(t *testing.T) {
	files := []string{"config.go", "config_test.go"}
	excluded := []string{"bud" + "get", "daily_" + "jobs", "Bud" + "getConfig", "Bud" + "getState"}
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err != nil {
			t.Fatalf("ReadFile(%q) error = %v", name, err)
		}
		text := string(data)
		for _, term := range excluded {
			if strings.Contains(text, term) {
				t.Fatalf("%s unexpectedly contains excluded term %q", name, term)
			}
		}
	}
}

func TestRuntimeProfileConstantsAndMethods(t *testing.T) {
	if RuntimeKataDragonball != "kata-dragonball" {
		t.Fatalf("RuntimeKataDragonball = %q, want kata-dragonball", RuntimeKataDragonball)
	}
	if RuntimeKataVZ != "kata-vz" {
		t.Fatalf("RuntimeKataVZ = %q, want kata-vz", RuntimeKataVZ)
	}
	if RuntimeSysbox != "sysbox" {
		t.Fatalf("RuntimeSysbox = %q, want sysbox", RuntimeSysbox)
	}
	if OCIRuntimeKataDragonball != "io.containerd.kata-rs.v2" {
		t.Fatalf("OCIRuntimeKataDragonball = %q", OCIRuntimeKataDragonball)
	}
	if OCIRuntimeKataVZ != "io.containerd.kata.v2" {
		t.Fatalf("OCIRuntimeKataVZ = %q", OCIRuntimeKataVZ)
	}
	if OCIRuntimeSysbox != "sysbox-runc" {
		t.Fatalf("OCIRuntimeSysbox = %q", OCIRuntimeSysbox)
	}

	def := DefaultConfig()
	if def.RuntimeProfile != RuntimeKataDragonball {
		t.Fatalf("DefaultConfig().RuntimeProfile = %q, want %q", def.RuntimeProfile, RuntimeKataDragonball)
	}
	if got := def.EffectiveRuntimeProfile(); got != RuntimeKataDragonball {
		t.Fatalf("DefaultConfig().EffectiveRuntimeProfile() = %q, want %q", got, RuntimeKataDragonball)
	}

	cases := []struct {
		profile   RuntimeProfile
		wantValid bool
		wantOCI   string
		wantEff   RuntimeProfile
	}{
		{"", false, OCIRuntimeKataDragonball, RuntimeKataDragonball},
		{RuntimeKataDragonball, true, OCIRuntimeKataDragonball, RuntimeKataDragonball},
		{RuntimeKataVZ, true, OCIRuntimeKataVZ, RuntimeKataVZ},
		{RuntimeSysbox, true, OCIRuntimeSysbox, RuntimeSysbox},
		{RuntimeProfile("runc"), false, "", RuntimeProfile("runc")},
		{RuntimeProfile("kata-qemu"), false, "", RuntimeProfile("kata-qemu")},
	}
	for _, tc := range cases {
		if got := tc.profile.IsValid(); got != tc.wantValid {
			t.Errorf("RuntimeProfile(%q).IsValid() = %v, want %v", tc.profile, got, tc.wantValid)
		}
		if tc.wantOCI != "" {
			if got := tc.profile.OCIRuntime(); got != tc.wantOCI {
				t.Errorf("RuntimeProfile(%q).OCIRuntime() = %q, want %q", tc.profile, got, tc.wantOCI)
			}
		}
		cfg := Config{RuntimeProfile: tc.profile}
		if got := cfg.EffectiveRuntimeProfile(); got != tc.wantEff {
			t.Errorf("Config{RuntimeProfile:%q}.EffectiveRuntimeProfile() = %q, want %q", tc.profile, got, tc.wantEff)
		}
	}
}

func TestRuntimeProfileYAMLRoundTripAndValidation(t *testing.T) {
	// Omitting runtime_profile preserves default kata-dragonball.
	omitted, err := Parse([]byte("host_tag: testbox\n"))
	if err != nil {
		t.Fatalf("Parse(omitted) error = %v", err)
	}
	if omitted.RuntimeProfile != RuntimeKataDragonball {
		t.Fatalf("omitted RuntimeProfile = %q, want %q", omitted.RuntimeProfile, RuntimeKataDragonball)
	}

	for _, profile := range []RuntimeProfile{RuntimeKataDragonball, RuntimeKataVZ, RuntimeSysbox} {
		t.Run(string(profile), func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.RuntimeProfile = profile
			raw, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatalf("yaml.Marshal() error = %v", err)
			}
			if !strings.Contains(string(raw), "runtime_profile: "+string(profile)) {
				t.Fatalf("marshaled YAML missing runtime_profile %q:\n%s", profile, string(raw))
			}

			parsed, err := Parse(raw)
			if err != nil {
				t.Fatalf("Parse(round-trip) error = %v", err)
			}
			if parsed.RuntimeProfile != profile {
				t.Fatalf("round-trip RuntimeProfile = %q, want %q", parsed.RuntimeProfile, profile)
			}
			if parsed.EffectiveRuntimeProfile() != profile {
				t.Fatalf("EffectiveRuntimeProfile() = %q, want %q", parsed.EffectiveRuntimeProfile(), profile)
			}
		})
	}

	// Empty RuntimeProfile on Config validates and defaults via EffectiveRuntimeProfile.
	emptyProfileCfg := DefaultConfig()
	emptyProfileCfg.RuntimeProfile = ""
	if err := emptyProfileCfg.Validate(); err != nil {
		t.Fatalf("Validate() with empty RuntimeProfile error = %v", err)
	}
	if got := emptyProfileCfg.EffectiveRuntimeProfile(); got != RuntimeKataDragonball {
		t.Fatalf("EffectiveRuntimeProfile() = %q, want %q", got, RuntimeKataDragonball)
	}

	// Unknown runtime_profile values are rejected by both Validate and Parse.
	for _, bad := range []string{"runc", "kata-qemu", "unknown"} {
		cfg := DefaultConfig()
		cfg.RuntimeProfile = RuntimeProfile(bad)
		if err := cfg.Validate(); err == nil {
			t.Errorf("Validate() accepted unknown runtime_profile %q", bad)
		}
		if _, err := Parse([]byte("runtime_profile: " + bad + "\n")); err == nil {
			t.Errorf("Parse() accepted unknown runtime_profile %q", bad)
		}
	}
}

func TestEgressModeDefaultsAndEffectiveResolution(t *testing.T) {
	if EgressModeAllowlist != "allowlist" {
		t.Fatalf("EgressModeAllowlist = %q, want allowlist", EgressModeAllowlist)
	}
	if EgressModeDirect != "direct" {
		t.Fatalf("EgressModeDirect = %q, want direct", EgressModeDirect)
	}

	def := DefaultConfig()
	if def.EgressMode != EgressModeAllowlist {
		t.Fatalf("DefaultConfig().EgressMode = %q, want %q", def.EgressMode, EgressModeAllowlist)
	}
	if def.UsesDirectEgress() {
		t.Fatal("DefaultConfig().UsesDirectEgress() = true, want false")
	}
	if got := def.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeAllowlist {
		t.Fatalf("DefaultConfig().EffectiveEgressMode() = %q, want %q", got, EgressModeAllowlist)
	}

	// Zero-value Config defaults to allowlist and does not use direct egress.
	var zero Config
	if zero.UsesDirectEgress() {
		t.Fatal("Config{}.UsesDirectEgress() = true, want false")
	}
	if got := zero.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeAllowlist {
		t.Fatalf("Config{}.EffectiveEgressMode() = %q, want %q", got, EgressModeAllowlist)
	}

	// Global allowlist + direct repo override.
	globalAllowWithDirectRepo, err := Parse([]byte(`
egress_mode: allowlist
repo_egress_modes:
  hanzhad/self-hosted-ci-runners: direct
`))
	if err != nil {
		t.Fatalf("Parse(allowlist + direct repo) error = %v", err)
	}
	if !globalAllowWithDirectRepo.UsesDirectEgress() {
		t.Fatal("UsesDirectEgress() = false, want true when a repo override uses direct")
	}
	if got := globalAllowWithDirectRepo.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeDirect {
		t.Fatalf("EffectiveEgressMode(direct repo) = %q, want %q", got, EgressModeDirect)
	}
	if got := globalAllowWithDirectRepo.EffectiveEgressMode("other/repo"); got != EgressModeAllowlist {
		t.Fatalf("EffectiveEgressMode(other repo) = %q, want %q", got, EgressModeAllowlist)
	}

	// Global allowlist + allowlist-only repo override.
	globalAllowWithAllowRepo, err := Parse([]byte(`
egress_mode: allowlist
repo_egress_modes:
  hanzhad/self-hosted-ci-runners: allowlist
`))
	if err != nil {
		t.Fatalf("Parse(allowlist + allowlist repo) error = %v", err)
	}
	if globalAllowWithAllowRepo.UsesDirectEgress() {
		t.Fatal("UsesDirectEgress() = true, want false when all overrides are allowlist")
	}
	if got := globalAllowWithAllowRepo.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeAllowlist {
		t.Fatalf("EffectiveEgressMode(allowlist repo) = %q, want %q", got, EgressModeAllowlist)
	}

	// Global direct + allowlist repo override.
	globalDirectWithAllowRepo, err := Parse([]byte(`
egress_mode: direct
repo_egress_modes:
  hanzhad/self-hosted-ci-runners: allowlist
`))
	if err != nil {
		t.Fatalf("Parse(direct + allowlist repo) error = %v", err)
	}
	if !globalDirectWithAllowRepo.UsesDirectEgress() {
		t.Fatal("UsesDirectEgress() = false, want true when global egress_mode is direct")
	}
	if got := globalDirectWithAllowRepo.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeAllowlist {
		t.Fatalf("EffectiveEgressMode(allowlist override) = %q, want %q", got, EgressModeAllowlist)
	}
	if got := globalDirectWithAllowRepo.EffectiveEgressMode("other/repo"); got != EgressModeDirect {
		t.Fatalf("EffectiveEgressMode(other repo) = %q, want %q", got, EgressModeDirect)
	}
}

func TestEgressModeYAMLRoundTripAndValidation(t *testing.T) {
	// Omitting egress_mode and repo_egress_modes defaults to allowlist.
	omitted, err := Parse([]byte("host_tag: testbox\n"))
	if err != nil {
		t.Fatalf("Parse(omitted) error = %v", err)
	}
	if omitted.EgressMode != EgressModeAllowlist {
		t.Fatalf("omitted EgressMode = %q, want %q", omitted.EgressMode, EgressModeAllowlist)
	}
	if omitted.UsesDirectEgress() {
		t.Fatal("omitted UsesDirectEgress() = true, want false")
	}

	// YAML round-trip preserves egress_mode and repo_egress_modes.
	inputYAML := `
egress_mode: direct
repo_egress_modes:
  hanzhad/self-hosted-ci-runners: allowlist
  example-org/sample.repo: direct
`
	parsed, err := Parse([]byte(inputYAML))
	if err != nil {
		t.Fatalf("Parse(inputYAML) error = %v", err)
	}
	raw, err := yaml.Marshal(parsed)
	if err != nil {
		t.Fatalf("yaml.Marshal() error = %v", err)
	}
	if !strings.Contains(string(raw), "egress_mode: direct") || !strings.Contains(string(raw), "repo_egress_modes:") {
		t.Fatalf("marshaled YAML missing egress fields:\n%s", string(raw))
	}
	roundTrip, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse(round-trip) error = %v", err)
	}
	if roundTrip.EgressMode != EgressModeDirect {
		t.Fatalf("round-trip EgressMode = %q, want %q", roundTrip.EgressMode, EgressModeDirect)
	}
	if roundTrip.EffectiveEgressMode("hanzhad/self-hosted-ci-runners") != EgressModeAllowlist {
		t.Fatalf("round-trip EffectiveEgressMode(allowlist repo) = %q", roundTrip.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"))
	}
	if roundTrip.EffectiveEgressMode("example-org/sample.repo") != EgressModeDirect {
		t.Fatalf("round-trip EffectiveEgressMode(direct repo) = %q", roundTrip.EffectiveEgressMode("example-org/sample.repo"))
	}

	// Empty Config.EgressMode validates and defaults via EffectiveEgressMode.
	emptyModeCfg := DefaultConfig()
	emptyModeCfg.EgressMode = ""
	if err := emptyModeCfg.Validate(); err != nil {
		t.Fatalf("Validate() with empty EgressMode error = %v", err)
	}
	if got := emptyModeCfg.EffectiveEgressMode("hanzhad/self-hosted-ci-runners"); got != EgressModeAllowlist {
		t.Fatalf("EffectiveEgressMode() with empty EgressMode = %q, want %q", got, EgressModeAllowlist)
	}

	// Invalid global egress_mode values rejected by both Validate() and Parse().
	for _, badMode := range []string{"open", "proxy", "DIRECT"} {
		t.Run("invalid_egress_mode_"+badMode, func(t *testing.T) {
			cfg := DefaultConfig()
			if err := yaml.Unmarshal([]byte("egress_mode: "+badMode+"\n"), &cfg); err != nil {
				t.Fatalf("yaml.Unmarshal error = %v", err)
			}
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate() accepted invalid egress_mode %q", badMode)
			}
			if _, err := Parse([]byte("egress_mode: " + badMode + "\n")); err == nil {
				t.Errorf("Parse() accepted invalid egress_mode %q", badMode)
			}
		})
	}

	// Invalid repo_egress_modes keys rejected by both Validate() and Parse().
	for _, badKey := range []string{"noslash", "a/b/c", "owner/..", "-bad/repo", ""} {
		t.Run("invalid_repo_key_"+badKey, func(t *testing.T) {
			doc := "repo_egress_modes:\n  " + `"` + badKey + `": direct` + "\n"
			cfg := DefaultConfig()
			if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
				t.Fatalf("yaml.Unmarshal error = %v", err)
			}
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate() accepted invalid repo_egress_modes key %q", badKey)
			}
			if _, err := Parse([]byte(doc)); err == nil {
				t.Errorf("Parse() accepted invalid repo_egress_modes key %q", badKey)
			}
		})
	}

	// Invalid repo_egress_modes mode values rejected by both Validate() and Parse().
	for _, badVal := range []string{"", "open", "DIRECT"} {
		t.Run("invalid_repo_mode_"+badVal, func(t *testing.T) {
			doc := "repo_egress_modes:\n  hanzhad/self-hosted-ci-runners: " + `"` + badVal + `"` + "\n"
			cfg := DefaultConfig()
			if err := yaml.Unmarshal([]byte(doc), &cfg); err != nil {
				t.Fatalf("yaml.Unmarshal error = %v", err)
			}
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate() accepted invalid repo_egress_modes value %q", badVal)
			}
			if _, err := Parse([]byte(doc)); err == nil {
				t.Errorf("Parse() accepted invalid repo_egress_modes value %q", badVal)
			}
		})
	}
}

func TestCacheMaxGBParseValidateAndBytes(t *testing.T) {
	omitted, err := Parse([]byte("host_tag: devbox\n"))
	if err != nil {
		t.Fatalf("Parse(omitted) error = %v", err)
	}
	if omitted.CacheMaxGB != DefaultCacheMaxGB || omitted.CacheMaxBytes() != int64(20)<<30 {
		t.Fatalf("omitted CacheMaxGB=%d CacheMaxBytes=%d, want 20 / %d", omitted.CacheMaxGB, omitted.CacheMaxBytes(), int64(20)<<30)
	}

	maxAllowed := int(math.MaxInt64 >> 30)
	for _, gb := range []int{1, 50, maxAllowed} {
		parsed, err := Parse([]byte("cache_max_gb: " + strconv.Itoa(gb) + "\n"))
		if err != nil {
			t.Fatalf("Parse(cache_max_gb: %d) error = %v", gb, err)
		}
		if parsed.CacheMaxGB != gb {
			t.Fatalf("CacheMaxGB = %d, want %d", parsed.CacheMaxGB, gb)
		}
		if got, want := parsed.CacheMaxBytes(), int64(gb)<<30; got != want {
			t.Fatalf("CacheMaxBytes() = %d, want %d", got, want)
		}
	}

	for _, zeroOrNeg := range []int{0, -1, -42} {
		cfg := Config{CacheMaxGB: zeroOrNeg}
		if got := cfg.CacheMaxBytes(); got != 0 {
			t.Fatalf("Config{CacheMaxGB:%d}.CacheMaxBytes() = %d, want 0", zeroOrNeg, got)
		}
	}

	for _, bad := range []int{0, -1, maxAllowed + 1} {
		cfg := DefaultConfig()
		cfg.CacheMaxGB = bad
		if err := cfg.Validate(); err == nil {
			t.Fatalf("Validate(CacheMaxGB=%d) = nil, want error", bad)
		}
		if _, err := Parse([]byte("cache_max_gb: " + strconv.Itoa(bad) + "\n")); err == nil {
			t.Fatalf("Parse(cache_max_gb: %d) = nil, want error", bad)
		}
	}

	for _, unknownYAML := range []string{
		"cache_mode: shared\n",
		"repo_cache_modes:\n  hanzhad/self-hosted-ci-runners: isolated\n",
	} {
		if _, err := Parse([]byte(unknownYAML)); err == nil {
			t.Fatalf("Parse(%q) succeeded, want unknown-field error", unknownYAML)
		}
	}
}

func TestVMProfilesMethodsLabelsAndValidation(t *testing.T) {
	if RuntimeTart != "tart" || RuntimeQEMU != "qemu" || RuntimeHyperV != "hyperv" {
		t.Fatalf("unexpected VM profile constants: %q %q %q", RuntimeTart, RuntimeQEMU, RuntimeHyperV)
	}
	if MaxTartConcurrentVMs != 2 {
		t.Fatalf("MaxTartConcurrentVMs = %d, want 2", MaxTartConcurrentVMs)
	}

	cases := []struct {
		profile   RuntimeProfile
		wantValid bool
		wantVM    bool
		wantOS    string
		wantOCI   string
	}{
		{"", false, false, "Linux", OCIRuntimeKataDragonball},
		{RuntimeKataDragonball, true, false, "Linux", OCIRuntimeKataDragonball},
		{RuntimeKataVZ, true, false, "Linux", OCIRuntimeKataVZ},
		{RuntimeSysbox, true, false, "Linux", OCIRuntimeSysbox},
		{RuntimeTart, true, true, "macOS", ""},
		{RuntimeQEMU, true, true, "Windows", ""},
		{RuntimeHyperV, true, true, "Windows", ""},
		{RuntimeProfile("unknown"), false, false, "Linux", ""},
	}
	for _, tc := range cases {
		if got := tc.profile.IsValid(); got != tc.wantValid {
			t.Errorf("RuntimeProfile(%q).IsValid() = %v, want %v", tc.profile, got, tc.wantValid)
		}
		if got := tc.profile.IsVM(); got != tc.wantVM {
			t.Errorf("RuntimeProfile(%q).IsVM() = %v, want %v", tc.profile, got, tc.wantVM)
		}
		if got := tc.profile.TargetOSLabel(); got != tc.wantOS {
			t.Errorf("RuntimeProfile(%q).TargetOSLabel() = %q, want %q", tc.profile, got, tc.wantOS)
		}
		if got := tc.profile.OCIRuntime(); got != tc.wantOCI {
			t.Errorf("RuntimeProfile(%q).OCIRuntime() = %q, want %q", tc.profile, got, tc.wantOCI)
		}
	}

	// Parse accepts VM profiles without requiring vm.base_image at parse time.
	for _, p := range []RuntimeProfile{RuntimeTart, RuntimeQEMU, RuntimeHyperV} {
		parsed, err := Parse([]byte("runtime_profile: " + string(p) + "\n"))
		if err != nil {
			t.Fatalf("Parse(runtime_profile: %s) error = %v", p, err)
		}
		if parsed.EffectiveRuntimeProfile() != p {
			t.Fatalf("EffectiveRuntimeProfile() = %q, want %q", parsed.EffectiveRuntimeProfile(), p)
		}
	}

	// VMConfig YAML round-trip including Headless *bool and omitempty.
	headless := false
	vmCfg := DefaultConfig()
	vmCfg.RuntimeProfile = RuntimeQEMU
	vmCfg.VM = VMConfig{
		BaseImage:  "ghcr.io/org/win11-runner:2026.12",
		WorkDir:    "/var/lib/ci-runners/vms",
		Binary:     "/usr/bin/qemu-system-x86_64",
		SwitchName: "br-ci",
		Headless:   &headless,
		SSHUser:    "runner",
		SSHKeyPath: "/etc/ci-runners/id_ed25519",
	}
	raw, err := yaml.Marshal(vmCfg)
	if err != nil {
		t.Fatalf("yaml.Marshal(vmCfg) error = %v", err)
	}
	rt, err := Parse(raw)
	if err != nil {
		t.Fatalf("Parse(vmCfg) error = %v", err)
	}
	if !reflect.DeepEqual(rt.VM, vmCfg.VM) || rt.VM.Headless == nil || *rt.VM.Headless {
		t.Fatalf("round-trip VMConfig = %+v, want %+v", rt.VM, vmCfg.VM)
	}

	// Reserved labels include macos and windows.
	for _, lbl := range []string{"macos", "macOS", "windows", "Windows", " macos "} {
		if !IsReservedLabel(lbl) {
			t.Fatalf("IsReservedLabel(%q) = false, want true", lbl)
		}
		badTag := DefaultConfig()
		badTag.HostTag = lbl
		if err := badTag.Validate(); err == nil {
			t.Fatalf("Validate(HostTag=%q) succeeded, want reserved error", lbl)
		}
		badAlias := DefaultConfig()
		badAlias.LabelAliases = map[string]SlotClass{lbl: SlotBig}
		if err := badAlias.Validate(); err == nil {
			t.Fatalf("Validate(LabelAliases[%q]) succeeded, want reserved error", lbl)
		}
	}

	// nodeLabelsForArch emits native OS label for VM profiles and preserves container Linux label.
	labelCases := []struct {
		profile RuntimeProfile
		goarch  string
		wantOS  string
		wantArc string
	}{
		{RuntimeKataDragonball, "amd64", "Linux", "X64"},
		{RuntimeKataVZ, "arm64", "Linux", "ARM64"},
		{RuntimeSysbox, "amd64", "Linux", "X64"},
		{RuntimeTart, "arm64", "macOS", "ARM64"},
		{RuntimeTart, "amd64", "macOS", "X64"},
		{RuntimeQEMU, "amd64", "Windows", "X64"},
		{RuntimeHyperV, "amd64", "Windows", "X64"},
		{RuntimeHyperV, "arm64", "Windows", "ARM64"},
	}
	for _, tc := range labelCases {
		c := DefaultConfig()
		c.RuntimeProfile = tc.profile
		got := c.nodeLabelsForArch(tc.goarch)
		want := []string{"self-hosted", tc.wantOS, tc.wantArc, "little", "big"}
		if !slices.Equal(got, want) {
			t.Errorf("nodeLabelsForArch(%s, %s) = %v, want %v", tc.profile, tc.goarch, got, want)
		}
	}
	// NodeLabels() matches TargetOSLabel() for current runtime.GOARCH.
	tartCfg := DefaultConfig()
	tartCfg.RuntimeProfile = RuntimeTart
	if got := tartCfg.NodeLabels(); !slices.Contains(got, "macOS") || slices.Contains(got, "Linux") {
		t.Fatalf("tart NodeLabels() = %v, want macOS without Linux", got)
	}

	// vm.base_image validation: valid OCI refs and paths vs whitespace, control chars, and '..' traversal.
	for _, validImg := range []string{
		"",
		"sonoma-base",
		"ghcr.io/org/image:tag",
		"ghcr.io/cirruslabs/macos-sonoma-base:latest",
		"/var/lib/ci-runners/win11.qcow2",
		`C:\vms\win11.vhdx`,
	} {
		c := DefaultConfig()
		c.RuntimeProfile = RuntimeTart
		c.VM.BaseImage = validImg
		if err := c.Validate(); err != nil {
			t.Errorf("Validate(VM.BaseImage=%q) error = %v, want nil", validImg, err)
		}
	}
	for _, badImg := range []string{
		"bad image",
		" leading",
		"trailing ",
		"tab\timg",
		"nl\nimg",
		"nul\x00img",
		"esc\x1bimg",
		"del\x7fimg",
		"..",
		"../secret",
		"dir/..",
		"dir/../secret",
		`dir\..\secret`,
		`C:\vms\..\secret.vhdx`,
	} {
		c := DefaultConfig()
		c.RuntimeProfile = RuntimeQEMU
		c.VM.BaseImage = badImg
		if err := c.Validate(); err == nil {
			t.Errorf("Validate(VM.BaseImage=%q) = nil, want error", badImg)
		}
	}
}

func TestPoolLimitsParseDefaultAndValidate(t *testing.T) {
	def := DefaultConfig()
	if def.PoolMemoryMiB != 0 || def.PoolCPUs != 0 {
		t.Fatalf("DefaultConfig() pool limits = (%d, %d), want (0, 0)", def.PoolMemoryMiB, def.PoolCPUs)
	}

	omitted, err := Parse([]byte("host_tag: devbox\n"))
	if err != nil {
		t.Fatalf("Parse(omitted) error = %v", err)
	}
	if omitted.PoolMemoryMiB != 0 || omitted.PoolCPUs != 0 {
		t.Fatalf("omitted pool limits = (%d, %d), want (0, 0)", omitted.PoolMemoryMiB, omitted.PoolCPUs)
	}

	parsed, err := Parse([]byte("pool_memory_mib: 16384\npool_cpus: 8\n"))
	if err != nil {
		t.Fatalf("Parse(pool limits) error = %v", err)
	}
	if parsed.PoolMemoryMiB != 16384 || parsed.PoolCPUs != 8 {
		t.Fatalf("parsed pool limits = (%d, %d), want (16384, 8)", parsed.PoolMemoryMiB, parsed.PoolCPUs)
	}

	negMem := DefaultConfig()
	negMem.PoolMemoryMiB = -1
	if err := negMem.Validate(); err == nil {
		t.Fatal("Validate(PoolMemoryMiB=-1) = nil, want error")
	}

	negCPU := DefaultConfig()
	negCPU.PoolCPUs = -2
	if err := negCPU.Validate(); err == nil {
		t.Fatal("Validate(PoolCPUs=-2) = nil, want error")
	}
}

func TestProfileSizingConfigParseAndValidate(t *testing.T) {
	parsed, err := Parse([]byte("profile_memory_headroom: 1.5\nprofile_min_memory_mib: 768\n"))
	if err != nil {
		t.Fatalf("Parse(profile sizing) error = %v", err)
	}
	if parsed.ProfileMemoryHeadroom != 1.5 || parsed.ProfileMinMemoryMiB != 768 {
		t.Fatalf("parsed profile sizing = (%v, %d), want (1.5, 768)", parsed.ProfileMemoryHeadroom, parsed.ProfileMinMemoryMiB)
	}

	negHeadroom := DefaultConfig()
	negHeadroom.ProfileMemoryHeadroom = -0.5
	if err := negHeadroom.Validate(); err == nil {
		t.Fatal("Validate(ProfileMemoryHeadroom=-0.5) = nil, want error")
	}

	negMinMem := DefaultConfig()
	negMinMem.ProfileMinMemoryMiB = -1
	if err := negMinMem.Validate(); err == nil {
		t.Fatal("Validate(ProfileMinMemoryMiB=-1) = nil, want error")
	}

	if _, err := Parse([]byte("profile_memory_headroom: -1.0\n")); err == nil {
		t.Fatal("Parse(profile_memory_headroom: -1.0) = nil, want error")
	}
	if _, err := Parse([]byte("profile_min_memory_mib: -256\n")); err == nil {
		t.Fatal("Parse(profile_min_memory_mib: -256) = nil, want error")
	}
}
