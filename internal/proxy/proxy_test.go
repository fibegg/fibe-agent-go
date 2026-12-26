package proxy

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func providerProxyURL(t *testing.T, port int, conversation string) *url.URL {
	t.Helper()
	t.Setenv("__FIBE_PROXY_PORT", fmt.Sprint(port))
	proxyURL, err := url.Parse(GetProxyEnv(conversation)["HTTPS_PROXY"])
	if err != nil {
		t.Fatal("invalid provider proxy URL")
	}
	require.Equal(t, fmt.Sprintf("127.0.0.1:%d", port), proxyURL.Host)
	require.Equal(t, conversation, proxyURL.User.Username())
	return proxyURL
}

func TestConnectProxyRequiresCredentialsBeforeHijack(t *testing.T) {
	p := NewConnectProxy(ConnectProxyOptions{})
	for _, header := range []string{"", "Basic malformed", "Basic Y29udjo=", "Basic Y29udjp3cm9uZw=="} {
		req := httptest.NewRequest(http.MethodConnect, "provider.test:443", nil)
		req.Header.Set("Proxy-Authorization", header)
		response := httptest.NewRecorder()
		p.serveHTTP(response, req)
		require.Equal(t, http.StatusProxyAuthRequired, response.Code)
		require.Contains(t, response.Header().Get("Proxy-Authenticate"), "Basic")
	}
}

func TestConnectProxyRejectsNonConnectHTTP(t *testing.T) {
	cm, err := NewCertificateManager(CertManagerOptions{CACertPath: filepath.Join(t.TempDir(), "ca.pem")})
	require.NoError(t, err)
	defer func() { _ = cm.Cleanup() }()

	p := NewConnectProxy(ConnectProxyOptions{CertManager: cm})
	port, err := p.Start()
	require.NoError(t, err)
	defer func() { _ = p.Stop() }()

	resp, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d/test", port))
	require.NoError(t, err)
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	require.Equal(t, http.StatusMethodNotAllowed, resp.StatusCode)
	require.Equal(t, "This proxy only supports CONNECT tunneling.", string(body))
}

func TestConnectProxyFullMITMInterceptionRedactionBrotliAndConversationID(t *testing.T) {
	// Fake upstream TLS server emulating api.anthropic.com with brotli-compressed SSE response.
	ssePayload := "event: message_start\n" +
		`data: {"type":"message_start","message":{"usage":{"input_tokens":42,"output_tokens":0}}}` + "\n\n" +
		"event: message_delta\n" +
		`data: {"type":"message_delta","usage":{"output_tokens":13}}` + "\n\n"
	brBody := compressBrotli(t, ssePayload)

	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Encoding", "br")
		w.Header().Set("Connection", "close")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(brBody)
	}))
	defer upstream.Close()
	upstreamAddr := upstream.Listener.Addr().String()

	cm, err := NewCertificateManager(CertManagerOptions{CACertPath: filepath.Join(t.TempDir(), "ca.pem")})
	require.NoError(t, err)
	defer func() { _ = cm.Cleanup() }()

	capturedCh := make(chan struct {
		rec    CapturedProviderRequest
		convID string
	}, 1)

	p := NewConnectProxy(ConnectProxyOptions{
		CertManager: cm,
		OnCapturedRequest: func(record CapturedProviderRequest, conversationID string) {
			capturedCh <- struct {
				rec    CapturedProviderRequest
				convID string
			}{rec: record, convID: conversationID}
		},
		// Route intercepted "api.anthropic.com:443" directly to our local loopback TLS server.
		UpstreamDialer: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, network, upstreamAddr)
		},
		UpstreamTLSConfig: func(string) *tls.Config {
			return &tls.Config{
				InsecureSkipVerify: true, // Local httptest self-signed cert
				NextProtos:         []string{"http/1.1"},
			}
		},
	})
	port, err := p.Start()
	require.NoError(t, err)
	defer func() { _ = p.Stop() }()

	// Build an HTTP client configured with Proxy-Authorization carrying a URL-encoded conversationId
	// and trusting ONLY our MITM CertificateManager CA.
	caPool := x509.NewCertPool()
	require.True(t, caPool.AppendCertsFromPEM([]byte(cm.GetCACertPEM())))
	proxyURL := providerProxyURL(t, port, "conv:123")

	client := &http.Client{
		Transport: &http.Transport{
			Proxy:              http.ProxyURL(proxyURL),
			TLSClientConfig:    &tls.Config{RootCAs: caPool},
			DisableKeepAlives:  true,
			DisableCompression: true, // Let client inspect raw br response while proxy decodes it
		},
		Timeout: 10 * time.Second,
	}

	req, err := http.NewRequest(http.MethodPost, "https://api.anthropic.com/v1/messages", io.NopCloser(
		io.NewSectionReader(bytesReaderAt([]byte(`{"prompt":"hello"}`)), 0, 18),
	))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer sk-ant-secret")
	req.Header.Set("X-Api-Key", "ant-key-123")
	req.Header.Set("Cookie", "sid=secret-cookie")
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
	require.NoError(t, err)
	rawResp, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, brBody, rawResp)

	select {
	case got := <-capturedCh:
		require.Equal(t, "conv:123", got.convID)
		require.Equal(t, ProviderAnthropic, got.rec.Provider)
		require.Equal(t, "POST", got.rec.Request.Method)
		require.Equal(t, "https://api.anthropic.com/v1/messages", got.rec.Request.URL)
		require.Equal(t, "[REDACTED]", got.rec.Request.Headers["authorization"])
		require.Equal(t, "[REDACTED]", got.rec.Request.Headers["x-api-key"])
		require.Equal(t, "[REDACTED]", got.rec.Request.Headers["cookie"])
		require.NotNil(t, got.rec.Request.Body)
		require.Equal(t, `{"prompt":"hello"}`, *got.rec.Request.Body)
		require.Equal(t, 200, got.rec.Response.StatusCode)
		require.NotNil(t, got.rec.Response.Body)
		require.Equal(t, ssePayload, *got.rec.Response.Body)
		require.NotNil(t, got.rec.Usage)
		require.Equal(t, 42, *got.rec.Usage.InputTokens)
		require.Equal(t, 13, *got.rec.Usage.OutputTokens)
		require.Nil(t, got.rec.Error)
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for captured request")
	}
}

