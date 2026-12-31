package traffic

import (
	"context"
	"crypto/tls"
	"errors"
	"maps"
	"net"
	"net/http"
	"time"

	"github.com/bnema/gordon/internal/adapters/in/http/httphelper"
	"github.com/bnema/gordon/internal/domain"
)

type SmartTCPHTTPServerConfig struct {
	Handler   http.Handler
	Protocols *http.Protocols
}

type SmartTCPTLSServerConfig struct {
	Handler   http.Handler
	TLSConfig *tls.Config
}

type smartHTTPServers map[string]SmartTCPHTTPServerConfig
type smartTLSServers map[string]SmartTCPTLSServerConfig

func (m *Manager) SetSmartTCPHTTPServer(entryPoint string, handler http.Handler, protocols *http.Protocols) {
	m.mu.Lock()
	current := m.loadSmartHTTPServers()
	next := make(smartHTTPServers, len(current)+1)
	maps.Copy(next, current)
	if handler == nil {
		delete(next, entryPoint)
	} else {
		next[entryPoint] = SmartTCPHTTPServerConfig{Handler: handler, Protocols: cloneHTTPProtocols(protocols)}
	}
	m.smartHTTPServers.Store(next)
	runtimes := m.smartTCPRuntimesLocked(entryPoint)
	m.mu.Unlock()
	for _, runtime := range runtimes {
		runtime.refreshSmartTCPHTTPServer(entryPoint)
	}
}

func cloneHTTPProtocols(protocols *http.Protocols) *http.Protocols {
	if protocols == nil {
		return nil
	}
	clone := *protocols
	return &clone
}

func (m *Manager) SetSmartTCPTLSServer(entryPoint string, handler http.Handler, tlsConfig *tls.Config) {
	m.mu.Lock()
	current := m.loadSmartTLSServers()
	next := make(smartTLSServers, len(current)+1)
	maps.Copy(next, current)
	if handler == nil || tlsConfig == nil {
		delete(next, entryPoint)
	} else {
		next[entryPoint] = SmartTCPTLSServerConfig{Handler: handler, TLSConfig: tlsConfig.Clone()}
	}
	m.smartTLSServers.Store(next)
	runtimes := m.smartTCPRuntimesLocked(entryPoint)
	m.mu.Unlock()
	for _, runtime := range runtimes {
		runtime.refreshSmartTCPTLSServer(entryPoint)
	}
}

func (m *Manager) smartTCPRuntimesLocked(entryPoint string) []*entryPointRuntime {
	runtimes := make([]*entryPointRuntime, 0, len(m.listeners))
	for _, runtime := range m.listeners {
		snapshot := runtime.entryPointSnapshot()
		if snapshot.Name == entryPoint && snapshot.Protocol == domain.EntryPointProtocolSmartTCP {
			runtimes = append(runtimes, runtime)
		}
	}
	return runtimes
}

func (m *Manager) smartHTTPServer(entryPoint string) (SmartTCPHTTPServerConfig, bool) {
	config, ok := m.loadSmartHTTPServers()[entryPoint]
	return config, ok
}

func (m *Manager) smartTLSServer(entryPoint string) (SmartTCPTLSServerConfig, bool) {
	config, ok := m.loadSmartTLSServers()[entryPoint]
	return config, ok
}

func (m *Manager) loadSmartHTTPServers() smartHTTPServers {
	value := m.smartHTTPServers.Load()
	if value == nil {
		return smartHTTPServers{}
	}
	return value.(smartHTTPServers)
}

func (m *Manager) loadSmartTLSServers() smartTLSServers {
	value := m.smartTLSServers.Load()
	if value == nil {
		return smartTLSServers{}
	}
	return value.(smartTLSServers)
}

