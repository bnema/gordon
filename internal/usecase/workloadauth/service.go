// Package workloadauth verifies workload identity tokens (OIDC JWTs) against
// configured trusted issuers. Network access goes through out.OIDCProvider.
package workloadauth

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"bnema.dev/zerowrap"
	"github.com/golang-jwt/jwt/v5"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
)

const (
	// CacheTTL is how long fetched keys are used before a refresh is required.
	CacheTTL = time.Hour
	// RefreshInterval bounds key fetches per issuer after the first success,
	// including TTL expiry, unknown kids and retries after failure. Before the
	// first success, failures back off from 2 seconds up to this interval.
	RefreshInterval = time.Minute
	// StaleLimit is how long keys stay usable while refreshes keep failing.
	StaleLimit = 24 * time.Hour
	// refreshTimeout bounds one discovery + JWKS fetch (two adapter requests).
	// It stays below the wait allowed by the token endpoint, so a request that
	// waits for a hung fetch can still fall back to stale keys.
	refreshTimeout = 15 * time.Second
	// maxWaiters caps, per issuer, the requests waiting for a key fetch.
	// Requests with an unverified signature and requests signed by a cached
	// key are counted separately, so forged tokens cannot exclude valid ones.
	maxWaiters = 32
)

var allowedAlgs = []string{"RS256", "ES256"}

// issuerState is one issuer's key cache. mu guards the mutable fields and is
// never held during network I/O.
type issuerState struct {
	policy     domain.TrustedIssuer // immutable after creation
	mu         sync.Mutex
	keys       []verificationKey
	fetched    time.Time     // start of the last successful fetch
	attempted  time.Time     // start of the last fetch, successful or not
	refreshing chan struct{} // non-nil while a fetch runs; closed when it ends
	retryDelay time.Duration // initial failures only; capped at RefreshInterval
	unverified int           // waiters whose signature no cached key verified
	verified   int           // waiters signed by a key of the expired cache
}

// Service implements in.WorkloadIdentityService. Each issuer has its own key
// cache; a changed issuer policy starts from an empty cache.
type Service struct {
	provider out.OIDCProvider
	now      func() time.Time
	ctx      context.Context
	mu       sync.RWMutex
	issuers  map[string]*issuerState
}

// NewService builds the verifier. ctx is the service lifetime: key fetches run
// on it (never on a caller's context) and stop when it is cancelled. now must
// be safe for concurrent use.
func NewService(ctx context.Context, provider out.OIDCProvider, now func() time.Time) *Service {
	if now == nil {
		now = time.Now
	}
	return &Service{ctx: ctx, provider: provider, now: now, issuers: make(map[string]*issuerState)}
}

// SetIssuers atomically replaces the trusted issuers and starts background key
// fetches; it never blocks on the network. Policies come from validated
// configuration with defaults applied (an explicit zero clock skew is kept).
func (s *Service) SetIssuers(issuers []domain.TrustedIssuer) {
	next := make(map[string]*issuerState, len(issuers))
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, policy := range issuers {
		if err := checkPolicy(policy); err != nil {
			log := zerowrap.FromCtx(s.ctx)
			log.Warn().Err(err).
				Str(zerowrap.FieldLayer, "usecase").
				Str("issuer", policy.Issuer).
				Msg("trusted issuer ignored")
			continue
		}
		state := s.issuers[policy.Issuer]
		if state == nil || state.policy != policy {
			state = &issuerState{policy: policy}
		}
		next[policy.Issuer] = state
	}
	s.issuers = next
	for _, state := range next {
		state.mu.Lock()
		s.startRefreshLocked(state, false)
		state.mu.Unlock()
	}
}

func checkPolicy(policy domain.TrustedIssuer) error {
	if err := policy.Validate(); err != nil {
		return err
	}
	if policy.MaxTokenLifetime <= 0 {
		return fmt.Errorf("max token lifetime must be positive")
	}
	return nil
}