type bytesReaderAt []byte

func (b bytesReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off >= int64(len(b)) {
		return 0, io.EOF
	}
	n := copy(p, b[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestConnectProxyStopClosesActivePassthroughTunnel(t *testing.T) {
	upstreamClosed := make(chan struct{})
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer ln.Close()
	go func() {
		conn, acceptErr := ln.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, _ = io.Copy(io.Discard, conn)
		close(upstreamClosed)
	}()

	cm, err := NewCertificateManager(CertManagerOptions{CACertPath: filepath.Join(t.TempDir(), "ca.pem")})
	require.NoError(t, err)
	defer func() { _ = cm.Cleanup() }()

	p := NewConnectProxy(ConnectProxyOptions{CertManager: cm})
	port, err := p.Start()
	require.NoError(t, err)

	defer func() { _ = p.Stop() }()
	conn, err := net.Dial("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	require.NoError(t, err)
	defer conn.Close()

	proxyURL := providerProxyURL(t, port, "")
	pw, ok := proxyURL.User.Password()
	require.True(t, ok && pw != "")
	request := httptest.NewRequest(http.MethodConnect, ln.Addr().String(), nil)
	request.SetBasicAuth(proxyURL.User.Username(), pw)
	_, err = fmt.Fprintf(conn, "CONNECT %s HTTP/1.1\r\nHost: %s\r\nProxy-Authorization: %s\r\n\r\n", ln.Addr().String(), ln.Addr().String(), request.Header.Get("Authorization"))
	require.NoError(t, err)
	buf := make([]byte, 64)
	n, err := conn.Read(buf)
	require.NoError(t, err)
	require.Contains(t, string(buf[:n]), "200 Connection Established")

	require.NoError(t, p.Stop())
	require.Equal(t, port, p.GetPort())

	select {
	case <-upstreamClosed:
	case <-time.After(2 * time.Second):
		t.Fatal("expected upstream tunnel connection to close when proxy stopped")
	}
}

type stubManagedCerts struct {
	cleaned *int
}

func (s *stubManagedCerts) GetCACertPath() string { return "/synthetic/ca.pem" }
func (s *stubManagedCerts) Cleanup() error {
	*s.cleaned++
	return nil
}

type stubManagedProxy struct {
	failStart *bool
	failStop  *bool
	starts    *int
}

func (s *stubManagedProxy) Start() (int, error) {
	*s.starts++
	if *s.failStart {
		return 0, errors.New("listen failure")
	}
	return 12345, nil
}

func (s *stubManagedProxy) Stop() error {
	if *s.failStop {
		return errors.New("close failure")
	}
	return nil
}

func (s *stubManagedProxy) GetPort() int { return 12345 }

func TestProxyServiceLifecycleEnvAndFailureRecovery(t *testing.T) {
	t.Setenv("__FIBE_PROXY_PORT", "")
	t.Setenv("__FIBE_PROXY_CA_PATH", "")
	t.Setenv("PROVIDER_TRAFFIC_CAPTURE", "true")
	_ = os.Unsetenv("__FIBE_PROXY_PORT")
	_ = os.Unsetenv("__FIBE_PROXY_CA_PATH")

	dir := t.TempDir()
	store := NewProviderTrafficStore(StoreOptions{DefaultDataDir: dir})
	defer func() { _ = store.Close() }()

	svc := NewProxyService(store, ProxyServiceOptions{
		CertManagerFn: func() (*CertificateManager, error) {
			return NewCertificateManager(CertManagerOptions{CACertPath: filepath.Join(dir, "fibe-proxy-ca-svc.pem")})
		},
	})
	require.NoError(t, svc.Init(context.Background()))
	require.True(t, svc.IsEnabled())
	require.NotEmpty(t, os.Getenv("__FIBE_PROXY_PORT"))
	require.Contains(t, os.Getenv("__FIBE_PROXY_CA_PATH"), "fibe-proxy-ca-")

	env := GetProxyEnv("conv/1")
	proxyURL := providerProxyURL(t, svc.proxy.GetPort(), "conv/1")
	require.True(t, strings.Contains(env["HTTPS_PROXY"], "conv%2F1:"))
	pw, ok := proxyURL.User.Password()
	require.True(t, ok && pw != "")
	require.True(t, env["HTTP_PROXY"] == env["HTTPS_PROXY"])
	require.Equal(t, os.Getenv("__FIBE_PROXY_CA_PATH"), env["NODE_EXTRA_CA_CERTS"])

	require.NoError(t, svc.Close(context.Background()))
	require.False(t, svc.IsEnabled())
	require.Empty(t, os.Getenv("__FIBE_PROXY_PORT"))
	require.Empty(t, os.Getenv("__FIBE_PROXY_CA_PATH"))
	require.EqualError(t, svc.SetCaptureEnabled(context.Background(), true), "Provider capture is shutting down")

	// Failure recovery: failed start cleans up cert and retries cleanly; failed stop retains effective state.
	var mu sync.Mutex
	failStart := true
	failStop := false
	starts := 0
	cleanups := 0
	svc2 := NewProxyService(nil, ProxyServiceOptions{
		managedCertsFn: func() (managedCerts, error) {
			return &stubManagedCerts{cleaned: &cleanups}, nil
		},
		managedProxyFn: func(ConnectProxyOptions) (managedProxy, error) {
			return &stubManagedProxy{failStart: &failStart, failStop: &failStop, starts: &starts}, nil
		},
	})
	defer func() {
		mu.Lock()
		failStop = false
		mu.Unlock()
		_ = svc2.Close(context.Background())
	}()

	require.EqualError(t, svc2.SetCaptureEnabled(context.Background(), true), "listen failure")
	require.False(t, svc2.IsEnabled())
	require.Equal(t, 1, cleanups)

	failStart = false
	require.NoError(t, svc2.SetCaptureEnabled(context.Background(), true))
	require.True(t, svc2.IsEnabled())
	require.Equal(t, 2, starts)
	require.Equal(t, "12345", os.Getenv("__FIBE_PROXY_PORT"))

	failStop = true
	require.EqualError(t, svc2.SetCaptureEnabled(context.Background(), false), "close failure")
	require.True(t, svc2.IsEnabled())
	require.Equal(t, "12345", os.Getenv("__FIBE_PROXY_PORT"))

	failStop = false
	require.NoError(t, svc2.SetCaptureEnabled(context.Background(), false))
	require.False(t, svc2.IsEnabled())
	require.Empty(t, os.Getenv("__FIBE_PROXY_PORT"))
}

func TestDisableCaptureDrainsActiveTurnsWithoutRecording(t *testing.T) {
	t.Setenv("__FIBE_PROXY_PORT", "")
	t.Setenv("__FIBE_PROXY_CA_PATH", "")
	starts, cleaned := 0, 0
	fail := false
	var opts ConnectProxyOptions
	svc := NewProxyService(nil, ProxyServiceOptions{
		managedCertsFn: func() (managedCerts, error) { return &stubManagedCerts{cleaned: &cleaned}, nil },
		managedProxyFn: func(o ConnectProxyOptions) (managedProxy, error) {
			opts = o
			return &stubManagedProxy{starts: &starts, failStart: &fail, failStop: &fail}, nil
		},
	})
	defer svc.Close(t.Context())
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), true))
	first, second := svc.HoldProviderTurn(), svc.HoldProviderTurn()
	original := opts.captureAllowed()
	require.True(t, original())
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), false))
	require.Empty(t, os.Getenv("__FIBE_PROXY_PORT"))
	require.False(t, original())
	disabled := opts.captureAllowed()
	require.False(t, disabled())
	first()
	first()
	require.Zero(t, cleaned)
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), true))
	require.Equal(t, 1, starts)
	require.False(t, original())
	require.False(t, disabled())
	require.True(t, opts.captureAllowed()())
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), false))
	require.Zero(t, cleaned)
	second()
	require.Equal(t, 1, cleaned)
	require.False(t, svc.IsEnabled())
}

