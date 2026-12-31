package proxy

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/boundaries/in"
	inmocks "github.com/bnema/gordon/internal/boundaries/in/mocks"
	"github.com/bnema/gordon/internal/domain"
)

const (
	appHost      = "app.example.com"
	otherHost    = "other.example.com"
	ciHost       = "ci.example.com"
	registryHost = "registry.example.com"

	clientA = "203.0.113.1:1000"
	clientB = "203.0.113.2:1000"

	// shareWait bounds the waits on a real connection.
	shareWait = 5 * time.Second
)

// sharesLimits are the reloadable limits behind a mocked ProxyService.
type sharesLimits struct {
	mu  sync.Mutex
	cfg in.ProxyServiceConfig
}

func (l *sharesLimits) config() in.ProxyServiceConfig {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.cfg
}

func (l *sharesLimits) reload(global, client, host int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cfg = in.ProxyServiceConfig{MaxConcurrentConns: global, MaxRequestsPerClient: client, MaxRequestsPerHost: host}
}

// newSharesProxy mocks a ProxyService whose limits follow limits. Which other
// methods a request reaches depends on where it is refused or answered.
func newSharesProxy(t *testing.T, limits *sharesLimits) *inmocks.MockProxyService {
	proxySvc := inmocks.NewMockProxyService(t)
	proxySvc.EXPECT().ProxyConfig().RunAndReturn(limits.config)
	// IsKnownHost accepts the spellings the real service accepts.
	proxySvc.EXPECT().IsKnownHost(mock.Anything, mock.Anything).RunAndReturn(func(_ context.Context, host string) bool {
		host, ok := domain.CanonicalRouteDomain(host)
		return ok && (host == appHost || host == otherHost || host == ciHost || host == registryHost)
	}).Maybe()
	proxySvc.EXPECT().IsCIDomain(mock.Anything).RunAndReturn(func(host string) bool { return host == ciHost }).Maybe()
	proxySvc.EXPECT().IsRegistryDomain(mock.Anything).RunAndReturn(func(host string) bool { return host == registryHost }).Maybe()
	proxySvc.EXPECT().TrackRegistryRequest().Return().Maybe()
	proxySvc.EXPECT().ReleaseRegistryRequest().Return().Maybe()
	return proxySvc
}

// sharesFixture answers every branch in place, holding the requests sent with
// hold until the test ends them.
type sharesFixture struct {
	t       *testing.T
	limits  *sharesLimits
	handler *Handler
	entered chan struct{}
	finish  chan struct{}
	wg      sync.WaitGroup
}

func newSharesFixture(t *testing.T, global, client, host int) *sharesFixture {
	f := &sharesFixture{t: t, limits: &sharesLimits{}, entered: make(chan struct{}), finish: make(chan struct{})}
	f.limits.reload(global, client, host)
	backend := http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("X-Test") {
		case "hold":
			// Read before signalling: releaseAll replaces the channel.
			finish := f.finish
			f.entered <- struct{}{}
			<-finish
		case "panic":
			panic("backend panic")
		}
	})
	f.handler = NewHandler(newSharesProxy(t, f.limits), httphelper.ParseTrustedProxies([]string{"198.51.100.0/24"}), testLogger()).
		WithRegistryHandler(backend).
		WithCIHandler(backend).
		WithAppAccess(func(http.Handler) http.Handler { return backend })
	t.Cleanup(f.releaseAll)
	return f
}

func shareRequest(peer, host, mode string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "http://"+appHost+"/", nil)
	r.RemoteAddr, r.Host = peer, host
	r.Header.Set("X-Test", mode)
	return r
}

func (f *sharesFixture) serve(r *http.Request) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	f.handler.ServeHTTP(w, r)
	return w
}

func (f *sharesFixture) status(peer, host string) int {
	return f.serve(shareRequest(peer, host, "")).Code
}

