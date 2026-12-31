package app

import (
	"context"
	"crypto/tls"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/container"
	"github.com/bnema/gordon/internal/usecase/proxy"
)

type configWatcher interface {
	Watch(ctx context.Context, onChange func()) error
}

// publicTLSReconciler is the interface for reconciling public TLS certificates.
type publicTLSReconciler interface {
	Reconcile(context.Context) error
}

type configReloader interface {
	Reload(ctx context.Context) error
}

type proxyConfigUpdater interface {
	UpdateConfig(config proxy.Config)
}

type reloadTrigger interface {
	Trigger(ctx context.Context) error
}

type loadedConfigApplier interface {
	ApplyLoadedConfig(ctx context.Context) error
}

type reloadCoordinator struct {
	mu                 reloadMutex
	lastRun            time.Time
	debounce           time.Duration
	trailingTimer      *time.Timer
	trailingGeneration uint64
	stopped            atomic.Bool

	// lifecycleCtx owns the context used by debounced trailing reloads. Its
	// base is detached from any caller's cancellation so a short-lived request
	// context cannot abort a coalesced apply, while lifecycleCancel lets Stop
	// tear the coordinator's own lifecycle down explicitly.
	lifecycleMu     sync.Mutex
	lifecycleCtx    context.Context
	lifecycleCancel context.CancelFunc
	// reconcileDone is non-nil while the background certificate
	// reconciliation goroutine runs and is closed when it exits.
	// reconcilePending asks that goroutine for one more run. Both are guarded
	// by lifecycleMu.
	reconcileDone    chan struct{}
	reconcilePending bool

	configSvc configReloader
	v         *viper.Viper
	proxySvc  proxyConfigUpdater
	// applyRuntime applies one validated config to the running daemon
	// (policies, management hosts, traffic, entrypoints, container
	// config). Nil when no runtime is wired (tests).
	applyRuntime   func(context.Context, Config) error
	registryLimits interface {
		UpdateBlobLimits(maxBlobChunkSize, maxBlobSize int64)
	}
	eventBus  out.EventPublisher
	publicTLS publicTLSReconciler
	// handover holds the startup-only handover limits. Reloads re-unmarshal
	// config without them, so every reloaded config inherits these values.
	handover HandoverConfig
	// startup is the config the daemon started with; nil in tests. Settings
	// read only at startup are compared with it, and the changed keys are kept
	// in restartRequired for the caller of a reload.
	startup         *Config
	restartRequired atomic.Pointer[[]string]
	log             zerowrap.Logger
}

// SetStartupConfig records the config whose startup-only settings stay in
// force until restart.
func (c *reloadCoordinator) SetStartupConfig(cfg Config) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.startup = &cfg
}

// RestartRequired returns the config keys whose current value in the file is
// not in force, because the daemon reads them only at startup.
func (c *reloadCoordinator) RestartRequired() []string {
	if keys := c.restartRequired.Load(); keys != nil {
		return slices.Clone(*keys)
	}
	return nil
}

func (c *reloadCoordinator) reportRestartRequired(cfg Config) {
	if c.startup == nil {
		return
	}
	keys := restartRequiredChanges(*c.startup, cfg)
	c.restartRequired.Store(&keys)
	if len(keys) > 0 {
		c.log.Warn().Strs("keys", keys).Msg("changed settings are not in force until Gordon restarts")
	}
}

func newReloadCoordinator(v *viper.Viper, configSvc configReloader, proxySvc proxyConfigUpdater, registryLimits interface {
	UpdateBlobLimits(maxBlobChunkSize, maxBlobSize int64)
}, eventBus out.EventPublisher, publicTLS publicTLSReconciler, applyRuntime func(context.Context, Config) error, log zerowrap.Logger) *reloadCoordinator {
	return &reloadCoordinator{
		debounce:       500 * time.Millisecond,
		configSvc:      configSvc,
		v:              v,
		proxySvc:       proxySvc,
		applyRuntime:   applyRuntime,
		registryLimits: registryLimits,
		eventBus:       eventBus,
		publicTLS:      publicTLS,
		log:            log,
	}
}

