package tart

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type recordedCmd struct {
	name string
	args []string
}

type fakeExecutor struct {
	cmds      []recordedCmd
	onRun     func(name string, args []string) error
	failOnCmd string
}

func (f *fakeExecutor) Run(_ context.Context, name string, args ...string) error {
	f.cmds = append(f.cmds, recordedCmd{name: name, args: slices.Clone(args)})
	if f.onRun != nil {
		if err := f.onRun(name, args); err != nil {
			return err
		}
	}
	if len(args) > 0 && args[0] == f.failOnCmd {
		return errors.New("boom: " + f.failOnCmd)
	}
	return nil
}

func TestRunEphemeralMountsReadOnlyJITAndDeletesVM(t *testing.T) {
	var seenJITPath string
	var seenJITContent string

	exec := &fakeExecutor{
		onRun: func(_ string, args []string) error {
			if len(args) > 0 && args[0] == "run" {
				for _, a := range args {
					if strings.HasPrefix(a, "--dir=jit:") {
						trimmed := strings.TrimPrefix(a, "--dir=jit:")
						if !strings.HasSuffix(trimmed, ":ro") {
							t.Fatalf("expected read-only mount, got %q", a)
						}
						seenJITPath = strings.TrimSuffix(trimmed, ":ro")
						b, err := os.ReadFile(filepath.Join(seenJITPath, "jitconfig"))
						if err != nil {
							t.Fatalf("failed reading mounted jitconfig: %v", err)
						}
						seenJITContent = string(b)
					}
				}
			}
			return nil
		},
	}

	r := NewRunner(Options{
		Binary:     "tart",
		Softnet:    true,
		NoGraphics: true,
		ExtraArgs:  []string{"--suspendable=false"},
		Executor:   exec,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	err := r.RunEphemeral(context.Background(), "gha-macos-arm64", "runner-abc123", "base64-jit-payload")
	if err != nil {
		t.Fatalf("RunEphemeral() error: %v", err)
	}

	if seenJITContent != "base64-jit-payload" {
		t.Fatalf("jitconfig content = %q, want %q", seenJITContent, "base64-jit-payload")
	}
	if _, err := os.Stat(seenJITPath); !os.IsNotExist(err) {
		t.Fatalf("expected temp jit dir %q to be removed after run", seenJITPath)
	}

	if len(exec.cmds) != 3 {
		t.Fatalf("len(cmds) = %d, want 3 (clone, run, delete): %+v", len(exec.cmds), exec.cmds)
	}
	if exec.cmds[0].args[0] != "clone" || exec.cmds[0].args[1] != "gha-macos-arm64" {
		t.Fatalf("unexpected clone args: %v", exec.cmds[0].args)
	}
	runArgs := exec.cmds[1].args
	if runArgs[0] != "run" || !slices.Contains(runArgs, "--net-softnet") || !slices.Contains(runArgs, "--no-graphics") {
		t.Fatalf("unexpected run args: %v", runArgs)
	}
	if exec.cmds[2].args[0] != "delete" || exec.cmds[2].args[1] != exec.cmds[0].args[2] {
		t.Fatalf("unexpected delete args: %v", exec.cmds[2].args)
	}
}

func TestRunEphemeralAlwaysDeletesVMWhenRunFails(t *testing.T) {
	exec := &fakeExecutor{failOnCmd: "run"}
	r := NewRunner(Options{
		Binary:     "tart",
		Softnet:    true,
		NoGraphics: true,
		Executor:   exec,
		Logger:     slog.New(slog.NewTextHandler(io.Discard, nil)),
	})

	err := r.RunEphemeral(context.Background(), "gha-macos-x64", "runner-xyz", "jit")
	if err == nil {
		t.Fatal("RunEphemeral() succeeded, want error")
	}

	if len(exec.cmds) != 3 || exec.cmds[2].args[0] != "delete" {
		t.Fatalf("expected tart delete to still run on failure, got cmds: %+v", exec.cmds)
	}
}