// hold keeps one admitted request in progress until releaseAll.
func (f *sharesFixture) hold(peer, host string) {
	f.t.Helper()
	r := shareRequest(peer, host, "hold")
	f.holdSent(func() int { return f.serve(r).Code })
}

// holdSent runs send, which must reach the backend with mode "hold", and fails
// the test instead of waiting when the request is answered without it.
func (f *sharesFixture) holdSent(send func() int) {
	f.t.Helper()
	answered := make(chan int, 1)
	f.wg.Go(func() { answered <- send() })
	select {
	case <-f.entered:
	case code := <-answered:
		require.Failf(f.t, "request not admitted", "answered %d", code)
	}
}

func (f *sharesFixture) releaseAll() {
	close(f.finish)
	f.wg.Wait()
	f.finish = make(chan struct{})
}

func (f *sharesFixture) requireIdle() {
	f.t.Helper()
	assert.Zero(f.t, f.handler.activeConns.Load(), "global slots")
	assert.Zero(f.t, f.handler.clients.Len(), "client entries")
	assert.Zero(f.t, f.handler.hosts.Len(), "host entries")
}

func TestShares_ClientOverItsShare(t *testing.T) {
	f := newSharesFixture(t, 10, 2, 0)
	f.hold(clientA, appHost)
	f.hold(clientA, appHost)

	for _, host := range []string{appHost, otherHost, ciHost, registryHost, "unknown.example.com"} {
		w := f.serve(shareRequest(clientA, host, ""))
		assert.Equal(t, http.StatusTooManyRequests, w.Code, host)
		assert.Equal(t, "5", w.Header().Get("Retry-After"), host)
		assert.Equal(t, http.StatusOK, f.status(clientB, host), host)
	}
	assert.EqualValues(t, 2, f.handler.activeConns.Load(), "a refused request holds nothing")

	f.releaseAll()
	f.requireIdle()
}

func TestShares_HostOverItsShare(t *testing.T) {
	f := newSharesFixture(t, 10, 0, 2)
	f.hold(clientA, appHost)
	f.hold(clientB, "APP.example.com.:443")

	w := f.serve(shareRequest("203.0.113.3:1", appHost, ""))
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Equal(t, "5", w.Header().Get("Retry-After"))
	// Every accepted spelling counts in the same share; the others are refused.
	for _, spelling := range []string{"App.Example.Com", appHost + ".", " " + appHost, appHost + ".:443", "[" + appHost + "]:443"} {
		assert.Equal(t, http.StatusServiceUnavailable, f.status(clientA, spelling), "%q", spelling)
	}
	for _, spelling := range []string{appHost + " .", appHost + "  .", appHost + "\t.", appHost + "\u00a0.", appHost + " .:443", appHost + " :443", "app .example.com"} {
		assert.Equal(t, http.StatusBadRequest, f.status(clientA, spelling), "%q", spelling)
	}
	// Names that no lookup accepts share the key of unknown hosts.
	for _, spelling := range []string{appHost + "..", "." + appHost} {
		assert.Equal(t, http.StatusOK, f.status(clientA, spelling), "%q", spelling)
	}
	for _, host := range []string{otherHost, ciHost, registryHost} {
		assert.Equal(t, http.StatusOK, f.status(clientA, host), host)
	}
	assert.EqualValues(t, 2, f.handler.activeConns.Load())
	assert.Equal(t, 2, f.handler.clients.Len(), "a host refusal gives the client slot back")

	f.releaseAll()
	f.requireIdle()
}

func TestShares_GlobalRefusalHoldsNothing(t *testing.T) {
	f := newSharesFixture(t, 1, 5, 5)
	f.hold(clientA, appHost)

	assert.Equal(t, http.StatusServiceUnavailable, f.status(clientB, otherHost))
	assert.Equal(t, 1, f.handler.clients.Len())
	assert.Equal(t, 1, f.handler.hosts.Len())

	f.releaseAll()
	f.requireIdle()
}