// SetHandoverConfig records the startup handover limits that every reload
// keeps, since traffic.handover is not reloadable.
func (c *reloadCoordinator) SetHandoverConfig(handover HandoverConfig) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handover = handover
}

// checkReloadedHandover validates a reloaded traffic.handover without
// applying it: the startup values stay in force until restart. It also
// warns when the kept hold can outlast the reloaded transfer idle timeout.
func (c *reloadCoordinator) checkReloadedHandover(cfg Config) {
	if _, err := parseHandoverLimits(cfg); err != nil {
		c.log.Warn().Err(err).Msg("invalid traffic.handover ignored until restart; keeping startup values")
	}
	// HTTP options were validated by loadedConfig, so the error is moot.
	_ = checkHandoverIdleTimeout(c.log, cfg, c.handover.MaxHold)
}

func (c *reloadCoordinator) SetRegistryLimits(limits interface {
	UpdateBlobLimits(maxBlobChunkSize, maxBlobSize int64)
}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.registryLimits = limits
}

// Trigger requests a config reload that first re-reads config from disk.
func (c *reloadCoordinator) Trigger(ctx context.Context) error {
	return c.requestReload(ctx, true)
}

// ApplyLoadedConfig requests a reload of the config the watcher already
// loaded from disk. It shares the debounce/coalescing policy with Trigger so
// a burst of fsnotify callbacks applies the final state exactly once.
func (c *reloadCoordinator) ApplyLoadedConfig(ctx context.Context) error {
	return c.requestReload(ctx, false)
}

// reloadDebouncedLocked is the single owner of the debounce/coalescing policy
// shared by every reload entrypoint. Requests inside the debounce window are
// merged into one trailing reload carrying the latest loadConfig intent.
func (c *reloadCoordinator) reloadDebouncedLocked(ctx context.Context, loadConfig bool) error {
	now := time.Now()
	if !c.lastRun.IsZero() && now.Sub(c.lastRun) < c.debounce {
		c.scheduleTrailingReloadLocked(ctx, loadConfig)
		return nil
	}

	return c.reloadLocked(ctx, loadConfig)
}

func (c *reloadCoordinator) scheduleTrailingReloadLocked(ctx context.Context, loadConfig bool) {
	if c.stopped.Load() {
		return
	}
	if c.trailingTimer != nil {
		c.trailingTimer.Stop()
	}
	c.reloadContext(ctx)
	c.trailingGeneration++
	generation := c.trailingGeneration
	trailingCtx := c.lifecycleCtx
	c.trailingTimer = time.AfterFunc(c.debounce, func() {
		c.runTrailingReload(trailingCtx, generation, loadConfig)
	})
	c.log.Debug().Msg("coalescing config reload trigger")
}

func (c *reloadCoordinator) runTrailingReload(ctx context.Context, generation uint64, loadConfig bool) {
	if err := c.mu.lockContext(ctx); err != nil {
		return
	}
	defer c.mu.Unlock()

	if c.stopped.Load() || generation != c.trailingGeneration {
		return
	}
	c.trailingTimer = nil
	if err := c.reloadLocked(ctx, loadConfig); err != nil {
		c.log.Error().Err(err).Msg("failed trailing config reload")
	}
}

// Stop cancels reload work without waiting for the reload serialization lock
// or for background certificate reconciliation; Shutdown also joins the latter.
func (c *reloadCoordinator) Stop() {
	c.stopped.Store(true)
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.lifecycleCancel != nil {
		c.lifecycleCancel()
	}
}

