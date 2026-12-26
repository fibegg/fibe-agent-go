package proxy

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/fibegg/fibe-agent-go/internal/logger"
	"github.com/fibegg/fibe-agent-go/internal/provider"
)

const proxyCopyBufSize = 32 * 1024

var copyBufPool = sync.Pool{
	New: func() any {
		buf := make([]byte, proxyCopyBufSize)
		return &buf
	},
}

// ConnectProxyOptions configures ConnectProxy.
type ConnectProxyOptions struct {
	CertManager        *CertificateManager
	captureAllowed     func() func() bool
	OnCapturedRequest  func(record CapturedProviderRequest, conversationID string)
	MaxBodySize        int
	RedactBodies       bool
	InterceptedDomains map[string]ProviderName
	UpstreamDialer     func(ctx context.Context, network, addr string) (net.Conn, error)
	UpstreamTLSConfig  func(hostname string) *tls.Config
}

// ConnectProxy is an HTTP CONNECT proxy on 127.0.0.1:0 that performs dual-TLS MITM
// interception for known AI provider domains and raw TCP passthrough for all other hosts.
type ConnectProxy struct {
	opts        ConnectProxyOptions
	log         *logger.Logger
	server      *http.Server
	listener    net.Listener
	dialCtx     context.Context
	cancelDials context.CancelFunc

	mu     sync.Mutex
	port   int
	closed bool
	conns  map[net.Conn]struct{}

	wg sync.WaitGroup
}

// NewConnectProxy constructs a ConnectProxy without starting the listener yet.
func NewConnectProxy(opts ConnectProxyOptions) *ConnectProxy {
	if opts.InterceptedDomains == nil {
		opts.InterceptedDomains = ProviderDomainMap
	}
	if opts.UpstreamDialer == nil {
		dialer := &net.Dialer{
			Timeout: 30 * time.Second, KeepAlive: 30 * time.Second,
			Control: checkResolvedProxyTarget,
		}
		opts.UpstreamDialer = dialer.DialContext
	}
	if opts.UpstreamTLSConfig == nil {
		opts.UpstreamTLSConfig = func(hostname string) *tls.Config {
			return &tls.Config{
				ServerName: hostname,
				NextProtos: []string{"http/1.1"},
			}
		}
	}
	dialCtx, cancelDials := context.WithCancel(context.Background())
	p := &ConnectProxy{
		dialCtx: dialCtx, cancelDials: cancelDials,
		opts:  opts,
		log:   logger.New("ConnectProxy"),
		conns: make(map[net.Conn]struct{}),
	}
	p.server = &http.Server{
		Handler: http.HandlerFunc(p.serveHTTP),
	}
	return p
}

// Start binds the proxy on 127.0.0.1:0 and starts serving CONNECT requests.
func (p *ConnectProxy) Start() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	tcpAddr, ok := ln.Addr().(*net.TCPAddr)
	if !ok {
		_ = ln.Close()
		return 0, errors.New("Failed to determine proxy port")
	}

	p.mu.Lock()
	if p.closed || p.listener != nil {
		p.mu.Unlock()
		_ = ln.Close()
		return 0, errors.New("Provider proxy already started or stopped")
	}
	p.wg.Add(1)
	p.listener = ln
	p.port = tcpAddr.Port
	p.mu.Unlock()

	p.log.Log(fmt.Sprintf("MITM proxy listening on 127.0.0.1:%d", tcpAddr.Port))

	go func() {
		defer p.wg.Done()
		if err := p.server.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			p.log.Error(fmt.Sprintf("Proxy server error: %v", err))
		}
	}()

	return tcpAddr.Port, nil
}

// A drain can fail after the listener has already closed. A service may
// retain a live proxy on a failed stop, but it cannot resume this one.
type closedListenerError struct{ error }

func (e *closedListenerError) Unwrap() error { return e.error }

// Stop closes the listener and forcefully destroys all active client/upstream CONNECT
// sockets, waiting up to 2 seconds for shutdown completion.
func (p *ConnectProxy) Stop() error {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return nil
	}
	p.closed = true
	p.listener = nil
	activeConns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		activeConns = append(activeConns, c)
	}
	p.mu.Unlock()

	p.cancelDials()
	for _, c := range activeConns {
		_ = c.Close()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()

	closeErr := p.server.Close()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		if closeErr != nil {
			return &closedListenerError{closeErr}
		}
		return nil
	case <-ctx.Done():
		return &closedListenerError{errors.New("Provider proxy did not close within 2 seconds")}
	}
}

