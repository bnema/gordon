package publictls

import (
	"context"
	"crypto/tls"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"time"

	"bnema.dev/zerowrap"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
)

// RouteSource provides ACTIVE-derived hosts from which certificate
// targets are derived, plus installation external routes.
type RouteSource interface {
	out.AppHostSource
	GetExternalRoutes() map[string]string
}

// ServiceDeps contains the dependencies for the Service.
type ServiceDeps struct {
	Config          Config
	Routes          RouteSource
	Issuer          out.PublicCertificateIssuer
	Store           out.CertificateStore
	ZoneResolver    out.CloudflareZoneResolver
	Challenges      *HTTP01Challenges
	Effective       EffectiveChallenge
	AdditionalHosts []string
	Log             zerowrap.Logger
}

const defaultObtainBatchSize = 1

// Service manages public TLS certificates via ACME.
type Service struct {
	mu sync.RWMutex
	// reconcileSlot serializes Load and Reconcile. It is a one-slot channel
	// so that waiting callers can give up when their context ends.
	reconcileSlot   chan struct{}
	cfg             Config
	deps            ServiceDeps
	log             zerowrap.Logger
	certs           map[string]*out.StoredCertificate // indexed by cert ID
	lastErr         map[string]string                 // indexed by cert ID
	routeErr        map[string]string                 // indexed by host
	obtainCursor    int                               // next missing target index for batched obtains
	additionalHosts []string                          // non-route hosts requiring certificate coverage

	// requiredHosts is the set of hosts that must be covered by ACME certs.
	requiredHosts map[string]struct{}

	// cancel cancels the renewal loop context.
	cancel context.CancelFunc
	// done is closed when the renewal loop exits.
	done chan struct{}
}

// NewService creates a new public TLS Service.
func NewService(cfg Config, deps ServiceDeps) *Service {
	deps.AdditionalHosts = append([]string(nil), deps.AdditionalHosts...)
	if deps.Challenges == nil {
		deps.Challenges = NewHTTP01Challenges()
	}
	if reflect.ValueOf(deps.Log).IsZero() {
		deps.Log = zerowrap.Default()
	}
	return &Service{
		reconcileSlot:   make(chan struct{}, 1),
		cfg:             cfg,
		deps:            deps,
		log:             deps.Log,
		certs:           make(map[string]*out.StoredCertificate),
		lastErr:         make(map[string]string),
		routeErr:        make(map[string]string),
		additionalHosts: deps.AdditionalHosts,
		requiredHosts:   make(map[string]struct{}),
	}
}

// Load loads all stored certificates from the store into the internal cache.
// If the store is nil, this is a no-op.
func (s *Service) Load(ctx context.Context) error {
	if s.deps.Store == nil {
		return nil
	}

	if err := s.lockReconcile(ctx); err != nil {
		return err
	}
	defer s.unlockReconcile()

	stored, err := s.deps.Store.LoadAll(ctx)
	if err != nil {
		return fmt.Errorf("load stored certificates: %w", err)
	}
	state, err := s.deps.Store.LoadState(ctx)
	if err != nil {
		s.log.Warn().Err(err).Msg("failed to load certificate store state; using in-memory ACME obtain cursor")
		state = out.CertificateStoreState{}
	}
	if state.ObtainCursor < 0 {
		state.ObtainCursor = 0
	}

	appHosts, external := s.currentRoutes()

	s.mu.Lock()
	defer s.mu.Unlock()
	required := canonicalHostSet(routeHosts(appHosts, external, s.additionalHosts))

	s.certs = make(map[string]*out.StoredCertificate, len(stored))
	s.lastErr = make(map[string]string)
	s.requiredHosts = make(map[string]struct{})
	s.obtainCursor = state.ObtainCursor

	for i := range stored {
		cert := &stored[i]
		if parseErr := populateStoredCertificate(cert); parseErr != nil {
			s.lastErr[cert.ID] = parseErr.Error()
			continue
		}
		s.certs[cert.ID] = cert
		if cert.LastError != "" {
			s.lastErr[cert.ID] = cert.LastError
		}
	}

	s.requiredHosts = required

	return nil
}

