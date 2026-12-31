package publictls

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"maps"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/boundaries/out"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
)

// ---------------------------------------------------------------------------
// Fakes
// ---------------------------------------------------------------------------

// fakeRoutes models a stateful RouteSource using an internal mutex and
// copy-on-read semantics. Generated mocks cannot easily replicate this
// pattern because the interface methods return slices/maps by value and
// callers may modify the returned data; a hand-rolled fake ensures each
// AppHosts/GetExternalRoutes call returns a defensive copy.
type fakeRoutes struct {
	mu       sync.Mutex
	hosts    []out.AppHost
	external map[string]string
}

func (f *fakeRoutes) AppHosts() []out.AppHost {
	f.mu.Lock()
	defer f.mu.Unlock()
	hostsCopy := make([]out.AppHost, len(f.hosts))
	copy(hostsCopy, f.hosts)
	return hostsCopy
}

func (f *fakeRoutes) GetExternalRoutes() map[string]string {
	f.mu.Lock()
	defer f.mu.Unlock()
	externalCopy := make(map[string]string, len(f.external))
	maps.Copy(externalCopy, f.external)
	return externalCopy
}

type mockIssuerRecorder struct {
	mu     sync.Mutex
	orders []out.CertificateOrder
}

func (r *mockIssuerRecorder) record(order out.CertificateOrder) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.orders = append(r.orders, order)
}

func (r *mockIssuerRecorder) Orders() []out.CertificateOrder {
	r.mu.Lock()
	defer r.mu.Unlock()
	orders := make([]out.CertificateOrder, len(r.orders))
	copy(orders, r.orders)
	return orders
}

func newMockPublicCertificateIssuer(
	t *testing.T,
	obtain func(context.Context, out.CertificateOrder) (*out.StoredCertificate, error),
	renew func(context.Context, out.StoredCertificate) (*out.StoredCertificate, error),
) (*outmocks.MockPublicCertificateIssuer, *mockIssuerRecorder) {
	t.Helper()
	recorder := &mockIssuerRecorder{}
	issuer := outmocks.NewMockPublicCertificateIssuer(t)

	obtainCall := issuer.EXPECT().Obtain(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, order out.CertificateOrder) (*out.StoredCertificate, error) {
			recorder.record(order)
			if obtain != nil {
				return obtain(ctx, order)
			}
			return defaultStoredCert(order)
		},
	)
	obtainCall.Maybe()

	renewCall := issuer.EXPECT().Renew(mock.Anything, mock.Anything).RunAndReturn(
		func(ctx context.Context, cert out.StoredCertificate) (*out.StoredCertificate, error) {
			if renew != nil {
				return renew(ctx, cert)
			}
			return &cert, nil
		},
	)
	renewCall.Maybe()

	return issuer, recorder
}

// defaultStoredCert creates a StoredCertificate with a self-signed TLS cert
// for the given order.
func defaultStoredCert(order out.CertificateOrder) (*out.StoredCertificate, error) {
	certPEM, keyPEM, err := generateTestCertPEM(order.Names)
	if err != nil {
		return nil, err
	}
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		return nil, err
	}
	return &out.StoredCertificate{
		ID:            order.ID,
		Names:         order.Names,
		Challenge:     order.Challenge,
		Certificate:   tlsCert,
		FullchainPEM:  certPEM,
		PrivateKeyPEM: keyPEM,
		NotAfter:      time.Now().Add(90 * 24 * time.Hour),
	}, nil
}

type mockCertificateStoreState struct {
	mu           sync.Mutex
	account      *out.ACMEAccount
	certs        []out.StoredCertificate
	state        out.CertificateStoreState
	loadStateErr error
	saveStateErr error
}

func (s *mockCertificateStoreState) All() []out.StoredCertificate {
	s.mu.Lock()
	defer s.mu.Unlock()
	certs := make([]out.StoredCertificate, len(s.certs))
	copy(certs, s.certs)
	return certs
}

func (s *mockCertificateStoreState) State() out.CertificateStoreState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.state
}

func (s *mockCertificateStoreState) SetState(state out.CertificateStoreState) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state = state
}

