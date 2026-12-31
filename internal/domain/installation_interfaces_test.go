package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestInstallationInterfacesCheckSpec(t *testing.T) {
	owned := NewInstallationInterfaces(map[string]EntryPointListener{
		"edge": {Address: ":443", Protocol: EntryPointProtocolSmartTCP},
		"mux":  {Address: ":8443", Protocol: EntryPointProtocolTLSMux},
		"game": {Address: ":25565", Protocol: EntryPointProtocolTCP},
		"db":   {Address: ":5432", Protocol: EntryPointProtocolTCP},
		"dns":  {Address: ":53", Protocol: EntryPointProtocolUDP},
	})
	owned.OwnHost("Gordon.Example.com:5000", "server.gordon_domain")
	owned.OwnHost(" ci.example.com. ", "server.ci_domain")
	owned.OwnHost("", "server.registry_domain")
	owned.OwnPassthroughSNI("raw.example.com", "raw")
	owned.OwnPassthroughSNI("*.tenant.example.com", "tenant")
	owned.OwnEntryPoint("db", "postgres")
	owned.OwnEntryPoint("dns", "resolver")

	http := func(host string) AppService { return AppService{HTTP: []AppHTTPInterface{{Host: host, Port: 80}}} }
	tcp := func(entryPoint, publish string) AppService {
		return AppService{TCP: []AppTCPInterface{{Entrypoint: entryPoint, Port: 1, Publish: publish}}}
	}
	for name, tc := range map[string]struct {
		service AppService
		want    error
	}{
		"free host":            {http("blog.example.com"), nil},
		"free entrypoint":      {tcp("game", ":25565"), nil},
		"gordon domain":        {http("gordon.example.com"), ErrAppReservationConflict},
		"ci domain":            {http("ci.example.com"), ErrAppReservationConflict},
		"passthrough":          {http("raw.example.com"), ErrAppReservationConflict},
		"wildcard passthrough": {http("a.tenant.example.com"), ErrAppReservationConflict},
		"routed entrypoint":    {tcp("db", ":5432"), ErrAppReservationConflict},
		"tcp on smart_tcp":     {tcp("edge", ":443"), ErrInvalidAppSpec},
		"tcp on tls_mux":       {tcp("mux", ":8443"), ErrInvalidAppSpec},
		"unknown entrypoint":   {tcp("nope", ":1"), ErrInvalidAppSpec},
		"routed udp": {AppService{UDP: []AppUDPInterface{{Entrypoint: "dns", Port: 53, Publish: ":53"}}},
			ErrAppReservationConflict},
		"internal host is never published": {AppService{HTTP: []AppHTTPInterface{{Host: "ci.example.com", Port: 80, Visibility: "internal"}}}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			require.ErrorIs(t, owned.CheckSpec(AppSpec{Name: "app", Services: []AppService{tc.service}}), tc.want)
		})
	}
	var none *InstallationInterfaces
	require.NoError(t, none.CheckSpec(AppSpec{Services: []AppService{http("ci.example.com")}}))
}
