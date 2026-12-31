package domain_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"

	"github.com/bnema/gordon/internal/domain"
)

func TestAppPrivateNetworkName_DerivesFromUUIDNotName(t *testing.T) {
	first := domain.AppPrivateNetworkName("gordon", "app-1")
	second := domain.AppPrivateNetworkName("gordon", "app-2")
	assert.NotEqual(t, first, second, "distinct incarnations must not share a network")
	assert.Equal(t, first, domain.AppPrivateNetworkName("gordon", "app-1"), "derivation is deterministic for recovery")
	assert.NotEqual(t, "default", first)
	assert.NotEqual(t, "bridge", first)

	// Same public name, new incarnation UUID: a different network.
	reused := domain.AppPrivateNetworkName("gordon", "app-9")
	assert.NotEqual(t, first, reused, "name reuse must not reattach the old network")
}

func TestAppPrivateNetworkName_AppliesDefaultPrefix(t *testing.T) {
	assert.Equal(t,
		domain.AppPrivateNetworkName("gordon", "app-1"),
		domain.AppPrivateNetworkName("", "app-1"),
	)
}

func TestAppSharedNetworkName_StablePerDeclaration(t *testing.T) {
	assert.Equal(t, domain.AppSharedNetworkName("gordon", "db"), domain.AppSharedNetworkName("gordon", "db"))
	assert.NotEqual(t, domain.AppSharedNetworkName("gordon", "db"), domain.AppSharedNetworkName("gordon", "cache"))
}

func TestNetworkOwnedBy_RequiresEveryExpectedLabel(t *testing.T) {
	expected := domain.AppPrivateNetworkLabels("blog", "app-1")
	assert.True(t, domain.NetworkOwnedBy(expected, expected))
	assert.True(t, domain.NetworkOwnedBy(map[string]string{
		domain.LabelManaged:        "true",
		domain.LabelApp:            "blog",
		domain.LabelAppNetworkRole: domain.AppNetworkRolePrivate,
		domain.LabelAppID:          "app-1",
		"extra":                    "tolerated",
	}, expected))
	assert.False(t, domain.NetworkOwnedBy(map[string]string{domain.LabelManaged: "true"}, expected))
	assert.False(t, domain.NetworkOwnedBy(nil, expected))
	assert.False(t, domain.NetworkOwnedBy(expected, nil), "empty expectation is never proof of ownership")
	assert.False(t, domain.NetworkOwnedBy(map[string]string{
		domain.LabelManaged:        "true",
		domain.LabelApp:            "blog",
		domain.LabelAppNetworkRole: domain.AppNetworkRolePrivate,
		domain.LabelAppID:          "app-2",
	}, expected), "a different incarnation is foreign")
}

func TestAppServiceSharedNetworks_FiltersAndDeduplicates(t *testing.T) {
	spec := domain.AppSpec{
		Name: "blog",
		Networks: []domain.AppSharedNetwork{
			{Network: "db", Services: []string{"web", "worker"}},
			{Network: "cache", Services: []string{"worker"}},
			{Network: "db", Services: []string{"web"}},
		},
	}
	web := domain.AppServiceSharedNetworks(spec, "web")
	assert.Equal(t, []domain.AppSharedNetwork{{Network: "db", Services: []string{"web", "worker"}}}, web)

	worker := domain.AppServiceSharedNetworks(spec, "worker")
	assert.Len(t, worker, 2)
	assert.Equal(t, "db", worker[0].Network)
	assert.Equal(t, "cache", worker[1].Network)

	assert.Empty(t, domain.AppServiceSharedNetworks(spec, "absent"))
}

func TestAppServiceNetworkName(t *testing.T) {
	long := strings.Repeat("a", 40)
	tests := []struct {
		name, app, service, want string
	}{
		{"normal", "blog", "db", "blog--db"},
		{"dots and underscores", "blog", "my.db_1", "blog--my-db-1"},
		{"exactly 63", long, strings.Repeat("b", 21), long + "--" + strings.Repeat("b", 21)},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.AppServiceNetworkName(tc.app, tc.service))
		})
	}
}

func TestAppServiceNetworkName_Truncates(t *testing.T) {
	label := `^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`
	tests := []struct {
		name, app, first, second string
	}{
		{"differ at the end", strings.Repeat("a", 40), strings.Repeat("b", 40) + "1", strings.Repeat("b", 40) + "2"},
		{"cut after separator", strings.Repeat("a", 53), "database-one", "database-two"},
		{"cut on a hyphen", strings.Repeat("a", 40), "bbbbbbbbbbb-cccccccccc1", "bbbbbbbbbbb-cccccccccc2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			first := domain.AppServiceNetworkName(tc.app, tc.first)
			second := domain.AppServiceNetworkName(tc.app, tc.second)
			assert.NotEqual(t, first, second)
			assert.Equal(t, first, domain.AppServiceNetworkName(tc.app, tc.first))
			for _, name := range []string{first, second} {
				assert.LessOrEqual(t, len(name), 63)
				assert.Regexp(t, label, name)
				assert.Regexp(t, `[a-z0-9]-[0-9a-f]{8}$`, name)
				assert.LessOrEqual(t, strings.Count(name, "--"), 1)
				assert.NotRegexp(t, `--[0-9a-f]{8}$`, name)
			}
		})
	}
}

func TestAppServiceNetworkName_UnambiguousAcrossApps(t *testing.T) {
	assert.NotEqual(t, domain.AppServiceNetworkName("a-b", "c"), domain.AppServiceNetworkName("a", "b-c"))
}

func TestSharedNetworkNames(t *testing.T) {
	tests := []struct {
		name       string
		membership domain.AppSharedNetwork
		want       []string
	}{
		{"no alias", domain.AppSharedNetwork{Services: []string{"db"}}, []string{"blog--db"}},
		{
			"one service",
			domain.AppSharedNetwork{Services: []string{"db"}, Aliases: []string{"primary", "blog--db", "primary", "db"}},
			[]string{"blog--db", "primary", "db"},
		},
		{
			"several services",
			domain.AppSharedNetwork{Services: []string{"db", "web"}, Aliases: []string{"primary"}},
			[]string{"blog--db"},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, domain.SharedNetworkNames("blog", "db", tc.membership))
		})
	}
}
