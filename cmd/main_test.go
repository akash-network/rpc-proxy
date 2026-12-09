package main

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/require"

	"github.com/akash-network/rpc-proxy/internal/config"
	"github.com/akash-network/rpc-proxy/internal/proxy"
)

func TestDefaultTimeoutsLeaveRoomForUpstreamError(t *testing.T) {
	v := viper.New()
	cmd := NewRootCmd(v)
	require.NoError(t, v.BindPFlags(cmd.PersistentFlags()))
	cfg, err := config.Read(v)
	require.NoError(t, err)
	require.Less(t, cfg.Health.ProxyRequestTimeout, 10*time.Second, "answer before the provider's fetch deadline")
	require.Greater(t, cfg.Server.Timeouts.Write, cfg.Server.Timeouts.Read+cfg.Health.ProxyRequestTimeout)

	v.Set("server.timeouts.write", cfg.Server.Timeouts.Read+cfg.Health.ProxyRequestTimeout)
	_, err = config.Read(v)
	require.ErrorContains(t, err, "server.timeouts.write")
	v.Set("server.timeouts.write", 0)
	_, err = config.Read(v)
	require.NoError(t, err, "an explicitly disabled write deadline remains supported")
}

func TestServerUsesSuppliedCertificateWithSNI(t *testing.T) {
	// Use a local test server's certificate to exercise ServeTLS without an ACME
	// request or any external endpoint.
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	cert := fixture.TLS.Certificates[0]
	parsed := fixture.Certificate()
	fixture.Close()
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	require.NoError(t, err)

	cache := filepath.Join("..", ".cache", "rpc-event-recovery")
	require.NoError(t, os.MkdirAll(cache, 0700))
	dir, err := os.MkdirTemp(cache, "tls-")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(dir)) })
	certPath := filepath.Join(dir, "cert.pem")
	keyPath := filepath.Join(dir, "key.pem")
	require.NoError(t, os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE",
		Bytes: cert.Certificate[0],
	}), 0600))
	require.NoError(t, os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{
		Type:  "PRIVATE KEY",
		Bytes: key,
	}), 0600))

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	rpc := proxy.NewRPCProxy(nil, config.HealthConfig{}, logger, proxy.NewRoundRobin(logger), nil)
	rest := proxy.NewRestProxy(nil, config.HealthConfig{}, logger, proxy.NewRoundRobin(logger), nil)
	srv := prepareRestAndRPCServer(logger, config.Config{
		TLS: config.TLSConfig{
			Cert: certPath,
			Key:  keyPath,
		},
	}, rpc, rest)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- srv.ServeTLS(ln, certPath, keyPath) }()
	defer func() {
		require.NoError(t, srv.Close())
		require.ErrorIs(t, <-done, http.ErrServerClosed)
	}()

	roots := x509.NewCertPool()
	roots.AddCert(parsed)
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{
			RootCAs:    roots,
			ServerName: parsed.DNSNames[0],
			MinVersion: tls.VersionTLS12,
		},
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Transport: transport,
		Timeout:   time.Second,
	}
	resp, err := client.Get("https://" + ln.Addr().String() + "/health/live")
	require.NoError(t, err)
	defer resp.Body.Close()
	require.Equal(t, cert.Certificate[0], resp.TLS.PeerCertificates[0].Raw)
}