// GetPort returns the ephemeral loopback port the proxy bound to.
func (p *ConnectProxy) GetPort() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.port
}

func (p *ConnectProxy) trackConn(c net.Conn) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return false
	}
	// Register under the same lock as Stop's closed check so shutdown
	// cannot finish between accepting a socket and launching its worker.
	p.wg.Add(1)
	p.conns[c] = struct{}{}
	return true
}

func (p *ConnectProxy) untrackConn(c net.Conn) {
	p.mu.Lock()
	delete(p.conns, c)
	p.mu.Unlock()
	p.wg.Done()
}

func (p *ConnectProxy) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodConnect {
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusMethodNotAllowed)
		_, _ = io.WriteString(w, "This proxy only supports CONNECT tunneling.")
		return
	}

	conversationID, authorized := proxyConversation(r.Header.Get("Proxy-Authorization"))
	if !authorized {
		w.Header().Set("Proxy-Authenticate", `Basic realm="Fibe provider proxy"`)
		http.Error(w, "Proxy authentication required", http.StatusProxyAuthRequired)
		return
	}

	hostname, port := parseConnectTarget(r)
	if hostname == "" {
		if hj, ok := w.(http.Hijacker); ok {
			if conn, _, err := hj.Hijack(); err == nil {
				_, _ = io.WriteString(conn, "HTTP/1.1 400 Bad Request\r\n\r\n")
				_ = conn.Close()
				return
			}
		}
		http.Error(w, "Bad Request", http.StatusBadRequest)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "Hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, brw, err := hj.Hijack()
	if err != nil {
		p.log.Warn(fmt.Sprintf("CONNECT hijack error: %v", err))
		return
	}

	var head []byte
	if brw != nil && brw.Reader.Buffered() > 0 {
		head = make([]byte, brw.Reader.Buffered())
		n, _ := io.ReadFull(brw.Reader, head)
		head = head[:n]
	}

	if !p.trackConn(clientConn) {
		_ = clientConn.Close()
		return
	}

	providerName, intercept := p.opts.InterceptedDomains[hostname]
	allowed := func() bool { return true }
	if p.opts.captureAllowed != nil {
		allowed = p.opts.captureAllowed()
	}

	go func() {
		defer p.untrackConn(clientConn)
		defer clientConn.Close()

		if intercept && allowed() {
			p.handleInterceptedConnect(hostname, port, providerName, clientConn, head, conversationID, allowed)
		} else {
			p.handlePassthroughConnect(hostname, port, clientConn, head)
		}
	}()
}

// A Dialer control is invoked for each resolved IP immediately before
// connect, so hostnames, literal addresses and DNS retries share one policy.
func checkResolvedProxyTarget(_, address string, _ syscall.RawConn) error {
	target, err := netip.ParseAddrPort(address)
	if err != nil {
		return errors.New("invalid resolved proxy destination")
	}
	dest := target.Addr().Unmap()
	if dest.IsLinkLocalUnicast() || dest.IsLinkLocalMulticast() {
		return errors.New("link-local destinations are unavailable through the provider proxy")
	}
	return nil
}

func parseConnectTarget(r *http.Request) (string, int) {
	target := r.Host
	if target == "" {
		target = r.RequestURI
	}
	if target == "" || strings.ContainsAny(target, "/?#@ \t\n\r\\") {
		return "", 0
	}

	host, portString, err := net.SplitHostPort(target)
	if err != nil {
		// A missing port defaults to 443. A malformed explicit port or a
		// multi-colon unbracketed IPv6 authority must never change destinations.
		switch {
		case strings.HasPrefix(target, "[") && strings.HasSuffix(target, "]"):
			host = target[1 : len(target)-1]
		case !strings.ContainsAny(target, "[]:"):
			host = target
		default:
			return "", 0
		}
		portString = "443"
	}
	if strings.HasPrefix(target, "[") {
		addr, err := netip.ParseAddr(host)
		if err != nil || !addr.Is6() {
			return "", 0
		}
	}
	port, err := strconv.ParseUint(portString, 10, 16)
	if host == "" || err != nil || port == 0 {
		return "", 0
	}
	return host, int(port)
}

