package deployment

import (
	"context"
	"errors"
	"fmt"
	"sync"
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

// bootRecovery tracks the app recoveries that outlive ReconcileBoot.
type bootRecovery struct {
	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// ReconcileBoot reconciles apps intended to run after a daemon boot:
// every non-stopped app with ACTIVE services is verified through Start,
// including all-running apps. Recovery first; no duplication of running
// instances; no activation of pending desired revisions. Explicitly stopped
// apps stay stopped.
//
// Loopback binds may shift across any runtime restart while the daemon is
// away, so the binds recorded before this start are first replaced by what the
// engine reports now. Nothing recorded earlier is ever dialled.
//
// A failing or slow app never blocks the verification of the following apps:
// after bootAppWait it continues in the background under its app lock, which
// also keeps the periodic pass away from it. Failures known by then are
// aggregated, and every unverified bind is withdrawn from ACTIVE.
func (s *Service) ReconcileBoot(ctx context.Context) error {
	ctx = lifecycleCtx(ctx, "ReconcileBoot", "boot")
	if err := s.deps.State.Recover(ctx); err != nil {
		return fmt.Errorf("deployment: recover before boot reconcile: %w", err)
	}
	apps, err := s.deps.State.ListApps(ctx)
	if err != nil {
		return fmt.Errorf("deployment: list apps: %w", err)
	}
	if err := s.refreshBindsAtBoot(ctx, apps); err != nil {
		return err
	}
	bootCtx, cancel := context.WithCancel(ctx)
	s.boot.mu.Lock()
	s.boot.cancel = cancel
	s.boot.mu.Unlock()
	var failures []error
	for _, app := range apps {
		if err := s.startBootApp(bootCtx, app); err != nil {
			failures = append(failures, err)
		}
	}
	return errors.Join(failures...)
}

// StopBoot cancels the app recoveries still running since boot and waits for
// them until ctx ends.
func (s *Service) StopBoot(ctx context.Context) {
	s.boot.mu.Lock()
	cancel := s.boot.cancel
	s.boot.mu.Unlock()
	if cancel == nil {
		return
	}
	cancel()
	done := make(chan struct{})
	go func() {
		s.boot.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		s.log.Warn().Msg("deployment: boot recovery still running at shutdown deadline")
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