func TestShares_UnknownHostsShareOneKey(t *testing.T) {
	f := newSharesFixture(t, 0, 0, 2)
	f.hold(clientA, "one.invalid.test")
	f.hold(clientA, "two.invalid.test")

	for _, host := range []string{"three.invalid.test", "four.invalid.test", "five.invalid.test"} {
		assert.Equal(t, http.StatusServiceUnavailable, f.status(clientB, host), host)
	}
	assert.Equal(t, 1, f.handler.hosts.Len())
	assert.Equal(t, http.StatusOK, f.status(clientB, appHost))

	f.releaseAll()
	f.requireIdle()
}

func TestShares_ReleasedOnPanic(t *testing.T) {
	f := newSharesFixture(t, 1, 1, 1)
	for _, host := range []string{appHost, ciHost, registryHost} {
		assert.Panics(t, func() { f.serve(shareRequest(clientA, host, "panic")) }, host)
		f.requireIdle()
		assert.Equal(t, http.StatusOK, f.status(clientA, host), host)
	}
}

func TestShares_ClientAddresses(t *testing.T) {
	tests := []struct {
		name    string
		peer    string
		forward string
		limited bool
	}{
		{name: "public", peer: clientA, limited: true},
		{name: "loopback", peer: "127.0.0.1:1"},
		{name: "IPv6 loopback", peer: "[::1]:1"},
		{name: "private", peer: "10.1.2.3:1"},
		{name: "unique local", peer: "[fd00::1]:1"},
		{name: "trusted proxy without client address", peer: "198.51.100.1:1"},
		{name: "trusted proxies only in the chain", peer: "198.51.100.1:1", forward: "198.51.100.2"},
		{name: "client behind a trusted proxy", peer: "198.51.100.1:1", forward: "203.0.113.9", limited: true},
		{name: "private client behind a trusted proxy", peer: "198.51.100.1:1", forward: "192.168.1.9"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharesFixture(t, 0, 1, 2)
			request := func(mode string) *http.Request {
				r := shareRequest(tc.peer, appHost, mode)
				if tc.forward != "" {
					r.Header.Set("X-Forwarded-For", tc.forward)
				}
				return r
			}
			hold := func() int { return f.serve(request("hold")).Code }
			f.holdSent(hold)

			if tc.limited {
				assert.Equal(t, http.StatusTooManyRequests, f.serve(request("")).Code)
				return
			}
			f.holdSent(hold)
			assert.Equal(t, http.StatusServiceUnavailable, f.serve(request("")).Code, "the host share still applies")
			assert.Zero(t, f.handler.clients.Len())
		})
	}
}

func TestShares_IPv6GroupedBy64(t *testing.T) {
	f := newSharesFixture(t, 0, 1, 0)
	f.hold("[2001:db8:1:2::1]:1", appHost)

	assert.Equal(t, http.StatusTooManyRequests, f.status("[2001:db8:1:2:ffff::9]:2", otherHost))
	assert.Equal(t, http.StatusOK, f.status("[2001:db8:1:3::1]:1", appHost))
}

func TestShares_Reload(t *testing.T) {
	f := newSharesFixture(t, 0, 0, 0)
	f.hold(clientA, appHost)
	f.hold(clientA, appHost)

	// Limits set by a reload count the requests already in progress.
	f.limits.reload(0, 2, 0)
	assert.Equal(t, http.StatusTooManyRequests, f.status(clientA, appHost))
	f.limits.reload(0, 0, 2)
	assert.Equal(t, http.StatusServiceUnavailable, f.status(clientA, appHost))
	f.limits.reload(2, 0, 0)
	assert.Equal(t, http.StatusServiceUnavailable, f.status(clientB, otherHost))

	f.limits.reload(10, 3, 3)
	f.hold(clientA, appHost)
	assert.Equal(t, http.StatusTooManyRequests, f.status(clientA, appHost))

	f.limits.reload(10, 1, 1)
	assert.Equal(t, http.StatusTooManyRequests, f.status(clientA, otherHost))
	assert.Equal(t, http.StatusServiceUnavailable, f.status(clientB, appHost))

	f.releaseAll()
	f.requireIdle()
	assert.Equal(t, http.StatusOK, f.status(clientA, appHost))
}