func (s *mockCertificateStoreState) SetLoadStateError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loadStateErr = err
}

func (s *mockCertificateStoreState) SetSaveStateError(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.saveStateErr = err
}

func newMockCertificateStore(t *testing.T, initial ...out.StoredCertificate) (*outmocks.MockCertificateStore, *mockCertificateStoreState) {
	t.Helper()
	state := &mockCertificateStoreState{certs: append([]out.StoredCertificate(nil), initial...)}
	store := outmocks.NewMockCertificateStore(t)

	loadAccountCall := store.EXPECT().LoadAccount(mock.Anything).RunAndReturn(func(context.Context) (*out.ACMEAccount, error) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.account == nil {
			return nil, nil
		}
		account := *state.account
		return &account, nil
	})
	loadAccountCall.Maybe()

	saveAccountCall := store.EXPECT().SaveAccount(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, account out.ACMEAccount) error {
		state.mu.Lock()
		defer state.mu.Unlock()
		accountCopy := account
		state.account = &accountCopy
		return nil
	})
	saveAccountCall.Maybe()

	loadAllCall := store.EXPECT().LoadAll(mock.Anything).RunAndReturn(func(context.Context) ([]out.StoredCertificate, error) {
		return state.All(), nil
	})
	loadAllCall.Maybe()

	loadStateCall := store.EXPECT().LoadState(mock.Anything).RunAndReturn(func(context.Context) (out.CertificateStoreState, error) {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.loadStateErr != nil {
			return out.CertificateStoreState{}, state.loadStateErr
		}
		return state.state, nil
	})
	loadStateCall.Maybe()

	saveStateCall := store.EXPECT().SaveState(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, storeState out.CertificateStoreState) error {
		state.mu.Lock()
		defer state.mu.Unlock()
		if state.saveStateErr != nil {
			return state.saveStateErr
		}
		state.state = storeState
		return nil
	})
	saveStateCall.Maybe()

	saveCall := store.EXPECT().Save(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, cert out.StoredCertificate) error {
		state.mu.Lock()
		defer state.mu.Unlock()
		for i, existing := range state.certs {
			if existing.ID == cert.ID {
				state.certs[i] = cert
				return nil
			}
		}
		state.certs = append(state.certs, cert)
		return nil
	})
	saveCall.Maybe()

	lockCall := store.EXPECT().Lock(mock.Anything).Return(func() error { return nil }, nil)
	lockCall.Maybe()

	return store, state
}

// ---------------------------------------------------------------------------
// Test certificate helpers
// ---------------------------------------------------------------------------

// generateTestCertPEM generates a self-signed certificate for the given names.
// Returns PEM-encoded fullchain and private key.
func generateTestCertPEM(names []string) (certPEM []byte, keyPEM []byte, err error) {
	if len(names) == 0 {
		names = []string{"localhost"}
	}

	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return nil, nil, fmt.Errorf("generate key: %w", err)
	}

	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return nil, nil, fmt.Errorf("generate serial: %w", err)
	}

	now := time.Now()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName: names[0],
		},
		NotBefore:             now.Add(-1 * time.Hour),
		NotAfter:              now.Add(90 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
		DNSNames:              names,
	}

	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		return nil, nil, fmt.Errorf("create certificate: %w", err)
	}

	certPEM = pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	if certPEM == nil {
		return nil, nil, fmt.Errorf("encode cert PEM")
	}

	keyDER := x509.MarshalPKCS1PrivateKey(key)
	keyPEM = pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: keyDER})
	if keyPEM == nil {
		return nil, nil, fmt.Errorf("encode key PEM")
	}

	return certPEM, keyPEM, nil
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestServiceReconcileLimitsMissingObtainsPerRun(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "one.example.com"},
			{Host: "two.example.com"},
			{Host: "three.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, nil, nil)
	store, storeState := newMockCertificateStore(t)

	cfg := Config{
		Enabled:         true,
		Email:           "admin@example.com",
		Challenge:       "http-01",
		HTTPPort:        8088,
		TLSPort:         8443,
		ObtainBatchSize: 2,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))

	orders := recorder.Orders()
	require.Len(t, orders, 2, "first reconcile should respect configured obtain batch size")
	assert.Len(t, storeState.All(), 2)

	require.NoError(t, svc.Reconcile(ctx))
	orders = recorder.Orders()
	require.Len(t, orders, 3, "second reconcile should continue remaining missing targets")
	assert.Len(t, storeState.All(), 3)
}

