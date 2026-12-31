package app

import (
	"context"
	"maps"
	"sync"

	"github.com/bnema/gordon/internal/boundaries/out"
	"github.com/bnema/gordon/internal/domain"
)

// publicTLSHosts adds the served hosts to those covered by public
// certificates, without network I/O and without waiting for a running
// reconciliation.
type publicTLSHosts interface {
	AddRouteHosts()
}

// appCertificates keeps public TLS in step with the published app hosts. A nil
// value, as when ACME is disabled, does nothing.
type appCertificates struct {
	tls publicTLSHosts
	// hosts reads the published app hosts.
	hosts func() []out.AppHost
	// reconcile requests a background reconciliation and never waits for it.
	reconcile func(context.Context)

	mu      sync.Mutex
	started bool
	// served is the certificate host set of the last publication. Only a host
	// missing from it needs to be added: public TLS removes hosts on its own.
	served map[string]struct{}
	// known are the hosts a reconciliation already read or was asked for. A
	// host that disappears and comes back, as with a crash loop, stays known
	// and causes no new ACME order.
	known map[string]struct{}
}

func newAppCertificates(tls publicTLSHosts, hosts func() []out.AppHost, reconcile func(context.Context)) *appCertificates {
	return &appCertificates{tls: tls, hosts: hosts, reconcile: reconcile, known: map[string]struct{}{}}
}

// published follows one replacement of the live host index. The caller must
// not hold the index lock: public TLS takes it while holding its own.
func (a *appCertificates) published(ctx context.Context) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	served := a.certificateHosts()
	added := false
	for host := range served {
		if _, ok := a.served[host]; !ok {
			added = true
		}
	}
	a.served = served
	if !added {
		return
	}
	// A host that comes back is added again: a reconciliation may have removed
	// it while it was away.
	a.tls.AddRouteHosts()
	if !a.started {
		return
	}
	known := len(a.known)
	maps.Copy(a.known, served)
	if len(a.known) > known {
		a.reconcile(ctx)
	}
}

// start allows reconciliation requests. The caller must run a reconciliation
// afterwards: it covers the hosts published until now.
func (a *appCertificates) start() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.started = true
	maps.Copy(a.known, a.certificateHosts())
}

func (a *appCertificates) certificateHosts() map[string]struct{} {
	hosts := map[string]struct{}{}
	for _, host := range a.hosts() {
		if host.TLSMode != domain.AppTLSNever {
			hosts[host.Host] = struct{}{}
		}
	}
	return hosts
}

// startingRuntime marks the start of the public TLS runtime: its first
// reconciliation is the one that runs once the listeners are bound.
type startingRuntime struct {
	publicTLSRuntime
	certificates *appCertificates
}

func (r startingRuntime) Reconcile(ctx context.Context) error {
	r.certificates.start()
	return r.publicTLSRuntime.Reconcile(ctx)
}
