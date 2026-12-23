package pool

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/actions/scaleset"
)

type fakeAcquirer struct {
	mu       sync.Mutex
	acquired []int64
	err      error
}

func (f *fakeAcquirer) AcquireJobs(_ context.Context, requestIDs []int64) ([]int64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.acquired = append(f.acquired, requestIDs...)
	return requestIDs, nil
}

type fakeJITGenerator struct {
	mu    sync.Mutex
	calls int
	err   error
}

func (f *fakeJITGenerator) GenerateJitRunnerConfig(_ context.Context, setting *scaleset.RunnerScaleSetJitRunnerSetting, _ int) (*scaleset.RunnerScaleSetJitRunnerConfig, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	f.calls++
	return &scaleset.RunnerScaleSetJitRunnerConfig{
		Runner:           &scaleset.RunnerReference{ID: f.calls, Name: setting.Name},
		EncodedJITConfig: "encoded-jit-" + setting.Name,
	}, nil
}

type fakeLauncher struct {
	started chan string
	release chan struct{}
	running atomic.Int32
	maxSeen atomic.Int32
	err     error
}

func newFakeLauncher() *fakeLauncher {
	return &fakeLauncher{
		started: make(chan string, 16),
		release: make(chan struct{}),
	}
}

func (f *fakeLauncher) RunEphemeral(ctx context.Context, baseImage, runnerName, encodedJIT string) error {
	cur := f.running.Add(1)
	for {
		prev := f.maxSeen.Load()
		if cur <= prev || f.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer f.running.Add(-1)

	f.started <- baseImage + ":" + runnerName + ":" + encodedJIT
	if f.err != nil {
		return f.err
	}
	select {
	case <-f.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestScalerAcquiresJobsAndSpawnsUpToDesired(t *testing.T) {
	slots := NewSlotPool(2)
	acq := &fakeAcquirer{}
	jit := &fakeJITGenerator{}
	launcher := newFakeLauncher()

	s := NewScaler(ScalerOptions{
		PoolName:     "tart-macos-arm64",
		ScaleSetID:   10,
		BaseImage:    "gha-macos-arm64",
		MaxRunners:   2,
		Slots:        slots,
		Acquirer:     acq,
		JITGenerator: jit,
		Launcher:     launcher,
		Logger:       discardLogger(),
	})

	msg := &scaleset.RunnerScaleSetMessage{
		MessageID: 1,
		Statistics: &scaleset.RunnerScaleSetStatistic{
			TotalAvailableJobs: 1,
			TotalAssignedJobs:  1,
		},
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 101}},
		},
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	if err := s.Scale(ctx, msg); err != nil {
		t.Fatalf("Scale() error: %v", err)
	}

	select {
	case got := <-launcher.started:
		if got == "" {
			t.Fatal("expected non-empty launch record")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for VM launch")
	}

	if len(acq.acquired) != 1 || acq.acquired[0] != 101 {
		t.Fatalf("acquired = %v, want [101]", acq.acquired)
	}

	close(launcher.release)
	s.Wait()
	if slots.InUse() != 0 {
		t.Fatalf("slots.InUse() = %d after completion, want 0", slots.InUse())
	}
}

func TestSharedSlotPoolEnforcesMax2AcrossArm64AndX64AndWakesWaitingPool(t *testing.T) {
	slots := NewSlotPool(2)
	launcher := newFakeLauncher()

	arm := NewScaler(ScalerOptions{
		PoolName:     "tart-macos-arm64",
		ScaleSetID:   1,
		BaseImage:    "gha-macos-arm64",
		MaxRunners:   2,
		Slots:        slots,
		Acquirer:     &fakeAcquirer{},
		JITGenerator: &fakeJITGenerator{},
		Launcher:     launcher,
		Logger:       discardLogger(),
	})
	x64 := NewScaler(ScalerOptions{
		PoolName:     "tart-macos-x64",
		ScaleSetID:   2,
		BaseImage:    "gha-macos-x64",
		MaxRunners:   2,
		Slots:        slots,
		Acquirer:     &fakeAcquirer{},
		JITGenerator: &fakeJITGenerator{},
		Launcher:     launcher,
		Logger:       discardLogger(),
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// ARM64 takes both global slots.
	if err := arm.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 2},
	}); err != nil {
		t.Fatalf("arm.Scale() error: %v", err)
	}
	<-launcher.started
	<-launcher.started

	// X64 wants 1 VM, but global cap (2) is full so Scale must return immediately without blocking.
	if err := x64.Scale(ctx, &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
	}); err != nil {
		t.Fatalf("x64.Scale() error: %v", err)
	}
	if launcher.maxSeen.Load() > 2 {
		t.Fatalf("max concurrent VMs = %d, must never exceed 2", launcher.maxSeen.Load())
	}

	// Release the running ARM64 VMs; X64 should wake up automatically and start its VM.
	close(launcher.release)
	select {
	case got := <-launcher.started:
		if got[:len("gha-macos-x64")] != "gha-macos-x64" {
			t.Fatalf("expected x64 VM to wake up, got %q", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for x64 VM to wake up after slot release")
	}

	arm.Wait()
	x64.Wait()
	if slots.InUse() != 0 {
		t.Fatalf("slots.InUse() = %d, want 0", slots.InUse())
	}
}

func TestScalerReturnsAcquireErrorWithoutSpawning(t *testing.T) {
	slots := NewSlotPool(2)
	acq := &fakeAcquirer{err: errors.New("acquire failed")}
	launcher := newFakeLauncher()

	s := NewScaler(ScalerOptions{
		PoolName:     "tart-macos-arm64",
		ScaleSetID:   1,
		BaseImage:    "gha-macos-arm64",
		MaxRunners:   2,
		Slots:        slots,
		Acquirer:     acq,
		JITGenerator: &fakeJITGenerator{},
		Launcher:     launcher,
		Logger:       discardLogger(),
	})

	err := s.Scale(context.Background(), &scaleset.RunnerScaleSetMessage{
		MessageID:  1,
		Statistics: &scaleset.RunnerScaleSetStatistic{TotalAssignedJobs: 1},
		JobAvailableMessages: []*scaleset.JobAvailable{
			{JobMessageBase: scaleset.JobMessageBase{RunnerRequestID: 55}},
		},
	})
	if err == nil {
		t.Fatal("Scale() succeeded, want acquire error")
	}
	if slots.InUse() != 0 {
		t.Fatalf("slots.InUse() = %d, want 0", slots.InUse())
	}
}