// stubAppRoutes is an ACTIVE-derived host source for public-TLS tests.
type stubAppRoutes struct {
	hosts []out.AppHost
}

func (s *stubAppRoutes) AppHosts() []out.AppHost { return s.hosts }

func (s *stubAppRoutes) GetExternalRoutes() map[string]string { return nil }

func TestServiceSetAdditionalHosts_ImmediatelyRevokesRemovedManagementDomain(t *testing.T) {
	ctx := t.Context()
	routes := &stubAppRoutes{}
	issuer, _ := newMockPublicCertificateIssuer(t, nil, nil)
	store, _ := newMockCertificateStore(t)

	svc := NewService(Config{Enabled: true, Email: "admin@example.com", Challenge: "http-01", ObtainBatchSize: 10}, ServiceDeps{
		Routes:          routes,
		Issuer:          issuer,
		Store:           store,
		AdditionalHosts: []string{"old.example.com"},
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
		},
	})

	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))
	cert, err := svc.GetCertificateForHost("old.example.com")
	require.NoError(t, err)
	require.NotNil(t, cert)

	svc.SetAdditionalHosts(ctx, []string{"new.example.com"})

	cert, err = svc.GetCertificateForHost("old.example.com")
	require.NoError(t, err)
	assert.Nil(t, cert)
}

func TestServiceSetAdditionalHosts_ReconcileReplacesManagementDomain(t *testing.T) {
	ctx := context.Background()
	routes := &fakeRoutes{}
	issuer, recorder := newMockPublicCertificateIssuer(t, nil, nil)
	store, _ := newMockCertificateStore(t)

	cfg := Config{Enabled: true, Email: "admin@example.com", Challenge: "http-01", ObtainBatchSize: 10}
	svc := NewService(cfg, ServiceDeps{
		Routes:          routes,
		Issuer:          issuer,
		Store:           store,
		AdditionalHosts: []string{"old.example.com"},
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
		},
	})

	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))
	svc.SetAdditionalHosts(ctx, []string{"NEW.EXAMPLE.COM."})
	require.NoError(t, svc.Reconcile(ctx))

	orders := recorder.Orders()
	require.Len(t, orders, 2)
	assert.Equal(t, "http01-old.example.com", orders[0].ID)
	assert.Equal(t, "http01-new.example.com", orders[1].ID)

	cert, err := svc.GetCertificateForHost("old.example.com")
	require.NoError(t, err)
	assert.Nil(t, cert)
}

func TestServiceReconcileRotatesBatchAfterFailedObtain(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "b.example.com"},
			{Host: "a.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, func(_ context.Context, order out.CertificateOrder) (*out.StoredCertificate, error) {
		if order.ID == "http01-a.example.com" {
			return nil, fmt.Errorf("acme validation failed")
		}
		return defaultStoredCert(order)
	}, nil)
	store, storeState := newMockCertificateStore(t)

	cfg := Config{
		Enabled:         true,
		Email:           "admin@example.com",
		Challenge:       "http-01",
		HTTPPort:        8088,
		TLSPort:         8443,
		ObtainBatchSize: 1,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))
	require.NoError(t, svc.Reconcile(ctx))

	orders := recorder.Orders()
	require.Len(t, orders, 2)
	assert.Equal(t, "http01-a.example.com", orders[0].ID)
	assert.Equal(t, "http01-b.example.com", orders[1].ID, "second reconcile should rotate past the failed first target")

	stored := storeState.All()
	require.Len(t, stored, 1)
	assert.Equal(t, "http01-b.example.com", stored[0].ID)
}