// lockReconcile waits for the reconcile slot until ctx ends.
func (s *Service) lockReconcile(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	select {
	case s.reconcileSlot <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) unlockReconcile() { <-s.reconcileSlot }

// SetAdditionalHosts atomically replaces non-route hosts that require public
// certificate coverage and immediately revokes hosts that are no longer required.
//
// It does not wait for a running Reconcile, whose certificate orders can take
// minutes: a config reload must not depend on them.
func (s *Service) SetAdditionalHosts(_ context.Context, hosts []string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	appHosts, external := s.currentRoutes()
	s.additionalHosts = append([]string(nil), hosts...)
	s.requiredHosts = canonicalHostSet(routeHosts(appHosts, external, s.additionalHosts))
	clearRouteErrorsLocked(s.routeErr, s.requiredHosts)
}

// AddRouteHosts adds the currently served hosts to those covered, so a host
// published since the last reconciliation is served its stored certificate at
// once. It removes none: a withdrawn host, as during a crash, keeps its
// certificate until Reconcile, SetAdditionalHosts or Load recompute the set.
// It orders nothing and does not wait for a running Reconcile.
func (s *Service) AddRouteHosts() {
	s.mu.Lock()
	defer s.mu.Unlock()
	appHosts, external := s.currentRoutes()
	maps.Copy(s.requiredHosts, canonicalHostSet(routeHosts(appHosts, external, s.additionalHosts)))
}

func (s *Service) currentRoutes() ([]out.AppHost, map[string]string) {
	if s.deps.Routes == nil {
		return nil, nil
	}
	return s.deps.Routes.AppHosts(), s.deps.Routes.GetExternalRoutes()
}

// Reconcile ensures all desired certificates are obtained and cached.
// If ACME is disabled, it is a no-op.
func (s *Service) Reconcile(ctx context.Context) error {
	ctx = zerowrap.CtxWithFields(ctx, map[string]any{
		zerowrap.FieldLayer:   "usecase",
		zerowrap.FieldUseCase: "Reconcile",
	})
	log := zerowrap.FromCtx(ctx)

	if !s.cfg.Enabled {
		log.Debug().Msg("acme disabled, skipping reconcile")
		return nil
	}

	if err := s.lockReconcile(ctx); err != nil {
		return err
	}
	defer s.unlockReconcile()

	log.Debug().Msg("starting certificate reconciliation")

	if err := s.checkReconcileDeps(log); err != nil {
		return err
	}

	// Determine effective challenge mode.
	effective := s.deps.Effective
	if effective.Mode == "" {
		resolved, err := ResolveEffectiveChallenge(ctx, s.cfg, nil)
		if err != nil {
			return fmt.Errorf("resolve effective challenge: %w", err)
		}
		effective = resolved
	}

	// Get route hosts early to build required hosts set before target derivation.
	// This ensures GetCertificate returns ErrTLSRouteNotCovered even if
	// DeriveCertificateTargets fails (e.g. broken DNS-01 zone resolver).
	// Set requiredHosts before DeriveCertificateTargets so GetCertificate
	// returns ErrTLSRouteNotCovered if target derivation/issuer fails. The
	// routes and additional hosts are read in the same critical section, so
	// hosts set later by a reload are never overwritten with older ones.
	s.mu.Lock()
	appHosts, external := s.currentRoutes()
	additionalHosts := s.additionalHosts
	required := canonicalHostSet(routeHosts(appHosts, external, additionalHosts))
	// A copy: AddRouteHosts grows the live set while this run reads its own.
	s.requiredHosts = maps.Clone(required)
	clearRouteErrorsLocked(s.routeErr, required)
	s.mu.Unlock()

	// Derive desired targets.
	targets, hostErrs, err := DeriveCertificateTargets(ctx, effective.Mode,
		appHosts, external,
		additionalHosts,
		s.deps.ZoneResolver,
	)
	if err != nil {
		s.mu.Lock()
		setRouteErrorsLocked(s.routeErr, required, fmt.Sprintf("derive certificate targets: %v", err))
		s.mu.Unlock()
		return fmt.Errorf("derive certificate targets: %w", err)
	}

	for host, hostErr := range hostErrs {
		log.Warn().Err(hostErr).Str("host", host).Msg("no certificate target for host; other hosts are unaffected")
	}

	// Keep authorization limited to exact configured hosts. Wildcard names on
	// certificates provide coverage but must not authorize unknown sibling SNI.

	// Under mu: record skipped hosts and compute missing targets.
	s.mu.Lock()
	for host, hostErr := range hostErrs {
		s.routeErr[host] = fmt.Sprintf("derive certificate targets: %v", hostErr)
	}

	batchSize := s.cfg.ObtainBatchSize
	if batchSize <= 0 {
		batchSize = defaultObtainBatchSize
	}

	previousCursor := s.obtainCursor
	missing, pendingCount, nextCursor, cursorChanged := s.selectMissingTargetsLocked(targets, batchSize)
	s.mu.Unlock()

	if cursorChanged {
		if err := s.persistObtainCursor(ctx, nextCursor); err != nil {
			log.Warn().Err(err).Int("obtain_cursor", nextCursor).Msg("failed to persist ACME obtain cursor; continuing with in-memory cursor")
		}
		s.mu.Lock()
		if s.obtainCursor == previousCursor {
			s.obtainCursor = nextCursor
		}
		s.mu.Unlock()
	}

	// Process missing targets without holding s.mu or the store lock so
	// GetCertificate/Status are not blocked during network I/O (Obtain).
	if remaining := pendingCount - len(missing); remaining > 0 {
		log.Info().
			Int("obtain_batch_size", len(missing)).
			Int("remaining_count", remaining).
			Msg("ACME obtain batch limit reached; remaining certificates will be reconciled later")
	}
	s.reconcileMissingTargets(ctx, missing, required)

	log.Debug().Int("missing_count", len(missing)).Int("pending_count", pendingCount).Msg("reconciled missing targets")
	return nil
}

func (s *Service) checkReconcileDeps(log zerowrap.Logger) error {
	if s.deps.Store == nil {
		log.Warn().Msg("certificate store is nil, cannot reconcile")
		return fmt.Errorf("%w: certificate store is nil", domain.ErrCertificateStoreRequired)
	}
	if s.deps.Issuer == nil {
		log.Warn().Msg("certificate issuer is nil, cannot reconcile")
		return fmt.Errorf("%w: certificate issuer is nil", domain.ErrCertificateIssuerRequired)
	}
	if s.deps.Routes == nil {
		log.Warn().Msg("route source is nil, cannot reconcile")
		return fmt.Errorf("%w: route source is nil", domain.ErrRouteSourceRequired)
	}
	return nil
}

// selectMissingTargetsLocked returns up to batchSize missing certificate targets.
// It rotates the starting point across reconcile runs so one repeatedly failing
// target cannot indefinitely block later targets when batching is enabled.
// Must be called with s.mu held.
func (s *Service) selectMissingTargetsLocked(targets []CertificateTarget, batchSize int) ([]CertificateTarget, int, int, bool) {
	if batchSize <= 0 {
		batchSize = defaultObtainBatchSize
	}
	previousCursor := s.obtainCursor

	allMissing := make([]CertificateTarget, 0, len(targets))
	for _, target := range targets {
		if !s.certificateExistsLocked(target) {
			allMissing = append(allMissing, target)
		}
	}

	pendingCount := len(allMissing)
	if pendingCount == 0 {
		nextCursor := 0
		return nil, 0, nextCursor, nextCursor != previousCursor
	}
	if batchSize >= pendingCount {
		nextCursor := 0
		return allMissing, pendingCount, nextCursor, nextCursor != previousCursor
	}

	start := s.obtainCursor % pendingCount
	missing := make([]CertificateTarget, 0, batchSize)
	for i := range batchSize {
		missing = append(missing, allMissing[(start+i)%pendingCount])
	}
	nextCursor := (start + batchSize) % pendingCount
	return missing, pendingCount, nextCursor, nextCursor != previousCursor
}

func (s *Service) persistObtainCursor(ctx context.Context, obtainCursor int) error {
	unlock, err := s.deps.Store.Lock(ctx)
	if err != nil {
		return fmt.Errorf("acquire store lock: %w", err)
	}
	saveErr := s.deps.Store.SaveState(ctx, out.CertificateStoreState{ObtainCursor: obtainCursor})
	if unlockErr := unlock(); unlockErr != nil {
		log := zerowrap.FromCtx(ctx)
		log.Warn().Err(unlockErr).Msg("failed to release store lock")
	}
	if saveErr != nil {
		return fmt.Errorf("save certificate store state: %w", saveErr)
	}
	return nil
}

func populateStoredCertificate(cert *out.StoredCertificate) error {
	if cert == nil {
		return fmt.Errorf("stored certificate is nil")
	}
	if len(cert.Certificate.Certificate) == 0 && len(cert.FullchainPEM) > 0 && len(cert.PrivateKeyPEM) > 0 {
		parsed, err := tls.X509KeyPair(cert.FullchainPEM, cert.PrivateKeyPEM)
		if err != nil {
			return fmt.Errorf("parse stored certificate: %w", err)
		}
		cert.Certificate = parsed
	}
	if len(cert.Certificate.Certificate) == 0 {
		return fmt.Errorf("stored certificate is empty")
	}
	return nil
}

func canonicalHostSet(hosts []string) map[string]struct{} {
	required := make(map[string]struct{}, len(hosts))
	for _, host := range hosts {
		host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
		if host != "" {
			required[host] = struct{}{}
		}
	}
	return required
}

func clearRouteErrorsLocked(routeErr map[string]string, hosts map[string]struct{}) {
	for host := range hosts {
		delete(routeErr, host)
	}
}

func setRouteErrorsLocked(routeErr map[string]string, hosts map[string]struct{}, message string) {
	for host := range hosts {
		routeErr[host] = message
	}
}

func setTargetRouteErrorLocked(routeErr map[string]string, required map[string]struct{}, target CertificateTarget, message string) {
	for host := range required {
		if hostMatchesCert(target.Names, host) {
			routeErr[host] = message
		}
	}
}

func clearTargetRouteErrorLocked(routeErr map[string]string, required map[string]struct{}, target CertificateTarget) {
	for host := range required {
		if hostMatchesCert(target.Names, host) {
			delete(routeErr, host)
		}
	}
}

// reconcileMissingTargets obtains and saves certificates for each missing
// target. Called without s.mu held so network I/O does not block readers.
func (s *Service) reconcileMissingTargets(ctx context.Context, missing []CertificateTarget, required map[string]struct{}) {
	log := zerowrap.FromCtx(ctx)
	for _, target := range missing {
		order := out.CertificateOrder{
			ID:        target.ID,
			Names:     target.Names,
			Challenge: target.Challenge,
		}

		stored, err := s.deps.Issuer.Obtain(ctx, order)
		if err != nil {
			errorMessage := fmt.Sprintf("obtain certificate: %v", err)
			s.mu.Lock()
			s.lastErr[target.ID] = errorMessage
			setTargetRouteErrorLocked(s.routeErr, required, target, errorMessage)
			s.mu.Unlock()
			continue
		}
		if stored == nil {
			errorMessage := "obtain certificate returned nil"
			s.mu.Lock()
			s.lastErr[target.ID] = errorMessage
			setTargetRouteErrorLocked(s.routeErr, required, target, errorMessage)
			s.mu.Unlock()
			continue
		}
		if err := populateStoredCertificate(stored); err != nil {
			errorMessage := err.Error()
			s.mu.Lock()
			s.lastErr[target.ID] = errorMessage
			setTargetRouteErrorLocked(s.routeErr, required, target, errorMessage)
			s.mu.Unlock()
			continue
		}

		unlock, err := s.deps.Store.Lock(ctx)
		if err != nil {
			errorMessage := fmt.Sprintf("acquire store lock: %v", err)
			s.mu.Lock()
			s.lastErr[target.ID] = errorMessage
			setTargetRouteErrorLocked(s.routeErr, required, target, errorMessage)
			s.mu.Unlock()
			continue
		}
		saveErr := s.deps.Store.Save(ctx, *stored)
		if unlockErr := unlock(); unlockErr != nil {
			log.Warn().Err(unlockErr).Msg("failed to release store lock")
		}
		if saveErr != nil {
			errorMessage := fmt.Sprintf("save certificate: %v", saveErr)
			s.mu.Lock()
			s.lastErr[target.ID] = errorMessage
			setTargetRouteErrorLocked(s.routeErr, required, target, errorMessage)
			s.mu.Unlock()
			continue
		}

		s.mu.Lock()
		s.certs[stored.ID] = stored
		delete(s.lastErr, stored.ID)
		clearTargetRouteErrorLocked(s.routeErr, required, target)
		s.mu.Unlock()
	}
}

// certificateExistsLocked checks if a valid non-expired cached certificate
// covers the target. Must be called with s.mu held.
func (s *Service) certificateExistsLocked(target CertificateTarget) bool {
	now := time.Now()
	for _, cert := range s.certs {
		if cert.NotAfter.IsZero() || now.After(cert.NotAfter) {
			continue // expired or no expiry
		}
		if exactNamesCoverAll(cert.Names, target.Names) {
			return true
		}
	}
	return false
}

// exactNamesCoverAll reports whether names contains every required name exactly, case-insensitively.
func exactNamesCoverAll(names, required []string) bool {
	covered := make(map[string]bool)
	for _, n := range names {
		covered[strings.ToLower(strings.TrimSuffix(n, "."))] = true
	}
	for _, r := range required {
		r = strings.ToLower(strings.TrimSuffix(r, "."))
		if !covered[r] {
			return false
		}
	}
	return true
}

// hostMatchesCert checks if any name in the given list matches host,
// including wildcard matching.
func hostMatchesCert(names []string, host string) bool {
	return domain.CertificateNamesCoverHost(names, host)
}

// GetCertificateForHost returns a TLS certificate for the given SNI host.
//
// If the SNI host does not require ACME coverage, returns nil, nil.
// If ACME is required but no cert covers the host, returns
// ErrTLSRouteNotCovered.
// If a valid cert is found, returns a pointer to it.
func (s *Service) GetCertificateForHost(host string) (*tls.Certificate, error) {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return nil, nil
	}

	s.mu.RLock()
	defer s.mu.RUnlock()

	// Check if this host requires ACME coverage.
	if !s.isRequiredHostLocked(host) {
		return nil, nil
	}

	// Look for a valid non-expired cached certificate covering this host.
	now := time.Now()
	for _, cert := range s.certs {
		if cert.NotAfter.IsZero() || now.After(cert.NotAfter) {
			continue
		}
		if hostMatchesCert(cert.Names, host) {
			return &cert.Certificate, nil
		}
	}

	return nil, fmt.Errorf("%w: %s", domain.ErrTLSRouteNotCovered, host)
}

// isRequiredHostLocked checks whether host is explicitly configured to require
// public TLS. Wildcard certificate names are coverage, not authorization.
// Must be called with s.mu held.
func (s *Service) isRequiredHostLocked(host string) bool {
	_, ok := s.requiredHosts[host]
	return ok
}

// GetHTTP01Challenge delegates to the HTTP-01 challenge store.
func (s *Service) GetHTTP01Challenge(ctx context.Context, token string) (string, bool) {
	return s.deps.Challenges.Get(ctx, token)
}

// getStoredCertificate returns a copy of the stored certificate for the given
// ID, or nil if not found.
func (s *Service) getStoredCertificate(id string) *out.StoredCertificate {
	s.mu.RLock()
	defer s.mu.RUnlock()
	cert := s.certs[id]
	if cert == nil {
		return nil
	}
	cpy := *cert
	return &cpy
}

// Stop gracefully stops the service. If a renewal loop is running, it is
// cancelled and Stop waits for it to finish (subject to ctx deadline).
func (s *Service) Stop(ctx context.Context) error {
	s.mu.Lock()
	cancel := s.cancel
	done := s.done
	s.cancel = nil
	s.done = nil
	s.mu.Unlock()

	if cancel != nil {
		cancel()
	}
	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}