// Shutdown stops the coordinator and joins the background certificate
// reconciliation. It returns ctx.Err() if that run does not unwind in time:
// parts of an ACME order do not observe cancellation.
func (c *reloadCoordinator) Shutdown(ctx context.Context) error {
	c.Stop()
	c.lifecycleMu.Lock()
	done := c.reconcileDone
	c.lifecycleMu.Unlock()
	if done == nil {
		return nil
	}
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// requestReconcile reconciles public TLS certificates in the background on the
// coordinator's lifecycle, so a reload never waits for certificate orders.
// Requests made during a run are merged into one following run, which reads
// the latest config.
func (c *reloadCoordinator) requestReconcile(ctx context.Context) {
	if c.publicTLS == nil {
		return
	}
	runCtx := c.reloadContext(ctx)

	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.stopped.Load() {
		return
	}
	c.reconcilePending = true
	if c.reconcileDone != nil {
		return
	}
	c.reconcileDone = make(chan struct{})
	go c.runReconciles(runCtx, c.reconcileDone)
}

func (c *reloadCoordinator) runReconciles(ctx context.Context, done chan struct{}) {
	defer close(done)
	for c.takeReconcile() {
		// A transient ACME issue only warns; an error caused by shutdown is
		// not worth one.
		if err := c.publicTLS.Reconcile(ctx); err != nil && ctx.Err() == nil {
			c.log.Warn().Err(err).Msg("failed to reconcile public TLS certificates after reload, continuing")
		}
	}
}

// takeReconcile claims the pending request, or retires the goroutine.
func (c *reloadCoordinator) takeReconcile() bool {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.stopped.Load() || !c.reconcilePending {
		c.reconcileDone = nil
		return false
	}
	c.reconcilePending = false
	return true
}

func (c *reloadCoordinator) reloadContext(ctx context.Context) context.Context {
	c.lifecycleMu.Lock()
	defer c.lifecycleMu.Unlock()
	if c.lifecycleCancel == nil {
		c.lifecycleCtx, c.lifecycleCancel = context.WithCancel(context.WithoutCancel(ctx))
	}
	if c.stopped.Load() {
		c.lifecycleCancel()
	}
	return c.lifecycleCtx
}

func (c *reloadCoordinator) reloadLocked(ctx context.Context, loadConfig bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.reloadContext(ctx), cancel)
	defer stop()
	if c.stopped.Load() {
		return context.Canceled
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	now := time.Now()
	if loadConfig {
		if err := c.configSvc.Reload(ctx); err != nil {
			c.log.Error().Err(err).Msg("failed to reload config")
			return fmt.Errorf("failed to reload config: %w", err)
		}
	}

	if err := c.applyLoadedConfig(ctx, now); err != nil {
		return err
	}

	return nil
}

func (c *reloadCoordinator) applyLoadedConfig(ctx context.Context, now time.Time) error {
	if err := c.checkReload(ctx); err != nil {
		return err
	}
	reloadCfg, err := c.loadedConfig()
	if err != nil {
		return err
	}
	c.checkReloadedHandover(reloadCfg)
	reloadCfg.Handover = c.handover

	reloadedProxy, err := buildProxyConfig(reloadCfg, c.log)
	if err != nil {
		c.log.Error().Err(err).Msg("failed to parse proxy config on reload")
		return fmt.Errorf("failed to parse proxy config on reload: %w", err)
	}

	if c.applyRuntime != nil {
		if err := c.applyRuntime(ctx, reloadCfg); err != nil {
			c.log.Error().Err(err).Msg("failed to apply runtime config on reload")
			return fmt.Errorf("failed to apply runtime config on reload: %w", err)
		}
	}
	// The runtime already uses the new config: a caller whose deadline expired
	// meanwhile must not leave the proxy at the previous version.
	if c.stopped.Load() {
		return context.Canceled
	}
	c.reportRestartRequired(reloadCfg)
	c.proxySvc.UpdateConfig(reloadedProxy.proxyConfig)
	if c.registryLimits != nil {
		c.registryLimits.UpdateBlobLimits(reloadedProxy.maxBlobChunkSize, reloadedProxy.maxBlobSize)
	}

	// The event clears the proxy's external route cache, so it must not wait
	// for certificate work. Removed hosts already lost their certificate
	// authorization when the runtime config was applied.
	publishErr := c.publishConfigReload()
	// Certificates are reconciled even if event delivery failed.
	c.requestReconcile(ctx)
	if publishErr != nil {
		return publishErr
	}

	c.lastRun = now

	c.log.Debug().Msg("config hot reload complete")
	return nil
}

func (c *reloadCoordinator) publishConfigReload() error {
	if c.eventBus == nil {
		return nil
	}
	if err := c.eventBus.Publish(domain.EventConfigReload, nil); err != nil {
		c.log.Error().Err(err).Msg("failed to publish config reload event")
		return fmt.Errorf("failed to publish config reload event: %w", err)
	}
	return nil
}

// reloadRuntime applies a validated config to the running daemon. It
// prepares every derived value before the first side effect, so a config
// that cannot be converted leaves the whole runtime at the previous
// version. Side effects then run in one fixed order: traffic graph (the
// only fallible step), app and image policies, management hosts, container
// config, HTTP entrypoints. Once the graph is accepted the rest always runs,
// so the graph and the policies never stay at different versions.
type reloadRuntime struct {
	v   *viper.Viper
	svc *services
	log zerowrap.Logger
}

// reloadPlan holds the values derived from one config before any apply.
type reloadPlan struct {
	setImage       SetImageSnapshot
	imagePolicy    domain.ImageSourcePolicy
	containerCfg   container.Config
	tlsConfig      *tls.Config
	bindPolicies   map[string]domain.AppBindPolicy
	devicePolicies map[string]domain.AppDevicePolicy
	capPolicies    map[string]domain.AppCapabilityPolicy
}

// Apply is the reloadCoordinator's runtime step.
func (r *reloadRuntime) Apply(ctx context.Context, cfg Config) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	plan, err := r.prepare(ctx, cfg)
	if err != nil {
		return fmt.Errorf("prepare reload: %w", err)
	}
	if r.svc.containerSvc != nil {
		if err := r.svc.appTrafficPublisher.RebuildWithConfig(ctx, cfg); err != nil {
			return fmt.Errorf("apply serving config: %w", err)
		}
	}
	r.svc.publishInstallation(cfg)
	r.applyAppPolicies(plan)
	r.svc.publishSetImage(plan.setImage, plan.imagePolicy, cfg)
	if r.svc.containerSvc != nil {
		r.applyServing(ctx, cfg, plan)
	}
	return nil
}

