package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestOrchestratorDeployConfigReapsZombies(t *testing.T) {
	dockerfilePath := filepath.Join("..", "..", "images", "ci-runners", "Dockerfile")
	dockerfileBytes, err := os.ReadFile(dockerfilePath)
	if err != nil {
		t.Fatalf("read %s: %v", dockerfilePath, err)
	}
	dockerfile := string(dockerfileBytes)
	if !strings.Contains(dockerfile, "tini") {
		t.Fatalf("%s must install tini for PID 1 zombie reaping", dockerfilePath)
	}
	wantEntrypoint := `ENTRYPOINT ["/sbin/tini", "--", "/usr/local/bin/ci-runners"]`
	if !strings.Contains(dockerfile, wantEntrypoint) {
		t.Fatalf("%s must wrap ENTRYPOINT with tini (%s)", dockerfilePath, wantEntrypoint)
	}

	composePath := filepath.Join("..", "..", "docker-compose.yml")
	composeBytes, err := os.ReadFile(composePath)
	if err != nil {
		t.Fatalf("read %s: %v", composePath, err)
	}
	var compose struct {
		Services map[string]struct {
			Init bool `yaml:"init"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(composeBytes, &compose); err != nil {
		t.Fatalf("parse %s: %v", composePath, err)
	}
	orch, ok := compose.Services["orchestrator"]
	if !ok {
		t.Fatalf("%s missing services.orchestrator", composePath)
	}
	if !orch.Init {
		t.Fatalf("%s services.orchestrator must set init: true", composePath)
	}
}
