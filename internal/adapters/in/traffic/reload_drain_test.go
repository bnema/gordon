package traffic

import (
	"bufio"
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// One client that never finishes its request must not delay a reload, hold the
// manager locks, or keep shutdown past its deadline.
func TestStalledRequestDoesNotBlockReload(t *testing.T) {
	const prompt = 2 * time.Second
	stalled := func(t *testing.T) (*Manager, domain.TrafficGraph, *bufio.Reader) {
		t.Helper()
		manager := NewManager()
		graph := smartTCPGraph(t, freeTCPAddress(t), nil, nil)
		graph.Options.TCP.DrainTimeout = 30 * time.Second
		entered := make(chan struct{}, 1)
		manager.SetSmartTCPHTTPServer("edge", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			entered <- struct{}{}
			<-r.Context().Done()
		}), nil)
		require.NoError(t, manager.Apply(t.Context(), &graph))
		conn := dialTCP(t, graph.EntryPoints[0].Address)
		t.Cleanup(func() { _ = conn.Close() })
		_, err := conn.Write([]byte("GET / HTTP/1.1\r\nHost: app.example.com\r\n\r\n"))
		require.NoError(t, err)
		<-entered
		return manager, graph, bufio.NewReader(conn)
	}
	shutdown := func(t *testing.T, manager *Manager) {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		start := time.Now()
		require.NoError(t, manager.Shutdown(ctx))
		require.Less(t, time.Since(start), prompt, "shutdown keeps its own deadline")
	}

	t.Run("handler replaced", func(t *testing.T) {
		manager, _, reader := stalled(t)
		start := time.Now()
		manager.SetSmartTCPHTTPServer("edge", http.NotFoundHandler(), nil)
		require.Less(t, time.Since(start), prompt)
		shutdown(t, manager)
		_, err := reader.ReadByte()
		require.Error(t, err, "shutdown closes the connection of the replaced server")
	})
	t.Run("entrypoint renamed", func(t *testing.T) {
		manager, graph, _ := stalled(t)
		manager.SetSmartTCPHTTPServer("renamed", http.NotFoundHandler(), nil)
		graph.EntryPoints[0].Name = "renamed"
		graph.Routers[0].EntryPoint = "renamed"
		start := time.Now()
		require.NoError(t, manager.Apply(t.Context(), &graph))
		manager.Status()
		require.Less(t, time.Since(start), prompt)
		shutdown(t, manager)
	})
	t.Run("entrypoint removed", func(t *testing.T) {
		manager, graph, reader := stalled(t)
		start := time.Now()
		require.NoError(t, manager.Apply(t.Context(), &domain.TrafficGraph{Options: graph.Options}))
		manager.Status()
		require.Less(t, time.Since(start), prompt)
		shutdown(t, manager)
		_, err := reader.ReadByte()
		require.Error(t, err)
	})
}