func proxyConversation(header string) (string, bool) {
	scheme, credentials, ok := strings.Cut(header, " ")
	if !ok || !strings.EqualFold(scheme, "Basic") {
		return "", false
	}
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(credentials))
	if err != nil {
		return "", false
	}
	raw := string(decoded)
	// HTTP clients differ on whether they percent-decode a conversation
	// ID containing a colon. Only the final separator precedes our password.
	separator := strings.LastIndexByte(raw, ':')
	if separator < 0 || !provider.ValidProxyPassword(raw[separator+1:]) {
		return "", false
	}
	user := strings.TrimSpace(raw[:separator])
	if strings.ContainsRune(user, '%') {
		if unescaped, err := url.PathUnescape(user); err == nil {
			user = strings.TrimSpace(unescaped)
		}
	}
	return user, true
}

type prefixedConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixedConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func wrapConnWithHead(c net.Conn, head []byte) net.Conn {
	if len(head) == 0 {
		return c
	}
	return &prefixedConn{
		Conn: c,
		r:    io.MultiReader(bufio.NewReaderSize(strings.NewReader(string(head)), len(head)), c),
	}
}

func (p *ConnectProxy) handleInterceptedConnect(
	hostname string,
	port int,
	providerName ProviderName,
	clientConn net.Conn,
	head []byte,
	conversationID string,
	allowed func() bool,
) {
	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	recorder := NewTrafficRecorder(hostname, port, func(record CapturedProviderRequest) {
		if allowed() && p.opts.OnCapturedRequest != nil {
			p.opts.OnCapturedRequest(record, conversationID)
		}
	}, RecorderOptions{
		MaxBodySize:  p.opts.MaxBodySize,
		RedactBodies: p.opts.RedactBodies,
		Provider:     providerName,
	})

	leaf, err := p.opts.CertManager.GetLeafCert(hostname)
	if err != nil {
		p.log.Warn(fmt.Sprintf("Leaf cert generation failed (%s): %v", hostname, err))
		recorder.End("cert_error: " + err.Error())
		return
	}

	rawClient := wrapConnWithHead(clientConn, head)
	clientTLS := tls.Server(rawClient, &tls.Config{
		Certificates: []tls.Certificate{leaf.TLSCert},
		NextProtos:   []string{"http/1.1"},
	})
	if err := clientTLS.Handshake(); err != nil {
		p.log.Warn(fmt.Sprintf("Client TLS error (%s): %v", hostname, err))
		recorder.End("client_error: " + err.Error())
		return
	}
	defer clientTLS.Close()

	dialCtx, dialCancel := context.WithTimeout(p.dialCtx, 30*time.Second)
	upTCP, err := p.opts.UpstreamDialer(dialCtx, "tcp", net.JoinHostPort(hostname, strconv.Itoa(port)))
	dialCancel()
	if err != nil {
		p.log.Warn(fmt.Sprintf("Server TLS error (%s): %v", hostname, err))
		recorder.End("server_error: " + err.Error())
		return
	}
	if !p.trackConn(upTCP) {
		_ = upTCP.Close()
		recorder.End("server_error: proxy closed")
		return
	}
	defer p.untrackConn(upTCP)
	defer upTCP.Close()

	upCfg := p.opts.UpstreamTLSConfig(hostname).Clone()
	if upCfg.ServerName == "" {
		upCfg.ServerName = hostname
	}
	if len(upCfg.NextProtos) == 0 {
		upCfg.NextProtos = []string{"http/1.1"}
	}
	upstreamTLS := tls.Client(upTCP, upCfg)
	if err := upstreamTLS.Handshake(); err != nil {
		p.log.Warn(fmt.Sprintf("Server TLS error (%s): %v", hostname, err))
		recorder.End("server_error: " + err.Error())
		return
	}
	defer upstreamTLS.Close()

	var (
		errMu      sync.Mutex
		captureErr string
		serverDone atomic.Bool
		clientDone atomic.Bool
		pumpWG     sync.WaitGroup
	)
	recordErr := func(prefix string, e error) {
		if e == nil || errors.Is(e, io.EOF) || errors.Is(e, net.ErrClosed) {
			return
		}
		errMu.Lock()
		if captureErr == "" {
			captureErr = prefix + ": " + e.Error()
		}
		errMu.Unlock()
	}

	pumpWG.Add(2)
	// Client -> Upstream
	go func() {
		defer pumpWG.Done()
		err := copyWithTap(upstreamTLS, clientTLS, func(data []byte) {
			if allowed() {
				recorder.FeedRequest(data)
			}
		})
		clientDone.Store(true)
		if !(serverDone.Load() && errors.Is(err, os.ErrDeadlineExceeded)) {
			recordErr("client_error", err)
		}
		_ = upstreamTLS.CloseWrite()
	}()
	// Upstream -> Client
	go func() {
		defer pumpWG.Done()
		err := copyWithTap(clientTLS, upstreamTLS, func(data []byte) {
			if allowed() {
				recorder.FeedResponse(data)
			}
		})
		serverDone.Store(true)
		if !(clientDone.Load() && errors.Is(err, os.ErrDeadlineExceeded)) {
			recordErr("server_error", err)
		}
		_ = clientTLS.CloseWrite()
		// Unblock client->upstream read gracefully without resetting the socket while the client drains response bytes.
		_ = clientTLS.SetReadDeadline(time.Now())
	}()

	pumpWG.Wait()
	recorder.End(captureErr)
}

