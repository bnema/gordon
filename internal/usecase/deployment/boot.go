package deployment

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/bnema/gordon/internal/domain"
)

const (
	// bootBindsDeadline bounds the inventory of live binds at boot.
	bootBindsDeadline = 30 * time.Second
	// bootAppWait is how long boot waits for one app before it goes on to the
	// next one. The app keeps recovering in the background.
	bootAppWait = 30 * time.Second
	// bootAppDeadline ends a recovery that an engine call never lets finish.
	bootAppDeadline = 30 * time.Minute
)

// bootRecovery tracks the boot preparation and the app recoveries that
// outlive ReconcileBoot.
type bootRecovery struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
	// prepareSlot serializes preparations and guards failed. It is a one-slot
	// channel so that a waiting caller can give up when its context ends.
	// prepared is set by the first successful preparation.
	prepareSlot chan struct{}
	failed      bool
	prepared    atomic.Bool
	// recovered is set once the boot recovery of the apps started.
	recovered atomic.Bool
}

// PrepareBoot recovers the state and replaces every recorded loopback bind
// and claim by what the engine reports now: binds may shift across any
// runtime restart while the daemon is away, so a recorded port may belong to
// another app's container. After the first success it does nothing.
//
// It takes no app lock. With Deps.GateOnBootPreparation it cannot race a
// mutation, because mutations are refused until it has succeeded.
func (s *Service) PrepareBoot(ctx context.Context) error {
	select {
	case s.boot.prepareSlot <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.boot.prepareSlot }()
	if s.boot.prepared.Load() {
		return nil
	}
	if err := s.replaceRecordedBinds(ctx); err != nil {
		// A canceled caller says nothing about the state or the engine.
		if ctx.Err() != nil {
			return err
		}
		s.boot.failed = true
		s.log.Error().Err(err).Msg("deployment: boot preparation failed; apps are not routed until it succeeds")
		return err
	}
	s.boot.prepared.Store(true)
	if s.boot.failed {
		s.log.Info().Msg("deployment: boot preparation succeeded after a failure; apps can be routed")
	}
	return nil
}

// Prepared reports whether the binds recorded in ACTIVE may be routed. It is
// always true without Deps.GateOnBootPreparation.
func (s *Service) Prepared() bool {
	return !s.deps.GateOnBootPreparation || s.boot.prepared.Load()
}

func (s *Service) admitMutation() error {
	if !s.Prepared() {
		return domain.ErrAppsNotPrepared
	}
	return nil
}

func (s *Service) replaceRecordedBinds(ctx context.Context) error {
	if err := s.deps.State.Recover(ctx); err != nil {
		return fmt.Errorf("deployment: recover before boot reconcile: %w", err)
	}
	apps, err := s.deps.State.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("deployment: list apps: %w", err)
	}
	return s.refreshBindsAtBoot(ctx, apps)
}

// ReconcileBoot reconciles apps intended to run after a daemon boot:
// every non-stopped app with ACTIVE services is verified through Start,
// including all-running apps. Recovery first; no duplication of running
// instances; no activation of pending desired revisions. Explicitly stopped
// apps stay stopped.
//
// It first runs PrepareBoot, unless that already succeeded, so it never starts
// or verifies an app over binds recorded before this start. When the
// preparation fails it does nothing else. Keeping those binds unrouted
// meanwhile is the job of the publisher, which checks Prepared.
//
// A failing or slow app never blocks the verification of the following apps:
// after bootAppWait it continues in the background under its app lock, which
// also keeps the periodic pass away from it. Failures known by then are
// aggregated, and every unverified bind is withdrawn from ACTIVE.
//
// When it cannot run at startup, the first periodic pass that can runs the
// same recovery instead.
func (s *Service) ReconcileBoot(ctx context.Context) error {
	ctx = lifecycleCtx(ctx, "ReconcileBoot", "boot")
	if err := s.PrepareBoot(ctx); err != nil {
		return err
	}
	apps, err := s.deps.State.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("deployment: list apps: %w", err)
	}
	return s.recoverBootApps(ctx, apps)
}