func TestConnectTargetRequiresAnUnambiguousAuthority(t *testing.T) {
	for _, tc := range []struct {
		authority, host string
		port            int
	}{
		{"provider.test", "provider.test", 443},
		{"provider.test:8443", "provider.test", 8443},
		{"[2001:db8::1]", "2001:db8::1", 443},
		{"[2001:db8::1]:9443", "2001:db8::1", 9443},
		{"2001:db8::1", "", 0},
		{"[2001:db8::1", "", 0},
		{"[provider.test]", "", 0},
		{"provider.test:", "", 0},
		{"provider.test:0", "", 0},
		{"provider.test:65536", "", 0},
		{"provider.test:+443", "", 0},
		{"provider.test:unknown", "", 0},
		{"provider.test/path", "", 0},
		{"user@provider.test", "", 0},
	} {
		t.Run(tc.authority, func(t *testing.T) {
			host, port := parseConnectTarget(&http.Request{Host: tc.authority})
			require.Equal(t, tc.host, host)
			require.Equal(t, tc.port, port)
		})
	}
}

func TestPassthroughClientFinStillDrainsServerReply(t *testing.T) {
	// Both endpoints use real loopback TCP. The upstream waits for the
	// request's FIN before it sends its reply.
	server, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defer server.Close()
	client, err := net.Dial("tcp", server.Addr().String())
	require.NoError(t, err)
	defer client.Close()
	serviceSide, err := server.Accept()
	require.NoError(t, err)
	defer serviceSide.Close()
	received := make(chan string, 1)
	go func() {
		request, _ := io.ReadAll(serviceSide)
		received <- string(request)
		_, _ = io.WriteString(serviceSide, "response after FIN")
		_ = serviceSide.(*net.TCPConn).CloseWrite()
	}()
	p := NewConnectProxy(ConnectProxyOptions{
		UpstreamDialer: func(context.Context, string, string) (net.Conn, error) { return client, nil },
	})
	defer p.Stop()
	local, err := net.Dial("tcp", server.Addr().String())
	require.NoError(t, err)
	defer local.Close()
	require.NoError(t, local.SetDeadline(time.Now().Add(3*time.Second)))
	proxySide, err := server.Accept()
	require.NoError(t, err)
	defer proxySide.Close()
	done := make(chan struct{})
	go func() {
		defer close(done)
		defer proxySide.Close()
		p.handlePassthroughConnect("provider.test", 443, proxySide, []byte("buffered "))
	}()
	_, err = io.WriteString(local, "request")
	require.NoError(t, err)
	require.NoError(t, local.(*net.TCPConn).CloseWrite())
	reply, err := io.ReadAll(local)
	require.NoError(t, err)
	require.Equal(t, "HTTP/1.1 200 Connection Established\r\n\r\nresponse after FIN", string(reply))
	require.Equal(t, "buffered request", <-received)
	<-done
}

