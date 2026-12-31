package app

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"bnema.dev/zerowrap"
	"github.com/spf13/viper"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
	configusecase "github.com/bnema/gordon/internal/usecase/config"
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

// configPublisher decodes the values of the config service and publishes them.
type configPublisher interface {
	Decode(ctx context.Context, v *viper.Viper) (configusecase.Config, error)
	Publish(configusecase.Config)
}

// configReader reads the config file into a new instance, so that a refused
// file changes no instance anything else reads.
type configReader func() (*viper.Viper, error)

// configFileReader reads the file v was loaded from, configured like v. The
// data directory stays the one of v: it is never moved under a running daemon.
func configFileReader(v *viper.Viper) configReader {
	path, dataDir := v.ConfigFileUsed(), v.GetString("server.data_dir")
	return func() (*viper.Viper, error) {
		next := viper.New()
		if err := loadConfig(next, path); err != nil {
			return nil, redactParseError(err)
		}
		if next.ConfigFileUsed() == "" {
			return nil, errors.New("no config file found")
		}
		next.Set("server.data_dir", dataDir)
		return next, nil
	}
}

// redactParseError replaces a parse error, whose text quotes the file and so
// possibly a secret, by the position of the fault.
func redactParseError(err error) error {
	var parse viper.ConfigParseError
	if !errors.As(err, &parse) {
		return err
	}
	var at interface{ Position() (int, int) }
	if errors.As(err, &at) {
		line, column := at.Position()
		return fmt.Errorf("failed to read config file: syntax error at line %d, column %d", line, column)
	}
	return errors.New("failed to read config file: syntax error")
}

// reloadCandidate holds the values of a config being applied that the config
// service does not publish yet.
type reloadCandidate struct {
	externalRoutes map[string]string
	publish        func()
}

// externalRoutes returns the external routes cfg is applied with: its own while
// it is reloaded, else the published ones.
func (cfg Config) externalRoutes(published func() map[string]string) map[string]string {
	if cfg.candidate != nil {
		return cfg.candidate.externalRoutes
	}
	return published()
}

// publishCandidate publishes the values of a reloaded config.
func (cfg Config) publishCandidate() {
	if cfg.candidate != nil {
		cfg.candidate.publish()
	}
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
	mu reloadMutex
	// waiting collects the callers of TriggerAndWait that the next reload
	// answers. Guarded by mu.
	waiting *reloadOutcome
	// held refuses reloads during the startup; heldPending records that one
	// was asked for. Both are guarded by mu.
	held, heldPending  bool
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

	configSvc configPublisher
	read      configReader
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

func newReloadCoordinator(read configReader, configSvc configPublisher, proxySvc proxyConfigUpdater, registryLimits interface {
	UpdateBlobLimits(maxBlobChunkSize, maxBlobSize int64)
}, eventBus out.EventPublisher, publicTLS publicTLSReconciler, applyRuntime func(context.Context, Config) error, log zerowrap.Logger) *reloadCoordinator {
	return &reloadCoordinator{
		debounce:       500 * time.Millisecond,
		configSvc:      configSvc,
		read:           read,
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

// errReloadHeld is returned for a reload asked for during the startup. It runs
// once the servers are ready.
var errReloadHeld = errors.New("config reload deferred until startup completes")

// hold makes the coordinator run no reload until release.
func (c *reloadCoordinator) hold() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.held = true
}

// release lets reloads run again and reports whether one was asked for
// meanwhile, which the caller then requests.
func (c *reloadCoordinator) release() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	pending := c.heldPending
	c.held, c.heldPending = false, false
	return pending
}

// reloadOutcome is the result of one reload, set before done is closed.
type reloadOutcome struct {
	done            chan struct{}
	restartRequired []string
	err             error
}

// Trigger requests a config reload from disk. It does not wait for a reload
// coalesced into a later one.
func (c *reloadCoordinator) Trigger(ctx context.Context) error {
	_, err := c.requestReload(ctx, false)
	return err
}

// TriggerAndWait requests a config reload from disk, waits until ctx ends for
// the reload that covers the request, and returns its result and the settings
// that then need a restart.
func (c *reloadCoordinator) TriggerAndWait(ctx context.Context) ([]string, error) {
	outcome, err := c.requestReload(ctx, true)
	if err != nil {
		return nil, err
	}
	select {
	case <-outcome.done:
		return outcome.restartRequired, outcome.err
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting for config reload: %w", ctx.Err())
	case <-c.reloadContext(ctx).Done():
		return nil, context.Canceled
	}
}

// ApplyLoadedConfig requests the reload of a config change seen by the watcher.
// It shares the debounce/coalescing policy with Trigger so a burst of fsnotify
// callbacks applies the final state exactly once.
func (c *reloadCoordinator) ApplyLoadedConfig(ctx context.Context) error {
	return c.Trigger(ctx)
}

// reloadDebouncedLocked is the single owner of the debounce/coalescing policy
// shared by every reload entrypoint. Requests inside the debounce window are
// merged into one trailing reload.
func (c *reloadCoordinator) reloadDebouncedLocked(ctx context.Context) error {
	now := time.Now()
	if !c.lastRun.IsZero() && now.Sub(c.lastRun) < c.debounce {
		c.scheduleTrailingReloadLocked(ctx)
		return nil
	}

	return c.reloadLocked(ctx)
}

func (c *reloadCoordinator) scheduleTrailingReloadLocked(ctx context.Context) {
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
		c.runTrailingReload(trailingCtx, generation)
	})
	c.log.Debug().Msg("coalescing config reload trigger")
}