// recoverBootApps starts the boot recovery of each app in turn. Recoveries
// still running when it returns stop with ctx or StopBoot.
func (s *Service) recoverBootApps(ctx context.Context, apps []string) error {
	s.boot.recovered.Store(true)
	bootCtx, cancel := context.WithCancel(ctx)
	s.boot.mu.Lock()
	s.boot.cancel = cancel
	s.boot.mu.Unlock()
	var failures []error
	for _, app := range apps {
		if bootCtx.Err() != nil {
			failures = append(failures, bootCtx.Err())
			break
		}
		if err := s.startBootApp(bootCtx, app); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// StopBoot cancels the app recoveries still running since boot and waits for
// them until ctx ends. An error means one still runs and may use the state and
// the runtime.
func (s *Service) StopBoot(ctx context.Context) error {
	s.boot.mu.Lock()
	cancel := s.boot.cancel
	s.boot.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	done := make(chan struct{})
	go func() {
		s.boot.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("deployment: boot recovery still running at shutdown deadline: %w", ctx.Err())
	}
}

func (s *Service) startBootApp(ctx context.Context, app string) error {
	result := make(chan error, 1)
	s.boot.wg.Go(func() {
		appCtx, cancel := context.WithTimeout(ctx, bootAppDeadline)
		defer cancel()
		result <- s.reconcileBootApp(appCtx, app)
	})
	timer := time.NewTimer(bootAppWait)
	defer timer.Stop()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		// StopBoot joins the recovery; the caller must not wait for it.
		return ctx.Err()
	case <-timer.C:
	}
	s.log.Warn().Str("app", app).Dur("waited", bootAppWait).
		Msg("deployment: app is slow to recover, continuing with the next one")
	s.boot.wg.Go(func() {
		if err := <-result; err != nil {
			s.log.Warn().Err(err).Str("app", app).Msg("deployment: background boot recovery failed")
			return
		}
		s.log.Info().Str("app", app).Msg("deployment: background boot recovery finished")
	})
	return nil
}

// refreshBindsAtBoot replaces every recorded bind and claim by the live ones.
// A container that is not running, cannot be inspected or must not be revived
// keeps none, so its service stays unrouted until it is verified.
func (s *Service) refreshBindsAtBoot(ctx context.Context, apps []string) error {
	inventoryCtx, cancel := context.WithTimeout(ctx, bootBindsDeadline)
	defer cancel()
	var live []domain.AppBackendBinds
	for _, app := range apps {
		live = append(live, s.liveAppBinds(inventoryCtx, app)...)
	}
	if err := s.deps.State.ReplaceBackendBinds(ctx, live); err != nil {
		return fmt.Errorf("deployment: replace recorded binds at boot: %w", err)
	}
	return nil
}

func (s *Service) liveAppBinds(ctx context.Context, app string) []domain.AppBackendBinds {
	if s.deps.Runtime == nil {
		return nil
	}
	intent, err := s.deps.State.LoadIntent(ctx, app)
	if err != nil || intent.Stopped {
		return nil
	}
	active, ok, err := s.deps.State.LoadActive(ctx, app)
	if err != nil || !ok {
		return nil
	}
	var live []domain.AppBackendBinds
	for _, name := range sortedServiceNames(active) {
		eff := active.Services[name]
		ports := backendPorts(eff.Spec)
		if eff.Container == "" || len(ports) == 0 {
			continue
		}
		if inhibited, err := s.recoveryInhibited(ctx, app, name, eff.Container); err != nil || inhibited {
			continue
		}
		if running, err := s.deps.Runtime.IsContainerRunning(ctx, eff.Container); err != nil || !running {
			continue
		}
		observed, err := s.deps.Runtime.GetContainerBackendBinds(ctx, eff.Container, ports)
		if err != nil {
			continue
		}
		tcp, udp := splitBackendBinds(observed)
		live = append(live, domain.AppBackendBinds{App: app, Service: name, ContainerID: eff.Container, TCP: tcp, UDP: udp})
	}
	return live
}