func TestResolvedProxyTargetFiltersEachLinkLocalAddress(t *testing.T) {
	for _, address := range []string{
		"169.254.169.254:80", "[::ffff:169.254.169.254]:443", "[fe80::1%lo0]:443",
		"[ff02::1]:443", "provider.test:443",
	} {
		require.Error(t, checkResolvedProxyTarget("tcp", address, nil))
	}
	for _, address := range []string{"127.0.0.1:443", "[::1]:443", "[2001:db8::1]:443", "192.0.2.1:443"} {
		require.NoError(t, checkResolvedProxyTarget("tcp", address, nil))
	}
}

func TestProxyAuthorizationPreservesConversationAttribution(t *testing.T) {
	proxyURL := providerProxyURL(t, 4321, "conv:123")
	pw, _ := proxyURL.User.Password()
	for raw, expected := range map[string]string{"conv%3A123": "conv:123", "conv:123": "conv:123", "conv/a": "conv/a", "": ""} {
		req := httptest.NewRequest(http.MethodConnect, "provider.test:443", nil)
		req.SetBasicAuth(raw, pw)
		id, ok := proxyConversation(req.Header.Get("Authorization"))
		require.True(t, ok)
		require.Equal(t, expected, id)
	}
	for _, port := range []string{"", "0", "65536", "1234@provider.test"} {
		t.Setenv("__FIBE_PROXY_PORT", port)
		require.True(t, len(GetProxyEnv("conv")) == 0)
	}
}