func (r *reloadRuntime) prepare(ctx context.Context, cfg Config) (reloadPlan, error) {
	var plan reloadPlan
	var err error
	if plan.setImage, err = buildSetImageSnapshot(cfg); err != nil {
		return plan, err
	}
	if plan.imagePolicy, err = buildImagePolicy(cfg); err != nil {
		return plan, err
	}
	if r.svc.containerSvc != nil {
		if plan.containerCfg, err = buildContainerServiceConfig(ctx, r.v, cfg, r.svc, r.log); err != nil {
			return plan, err
		}
		// The TLS config selects certificates at handshake time, so it is
		// safe to build before management hosts change; building it here
		// surfaces keypair load errors before any side effect.
		if hasTLSCapableEntrypoint(cfg) && r.svc.httpsProxyHandler != nil {
			if plan.tlsConfig, err = proxyTLSConfig(cfg, r.svc.pkiSvc, r.svc.publicTLSSvc, r.log); err != nil {
				return plan, err
			}
		}
	}
	if r.svc.appSvcImpl != nil {
		if plan.bindPolicies, err = buildAppMountPolicies(cfg); err != nil {
			return plan, err
		}
		if plan.devicePolicies, err = buildAppDevicePolicies(cfg); err != nil {
			return plan, err
		}
		if plan.capPolicies, err = buildAppCapabilityPolicies(cfg); err != nil {
			return plan, err
		}
	}
	return plan, nil
}

