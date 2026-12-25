package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/actions/scaleset"
	"github.com/actions/scaleset/listener"

	"github.com/vscode-shellcheck/ci-macos-runner/internal/config"
	"github.com/vscode-shellcheck/ci-macos-runner/internal/heartbeat"
	"github.com/vscode-shellcheck/ci-macos-runner/internal/pool"
	"github.com/vscode-shellcheck/ci-macos-runner/internal/tart"
)

const (
	systemName    = "tart-gha-runner"
	systemVersion = "0.1.0"
)

func main() {
	cfgPath := flag.String("config", "config.yaml", "path to YAML configuration file")
	flag.Parse()

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		logger.Error("failed to load config", "path", *cfgPath, "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	client, err := newScaleSetClient(cfg)
	if err != nil {
		logger.Error("failed to create GitHub scaleset client", "err", err)
		os.Exit(1)
	}

	host, err := os.Hostname()
	if err != nil || host == "" {
		host = "mac-host"
	}

	slots := pool.NewSlotPool(cfg.MaxConcurrentVMs)
	vmRunner := tart.NewRunner(tart.Options{
		Binary:     cfg.Tart.Binary,
		Softnet:    cfg.Tart.Softnet,
		NoGraphics: cfg.Tart.NoGraphics,
		ExtraArgs:  cfg.Tart.ExtraArgs,
		Logger:     logger,
	})

	var wg sync.WaitGroup
	errCh := make(chan error, len(cfg.Pools))

	if cfg.Heartbeat.Enabled {
		pub, err := newHeartbeatPublisher(cfg, logger)
		if err != nil {
			logger.Error("failed to initialize heartbeat publisher", "err", err)
			os.Exit(1)
		}
		logger.Info("heartbeat enabled",
			"mode", cfg.Heartbeat.Mode,
			"repo", cfg.Heartbeat.Repo,
			"variable", cfg.Heartbeat.VariableName,
			"release_tag", cfg.Heartbeat.ReleaseTag,
			"interval_seconds", cfg.Heartbeat.IntervalSeconds,
		)
		wg.Add(1)
		go func() {
			defer wg.Done()
			pub.Run(ctx)
		}()
	}

	for _, poolCfg := range cfg.Pools {
		ss, err := ensureScaleSet(ctx, client, cfg.GitHub.RunnerGroupID, poolCfg.Name)
		if err != nil {
			logger.Error("failed to ensure runner scale set", "pool", poolCfg.Name, "err", err)
			os.Exit(1)
		}

		logger.Info("scale set ready", "pool", poolCfg.Name, "scale_set_id", ss.ID, "base_image", poolCfg.BaseImage)

		wg.Add(1)
		go func(p config.PoolConfig, scaleSetID int) {
			defer wg.Done()
			if err := runPoolListener(ctx, client, scaleSetID, host, p, slots, vmRunner, logger); err != nil && !errors.Is(err, context.Canceled) {
				errCh <- fmt.Errorf("pool %s: %w", p.Name, err)
			}
		}(poolCfg, ss.ID)
	}

	select {
	case <-ctx.Done():
		logger.Info("shutting down, waiting for running VMs to finish...")
	case err := <-errCh:
		logger.Error("listener failed", "err", err)
		stop()
	}

	wg.Wait()
	logger.Info("stopped cleanly")
}

func newScaleSetClient(cfg *config.Config) (*scaleset.Client, error) {
	sysInfo := scaleset.SystemInfo{
		System:    systemName,
		Version:   systemVersion,
		Subsystem: "listener",
	}

	if cfg.GitHub.App != nil {
		keyPath, err := config.ExpandPath(cfg.GitHub.App.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("expand private_key_path: %w", err)
		}
		pemBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read GitHub App private key %q: %w", keyPath, err)
		}
		return scaleset.NewClientWithGitHubApp(scaleset.ClientWithGitHubAppConfig{
			GitHubConfigURL: cfg.GitHub.ConfigURL,
			GitHubAppAuth: scaleset.GitHubAppAuth{
				ClientID:       cfg.GitHub.App.ClientID,
				InstallationID: cfg.GitHub.App.InstallationID,
				PrivateKey:     string(pemBytes),
			},
			SystemInfo: sysInfo,
		})
	}

	return scaleset.NewClientWithPersonalAccessToken(scaleset.NewClientWithPersonalAccessTokenConfig{
		GitHubConfigURL:     cfg.GitHub.ConfigURL,
		PersonalAccessToken: cfg.GitHub.PAT,
		SystemInfo:          sysInfo,
	})
}