func (r *entryPointRuntime) startSmartTCPHTTPServers(entryPoint domain.EntryPoint) {
	if entryPoint.Protocol != domain.EntryPointProtocolSmartTCP {
		return
	}
	if config, ok := r.manager.smartHTTPServer(entryPoint.Name); ok && config.Handler != nil {
		r.replaceSmartTCPHTTPServer(entryPoint, config)
	}
	if config, ok := r.manager.smartTLSServer(entryPoint.Name); ok && config.Handler != nil && config.TLSConfig != nil {
		r.replaceSmartTCPTLSServer(entryPoint, config)
	}
}

func (r *entryPointRuntime) refreshSmartTCPHTTPServer(entryPointName string) {
	entryPoint := r.entryPointSnapshot()
	if entryPoint.Name != entryPointName || entryPoint.Protocol != domain.EntryPointProtocolSmartTCP {
		return
	}
	config, ok := r.manager.smartHTTPServer(entryPointName)
	if !ok || config.Handler == nil {
		r.retireSmartTCPHTTPServer()
		return
	}
	r.replaceSmartTCPHTTPServer(entryPoint, config)
}

func (r *entryPointRuntime) refreshSmartTCPTLSServer(entryPointName string) {
	entryPoint := r.entryPointSnapshot()
	if entryPoint.Name != entryPointName || entryPoint.Protocol != domain.EntryPointProtocolSmartTCP {
		return
	}
	config, ok := r.manager.smartTLSServer(entryPointName)
	if !ok || config.Handler == nil || config.TLSConfig == nil {
		r.retireSmartTCPTLSServer()
		return
	}
	r.replaceSmartTCPTLSServer(entryPoint, config)
}

func (r *entryPointRuntime) replaceSmartTCPHTTPServer(entryPoint domain.EntryPoint, config SmartTCPHTTPServerConfig) {
	r.smartHTTPReplaceMu.Lock()
	defer r.smartHTTPReplaceMu.Unlock()
	if r.isClosed() {
		return
	}
	listener := newTLSHTTPListener(r.listener.Addr())
	server := newEntryPointHTTPServer(config.Handler, r.manager.httpOptions())
	listener.drain = httphelper.TrackHTTPDrain(server)
	server.Protocols = config.Protocols
	done := make(chan struct{})
	r.mu.Lock()
	oldListener := r.smartHTTPListener
	oldServer := r.smartHTTPServer
	oldDone := r.smartHTTPDone
	if r.isClosed() {
		r.mu.Unlock()
		_ = listener.Close()
		return
	}
	r.smartHTTPListener = listener
	r.smartHTTPServer = server
	r.smartHTTPDone = done
	r.mu.Unlock()
	go func() {
		defer close(done)
		if err := server.Serve(listener); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			trafficWarn(r.ctx).Err(err).Str("entrypoint", entryPoint.Name).Msg("smart tcp http server stopped with error")
		}
	}()
	r.retireHTTPServer(oldListener, oldServer, oldDone, "smart_tcp HTTP")
}

func (r *entryPointRuntime) replaceSmartTCPTLSServer(entryPoint domain.EntryPoint, config SmartTCPTLSServerConfig) {
	r.smartTLSReplaceMu.Lock()
	defer r.smartTLSReplaceMu.Unlock()
	if r.isClosed() {
		return
	}
	listener := newTLSHTTPListener(r.listener.Addr())
	server := newEntryPointHTTPServer(config.Handler, r.manager.httpOptions())
	listener.drain = httphelper.TrackHTTPDrain(server)
	server.TLSConfig = config.TLSConfig.Clone()
	done := make(chan struct{})
	r.mu.Lock()
	oldListener := r.smartTLSListener
	oldServer := r.smartTLSServer
	oldDone := r.smartTLSDone
	if r.isClosed() {
		r.mu.Unlock()
		_ = listener.Close()
		return
	}
	r.smartTLSListener = listener
	r.smartTLSServer = server
	r.smartTLSDone = done
	r.mu.Unlock()
	go func() {
		defer close(done)
		if err := server.ServeTLS(listener, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) && !errors.Is(err, net.ErrClosed) {
			trafficWarn(r.ctx).Err(err).Str("entrypoint", entryPoint.Name).Msg("smart tcp https server stopped with error")
		}
	}()
	r.retireHTTPServer(oldListener, oldServer, oldDone, "smart_tcp HTTPS")
}