func TestProxyStopCancelsPendingUpstreamDial(t *testing.T) {
	entered := make(chan struct{})
	dialResult := make(chan error, 1)
	abort := make(chan struct{})
	defer close(abort)
	p := NewConnectProxy(ConnectProxyOptions{UpstreamDialer: func(ctx context.Context, _, _ string) (net.Conn, error) {
		close(entered)
		select {
		case <-ctx.Done():
			dialResult <- ctx.Err()
			return nil, ctx.Err()
		case <-abort:
			return nil, errors.New("test finished")
		}
	}})
	client, peer := net.Pipe()
	defer peer.Close()
	require.True(t, p.trackConn(client))
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.untrackConn(client)
		defer client.Close()
		p.handlePassthroughConnect("provider.test", 443, client, nil)
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("dial never started")
	}
	require.NoError(t, p.Stop())
	require.ErrorIs(t, <-dialResult, context.Canceled)
}

func TestDrainedProxyTimeoutCannotResumeClosedListener(t *testing.T) {
	t.Setenv("__FIBE_PROXY_PORT", "")
	t.Setenv("__FIBE_PROXY_CA_PATH", "")
	t.Setenv("TMPDIR", t.TempDir())
	cleaned := 0
	svc := NewProxyService(nil, ProxyServiceOptions{
		managedCertsFn: func() (managedCerts, error) { return &stubManagedCerts{cleaned: &cleaned}, nil },
	})
	defer svc.Close(t.Context())
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), true))
	original := svc.proxy.(*ConnectProxy)
	prior := original.opts.captureAllowed()
	require.True(t, prior())
	release := svc.HoldProviderTurn()
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), false))
	require.False(t, prior())
	// Model a stuck worker that ignores shutdown past the bounded stop.
	original.wg.Add(1)
	release()
	original.wg.Done()
	require.False(t, svc.IsEnabled())
	require.Empty(t, os.Getenv("__FIBE_PROXY_PORT"))
	require.NoError(t, svc.SetCaptureEnabled(t.Context(), true))
	require.True(t, svc.proxy != original, "a closed listener cannot resume after the last turn drains")
	require.Equal(t, 1, cleaned)
	require.False(t, prior())
	require.True(t, svc.IsEnabled())
	require.Equal(t, fmt.Sprint(svc.proxy.GetPort()), os.Getenv("__FIBE_PROXY_PORT"))
	require.True(t, svc.proxy.(*ConnectProxy).opts.captureAllowed()())
}