func TestServiceLoadUsesZeroCursorWhenLoadStateFails(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "b.example.com"},
			{Host: "a.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, nil, nil)
	store, storeState := newMockCertificateStore(t)
	storeState.SetState(out.CertificateStoreState{ObtainCursor: 1})
	storeState.SetLoadStateError(fmt.Errorf("state unreadable"))

	cfg := Config{
		Enabled:         true,
		Email:           "admin@example.com",
		Challenge:       "http-01",
		HTTPPort:        8088,
		TLSPort:         8443,
		ObtainBatchSize: 1,
	}
	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))

	orders := recorder.Orders()
	require.Len(t, orders, 1)
	assert.Equal(t, "http01-a.example.com", orders[0].ID, "LoadState failure should fall back to the zero cursor")
}

func TestServiceReconcileUsesInMemoryCursorWhenPersistFails(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "b.example.com"},
			{Host: "a.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, func(_ context.Context, order out.CertificateOrder) (*out.StoredCertificate, error) {
		if order.ID == "http01-a.example.com" {
			return nil, fmt.Errorf("acme validation failed")
		}
		return defaultStoredCert(order)
	}, nil)
	store, storeState := newMockCertificateStore(t)

	cfg := Config{
		Enabled:         true,
		Email:           "admin@example.com",
		Challenge:       "http-01",
		HTTPPort:        8088,
		TLSPort:         8443,
		ObtainBatchSize: 1,
	}
	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	storeState.SetSaveStateError(fmt.Errorf("disk full"))
	require.NoError(t, svc.Load(ctx))
	require.NoError(t, svc.Reconcile(ctx))
	require.NoError(t, svc.Reconcile(ctx))
	assert.Equal(t, out.CertificateStoreState{}, storeState.State(), "failed SaveState should leave persisted state unchanged")

	orders := recorder.Orders()
	require.Len(t, orders, 2)
	assert.Equal(t, "http01-a.example.com", orders[0].ID)
	assert.Equal(t, "http01-b.example.com", orders[1].ID, "SaveState failure should still advance the in-memory cursor")

	stored := storeState.All()
	require.Len(t, stored, 1)
	assert.Equal(t, "http01-b.example.com", stored[0].ID)
}

func TestServiceReconcilePersistsBatchCursorAcrossRestart(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "b.example.com"},
			{Host: "a.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, func(_ context.Context, order out.CertificateOrder) (*out.StoredCertificate, error) {
		if order.ID == "http01-a.example.com" {
			return nil, fmt.Errorf("acme validation failed")
		}
		return defaultStoredCert(order)
	}, nil)
	store, storeState := newMockCertificateStore(t)

	cfg := Config{
		Enabled:         true,
		Email:           "admin@example.com",
		Challenge:       "http-01",
		HTTPPort:        8088,
		TLSPort:         8443,
		ObtainBatchSize: 1,
	}
	deps := ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	}

	firstSvc := NewService(cfg, deps)
	require.NoError(t, firstSvc.Load(ctx))
	require.NoError(t, firstSvc.Reconcile(ctx))
	assert.Equal(t, out.CertificateStoreState{ObtainCursor: 1}, storeState.State())

	secondSvc := NewService(cfg, deps)
	require.NoError(t, secondSvc.Load(ctx))
	require.NoError(t, secondSvc.Reconcile(ctx))

	orders := recorder.Orders()
	require.Len(t, orders, 2)
	assert.Equal(t, "http01-a.example.com", orders[0].ID)
	assert.Equal(t, "http01-b.example.com", orders[1].ID, "restart should resume from the persisted obtain cursor")

	stored := storeState.All()
	require.Len(t, stored, 1)
	assert.Equal(t, "http01-b.example.com", stored[0].ID)
}