func (r *entryPointRuntime) stopSmartTCPHTTPServer(ctx context.Context, drainTimeout time.Duration) {
	// Not held while draining: a second stop must reach its own deadline.
	r.smartHTTPReplaceMu.Lock()
	listener, server, done := r.takeSmartTCPHTTPServer()
	r.smartHTTPReplaceMu.Unlock()
	stopHTTPServer(ctx, listener, server, done, drainTimeout, "smart_tcp HTTP")
}

func (r *entryPointRuntime) retireSmartTCPHTTPServer() {
	r.smartHTTPReplaceMu.Lock()
	defer r.smartHTTPReplaceMu.Unlock()
	listener, server, done := r.takeSmartTCPHTTPServer()
	r.retireHTTPServer(listener, server, done, "smart_tcp HTTP")
}

func (r *entryPointRuntime) takeSmartTCPHTTPServer() (*tlsHTTPListener, *http.Server, chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	listener, server, done := r.smartHTTPListener, r.smartHTTPServer, r.smartHTTPDone
	r.smartHTTPListener, r.smartHTTPServer, r.smartHTTPDone = nil, nil, nil
	return listener, server, done
}

func (r *entryPointRuntime) stopSmartTCPTLSServer(ctx context.Context, drainTimeout time.Duration) {
	// Not held while draining: a second stop must reach its own deadline.
	r.smartTLSReplaceMu.Lock()
	listener, server, done := r.takeSmartTCPTLSServer()
	r.smartTLSReplaceMu.Unlock()
	stopHTTPServer(ctx, listener, server, done, drainTimeout, "smart_tcp HTTPS")
}

func (r *entryPointRuntime) retireSmartTCPTLSServer() {
	r.smartTLSReplaceMu.Lock()
	defer r.smartTLSReplaceMu.Unlock()
	listener, server, done := r.takeSmartTCPTLSServer()
	r.retireHTTPServer(listener, server, done, "smart_tcp HTTPS")
}

func (r *entryPointRuntime) takeSmartTCPTLSServer() (*tlsHTTPListener, *http.Server, chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	listener, server, done := r.smartTLSListener, r.smartTLSServer, r.smartTLSDone
	r.smartTLSListener, r.smartTLSServer, r.smartTLSDone = nil, nil, nil
	return listener, server, done
}

// retireHTTPServer stops a replaced or removed HTTP server. New connections
// already go elsewhere, so the drain runs in the background: a client that
// holds a request open must not delay a reload, nor run it under the manager
// locks. The drain outlives r.ctx; when the entrypoint itself stops, stop()
// closes the remaining connections at its own deadline, which ends the drain.
func (r *entryPointRuntime) retireHTTPServer(listener *tlsHTTPListener, server *http.Server, done chan struct{}, component string) {
	if listener == nil || server == nil || done == nil {
		return
	}
	_ = listener.Close()
	drainTimeout := effectiveTCPOptions(snapshotTCPOptions(r.manager.snapshot.Load())).DrainTimeout
	go stopHTTPServer(context.WithoutCancel(r.ctx), listener, server, done, drainTimeout, component)
}

func stopHTTPServer(ctx context.Context, listener *tlsHTTPListener, server *http.Server, done chan struct{}, drainTimeout time.Duration, component string) {
	if listener == nil || server == nil || done == nil {
		return
	}
	_ = listener.Close()
	if drainTimeout <= 0 {
		drainTimeout = defaultTCPOptions().DrainTimeout
	}
	shutdownCtx, cancel := context.WithTimeout(ctx, drainTimeout)
	defer cancel()
	listener.drain.Shutdown(shutdownCtx, server, component)
	select {
	case <-done:
	case <-shutdownCtx.Done():
	}
}
