package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadAndValidate(t *testing.T) {
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "app.pem")
	if err := os.WriteFile(keyPath, []byte("-----BEGIN RSA PRIVATE KEY-----\ntest\n-----END RSA PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	cfgPath := filepath.Join(dir, "config.yaml")
	raw := `
github:
  config_url: "https://github.com/vscode-shellcheck/vscode-shellcheck"
  app:
    client_id: "Iv1.1234567890"
    installation_id: 99999
    private_key_path: "` + keyPath + `"
max_concurrent_vms: 2
tart:
  softnet: true
  no_graphics: true
pools:
  - name: "tart-macos-arm64"
    base_image: "gha-macos-arm64"
    max_runners: 2
  - name: "tart-macos-x64"
    base_image: "gha-macos-x64"
    max_runners: 2
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.MaxConcurrentVMs != 2 {
		t.Fatalf("MaxConcurrentVMs = %d, want 2", cfg.MaxConcurrentVMs)
	}
	if len(cfg.Pools) != 2 {
		t.Fatalf("len(Pools) = %d, want 2", len(cfg.Pools))
	}
	if cfg.Tart.Binary != "tart" {
		t.Fatalf("Tart.Binary = %q, want default %q", cfg.Tart.Binary, "tart")
	}
	if cfg.GitHub.RunnerGroupID != 1 {
		t.Fatalf("RunnerGroupID = %d, want default 1", cfg.GitHub.RunnerGroupID)
	}
}

func TestLoadHeartbeatModesAndDefaults(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.yaml")
	raw := `
github:
  config_url: "https://github.com/vscode-shellcheck/vscode-shellcheck"
  pat: "ghp_test"
heartbeat:
  enabled: true
  mode: "release"
  repo: "vscode-shellcheck/ci-macos-runner"
pools:
  - name: "tart-macos-arm64"
    base_image: "gha-macos-arm64"
`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(cfgPath)
	if err != nil {
		t.Fatalf("Load() unexpected error: %v", err)
	}
	if cfg.Heartbeat.Mode != "release" {
		t.Fatalf("Heartbeat.Mode = %q, want %q", cfg.Heartbeat.Mode, "release")
	}
	if cfg.Heartbeat.ReleaseTag != "heartbeat" {
		t.Fatalf("Heartbeat.ReleaseTag = %q, want default %q", cfg.Heartbeat.ReleaseTag, "heartbeat")
	}
	if cfg.Heartbeat.IntervalSeconds != 120 {
		t.Fatalf("Heartbeat.IntervalSeconds = %d, want default 120", cfg.Heartbeat.IntervalSeconds)
	}
	if cfg.Heartbeat.Repo != "vscode-shellcheck/ci-macos-runner" {
		t.Fatalf("Heartbeat.Repo = %q, want %q", cfg.Heartbeat.Repo, "vscode-shellcheck/ci-macos-runner")
	}
}

func TestValidateRejectsInvalidConfigs(t *testing.T) {
	validPool := []PoolConfig{{Name: "tart-macos-arm64", BaseImage: "gha-macos-arm64", MaxRunners: 2}}

	tests := []struct {
		name string
		cfg  Config
	}{
		{
			name: "missing config_url",
			cfg: Config{
				GitHub:           GitHubConfig{PAT: "ghp_test"},
				MaxConcurrentVMs: 2,
				Pools:            validPool,
			},
		},
		{
			name: "missing both app and pat",
			cfg: Config{
				GitHub:           GitHubConfig{ConfigURL: "https://github.com/org/repo"},
				MaxConcurrentVMs: 2,
				Pools:            validPool,
			},
		},
		{
			name: "max_concurrent_vms exceeds apple limit",
			cfg: Config{
				GitHub:           GitHubConfig{ConfigURL: "https://github.com/org/repo", PAT: "ghp_test"},
				MaxConcurrentVMs: 3,
				Pools:            validPool,
			},
		},
		{
			name: "no pools",
			cfg: Config{
				GitHub:           GitHubConfig{ConfigURL: "https://github.com/org/repo", PAT: "ghp_test"},
				MaxConcurrentVMs: 2,
			},
		},
		{
			name: "duplicate pool name",
			cfg: Config{
				GitHub:           GitHubConfig{ConfigURL: "https://github.com/org/repo", PAT: "ghp_test"},
				MaxConcurrentVMs: 2,
				Pools: []PoolConfig{
					{Name: "dup", BaseImage: "a", MaxRunners: 1},
					{Name: "dup", BaseImage: "b", MaxRunners: 1},
				},
			},
		},
		{
			name: "invalid heartbeat mode",
			cfg: Config{
				GitHub:           GitHubConfig{ConfigURL: "https://github.com/org/repo", PAT: "ghp_test"},
				MaxConcurrentVMs: 2,
				Heartbeat:        HeartbeatConfig{Enabled: true, Mode: "gist"},
				Pools:            validPool,
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if err := tc.cfg.Validate(); err == nil {
				t.Fatalf("Validate() succeeded, want error")
			}
		})
	}
}