func TestServiceReconcileObtainsMissingHTTP01Cert(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "app.example.com"},
		},
	}
	issuer, recorder := newMockPublicCertificateIssuer(t, nil, nil)
	store, storeState := newMockCertificateStore(t)

	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	// Load (nothing stored yet).
	err := svc.Load(ctx)
	require.NoError(t, err)

	// Reconcile — should obtain one certificate for app.example.com.
	err = svc.Reconcile(ctx)
	require.NoError(t, err)

	// Verify the issuer received exactly one order.
	orders := recorder.Orders()

	require.Len(t, orders, 1, "expected one order to be placed")
	assert.Equal(t, "http01-app.example.com", orders[0].ID)
	assert.Equal(t, []string{"app.example.com"}, orders[0].Names)
	assert.Equal(t, domain.ACMEChallengeHTTP01, orders[0].Challenge)

	// Verify the store has the saved certificate.
	stored := storeState.All()
	require.Len(t, stored, 1)
	assert.Equal(t, "http01-app.example.com", stored[0].ID)
	assert.Equal(t, []string{"app.example.com"}, stored[0].Names)
	assert.False(t, stored[0].NotAfter.IsZero())
	assert.NotEmpty(t, stored[0].Certificate.Certificate)
}

func TestServiceReconcile_SerializesConcurrentRuns(t *testing.T) {
	ctx := context.Background()
	routes := &fakeRoutes{hosts: []out.AppHost{{Host: "app.example.com"}}}
	obtainStarted := make(chan struct{}, 2)
	releaseObtain := make(chan struct{})

	issuer, recorder := newMockPublicCertificateIssuer(t, func(_ context.Context, order out.CertificateOrder) (*out.StoredCertificate, error) {
		obtainStarted <- struct{}{}
		<-releaseObtain
		return defaultStoredCert(order)
	}, nil)
	store, _ := newMockCertificateStore(t)

	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	require.NoError(t, svc.Load(ctx))

	errCh := make(chan error, 2)
	go func() { errCh <- svc.Reconcile(ctx) }()

	select {
	case <-obtainStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("first reconcile did not start certificate obtain")
	}

	secondStarted := make(chan struct{})
	go func() {
		close(secondStarted)
		errCh <- svc.Reconcile(ctx)
	}()
	<-secondStarted
	close(releaseObtain)

	require.NoError(t, <-errCh)
	require.NoError(t, <-errCh)
	assert.Len(t, recorder.Orders(), 1)
}

func TestServiceReconcileResolvesMissingEffectiveChallenge(t *testing.T) {
	ctx := context.Background()
	routes := &fakeRoutes{hosts: []out.AppHost{{Host: "app.example.com"}}}
	issuer, _ := newMockPublicCertificateIssuer(t, nil, nil)
	store, _ := newMockCertificateStore(t)
	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		// Missing TLSPort should be caught by ResolveEffectiveChallenge rather
		// than silently defaulting an effective mode.
	}

	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: routes,
		Issuer: issuer,
		Store:  store,
	})

	err := svc.Reconcile(ctx)
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrACMEChallengeInvalid)
}

func TestServiceStatusReportsCoverage(t *testing.T) {
	ctx := context.Background()

	// Pre-populate the store with a valid certificate.
	certPEM, keyPEM, err := generateTestCertPEM([]string{"app.example.com"})
	require.NoError(t, err)
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	store, _ := newMockCertificateStore(t, out.StoredCertificate{
		ID:            "http01-app.example.com",
		Names:         []string{"app.example.com"},
		Challenge:     domain.ACMEChallengeHTTP01,
		Certificate:   tlsCert,
		FullchainPEM:  certPEM,
		PrivateKeyPEM: keyPEM,
		NotAfter:      time.Now().Add(90 * 24 * time.Hour),
	})

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "app.example.com"},
		},
	}
	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: routes,
		Store:  store,
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	// Load the cert into the cache.
	err = svc.Load(ctx)
	require.NoError(t, err)

	// Get status.
	status := svc.Status(ctx)

	assert.True(t, status.ACMEEnabled)
	assert.Equal(t, domain.ACMEChallengeHTTP01, status.ConfiguredMode)
	assert.Equal(t, domain.ACMEChallengeHTTP01, status.EffectiveMode)

	require.Len(t, status.Certificates, 1, "expected one managed certificate")
	assert.Equal(t, "http01-app.example.com", status.Certificates[0].ID)
	assert.Equal(t, domain.TLSCertificateStatusValid, status.Certificates[0].Status)

	require.Len(t, status.Routes, 1, "expected one route coverage")
	assert.Equal(t, "app.example.com", status.Routes[0].Domain)
	assert.True(t, status.Routes[0].Covered, "route should be covered")
	assert.Equal(t, "http01-app.example.com", status.Routes[0].CoveredBy)
	assert.True(t, status.Routes[0].RequiredACME)
}

