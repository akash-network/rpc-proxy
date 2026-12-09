package proxy

import (
	"context"
	"io"
	"log/slog"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/akash-network/rpc-proxy/internal/config"
	"github.com/akash-network/rpc-proxy/internal/seed"
)

func TestRPCSubscriptionSurvivesRequestTimeout(t *testing.T) {
	upgrader := websocket.Upgrader{}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer conn.Close()
		for {
			kind, msg, err := conn.ReadMessage()
			if err != nil {
				return
			}
			if conn.WriteMessage(kind, msg) != nil {
				return
			}
		}
	}))
	defer upstream.Close()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewRPCProxy(nil, config.HealthConfig{
		ProxyRequestTimeout: 100 * time.Millisecond,
	}, logger, NewRoundRobin(logger), nil)
	require.NoError(t, p.doUpdate([]seed.Node{healthyNode("node", upstream.URL)}))
	srv := httptest.NewServer(p)
	defer srv.Close()

	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/rpc/websocket", nil)
	if resp != nil {
		defer resp.Body.Close()
	}
	require.NoError(t, err)
	defer conn.Close()

	time.Sleep(300 * time.Millisecond)
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(time.Second)))
	require.NoError(t, conn.WriteMessage(websocket.TextMessage, []byte("block 101")))
	_, msg, err := conn.ReadMessage()
	require.NoError(t, err, "the request deadline must end at the successful upgrade")
	require.Equal(t, "block 101", string(msg))
}

func TestRPCSubscriptionHandshakeRemainsBounded(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	defer upstream.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewRPCProxy(nil, config.HealthConfig{
		ProxyRequestTimeout: 50 * time.Millisecond,
		EjectionThreshold:   1,
		EjectionCooldown:    time.Minute,
	}, logger, NewRoundRobin(logger), nil)
	require.NoError(t, p.doUpdate([]seed.Node{healthyNode("node", upstream.URL)}))
	srv := httptest.NewServer(p)
	defer srv.Close()
	dialer := websocket.Dialer{HandshakeTimeout: time.Second}
	_, resp, err := dialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/rpc/websocket", nil)
	require.Error(t, err)
	require.NotNil(t, resp, "proxy must answer before the client's timeout")
	defer resp.Body.Close()
	require.Equal(t, http.StatusGatewayTimeout, resp.StatusCode)
	require.Nil(t, p.lb.NextServer(nil), "timed out handshakes still count toward peer ejection")
}

func TestReadinessRequiresBackendsAndStopsOnShutdown(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewRPCProxy(nil, config.HealthConfig{}, logger, NewRoundRobin(logger), nil)
	require.False(t, p.Ready())
	require.NoError(t, p.doUpdate(nil))
	require.False(t, p.Ready())
	require.True(t, p.Live(), "an empty pool must not trigger liveness restarts")
	require.NoError(t, p.doUpdate([]seed.Node{healthyNode("node", "http://localhost:26657")}))
	require.True(t, p.Ready())
	ctx, cancel := context.WithCancel(context.Background())
	p.Start(ctx)
	cancel()
	require.Eventually(t, func() bool { return !p.Ready() }, time.Second, time.Millisecond)
}

func TestLatencyFloorKeepsRemotePeersInRotation(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	lb := NewLatencyBased(logger)
	lb.randomizer = rand.New(rand.NewSource(1))
	lb.Update([]*Server{
		createTestServer("local", 100*time.Microsecond),
		createTestServer("remote", 20*time.Millisecond),
	})
	counts := make(map[string]int)
	for i := 0; i < 3000; i++ {
		counts[lb.NextServer(nil).name]++
	}
	require.InDelta(t, 2000, counts["local"], 150)
	require.InDelta(t, 1000, counts["remote"], 150)
}

func TestForwardClientCancellationDoesNotEjectPeer(t *testing.T) {
	started := make(chan struct{})
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer upstream.Close()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	p := NewRPCProxy(nil, config.HealthConfig{
		ProxyRequestTimeout: time.Second,
		EjectionThreshold:   1,
		EjectionCooldown:    time.Minute,
	}, logger, NewRoundRobin(logger), nil)
	require.NoError(t, p.doUpdate([]seed.Node{healthyNode("node", upstream.URL)}))
	finished := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(finished)
		p.ServeHTTP(w, r)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/rpc/status", nil)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() {
		resp, err := srv.Client().Do(req)
		if resp != nil {
			_ = resp.Body.Close()
		}
		done <- err
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("upstream did not receive request")
	}
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	select {
	case <-finished:
	case <-time.After(2 * time.Second):
		t.Fatal("proxy did not finish canceled request")
	}
	require.NotNil(t, p.lb.NextServer(nil), "a client disconnect is not an upstream failure")
}