// Verify returns the token principal. Invalid or untrusted tokens yield
// domain.ErrInvalidToken; domain.ErrIdentityProviderUnavailable means no usable
// keys exist for the issuer (empty cache, keys older than StaleLimit, or ctx
// ended while waiting for a fetch).
func (s *Service) Verify(ctx context.Context, raw string) (domain.WorkloadPrincipal, error) {
	var unverified jwt.RegisteredClaims
	token, _, err := jwt.NewParser().ParseUnverified(raw, &unverified)
	if err != nil || !slices.Contains(allowedAlgs, token.Method.Alg()) {
		return domain.WorkloadPrincipal{}, domain.ErrInvalidToken
	}
	s.mu.RLock()
	state := s.issuers[unverified.Issuer]
	s.mu.RUnlock()
	if state == nil {
		return domain.WorkloadPrincipal{}, domain.ErrInvalidToken
	}
	state.mu.Lock()
	key, wait, err := s.lookupLocked(state, token, true)
	state.mu.Unlock()
	if err != nil {
		return domain.WorkloadPrincipal{}, err
	}
	if key != nil {
		// Checked before any wait: a forged token never waits as verified.
		principal, err := s.verifySigned(raw, state.policy, key)
		if err != nil || wait == nil {
			return principal, err
		}
	}
	if err := s.wait(ctx, state, wait, key != nil); err != nil {
		return domain.WorkloadPrincipal{}, err
	}
	state.mu.Lock()
	key, _, err = s.lookupLocked(state, token, false)
	state.mu.Unlock()
	if err != nil {
		return domain.WorkloadPrincipal{}, err
	}
	return s.verifySigned(raw, state.policy, key)
}

func (s *Service) verifySigned(raw string, p domain.TrustedIssuer, key any) (domain.WorkloadPrincipal, error) {
	var claims jwt.RegisteredClaims
	_, err := jwt.ParseWithClaims(raw, &claims, func(*jwt.Token) (any, error) { return key, nil },
		jwt.WithValidMethods(allowedAlgs), jwt.WithIssuer(p.Issuer), jwt.WithAudience(p.Audience),
		jwt.WithExpirationRequired(), jwt.WithIssuedAt(), jwt.WithLeeway(p.ClockSkew), jwt.WithTimeFunc(s.now))
	if err != nil || claims.Subject == "" || claims.IssuedAt == nil || claims.ExpiresAt == nil {
		return domain.WorkloadPrincipal{}, domain.ErrInvalidToken
	}
	if lifetime := claims.ExpiresAt.Sub(claims.IssuedAt.Time); lifetime <= 0 || lifetime > p.MaxTokenLifetime {
		return domain.WorkloadPrincipal{}, domain.ErrInvalidToken
	}
	return domain.WorkloadPrincipal{Issuer: p.Issuer, Subject: claims.Subject}, nil
}

// wait blocks until the in-flight fetch ends, the caller gives up or the
// service shuts down. It refuses at once when the issuer already has
// maxWaiters requests of the same kind waiting. The fetch never runs on ctx.
func (s *Service) wait(ctx context.Context, state *issuerState, done <-chan struct{}, verified bool) error {
	waiters := &state.unverified
	if verified {
		waiters = &state.verified
	}
	state.mu.Lock()
	if *waiters >= maxWaiters {
		state.mu.Unlock()
		return fmt.Errorf("%w: too many requests waiting for issuer keys", domain.ErrIdentityProviderUnavailable)
	}
	*waiters++
	state.mu.Unlock()
	defer func() {
		state.mu.Lock()
		*waiters--
		state.mu.Unlock()
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", domain.ErrIdentityProviderUnavailable, ctx.Err())
	case <-s.ctx.Done():
	}
	if err := s.ctx.Err(); err != nil {
		return fmt.Errorf("%w: service stopping: %w", domain.ErrIdentityProviderUnavailable, err)
	}
	return nil
}