func TestServiceGetCertificateReturnsErrTLSRouteNotCovered(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "app.example.com"},
		},
	}
	// Make Obtain fail so no cert is cached.
	issuer, _ := newMockPublicCertificateIssuer(t, func(_ context.Context, _ out.CertificateOrder) (*out.StoredCertificate, error) {
		return nil, fmt.Errorf("acme provider unavailable")
	}, nil)
	store, _ := newMockCertificateStore(t)

	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:     cfg,
		Routes:     routes,
		Issuer:     issuer,
		Store:      store,
		Challenges: NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	// Load (no certs stored).
	err := svc.Load(ctx)
	require.NoError(t, err)

	// Reconcile — issuer fails, no cert cached but requiredHosts is set.
	err = svc.Reconcile(ctx)
	require.NoError(t, err) // Reconcile swallows per-target obtain errors

	// GetCertificateForHost for app.example.com should return ErrTLSRouteNotCovered.
	_, err = svc.GetCertificateForHost("app.example.com")
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrTLSRouteNotCovered)
	assert.Contains(t, err.Error(), "app.example.com")
}

func TestServiceReconcileDNS01BrokenResolverReturnsErrTLSRouteNotCovered(t *testing.T) {
	ctx := context.Background()

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "app.example.com"},
		},
	}
	issuer, _ := newMockPublicCertificateIssuer(t, nil, nil)
	store, _ := newMockCertificateStore(t)

	// Use generated mock that always returns an error.
	zoneResolver := outmocks.NewMockCloudflareZoneResolver(t)
	zoneResolver.EXPECT().FindZone(mock.Anything, "app.example.com").Return(
		out.CloudflareZone{}, fmt.Errorf("zone resolver unavailable for app.example.com"),
	)

	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "dns-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config:       cfg,
		Routes:       routes,
		Issuer:       issuer,
		Store:        store,
		ZoneResolver: zoneResolver, // generated mock that always fails
		Challenges:   NewHTTP01Challenges(),
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeCloudflareDNS01,
			Mode:           domain.ACMEChallengeCloudflareDNS01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "dns-01 challenge selected",
		},
	})

	// Load (nothing stored).
	err := svc.Load(ctx)
	require.NoError(t, err)

	// Reconcile — zone resolver is broken, so DeriveCertificateTargets fails.
	err = svc.Reconcile(ctx)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "derive certificate targets")

	// GetCertificateForHost for the configured route should return ErrTLSRouteNotCovered,
	// not nil,nil, because requiredHosts was set from route hosts before
	// the failed DeriveCertificateTargets call.
	_, err = svc.GetCertificateForHost("app.example.com")
	require.Error(t, err)
	assert.ErrorIs(t, err, domain.ErrTLSRouteNotCovered)
	assert.Contains(t, err.Error(), "app.example.com")
}

func TestServiceLoadParsesPEMIntoTLSCertificate(t *testing.T) {
	ctx := context.Background()

	// Generate valid PEM cert data.
	certPEM, keyPEM, err := generateTestCertPEM([]string{"test.example.com"})
	require.NoError(t, err)

	// Store a cert with PEM data but empty tls.Certificate.
	store, _ := newMockCertificateStore(t, out.StoredCertificate{
		ID:            "http01-test.example.com",
		Names:         []string{"test.example.com"},
		Challenge:     domain.ACMEChallengeHTTP01,
		FullchainPEM:  certPEM,
		PrivateKeyPEM: keyPEM,
		NotAfter:      time.Now().Add(90 * 24 * time.Hour),
		// Certificate field is zero — will be populated by Load.
	})

	routes := &fakeRoutes{hosts: []out.AppHost{{Host: "test.example.com"}}}
	cfg := Config{Enabled: true}

	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: routes,
		Store:  store,
	})

	// Load — should parse PEM into tls.Certificate.
	err = svc.Load(ctx)
	require.NoError(t, err)

	// Verify the cached cert has a valid tls.Certificate via the accessor.
	cached := svc.getStoredCertificate("http01-test.example.com")
	require.NotNil(t, cached, "cert should be cached")
	assert.NotEmpty(t, cached.Certificate.Certificate, "tls.Certificate should be populated")
	assert.NotNil(t, cached.Certificate.PrivateKey, "private key should be populated")

	// Verify it's a valid TLS cert by performing a parse round-trip.
	leaf, err := x509.ParseCertificate(cached.Certificate.Certificate[0])
	require.NoError(t, err)
	assert.Contains(t, leaf.DNSNames, "test.example.com")

	served, err := svc.GetCertificateForHost("test.example.com")
	require.NoError(t, err)
	require.NotNil(t, served, "loaded certificate should cover the configured host")
}

