package app

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"encoding/pem"
	"math/big"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"bnema.dev/zerowrap"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	"github.com/bnema/gordon/internal/boundaries/out"
	outmocks "github.com/bnema/gordon/internal/boundaries/out/mocks"
	"github.com/bnema/gordon/internal/domain"
	"github.com/bnema/gordon/internal/usecase/apptraffic"
	"github.com/bnema/gordon/internal/usecase/publictls"
)

// certificateFixture publishes the hosts of one app whose services the test
// changes, through the real publisher.
type certificateFixture struct {
	svc       *services
	index     *apptraffic.HostIndex
	publisher *appTrafficPublisher
	// host is the app host of the next publication; empty serves none.
	host string
}

func newCertificateFixture(t *testing.T) *certificateFixture {
	t.Helper()
	state := outmocks.NewMockAppState(t)
	f := &certificateFixture{}
	f.svc, f.index = newPublisherServices(state)
	state.EXPECT().ListApps(mock.Anything).Return([]string{"blog"}, nil).Maybe()
	state.EXPECT().LoadIntent(mock.Anything, "blog").Return(domain.AppStopIntent{}, nil).Maybe()
	state.EXPECT().LoadActive(mock.Anything, "blog").RunAndReturn(func(context.Context, string) (domain.AppActive, bool, error) {
		service := domain.AppEffectiveService{Container: "c", Spec: httpAppSpec()}
		service.Spec.HTTP[0].Host = f.host
		if f.host != "" {
			service.BackendBinds = map[int]int{service.Spec.HTTP[0].Port: 18080}
		}
		return domain.AppActive{App: "blog", Services: map[string]domain.AppEffectiveService{"web": service}}, true, nil
	}).Maybe()
	f.publisher = newReadyTrafficPublisher(f.svc, edgeConfig())
	f.publisher.applyGraph = func(context.Context, Config, appHostRoutes) error { return nil }
	return f
}

func (f *certificateFixture) publish(t *testing.T, host string) {
	t.Helper()
	f.host = host
	require.NoError(t, f.publisher.RebuildTraffic(t.Context()))
}

func storedCertificate(t *testing.T, host string) out.StoredCertificate {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	require.NoError(t, err)
	template := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(24 * time.Hour)}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	require.NoError(t, err)
	keyDER, err := x509.MarshalECPrivateKey(key)
	require.NoError(t, err)
	return out.StoredCertificate{
		ID: host, Names: []string{host}, NotAfter: template.NotAfter,
		FullchainPEM:  pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		PrivateKeyPEM: pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}),
	}
}

// newStoredTLS is public TLS over the fixture's index, holding a stored
// certificate for host.
func newStoredTLS(t *testing.T, f *certificateFixture, host string, issuer out.PublicCertificateIssuer) *publictls.Service {
	t.Helper()
	store := outmocks.NewMockCertificateStore(t)
	store.EXPECT().LoadAll(mock.Anything).Return([]out.StoredCertificate{storedCertificate(t, host)}, nil)
	store.EXPECT().LoadState(mock.Anything).Return(out.CertificateStoreState{}, nil)
	tlsSvc := publictls.NewService(publictls.Config{Enabled: true}, publictls.ServiceDeps{
		Routes: &appRouteSource{index: func() *apptraffic.HostIndex { return f.index }},
		Issuer: issuer, Store: store,
		Effective:       publictls.EffectiveChallenge{Mode: domain.ACMEChallengeHTTP01},
		AdditionalHosts: []string{"gordon.example.com"},
		Log:             zerowrap.Default(),
	})
	require.NoError(t, tlsSvc.Load(t.Context()))
	f.svc.appCertificates = newAppCertificates(tlsSvc, f.index.AppHosts, func(context.Context) {})
	return tlsSvc
}

// A crashed or stopped app must still answer over TLS with its certificate.
func TestWithdrawnAppHostKeepsItsCertificate(t *testing.T) {
	f := newCertificateFixture(t)
	tlsSvc := newStoredTLS(t, f, "blog.example.com", outmocks.NewMockPublicCertificateIssuer(t))
	f.publish(t, "blog.example.com")

	covered := func(when string) {
		t.Helper()
		certificate, err := tlsSvc.GetCertificateForHost("blog.example.com")
		require.NoError(t, err, when)
		require.NotNil(t, certificate, when)
	}

	f.publish(t, "")
	require.Empty(t, f.index.AppHosts())
	covered("withdrawn")

	// A publication that adds another host must not drop it either.
	f.publish(t, "other.example.com")
	covered("another host added")
}

func TestLateAppHostGetsStoredCertificateDuringAnOrder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCertificateFixture(t)
		release := make(chan struct{})
		// Deferred too: a failed assertion must not leave the order blocked.
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		issuer := outmocks.NewMockPublicCertificateIssuer(t)
		issuer.EXPECT().Obtain(mock.Anything, mock.Anything).RunAndReturn(func(context.Context, out.CertificateOrder) (*out.StoredCertificate, error) {
			<-release
			return nil, assert.AnError
		})
		tlsSvc := newStoredTLS(t, f, "late.example.com", issuer)
		reconciled := make(chan error, 1)
		go func() { reconciled <- tlsSvc.Reconcile(t.Context()) }()
		synctest.Wait()

		f.publish(t, "late.example.com")

		certificate, err := tlsSvc.GetCertificateForHost("late.example.com")
		require.NoError(t, err)
		require.NotNil(t, certificate)
		unblock()
		require.NoError(t, <-reconciled)
	})
}

type refreshedHosts struct{}

func (refreshedHosts) AddRouteHosts() {}

func TestAppHostReconcileRequests(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := newCertificateFixture(t)
		requests := 0
		reconciler := inmocks.NewMockPublicTLSService(t)
		reconciler.EXPECT().Reconcile(mock.Anything).RunAndReturn(func(context.Context) error {
			requests++
			return nil
		}).Maybe()
		coordinator := newReloadCoordinator(nil, nil, nil, nil, nil, reconciler, nil, zerowrap.Default())
		certificates := newAppCertificates(refreshedHosts{}, f.index.AppHosts, coordinator.requestReconcile)
		f.svc.appCertificates = certificates
		expect := func(host string, want int, why string) {
			t.Helper()
			f.publish(t, host)
			synctest.Wait()
			assert.Equal(t, want, requests, why)
		}

		expect("boot.example.com", 0, "nothing before the runtime start")
		runtime := startingRuntime{publicTLSRuntime: &recordingPublicTLSRuntime{}, certificates: certificates}
		require.NoError(t, runtime.Reconcile(t.Context()))
		expect("", 0, "a removed host orders nothing")
		expect("boot.example.com", 0, "the startup run covered it")
		expect("new.example.com", 1, "a new host")
		expect("", 1, "crash loop: gone")
		expect("new.example.com", 1, "crash loop: back")
		coordinator.Stop()
		expect("late.example.com", 1, "nothing after Stop")
	})
}

func TestAppHostPublicationWithoutACME(t *testing.T) {
	f := newCertificateFixture(t)
	f.publish(t, "blog.example.com")
	_, _, ok := f.index.LookupRoute("blog.example.com")
	assert.True(t, ok)
}