// lookupLocked answers from the cache. With mayRefresh it starts a fetch when
// the cache is older than CacheTTL or the kid is unknown, and returns a channel
// to wait on before looking up again. A key returned with a channel comes from
// an expired cache: the issuer may have withdrawn it, so it is only trusted
// when that fetch fails. Without a channel, an expired cache answers because
// the last fetch failed less than RefreshInterval ago.
func (s *Service) lookupLocked(state *issuerState, token *jwt.Token, mayRefresh bool) (any, <-chan struct{}, error) {
	var inflight chan struct{}
	if mayRefresh {
		inflight = s.startRefreshLocked(state, false)
	}
	if !s.usableLocked(state) {
		if inflight != nil {
			return nil, inflight, nil
		}
		return nil, nil, domain.ErrIdentityProviderUnavailable
	}
	key, known := selectKey(state.keys, token)
	if key != nil {
		if inflight != nil && s.now().Sub(state.fetched) >= CacheTTL {
			return key, inflight, nil
		}
		return key, nil, nil
	}
	if !known && mayRefresh {
		// An explicit kid absent from the cache may be a rotated key.
		if inflight = s.startRefreshLocked(state, true); inflight != nil {
			return nil, inflight, nil
		}
	}
	return nil, nil, domain.ErrInvalidToken
}

func (s *Service) usableLocked(state *issuerState) bool {
	return len(state.keys) > 0 && s.now().Sub(state.fetched) <= StaleLimit
}

// selectKey returns the matching key. known reports that the token cannot match
// any key a refresh could add: no kid (or a malformed one), or a kid already
// cached with another algorithm.
func selectKey(keys []verificationKey, token *jwt.Token) (key any, known bool) {
	alg := token.Method.Alg()
	rawKid, hasKid := token.Header["kid"]
	if !hasKid {
		if len(keys) == 1 && keys[0].alg == alg {
			return keys[0].public, true
		}
		return nil, true // kid is required when the set has several keys
	}
	kid, ok := rawKid.(string)
	if !ok || kid == "" {
		return nil, true
	}
	for _, k := range keys {
		if k.kid == kid {
			if k.alg != alg {
				return nil, true
			}
			return k.public, true
		}
	}
	return nil, false
}

// startRefreshLocked returns the in-flight fetch, or starts one when the cache
// is older than CacheTTL (always when force is set) and the retry interval has
// passed since the last attempt. Initial failures use a shorter backoff.
// It returns nil when no fetch runs.
func (s *Service) startRefreshLocked(state *issuerState, force bool) chan struct{} {
	if state.refreshing != nil {
		return state.refreshing
	}
	now := s.now()
	if !force && len(state.keys) > 0 && now.Sub(state.fetched) < CacheTTL {
		return nil
	}
	interval := RefreshInterval
	if state.fetched.IsZero() && state.retryDelay > 0 {
		interval = state.retryDelay
	}
	if !state.attempted.IsZero() && now.Sub(state.attempted) < interval {
		return nil
	}
	state.attempted = now
	done := make(chan struct{})
	state.refreshing = done
	go s.refresh(state, now, done)
	return done
}

// refresh fetches keys on a context detached from any caller, bounded by the
// service lifetime and refreshTimeout, then publishes them and closes done.
func (s *Service) refresh(state *issuerState, started time.Time, done chan struct{}) {
	ctx, cancel := context.WithTimeout(s.ctx, refreshTimeout)
	defer cancel()
	keys, err := s.fetch(ctx, state.policy)
	if err != nil {
		log := zerowrap.FromCtx(s.ctx)
		log.Warn().Err(err).
			Str(zerowrap.FieldLayer, "usecase").
			Str("issuer", state.policy.Issuer).
			Msg("workload identity key refresh failed")
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if err == nil {
		state.keys, state.fetched = keys, started
		state.retryDelay = 0
	} else if state.fetched.IsZero() {
		if state.retryDelay == 0 {
			state.retryDelay = 2 * time.Second
		} else {
			state.retryDelay = min(2*state.retryDelay, RefreshInterval)
		}
	}
	state.refreshing = nil
	close(done)
}

func (s *Service) fetch(ctx context.Context, policy domain.TrustedIssuer) ([]verificationKey, error) {
	uri := policy.JWKSURI
	if uri == "" {
		discovered, err := s.provider.Discover(ctx, policy)
		if err != nil {
			return nil, err
		}
		uri = discovered
	}
	raw, err := s.provider.FetchJWKS(ctx, policy, uri)
	if err != nil {
		return nil, err
	}
	return parseJWKS(raw)
}