func TestServiceStatusReportsRouteErrorAfterObtainFailure(t *testing.T) {
	ctx := context.Background()
	routes := &fakeRoutes{hosts: []out.AppHost{{Host: "app.example.com"}}}
	issuer, _ := newMockPublicCertificateIssuer(t, func(_ context.Context, _ out.CertificateOrder) (*out.StoredCertificate, error) {
		return nil, fmt.Errorf("acme unavailable token=sk-secret")
	}, nil)
	store, _ := newMockCertificateStore(t)
	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}
	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: routes,
		Issuer: issuer,
		Store:  store,
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
		},
	})

	require.NoError(t, svc.Reconcile(ctx))
	status := svc.Status(ctx)
	require.Len(t, status.Routes, 1)
	assert.False(t, status.Routes[0].Covered)
	assert.Contains(t, status.Routes[0].Error, "token=redacted")
	assert.NotContains(t, status.Routes[0].Error, "sk-secret")
}

func TestServiceStatusCoverageUsesServingCertDespiteTransientError(t *testing.T) {
	ctx := context.Background()
	certPEM, keyPEM, err := generateTestCertPEM([]string{"app.example.com"})
	require.NoError(t, err)
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)
	store, _ := newMockCertificateStore(t, out.StoredCertificate{
		ID:            "http01-app.example.com",
		Names:         []string{"app.example.com"},
		Challenge:     domain.ACMEChallengeHTTP01,
		Certificate:   tlsCert,
		FullchainPEM:  certPEM,
		PrivateKeyPEM: keyPEM,
		NotAfter:      time.Now().Add(90 * 24 * time.Hour),
		LastError:     "transient renewal error",
	})
	cfg := Config{Enabled: true}
	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: &fakeRoutes{hosts: []out.AppHost{{Host: "app.example.com"}}},
		Store:  store,
	})
	require.NoError(t, svc.Load(ctx))

	status := svc.Status(ctx)
	require.Len(t, status.Routes, 1)
	assert.True(t, status.Routes[0].Covered)
	assert.Equal(t, "http01-app.example.com", status.Routes[0].CoveredBy)
}

func TestServiceStatusRedactsSensitiveStrings(t *testing.T) {
	ctx := context.Background()

	// Pre-populate the store with a certificate that has a LastError
	// containing sensitive data.
	certPEM, keyPEM, err := generateTestCertPEM([]string{"app.example.com"})
	require.NoError(t, err)
	tlsCert, err := tls.X509KeyPair(certPEM, keyPEM)
	require.NoError(t, err)

	store, _ := newMockCertificateStore(t, out.StoredCertificate{
		ID:            "http01-app.example.com",
		Names:         []string{"app.example.com"},
		Challenge:     domain.ACMEChallengeHTTP01,
		Certificate:   tlsCert,
		FullchainPEM:  certPEM,
		PrivateKeyPEM: keyPEM,
		NotAfter:      time.Now().Add(90 * 24 * time.Hour),
		LastError:     "failed to obtain: token=sk-secret-goes-here provider said invalid",
	})

	routes := &fakeRoutes{
		hosts: []out.AppHost{
			{Host: "app.example.com"},
		},
	}
	cfg := Config{
		Enabled:   true,
		Email:     "admin@example.com",
		Challenge: "http-01",
		HTTPPort:  8088,
		TLSPort:   8443,
	}

	svc := NewService(cfg, ServiceDeps{
		Config: cfg,
		Routes: routes,
		Store:  store,
		Effective: EffectiveChallenge{
			ConfiguredMode: domain.ACMEChallengeHTTP01,
			Mode:           domain.ACMEChallengeHTTP01,
			TokenSource:    domain.ACMETokenSourceNone,
			Reason:         "http-01 challenge selected",
		},
	})

	// Load the cert into the cache.
	err = svc.Load(ctx)
	require.NoError(t, err)

	// Get status.
	status := svc.Status(ctx)

	require.Len(t, status.Certificates, 1)
	lastErr := status.Certificates[0].LastError
	t.Logf("sanitized LastError: %q", lastErr)

	// The original error contained "token=sk-secret-goes-here".
	// After sanitization, the secret value should be redacted.
	assert.NotContains(t, lastErr, "sk-secret-goes-here",
		"LastError must not contain the raw secret value")
	assert.Contains(t, lastErr, "token=redacted",
		"LastError should contain token=redacted")
}

