package pool

import (
	"context"
	"fmt"
	"log/slog"
	"sync"

	"github.com/actions/scaleset"
	"github.com/google/uuid"
)

type JobAcquirer interface {
	AcquireJobs(ctx context.Context, requestIDs []int64) ([]int64, error)
}

type JITGenerator interface {
	GenerateJitRunnerConfig(ctx context.Context, jitRunnerSetting *scaleset.RunnerScaleSetJitRunnerSetting, scaleSetID int) (*scaleset.RunnerScaleSetJitRunnerConfig, error)
}

type VMLauncher interface {
	RunEphemeral(ctx context.Context, baseImage, runnerName, encodedJIT string) error
}

type ScalerOptions struct {
	PoolName     string
	ScaleSetID   int
	BaseImage    string
	MaxRunners   int
	Slots        *SlotPool
	Acquirer     JobAcquirer
	JITGenerator JITGenerator
	Launcher     VMLauncher
	Logger       *slog.Logger
}

type Scaler struct {
	opts ScalerOptions

	mu      sync.Mutex
	desired int
	active  int
	runCtx  context.Context
	wg      sync.WaitGroup
}

func NewScaler(opts ScalerOptions) *Scaler {
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	s := &Scaler{opts: opts}
	if opts.Slots != nil {
		opts.Slots.OnFree(s.onSlotFreed)
	}
	return s
}

// Scale implements github.com/actions/scaleset/listener.Scaler.
// It never blocks waiting for a VM slot so the listener can ack messages and keep polling.
func (s *Scaler) Scale(ctx context.Context, msg *scaleset.RunnerScaleSetMessage) error {
	s.mu.Lock()
	s.runCtx = ctx
	s.mu.Unlock()

	if msg != nil && len(msg.JobAvailableMessages) > 0 {
		ids := make([]int64, 0, len(msg.JobAvailableMessages))
		for _, job := range msg.JobAvailableMessages {
			ids = append(ids, job.RunnerRequestID)
		}
		acquired, err := s.opts.Acquirer.AcquireJobs(ctx, ids)
		if err != nil {
			return fmt.Errorf("acquire jobs for %s: %w", s.opts.PoolName, err)
		}
		s.opts.Logger.Info("acquired jobs", "pool", s.opts.PoolName, "count", len(acquired))
	}

	if msg != nil && msg.Statistics != nil {
		desired := msg.Statistics.TotalAssignedJobs
		if desired > s.opts.MaxRunners {
			desired = s.opts.MaxRunners
		}
		if desired < 0 {
			desired = 0
		}
		s.mu.Lock()
		s.desired = desired
		s.mu.Unlock()
	}

	s.converge(ctx)
	return nil
}

func (s *Scaler) onSlotFreed() {
	s.mu.Lock()
	ctx := s.runCtx
	needMore := s.active < s.desired
	s.mu.Unlock()

	if !needMore || ctx == nil || ctx.Err() != nil {
		return
	}
	s.converge(ctx)
}

func (s *Scaler) converge(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}

		s.mu.Lock()
		if s.active >= s.desired || s.active >= s.opts.MaxRunners {
			s.mu.Unlock()
			return
		}
		if !s.opts.Slots.TryAcquire() {
			s.mu.Unlock()
			s.opts.Logger.Debug("global VM slots full, waiting for next free slot", "pool", s.opts.PoolName, "desired", s.desired)
			return
		}
		s.active++
		s.wg.Add(1)
		s.mu.Unlock()

		go s.launchOne(ctx)
	}
}

func (s *Scaler) launchOne(ctx context.Context) {
	defer func() {
		s.mu.Lock()
		s.active--
		// Consume one pending desired slot so onSlotFreed does not spin in a tight loop
		// before GitHub's next poll updates TotalAssignedJobs.
		if s.desired > 0 {
			s.desired--
		}
		s.mu.Unlock()
		s.opts.Slots.Release()
		s.wg.Done()
	}()

	runnerName := fmt.Sprintf("%s-%s", s.opts.PoolName, uuid.NewString()[:8])
	// Keep the work directory path short (/Users/admin/w/...) so macOS AF_UNIX
	// sockets (103-byte sun_path limit, e.g. VS Code IPC) do not fail with EINVAL.
	jitCfg, err := s.opts.JITGenerator.GenerateJitRunnerConfig(ctx, &scaleset.RunnerScaleSetJitRunnerSetting{
		Name:       runnerName,
		WorkFolder: "../w",
	}, s.opts.ScaleSetID)
	if err != nil {
		s.opts.Logger.Error("generate JIT runner config failed", "pool", s.opts.PoolName, "runner", runnerName, "err", err)
		return
	}

	s.opts.Logger.Info("starting ephemeral VM", "pool", s.opts.PoolName, "runner", runnerName, "base_image", s.opts.BaseImage)
	if err := s.opts.Launcher.RunEphemeral(ctx, s.opts.BaseImage, runnerName, jitCfg.EncodedJITConfig); err != nil {
		s.opts.Logger.Error("ephemeral VM exited with error", "pool", s.opts.PoolName, "runner", runnerName, "err", err)
		return
	}
	s.opts.Logger.Info("ephemeral VM finished and cleaned up", "pool", s.opts.PoolName, "runner", runnerName)
}

func (s *Scaler) Wait() {
	s.wg.Wait()
}
