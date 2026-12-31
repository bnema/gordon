package traffic

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/bnema/gordon/internal/domain"
)

// One client that never finishes its request must not delay a reload, hold the
// manager locks, or keep shutdown past its deadline.
func TestStalledRequestDoesNotBlockReload(t *testing.T) {
	const (
		// retirement is how long a replaced server may keep its requests: a
		// call that waited for the stalled one takes that long.
		retirement = 30 * time.Second
		prompt     = retirement / 2
		wait       = 5 * time.Second
	)
	closed := func(t *testing.T, conn net.Conn, reader *bufio.Reader, msg string) {
		t.Helper()
		require.NoError(t, conn.SetReadDeadline(time.Now().Add(wait)))
		_, err := reader.ReadByte()
		require.Error(t, err, msg)
		require.NotErrorIs(t, err, os.ErrDeadlineExceeded, msg)
	}
	stalled := func(t *testing.T) (*Manager, domain.TrafficGraph, net.Conn) {
		t.Helper()
		manager := NewManager()
		graph := smartTCPGraph(t, freeTCPAddress(t), nil, nil)
		graph.Options.TCP.DrainTimeout = retirement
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
		select {
		case <-entered:
		case <-time.After(wait):
			require.Fail(t, "the request did not reach the server")
		}
		return manager, graph, conn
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
		manager, _, conn := stalled(t)
		start := time.Now()
		manager.SetSmartTCPHTTPServer("edge", http.NotFoundHandler(), nil)
		require.Less(t, time.Since(start), prompt)
		shutdown(t, manager)
		closed(t, conn, bufio.NewReader(conn), "shutdown closes the connection of the replaced server")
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
		manager, graph, conn := stalled(t)
		start := time.Now()
		require.NoError(t, manager.Apply(t.Context(), &domain.TrafficGraph{Options: graph.Options}))
		manager.Status()
		require.Less(t, time.Since(start), prompt)
		shutdown(t, manager)
		closed(t, conn, bufio.NewReader(conn), "the connection of the removed entrypoint is closed")
	})
}