func (c *reloadCoordinator) runTrailingReload(ctx context.Context, generation uint64) {
	if err := c.mu.lockContext(ctx); err != nil {
		return
	}
	defer c.mu.Unlock()

	if c.stopped.Load() || generation != c.trailingGeneration {
		return
	}
	c.trailingTimer = nil
	// reloadLocked logs a refusal and hands the error to any waiting caller.
	_ = c.reloadLocked(ctx)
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

func (c *reloadCoordinator) reloadLocked(ctx context.Context) (err error) {
	// Every waiting request was made before this reload reads the file.
	if outcome := c.waiting; outcome != nil {
		c.waiting = nil
		defer func() {
			outcome.restartRequired, outcome.err = c.RestartRequired(), err
			close(outcome.done)
		}()
	}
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
	v, err := c.read()
	if err != nil {
		c.logRefused(err)
		return fmt.Errorf("failed to reload config: %w", err)
	}

	return c.applyConfig(ctx, v, now)
}

// acceptConfig validates the candidate read in v and applies it to the runtime.
// An error means the running config is unchanged.
func (c *reloadCoordinator) acceptConfig(ctx context.Context, v *viper.Viper) (Config, *proxyConfigResult, error) {
	if err := c.checkReload(ctx); err != nil {
		return Config{}, nil, err
	}
	reloadCfg, err := c.loadedConfig(v)
	if err != nil {
		return Config{}, nil, err
	}
	values, err := c.configSvc.Decode(ctx, v)
	if err != nil {
		return Config{}, nil, fmt.Errorf("failed to load configuration on reload: %w", err)
	}
	reloadCfg.candidate = &reloadCandidate{
		externalRoutes: values.ExternalRoutes,
		publish:        func() { c.configSvc.Publish(values) },
	}
	c.checkReloadedHandover(reloadCfg)
	reloadCfg.Handover = c.handover

	reloadedProxy, err := buildProxyConfig(reloadCfg, c.log)
	if err != nil {
		return Config{}, nil, fmt.Errorf("failed to parse proxy config on reload: %w", err)
	}

	if c.applyRuntime != nil {
		if err := c.applyRuntime(ctx, reloadCfg); err != nil {
			return Config{}, nil, fmt.Errorf("failed to apply runtime config on reload: %w", err)
		}
	}
	return reloadCfg, reloadedProxy, nil
}

// logRefused is the one log of a refused reload, whatever asked for it.
func (c *reloadCoordinator) logRefused(err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	c.log.Error().Err(err).Msg("config reload refused; the running config is unchanged")
}

// applyConfig validates the candidate read in v, applies it, and publishes it.
func (c *reloadCoordinator) applyConfig(ctx context.Context, v *viper.Viper, now time.Time) error {
	reloadCfg, reloadedProxy, err := c.acceptConfig(ctx, v)
	if err != nil {
		c.logRefused(err)
		return err
	}
	// Again when the runtime already did it: publication is idempotent.
	reloadCfg.publishCandidate()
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
// so the graph and the policies never stay at different versions. The config
// service values are published then too.
type reloadRuntime struct {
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
	plan, err := r.prepare(cfg)
	if err != nil {
		return fmt.Errorf("prepare reload: %w", err)
	}
	if r.svc.containerSvc != nil {
		if err := r.svc.appTrafficPublisher.RebuildWithConfig(ctx, cfg); err != nil {
			return fmt.Errorf("apply serving config: %w", err)
		}
	}
	cfg.publishCandidate()
	r.svc.imagePruneKeepLast.Store(int64(cfg.Images.Prune.KeepLast))
	r.svc.publishInstallation(cfg)
	r.applyAppPolicies(plan)
	r.svc.publishSetImage(plan.setImage, plan.imagePolicy, cfg)
	if r.svc.containerSvc != nil {
		r.applyServing(ctx, cfg, plan)
	}
	return nil
}

func (r *reloadRuntime) prepare(cfg Config) (reloadPlan, error) {
	var plan reloadPlan
	var err error
	if plan.setImage, err = buildSetImageSnapshot(cfg); err != nil {
		return plan, err
	}
	if plan.imagePolicy, err = buildImagePolicy(cfg); err != nil {
		return plan, err
	}
	if r.svc.containerSvc != nil {
		plan.containerCfg = buildContainerServiceConfig(cfg)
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

func (c *reloadCoordinator) loadedConfig(v *viper.Viper) (Config, error) {
	var reloadCfg Config
	if err := decodeConfig(v, &reloadCfg); err != nil {
		return Config{}, fmt.Errorf("failed to unmarshal config on reload: %w", err)
	}
	if err := validateHTTPTimeouts(reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateEntrypointMigration(v, reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateRetiredAppConfig(v); err != nil {
		return Config{}, err
	}
	if err := validateSetImageConfig(v, reloadCfg); err != nil {
		return Config{}, err
	}
	if err := validateAppPolicies(v, reloadCfg); err != nil {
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

// requestReload runs or schedules a reload. With wait, it returns the outcome
// of the reload that will cover the request, which then carries its error.
func (c *reloadCoordinator) requestReload(ctx context.Context, wait bool) (*reloadOutcome, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	stop := context.AfterFunc(c.reloadContext(ctx), cancel)
	defer stop()
	if err := c.mu.lockContext(ctx); err != nil {
		return nil, err
	}
	defer c.mu.Unlock()
	if err := c.checkReload(ctx); err != nil {
		return nil, err
	}
	var outcome *reloadOutcome
	if wait {
		if c.waiting == nil {
			c.waiting = &reloadOutcome{done: make(chan struct{})}
		}
		outcome = c.waiting
	}
	if c.held {
		c.heldPending = true
		if wait {
			return outcome, nil
		}
		return nil, errReloadHeld
	}
	err := c.reloadDebouncedLocked(ctx)
	if wait {
		return outcome, nil
	}
	return nil, err
}