// publicPeer serves h as if every connection came from clientA, and reports
// each handled request on done when it is set.
func publicPeer(h http.Handler, done chan<- struct{}) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = clientA
		h.ServeHTTP(w, r)
		if done != nil {
			done <- struct{}{}
		}
	})
}

func TestShares_UpgradedConnectionHoldsItsSlot(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		conn, buf, err := http.NewResponseController(w).Hijack()
		if !assert.NoError(t, err) {
			return
		}
		defer conn.Close()
		_, _ = buf.WriteString("HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_ = buf.Flush()
		_, _ = io.Copy(io.Discard, buf)
	}))
	defer backend.Close()

	limits := &sharesLimits{}
	limits.reload(1, 1, 1)
	proxySvc := newSharesProxy(t, limits)
	proxySvc.EXPECT().GetTarget(mock.Anything, appHost).
		Return(&domain.ProxyTarget{Host: "127.0.0.1", Port: backend.Listener.Addr().(*net.TCPAddr).Port, Scheme: "http"}, nil)
	proxySvc.EXPECT().TrackInFlight(mock.Anything).Return(func() {})
	handler := NewHandler(proxySvc, nil, testLogger())
	done := make(chan struct{}, 1)
	front := httptest.NewServer(publicPeer(handler, done))
	defer front.Close()

	conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", front.Listener.Addr().String())
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(shareWait)))
	_, err = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: "+appHost+"\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
	require.NoError(t, err)
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusSwitchingProtocols, resp.StatusCode)

	refused := httptest.NewRecorder()
	handler.ServeHTTP(refused, shareRequest(clientA, appHost, ""))
	assert.Equal(t, http.StatusTooManyRequests, refused.Code)

	require.NoError(t, conn.Close())
	select {
	case <-done:
	case <-time.After(shareWait):
		require.Fail(t, "the upgraded request did not end with its connection")
	}
	assert.Zero(t, handler.activeConns.Load())
	assert.Zero(t, handler.clients.Len())
	assert.Zero(t, handler.hosts.Len())
}

func TestShares_HTTP2StreamsOfOneConnection(t *testing.T) {
	f := newSharesFixture(t, 10, 3, 0)
	var (
		mu    sync.Mutex
		peers = map[string]bool{}
	)
	front := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		peers[r.RemoteAddr] = true
		mu.Unlock()
		publicPeer(f.handler, nil).ServeHTTP(w, r)
	}))
	front.EnableHTTP2 = true
	front.StartTLS()
	// Held streams end before the server closes, also when the test fails.
	t.Cleanup(front.Close)
	t.Cleanup(f.releaseAll)

	get := func(mode string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, front.URL, nil)
		if !assert.NoError(t, err) {
			return 0
		}
		req.Host = appHost
		req.Header.Set("X-Test", mode)
		resp, err := front.Client().Do(req)
		if !assert.NoError(t, err) {
			return 0
		}
		defer resp.Body.Close()
		assert.Equal(t, 2, resp.ProtoMajor)
		return resp.StatusCode
	}
	require.Equal(t, http.StatusOK, get(""), "connection established")
	for range 3 {
		f.holdSent(func() int {
			code := get("hold")
			assert.Equal(t, http.StatusOK, code)
			return code
		})
	}

	assert.Equal(t, http.StatusTooManyRequests, get(""))
	mu.Lock()
	assert.Len(t, peers, 1, "every stream used one connection")
	mu.Unlock()

	f.releaseAll()
}