func TestServiceReconcileLockWaitHonorsContext(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		issuer := outmocks.NewMockPublicCertificateIssuer(t)
		issuer.EXPECT().Obtain(mock.Anything, mock.Anything).RunAndReturn(
			func(context.Context, out.CertificateOrder) (*out.StoredCertificate, error) {
				<-release
				return nil, fmt.Errorf("order abandoned")
			}).Once()
		store, _ := newMockCertificateStore(t)
		svc := NewService(Config{Enabled: true, Email: "admin@example.com", Challenge: "http-01"}, ServiceDeps{
			Routes:    &stubAppRoutes{hosts: []out.AppHost{{Host: "a.example.com"}}},
			Issuer:    issuer,
			Store:     store,
			Effective: EffectiveChallenge{Mode: domain.ACMEChallengeHTTP01},
		})

		first := make(chan error, 1)
		go func() { first <- svc.Reconcile(context.Background()) }()
		synctest.Wait()

		ctx, cancel := context.WithCancel(context.Background())
		reconcile, load := make(chan error, 1), make(chan error, 1)
		go func() { reconcile <- svc.Reconcile(ctx) }()
		go func() { load <- svc.Load(ctx) }()
		synctest.Wait()
		cancel()

		require.ErrorIs(t, <-reconcile, context.Canceled)
		require.ErrorIs(t, <-load, context.Canceled)
		close(release)
		require.NoError(t, <-first)
	})
}

// lockProbeRoutes records whether routes are read while the service lock is free.
type lockProbeRoutes struct {
	stubAppRoutes
	svc      *Service
	read     bool
	unlocked bool
}

func (r *lockProbeRoutes) GetExternalRoutes() map[string]string {
	r.read = true
	if r.svc.mu.TryLock() {
		r.unlocked = true
		r.svc.mu.Unlock()
	}
	return nil
}

// A snapshot taken outside the lock could restore a host that a concurrent
// reload just removed.
func TestServiceRequiredHostsReadRoutesUnderLock(t *testing.T) {
	tests := []struct {
		name string
		run  func(context.Context, *Service) error
	}{
		{name: "Load", run: func(ctx context.Context, svc *Service) error { return svc.Load(ctx) }},
		{name: "Reconcile", run: func(ctx context.Context, svc *Service) error { return svc.Reconcile(ctx) }},
		{name: "SetAdditionalHosts", run: func(ctx context.Context, svc *Service) error {
			svc.SetAdditionalHosts(ctx, nil)
			return nil
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			routes := &lockProbeRoutes{}
			issuer, _ := newMockPublicCertificateIssuer(t, nil, nil)
			store, _ := newMockCertificateStore(t)
			svc := NewService(Config{Enabled: true, Challenge: "http-01"}, ServiceDeps{
				Routes:    routes,
				Issuer:    issuer,
				Store:     store,
				Effective: EffectiveChallenge{Mode: domain.ACMEChallengeHTTP01},
			})
			routes.svc = svc

			require.NoError(t, tt.run(t.Context(), svc))

			assert.True(t, routes.read)
			assert.False(t, routes.unlocked)
		})
	}
}
