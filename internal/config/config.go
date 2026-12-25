package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

// Apple's macOS virtualization license and hypervisor cap concurrent macOS guests at 2 per host.
const appleMaxConcurrentMacOSVMs = 2

type Config struct {
	GitHub           GitHubConfig    `yaml:"github"`
	MaxConcurrentVMs int             `yaml:"max_concurrent_vms"`
	Tart             TartConfig      `yaml:"tart"`
	Heartbeat        HeartbeatConfig `yaml:"heartbeat"`
	Pools            []PoolConfig    `yaml:"pools"`
}

type HeartbeatConfig struct {
	Enabled         bool   `yaml:"enabled"`
	Mode            string `yaml:"mode,omitempty"`
	Repo            string `yaml:"repo,omitempty"`
	VariableName    string `yaml:"variable_name,omitempty"`
	ReleaseTag      string `yaml:"release_tag,omitempty"`
	IntervalSeconds int    `yaml:"interval_seconds,omitempty"`
}

type GitHubConfig struct {
	// ConfigURL is a repository URL ("https://github.com/owner/repo") or organization URL ("https://github.com/org").
	ConfigURL     string           `yaml:"config_url"`
	RunnerGroupID int              `yaml:"runner_group_id"`
	App           *GitHubAppConfig `yaml:"app,omitempty"`
	PAT           string           `yaml:"pat,omitempty"`
}

type GitHubAppConfig struct {
	ClientID       string `yaml:"client_id"`
	InstallationID int64  `yaml:"installation_id"`
	PrivateKeyPath string `yaml:"private_key_path"`
}

type TartConfig struct {
	Binary     string   `yaml:"binary"`
	Softnet    bool     `yaml:"softnet"`
	NoGraphics bool     `yaml:"no_graphics"`
	ExtraArgs  []string `yaml:"extra_args,omitempty"`
}

type PoolConfig struct {
	Name       string `yaml:"name"`
	BaseImage  string `yaml:"base_image"`
	MaxRunners int    `yaml:"max_runners"`
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %q: %w", path, err)
	}

	var cfg Config
	if err := yaml.Unmarshal(b, &cfg); err != nil {
		return nil, fmt.Errorf("parse config %q: %w", path, err)
	}

	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return &cfg, nil
}

func (c *Config) applyDefaults() {
	if c.MaxConcurrentVMs == 0 {
		c.MaxConcurrentVMs = appleMaxConcurrentMacOSVMs
	}
	if c.GitHub.RunnerGroupID == 0 {
		c.GitHub.RunnerGroupID = 1
	}
	if strings.TrimSpace(c.Tart.Binary) == "" {
		c.Tart.Binary = "tart"
	}
	if c.Heartbeat.Enabled {
		c.Heartbeat.Mode = strings.TrimSpace(c.Heartbeat.Mode)
		if c.Heartbeat.Mode == "" {
			c.Heartbeat.Mode = "variable"
		}
		if strings.TrimSpace(c.Heartbeat.VariableName) == "" {
			c.Heartbeat.VariableName = "MACOS_RUNNER_HEARTBEAT"
		}
		if strings.TrimSpace(c.Heartbeat.ReleaseTag) == "" {
			c.Heartbeat.ReleaseTag = "heartbeat"
		}
		if c.Heartbeat.IntervalSeconds <= 0 {
			c.Heartbeat.IntervalSeconds = 120
		}
	}
	for i := range c.Pools {
		if c.Pools[i].MaxRunners == 0 {
			c.Pools[i].MaxRunners = c.MaxConcurrentVMs
		}
	}
}

func (c *Config) Validate() error {
	if strings.TrimSpace(c.GitHub.ConfigURL) == "" {
		return errors.New("github.config_url is required")
	}
	hasApp := c.GitHub.App != nil
	hasPAT := strings.TrimSpace(c.GitHub.PAT) != ""
	if !hasApp && !hasPAT {
		return errors.New("either github.app or github.pat must be configured")
	}
	if hasApp {
		if strings.TrimSpace(c.GitHub.App.ClientID) == "" {
			return errors.New("github.app.client_id is required")
		}
		if c.GitHub.App.InstallationID <= 0 {
			return errors.New("github.app.installation_id must be > 0")
		}
		if strings.TrimSpace(c.GitHub.App.PrivateKeyPath) == "" {
			return errors.New("github.app.private_key_path is required")
		}
	}
	if c.MaxConcurrentVMs < 1 || c.MaxConcurrentVMs > appleMaxConcurrentMacOSVMs {
		return fmt.Errorf("max_concurrent_vms must be between 1 and %d", appleMaxConcurrentMacOSVMs)
	}
	if c.Heartbeat.Enabled {
		switch c.Heartbeat.Mode {
		case "", "variable", "release":
		default:
			return fmt.Errorf("heartbeat.mode must be \"variable\" or \"release\", got %q", c.Heartbeat.Mode)
		}
	}
	if len(c.Pools) == 0 {
		return errors.New("at least one pool must be configured")
	}

	seen := make(map[string]struct{}, len(c.Pools))
	for i, p := range c.Pools {
		if strings.TrimSpace(p.Name) == "" {
			return fmt.Errorf("pools[%d].name is required", i)
		}
		if strings.TrimSpace(p.BaseImage) == "" {
			return fmt.Errorf("pools[%d].base_image is required", i)
		}
		if p.MaxRunners < 1 {
			return fmt.Errorf("pools[%d].max_runners must be >= 1", i)
		}
		if _, dup := seen[p.Name]; dup {
			return fmt.Errorf("duplicate pool name %q", p.Name)
		}
		seen[p.Name] = struct{}{}
	}
	return nil
}

func ExpandPath(p string) (string, error) {
	if strings.HasPrefix(p, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(home, p[2:]), nil
	}
	return p, nil
}
