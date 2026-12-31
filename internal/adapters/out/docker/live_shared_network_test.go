//go:build live

package docker

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// liveHelperSleep outlives the 5 minute context of liveRuntime, so a helper
// never exits under a poll. The test cleanup removes it.
const liveHelperSleep = "600"

// TestLiveRuntime_SharedMembershipAndDetachment proves cross-app traffic is
// possible only for services explicitly enrolled in the same shared
// network, and that unrelated services stay detached.
func TestLiveRuntime_SharedMembershipAndDetachment(t *testing.T) {
	runtime, ctx := liveRuntime(t)
	netA := liveProbeNetwork(t, runtime, ctx)
	netB := liveProbeNetwork(t, runtime, ctx)

	sharedName := liveName("gordon-live-shared")
	require.NoError(t, runtime.CreateNetwork(ctx, sharedName, domain.NetworkConfig{
		Driver: "bridge", Labels: domain.AppSharedNetworkLabels("live-shared"),
	}))
	t.Cleanup(func() {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = runtime.RemoveNetwork(cleanup, sharedName)
	})

	listenerName := liveName("live-shared-listener")
	listener := liveCreate(t, runtime, ctx, &domain.ContainerConfig{
		Image: liveImage, Name: listenerName, NetworkMode: netA,
		Entrypoint: []string{"sh", "-c", "while true; do nc -l -p 9100 >/dev/null 2>&1; done"},
		AutoRemove: false,
	})
	require.NoError(t, runtime.ConnectContainerToNetwork(ctx, listener.ID, sharedName, nil))

	// Enrolled on the shared network from another app network.
	enrolled := liveCreate(t, runtime, ctx, &domain.ContainerConfig{
		Image: liveImage, Name: liveName("live-shared-enrolled"), NetworkMode: netB,
		Entrypoint: []string{"sleep", liveHelperSleep}, AutoRemove: false,
	})
	require.NoError(t, runtime.ConnectContainerToNetwork(ctx, enrolled.ID, sharedName, nil))

	// An unrelated service on the same app network but NOT enrolled.
	outsider := liveCreate(t, runtime, ctx, &domain.ContainerConfig{
		Image: liveImage, Name: liveName("live-shared-outsider"), NetworkMode: netB,
		Entrypoint: []string{"sleep", liveHelperSleep}, AutoRemove: false,
	})

	probe := []string{"sh", "-c", "nc -z -w 3 " + listenerName + " 9100"}

	require.Eventually(t, func() bool {
		result, err := runtime.ExecInContainer(ctx, enrolled.ID, probe)
		return err == nil && result.ExitCode == 0
	}, 60*time.Second, 2*time.Second, "an enrolled service must reach the peer through the shared network")

	result, err := runtime.ExecInContainer(ctx, outsider.ID, probe)
	require.NoError(t, err, "the exec itself must run; a transport error is not proof of isolation")
	assert.NotZero(t, result.ExitCode, "an unrelated service must not reach a peer it is not enrolled with")
}

// TestLiveRuntime_SharedNetworkNames proves that two services named db on one
// shared network are reachable only by app-qualified name or alias there,
// while the bare name keeps resolving inside each app's private network.
func TestLiveRuntime_SharedNetworkNames(t *testing.T) {
	runtime, ctx := liveRuntime(t)
	netBlog := liveProbeNetwork(t, runtime, ctx)
	netShop := liveProbeNetwork(t, runtime, ctx)
	netOther := liveProbeNetwork(t, runtime, ctx)
	shared := liveProbeNetwork(t, runtime, ctx)

	start := func(private, hostname, service string, names []string) *domain.Container {
		created := liveCreate(t, runtime, ctx, &domain.ContainerConfig{
			Image: liveImage, Name: liveName("live-names-" + hostname), NetworkMode: private,
			Hostname: hostname, Aliases: []string{service},
			Entrypoint: []string{"sleep", liveHelperSleep}, AutoRemove: false,
		})
		require.NoError(t, runtime.ConnectContainerToNetwork(ctx, created.ID, shared, names))
		return created
	}
	blogDB := start(netBlog, "blog--db", "db", []string{"blog--db", "blog-primary"})
	start(netShop, "shop--db", "db", []string{"shop--db", "shop-primary"})
	blogWeb := start(netBlog, "blog--web", "web", []string{"blog--web"})
	outsideApp := start(netOther, "other--web", "web", []string{"other--web"})

	// An exec failure is never proof that a name does not resolve.
	lookup := func(from *domain.Container, name string) (bool, error) {
		result, err := runtime.ExecInContainer(ctx, from.ID, []string{"getent", "hosts", name})
		if err != nil {
			return false, err
		}
		return result.ExitCode == 0, nil
	}
	requireLookup := func(from *domain.Container, name string, want bool, msg string) {
		got, err := lookup(from, name)
		require.NoError(t, err)
		assert.Equal(t, want, got, msg)
	}
	// One deadline covers the convergence of every name.
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		for _, name := range []string{"blog--db", "blog-primary", "shop--db", "shop-primary"} {
			ok, err := lookup(outsideApp, name)
			assert.NoError(c, err, name)
			assert.True(c, ok, name)
		}
	}, 60*time.Second, 2*time.Second)
	requireLookup(outsideApp, "db", false, "the bare name must not be published on the shared network")
	requireLookup(blogWeb, "db", true, "the bare name resolves inside the app")

	require.NoError(t, runtime.StopContainer(ctx, blogDB.ID, time.Second))
	require.Eventually(t, func() bool {
		ok, err := lookup(blogWeb, "db")
		return err == nil && !ok
	}, 30*time.Second, time.Second, "a stopped own db must not fall through to another app")
	requireLookup(blogWeb, "shop--db", true, "the other app stays reachable by its qualified name")
}