// applyServing updates what serves traffic beside the graph. It runs after the
// graph was accepted and cannot fail.
func (r *reloadRuntime) applyServing(ctx context.Context, cfg Config, plan reloadPlan) {
	svc := r.svc
	hosts := managementHosts(cfg)
	if svc.pkiSvc != nil {
		svc.pkiSvc.SetAdditionalDomains(hosts)
	}
	if svc.publicTLSSvc != nil {
		svc.publicTLSSvc.SetAdditionalHosts(ctx, hosts)
	}
	svc.containerSvc.UpdateConfig(plan.containerCfg)
	svc.tlsHTTPEntryPoints = registerTLSMuxHTTPServers(svc.trafficManager, cfg, svc.httpsProxyHandler, plan.tlsConfig, svc.tlsHTTPEntryPoints)
	svc.smartHTTPEntryPoints = registerSmartTCPHTTPServers(svc.trafficManager, cfg, svc.httpProxyHandler, svc.httpsProxyHandler, plan.tlsConfig, svc.smartHTTPEntryPoints)
}

// applyAppPolicies publishes the reloaded bind, device, and capability policies to both
// app services that enforce them.
func (r *reloadRuntime) applyAppPolicies(plan reloadPlan) {
	if r.svc.appSvcImpl == nil {
		return
	}
	r.svc.appSvcImpl.SetBindPolicies(plan.bindPolicies)
	r.svc.appSvcImpl.SetDevicePolicies(plan.devicePolicies)
	r.svc.appSvcImpl.SetCapabilityPolicies(plan.capPolicies)
	if r.svc.appDeploySvc != nil {
		r.svc.appDeploySvc.SetBindPolicies(plan.bindPolicies)
		r.svc.appDeploySvc.SetDevicePolicies(plan.devicePolicies)
		r.svc.appDeploySvc.SetCapabilityPolicies(plan.capPolicies)
	}
}

// setupConfigHotReload sets up config hot reload.
func setupConfigHotReload(ctx context.Context, configSvc configWatcher, coordinator loadedConfigApplier) error {
	if err := configSvc.Watch(ctx, func() {
		if ctx.Err() == nil {
			_ = coordinator.ApplyLoadedConfig(ctx)
		}
	}); err != nil {
		return fmt.Errorf("failed to watch config: %w", err)
	}

	return nil
}

func (c *reloadCoordinator) checkReload(ctx context.Context) error {
	if c.stopped.Load() {
		return context.Canceled
	}
	return ctx.Err()
}

func (c *reloadCoordinator) loadedConfig() (Config, error) {
	var reloadCfg Config
	if err := decodeConfig(c.v, &reloadCfg); err != nil {
		c.log.Error().Err(err).Msg("failed to unmarshal config on reload")
		return Config{}, fmt.Errorf("failed to unmarshal config on reload: %w", err)
	}
	if err := validateHTTPTimeouts(reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateEntrypointMigration(c.v, reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateRetiredAppConfig(c.v); err != nil {
		return Config{}, err
	}
	if err := validateSetImageConfig(c.v, reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateAppPolicies(c.v, reloadCfg); err != nil {
		return Config{}, err
	}

	return reloadCfg, nil
}

// reloadMutex preserves serialization while allowing queued signal/watcher work
// to leave on cancellation instead of waiting behind a slow reload.
type reloadMutex struct {
	once  sync.Once
	token chan struct{}
}

func (m *reloadMutex) init()   { m.once.Do(func() { m.token = make(chan struct{}, 1) }) }
func (m *reloadMutex) Lock()   { m.init(); m.token <- struct{}{} }
func (m *reloadMutex) Unlock() { <-m.token }
func (m *reloadMutex) lockContext(ctx context.Context) error {
	m.init()
	select {
	case m.token <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (c *reloadCoordinator) requestReload(ctx context.Context, loadConfig bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.reloadContext(ctx), cancel)
	defer stop()
	if err := c.mu.lockContext(ctx); err != nil {
		return err
	}
	defer c.mu.Unlock()
	if err := c.checkReload(ctx); err != nil {
		return err
	}
	return c.reloadDebouncedLocked(ctx, loadConfig)
}
