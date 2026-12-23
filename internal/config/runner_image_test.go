package config

import (
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestRunnerImageParseAndValidate(t *testing.T) {
	t.Run("omitted runner_image defaults to empty", func(t *testing.T) {
		cfg, err := Parse([]byte("host_tag: box\n"))
		if err != nil {
			t.Fatalf("Parse(omitted) error = %v", err)
		}
		if cfg.RunnerImage != "" {
			t.Fatalf("RunnerImage = %q, want empty", cfg.RunnerImage)
		}
	})

	t.Run("accepts valid tags and sha256 digests", func(t *testing.T) {
		validImages := []string{
			"",
			"ci-runner:local",
			"ghcr.io/hanzhad/self-hosted-ci-runners/runner:latest",
			"ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.2.3",
			"ghcr.io/hanzhad/self-hosted-ci-runners/runner:1.2_rc-1",
			"ghcr.io/hanzhad/self-hosted-ci-runners/runner@sha256:" + strings.Repeat("a", 64),
			"ghcr.io/hanzhad/self-hosted-ci-runners/runner:v1.2.3@sha256:" + strings.Repeat("0123456789abcdef", 4),
		}
		for _, img := range validImages {
			cfg := DefaultConfig()
			cfg.RunnerImage = img
			if err := cfg.Validate(); err != nil {
				t.Errorf("Validate(RunnerImage=%q) error = %v, want nil", img, err)
			}
			parsed, err := Parse([]byte("runner_image: \"" + img + "\"\n"))
			if err != nil {
				t.Errorf("Parse(runner_image=%q) error = %v, want nil", img, err)
			} else if parsed.RunnerImage != img {
				t.Errorf("Parse(runner_image=%q).RunnerImage = %q", img, parsed.RunnerImage)
			}
		}
	})

	t.Run("rejects invalid runner_image values", func(t *testing.T) {
		invalidImages := []string{
			"bad image",
			" leading",
			"trailing ",
			"tab\timg",
			"nl\nimg",
			"nul\x00img",
			"esc\x1bimg",
			"del\x7fimg",
			"-bad:latest",
			"..",
			"ghcr.io/org/../runner:latest",
			"ghcr.io//org/runner:latest",
			"//runner:v1",
			"ghcr.io/org/runner:.bad",
			"ghcr.io/org/runner:-bad",
			"ghcr.io/org/runner:" + strings.Repeat("a", 129),
			"ghcr.io/org/runner@sha256:abcd",
			"ghcr.io/org/runner@sha512:" + strings.Repeat("a", 64),
			"ghcr.io/org/runner@sha256:" + strings.Repeat("A", 64),
		}
		for _, img := range invalidImages {
			cfg := DefaultConfig()
			cfg.RunnerImage = img
			if err := cfg.Validate(); err == nil {
				t.Errorf("Validate(RunnerImage=%q) = nil, want error", img)
			}
		}
	})

	t.Run("yaml round-trip preserves runner_image", func(t *testing.T) {
		cfg := DefaultConfig()
		cfg.RunnerImage = "ghcr.io/hanzhad/self-hosted-ci-runners/runner:v2.3.4"
		raw, err := yaml.Marshal(cfg)
		if err != nil {
			t.Fatalf("yaml.Marshal error = %v", err)
		}
		if !strings.Contains(string(raw), "runner_image:") {
			t.Fatalf("marshaled YAML missing runner_image key:\n%s", string(raw))
		}
		parsed, err := Parse(raw)
		if err != nil {
			t.Fatalf("Parse(round-trip) error = %v", err)
		}
		if parsed.RunnerImage != cfg.RunnerImage {
			t.Fatalf("round-trip RunnerImage = %q, want %q", parsed.RunnerImage, cfg.RunnerImage)
		}
	})
}
