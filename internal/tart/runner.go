package tart

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type Executor interface {
	Run(ctx context.Context, name string, args ...string) error
}

type osExecutor struct{}

func (osExecutor) Run(ctx context.Context, name string, args ...string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

type Options struct {
	Binary     string
	Softnet    bool
	NoGraphics bool
	ExtraArgs  []string
	Executor   Executor
	Logger     *slog.Logger
}

type Runner struct {
	opts Options
}

func NewRunner(opts Options) *Runner {
	if opts.Binary == "" {
		opts.Binary = "tart"
	}
	if opts.Executor == nil {
		opts.Executor = osExecutor{}
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Runner{opts: opts}
}

// RunEphemeral clones baseImage, mounts encodedJIT as a read-only VirtioFS volume
// (so --net-softnet stays completely isolated without SSH or host networking), runs
// the VM until it shuts down, and unconditionally deletes the cloned VM.
func (r *Runner) RunEphemeral(ctx context.Context, baseImage, runnerName, encodedJIT string) error {
	vmName := "ephemeral-" + runnerName

	jitDir, err := os.MkdirTemp("", "tart-jit-*")
	if err != nil {
		return fmt.Errorf("create temp jit dir: %w", err)
	}
	defer os.RemoveAll(jitDir)

	// Guest VM runs as a different UID over VirtioFS, so the read-only mount file needs 0444.
	jitFile := filepath.Join(jitDir, "jitconfig")
	if err := os.WriteFile(jitFile, []byte(encodedJIT), 0o444); err != nil {
		return fmt.Errorf("write jitconfig: %w", err)
	}

	if err := r.opts.Executor.Run(ctx, r.opts.Binary, "clone", baseImage, vmName); err != nil {
		return fmt.Errorf("tart clone %s -> %s: %w", baseImage, vmName, err)
	}

	defer func() {
		cleanupCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if delErr := r.opts.Executor.Run(cleanupCtx, r.opts.Binary, "delete", vmName); delErr != nil {
			r.opts.Logger.Error("failed to delete ephemeral VM", "vm", vmName, "err", delErr)
		}
	}()

	runArgs := []string{"run"}
	if r.opts.NoGraphics {
		runArgs = append(runArgs, "--no-graphics")
	}
	if r.opts.Softnet {
		runArgs = append(runArgs, "--net-softnet")
	}
	runArgs = append(runArgs, fmt.Sprintf("--dir=jit:%s:ro", jitDir))
	runArgs = append(runArgs, r.opts.ExtraArgs...)
	runArgs = append(runArgs, vmName)

	if err := r.opts.Executor.Run(ctx, r.opts.Binary, runArgs...); err != nil {
		return fmt.Errorf("tart run %s: %w", vmName, err)
	}
	return nil
}
