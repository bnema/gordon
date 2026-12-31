package traffic

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

func TestManagementHostsNeedAnExplicitEntryPoint(t *testing.T) {
	smart := func(address string, routes bool) EntryPointConfig {
		return EntryPointConfig{Address: address, Protocol: domain.EntryPointProtocolSmartTCP, HTTPRoutes: routes}
	}
	cases := map[string]struct {
		entryPoints map[string]EntryPointConfig
		serves      []string
		refused     bool
	}{
		"ambiguous":          {entryPoints: map[string]EntryPointConfig{"a": smart(":1", false), "b": smart(":2", false)}, refused: true},
		"ambiguous, opt-in":  {entryPoints: map[string]EntryPointConfig{"a": smart(":1", false), "b": smart(":2", true)}, serves: []string{"b"}},
		"ambiguous, two":     {entryPoints: map[string]EntryPointConfig{"a": smart(":1", true), "b": smart(":2", true), "c": smart(":3", false)}, serves: []string{"a", "b"}},
		"single, any name":   {entryPoints: map[string]EntryPointConfig{"public": smart(":1", false)}, serves: []string{"public"}},
		"edge among several": {entryPoints: map[string]EntryPointConfig{"edge": smart(":1", false), "b": smart(":2", false)}, serves: []string{"edge"}},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			var serves []string
			for _, entryPoint := range sortedKeys(tc.entryPoints) {
				if ServesHTTPRoutes(tc.entryPoints, entryPoint) {
					serves = append(serves, entryPoint)
				}
			}
			assert.Equal(t, tc.serves, serves)

			input := Input{EntryPoints: tc.entryPoints, ManagementHosts: []string{"", "gordon.example.com"}}
			_, err := Build(input)
			if tc.refused {
				require.ErrorContains(t, err, "a, b")
				require.ErrorContains(t, err, "http_routes = true")
				input.ManagementHosts = []string{"", ""}
				_, err = Build(input)
			} else if err == nil {
				input.Routes = []domain.Route{{Domain: "app.example.com"}}
				_, err = Build(input)
			}
			require.NoError(t, err)
		})
	}
}