func newHeartbeatPublisher(cfg *config.Config, logger *slog.Logger) (*heartbeat.Publisher, error) {
	targetRepo := cfg.Heartbeat.Repo
	if targetRepo == "" {
		targetRepo = cfg.GitHub.ConfigURL
	}
	owner, repo, err := heartbeat.ParseRepoURL(targetRepo)
	if err != nil {
		return nil, err
	}

	var tokenFn heartbeat.TokenFunc
	if cfg.GitHub.App != nil {
		keyPath, err := config.ExpandPath(cfg.GitHub.App.PrivateKeyPath)
		if err != nil {
			return nil, fmt.Errorf("expand private_key_path: %w", err)
		}
		pemBytes, err := os.ReadFile(keyPath)
		if err != nil {
			return nil, fmt.Errorf("read GitHub App private key %q: %w", keyPath, err)
		}
		tokenFn, err = heartbeat.NewAppTokenFunc(cfg.GitHub.App.ClientID, cfg.GitHub.App.InstallationID, pemBytes)
		if err != nil {
			return nil, err
		}
	} else {
		pat := cfg.GitHub.PAT
		tokenFn = func(_ context.Context) (string, error) { return pat, nil }
	}

	return heartbeat.NewPublisher(heartbeat.Options{
		Owner:        owner,
		Repo:         repo,
		Mode:         cfg.Heartbeat.Mode,
		VariableName: cfg.Heartbeat.VariableName,
		ReleaseTag:   cfg.Heartbeat.ReleaseTag,
		Interval:     time.Duration(cfg.Heartbeat.IntervalSeconds) * time.Second,
		TokenFunc:    tokenFn,
		Logger:       logger,
	}), nil
}

func ensureScaleSet(ctx context.Context, client *scaleset.Client, runnerGroupID int, name string) (*scaleset.RunnerScaleSet, error) {
	existing, err := client.GetRunnerScaleSet(ctx, runnerGroupID, name)
	if err == nil && existing != nil {
		return existing, nil
	}

	return client.CreateRunnerScaleSet(ctx, &scaleset.RunnerScaleSet{
		Name:          name,
		RunnerGroupID: runnerGroupID,
		Labels: []scaleset.Label{
			{Type: "System", Name: name},
		},
		RunnerSetting: scaleset.RunnerSetting{
			DisableUpdate: true,
		},
	})
}

func runPoolListener(
	ctx context.Context,
	client *scaleset.Client,
	scaleSetID int,
	host string,
	poolCfg config.PoolConfig,
	slots *pool.SlotPool,
	vmRunner *tart.Runner,
	logger *slog.Logger,
) error {
	owner := fmt.Sprintf("%s-%s", host, poolCfg.Name)
	session, err := client.MessageSessionClient(ctx, scaleSetID, owner)
	if err != nil {
		return fmt.Errorf("open message session: %w", err)
	}
	defer func() {
		closeCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = session.Close(closeCtx)
	}()

	l, err := listener.New(session, listener.Config{
		ScaleSetID: scaleSetID,
		MaxRunners: poolCfg.MaxRunners,
		Logger:     logger.With("pool", poolCfg.Name),
	})
	if err != nil {
		return fmt.Errorf("create listener: %w", err)
	}

	scaler := pool.NewScaler(pool.ScalerOptions{
		PoolName:     poolCfg.Name,
		ScaleSetID:   scaleSetID,
		BaseImage:    poolCfg.BaseImage,
		MaxRunners:   poolCfg.MaxRunners,
		Slots:        slots,
		Acquirer:     session,
		JITGenerator: client,
		Launcher:     vmRunner,
		Logger:       logger,
	})
	defer scaler.Wait()

	return l.Run(ctx, scaler)
}