func (p *ConnectProxy) handlePassthroughConnect(hostname string, port int, clientConn net.Conn, head []byte) {
	dialCtx, dialCancel := context.WithTimeout(p.dialCtx, 30*time.Second)
	upstreamConn, err := p.opts.UpstreamDialer(dialCtx, "tcp", net.JoinHostPort(hostname, strconv.Itoa(port)))
	dialCancel()
	if err != nil {
		p.log.Warn(fmt.Sprintf("Passthrough tunnel error (%s:%d): %v", hostname, port, err))
		_, _ = io.WriteString(clientConn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	if !p.trackConn(upstreamConn) {
		_ = upstreamConn.Close()
		return
	}
	defer p.untrackConn(upstreamConn)
	defer upstreamConn.Close()

	if _, err := io.WriteString(clientConn, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}
	if len(head) > 0 {
		if _, err := upstreamConn.Write(head); err != nil {
			return
		}
	}

	var pumpWG sync.WaitGroup
	pump := func(dst, src net.Conn) {
		defer pumpWG.Done()
		bufPtr := copyBufPool.Get().(*[]byte)
		defer copyBufPool.Put(bufPtr)
		_, err := io.CopyBuffer(dst, src, *bufPtr)
		// End only this direction on clean EOF. The peer may wait for FIN
		// before producing a response that the opposite pump still needs to read.
		if tcp, ok := dst.(interface{ CloseWrite() error }); ok && err == nil && tcp.CloseWrite() == nil {
			return
		}
		_ = dst.Close()
	}
	pumpWG.Add(2)
	go pump(upstreamConn, clientConn)
	go pump(clientConn, upstreamConn)
	pumpWG.Wait()
}

func copyWithTap(dst io.Writer, src io.Reader, tap func([]byte)) error {
	bufPtr := copyBufPool.Get().(*[]byte)
	defer copyBufPool.Put(bufPtr)
	buf := *bufPtr
	for {
		n, rErr := src.Read(buf)
		if n > 0 {
			tap(buf[:n])
			if _, wErr := dst.Write(buf[:n]); wErr != nil {
				return wErr
			}
		}
		if rErr != nil {
			if errors.Is(rErr, io.EOF) {
				return nil
			}
			return rErr
		}
	}
}

// TrafficAppender receives captured provider requests from ProxyService.
type TrafficAppender interface {
	Append(record CapturedProviderRequest, conversationID string)
}

// CaptureSettingsReader supplies the initial rawProviderCapture preference to ProxyService.
type CaptureSettingsReader interface {
	GetRawProviderCapture() bool
}

// managedCerts & managedProxy allow dependency injection for failure/rollback tests.
type managedCerts interface {
	GetCACertPath() string
	Cleanup() error
}

type managedProxy interface {
	Start() (int, error)
	Stop() error
	GetPort() int
}

// ProxyServiceOptions configures ProxyService.
type ProxyServiceOptions struct {
	Settings      CaptureSettingsReader
	CertManagerFn func() (*CertificateManager, error)
	ProxyFn       func(opts ConnectProxyOptions) (*ConnectProxy, error)
	// Test hooks for failure/rollback scenarios:
	managedCertsFn func() (managedCerts, error)
	managedProxyFn func(opts ConnectProxyOptions) (managedProxy, error)
}

// ProxyService manages the serialized lifecycle of the local MITM proxy, its ephemeral CA,
// and the __FIBE_PROXY_PORT / __FIBE_PROXY_CA_PATH process environment variables.
type ProxyService struct {
	log          *logger.Logger
	trafficStore TrafficAppender
	opts         ProxyServiceOptions

	transitionMu sync.Mutex
	activeTurns  int
	paused       bool
	captureEpoch atomic.Uint64
	certManager  managedCerts
	proxy        managedProxy
	enabled      atomic.Bool
	destroyed    atomic.Bool
}

// NewProxyService creates a ProxyService.
func NewProxyService(trafficStore TrafficAppender, opts ...ProxyServiceOptions) *ProxyService {
	var o ProxyServiceOptions
	if len(opts) > 0 {
		o = opts[0]
	}
	return &ProxyService{
		log:          logger.New("ProxyService"),
		trafficStore: trafficStore,
		opts:         o,
	}
}

// Init starts the proxy on boot if rawProviderCapture is enabled in settings or PROVIDER_TRAFFIC_CAPTURE=true.
func (s *ProxyService) Init(ctx context.Context) error {
	captureEnabled := os.Getenv("PROVIDER_TRAFFIC_CAPTURE") == "true"
	if s.opts.Settings != nil {
		captureEnabled = s.opts.Settings.GetRawProviderCapture()
	}
	if !captureEnabled {
		s.log.Log("Provider traffic capture is disabled (set PROVIDER_TRAFFIC_CAPTURE=true to enable)")
		return nil
	}
	return s.SetCaptureEnabled(ctx, true)
}

// SetCaptureEnabled serializes start/stop transitions of the MITM proxy.
func (s *ProxyService) SetCaptureEnabled(_ context.Context, enabled bool) error {
	s.transitionMu.Lock()
	defer s.transitionMu.Unlock()

	if enabled && s.destroyed.Load() {
		return errors.New("Provider capture is shutting down")
	}
	if enabled {
		return s.startCaptureLocked()
	}
	if !s.destroyed.Load() && s.activeTurns > 0 && (s.enabled.Load() || s.paused) {
		// Children retain their original proxy address. Disable all recording
		// while keeping transport available until these turns have ended.
		s.enabled.Store(false)
		s.captureEpoch.Add(1)
		s.paused = true
		_ = os.Unsetenv("__FIBE_PROXY_PORT")
		_ = os.Unsetenv("__FIBE_PROXY_CA_PATH")
		return nil
	}
	return s.stopCaptureLocked()
}

// HoldProviderTurn pins the runtime transport for a provider execution.
func (s *ProxyService) HoldProviderTurn() func() {
	s.transitionMu.Lock()
	s.activeTurns++
	s.transitionMu.Unlock()
	return sync.OnceFunc(func() {
		s.transitionMu.Lock()
		defer s.transitionMu.Unlock()
		s.activeTurns--
		if s.activeTurns == 0 && s.paused {
			if err := s.stopCaptureLocked(); err != nil {
				s.log.Warn("Could not close the drained provider proxy")
			}
		}
	})
}

// IsEnabled reports whether the MITM proxy is currently active.
func (s *ProxyService) IsEnabled() bool {
	return s.enabled.Load()
}

// Close marks ProxyService as shutting down and disables capture.
func (s *ProxyService) Close(ctx context.Context) error {
	s.destroyed.Store(true)
	return s.SetCaptureEnabled(ctx, false)
}

func (s *ProxyService) startCaptureLocked() error {
	if s.enabled.Load() {
		return nil
	}
	if s.paused && s.proxy != nil && s.certManager != nil {
		s.paused = false
		_ = os.Setenv("__FIBE_PROXY_PORT", strconv.Itoa(s.proxy.GetPort()))
		_ = os.Setenv("__FIBE_PROXY_CA_PATH", s.certManager.GetCACertPath())
		s.enabled.Store(true)
		return nil
	}
	// Clean up any leftover resources from a previous partial startup failure.
	if s.proxy != nil || s.certManager != nil {
		if err := s.stopCaptureLocked(); err != nil {
			return err
		}
	}
	s.log.Log("Initializing MITM provider traffic capture...")
	CleanupStale("")

	maxBodySize := 0
	if raw := strings.TrimSpace(os.Getenv("PROVIDER_TRAFFIC_MAX_BODY_SIZE")); raw != "" {
		if parsed, err := strconv.Atoi(raw); err == nil && parsed > 0 {
			maxBodySize = parsed
		}
	}
	redactBodies := os.Getenv("PROVIDER_TRAFFIC_REDACT_BODIES") == "true"

	var cm *CertificateManager
	var mcm managedCerts
	var err error
	if s.opts.managedCertsFn != nil {
		mcm, err = s.opts.managedCertsFn()
	} else if s.opts.CertManagerFn != nil {
		cm, err = s.opts.CertManagerFn()
		mcm = cm
	} else {
		cm, err = NewCertificateManager()
		mcm = cm
	}
	if err != nil {
		_ = s.stopCaptureLocked()
		return err
	}
	s.certManager = mcm

	proxyOpts := ConnectProxyOptions{
		CertManager: cm,
		captureAllowed: func() func() bool {
			epoch := s.captureEpoch.Load()
			enabled := s.enabled.Load()
			return func() bool {
				return enabled && s.enabled.Load() && epoch == s.captureEpoch.Load()
			}
		},
		OnCapturedRequest: func(record CapturedProviderRequest, conversationID string) {
			s.log.Debug(fmt.Sprintf("Captured %s %s -> %d (%dms)",
				record.Request.Method, record.Request.URL, record.Response.StatusCode, record.DurationMs))
			if s.trafficStore != nil {
				s.trafficStore.Append(record, conversationID)
			}
		},
		MaxBodySize:  maxBodySize,
		RedactBodies: redactBodies,
	}

	var mp managedProxy
	if s.opts.managedProxyFn != nil {
		mp, err = s.opts.managedProxyFn(proxyOpts)
	} else if s.opts.ProxyFn != nil {
		mp, err = s.opts.ProxyFn(proxyOpts)
	} else {
		mp = NewConnectProxy(proxyOpts)
	}
	if err != nil {
		_ = s.stopCaptureLocked()
		return err
	}
	s.proxy = mp

	port, err := mp.Start()
	if err != nil {
		_ = s.stopCaptureLocked()
		return err
	}

	caPath := s.certManager.GetCACertPath()
	_ = os.Setenv("__FIBE_PROXY_PORT", strconv.Itoa(port))
	_ = os.Setenv("__FIBE_PROXY_CA_PATH", caPath)
	s.enabled.Store(true)

	s.log.Log(fmt.Sprintf("MITM proxy active on 127.0.0.1:%d: CA cert at %s", port, caPath))
	return nil
}

func (s *ProxyService) stopCaptureLocked() error {
	if !s.enabled.Load() && s.proxy == nil && s.certManager == nil {
		return nil
	}
	s.log.Log("Shutting down MITM proxy...")
	var stopErr error
	if s.proxy != nil {
		stopErr = s.proxy.Stop()
		var closed *closedListenerError
		if stopErr != nil && !errors.As(stopErr, &closed) {
			return stopErr
		}
		s.proxy = nil
	}
	s.enabled.Store(false)
	s.captureEpoch.Add(1)
	s.paused = false
	_ = os.Unsetenv("__FIBE_PROXY_PORT")
	_ = os.Unsetenv("__FIBE_PROXY_CA_PATH")

	if s.certManager != nil {
		if err := s.certManager.Cleanup(); err != nil {
			return errors.Join(stopErr, err)
		}
		s.certManager = nil
	}
	s.log.Log("MITM proxy shut down.")
	return stopErr
}
