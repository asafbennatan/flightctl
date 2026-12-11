// Command proxyprobe shows how the Flightctl agent's real network clients
// behave when the only route to the service is an HTTP CONNECT forward proxy
// (HTTPS_PROXY), and measures the bytes each exchange puts on the wire.
//
// It uses the agent's own client constructors (internal/client) for the HTTP
// and gRPC paths. For WebSocket it dials with the agent's mTLS config over
// HTTP/1.1 (gorilla/websocket, already a flightctl dependency), once with no
// proxy support (Proxy: nil) and once honoring HTTPS_PROXY.
//
// The service is addressed as "flightctl.test" (RFC 2606 reserved name). It
// never resolves through DNS, so the only way to reach it is through the proxy,
// which maps the name to the loopback listener. That emulates a site whose
// egress is proxy-only.
//
// Byte counts are TLS record bytes through the proxy tunnel (both directions).
// They exclude TCP/IP headers and ACKs.
//
// Run: go run ./spike/bidirectional-transport/evidence/proxyprobe
package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	grpcv1 "github.com/flightctl/flightctl/api/grpc/v1"
	"github.com/flightctl/flightctl/internal/client"
	"github.com/gorilla/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

const fakeHost = "flightctl.test"

// ---------- forward proxy ----------

type tunnel struct {
	target   string
	up, down atomic.Int64 // up: client->server, down: server->client
}

func (t *tunnel) total() int64 { return t.up.Load() + t.down.Load() }

type forwardProxy struct {
	ln      net.Listener
	mu      sync.Mutex
	tunnels []*tunnel
	// backend maps "flightctl.test:<port>" to a loopback address.
	backend func(hostport string) (string, bool)
}

func (p *forwardProxy) serve() {
	for {
		c, err := p.ln.Accept()
		if err != nil {
			return
		}
		go p.handle(c)
	}
}

func (p *forwardProxy) handle(c net.Conn) {
	br := bufio.NewReader(c)
	req, err := http.ReadRequest(br)
	if err != nil {
		c.Close()
		return
	}
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(c, "HTTP/1.1 405 Method Not Allowed\r\nContent-Length: 0\r\n\r\n")
		c.Close()
		return
	}
	addr, ok := p.backend(req.Host)
	if !ok {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		c.Close()
		return
	}
	s, err := net.Dial("tcp", addr)
	if err != nil {
		_, _ = io.WriteString(c, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n")
		c.Close()
		return
	}
	t := &tunnel{target: req.Host}
	p.mu.Lock()
	p.tunnels = append(p.tunnels, t)
	p.mu.Unlock()
	_, _ = io.WriteString(c, "HTTP/1.1 200 Connection established\r\n\r\n")

	go func() {
		if n := br.Buffered(); n > 0 {
			b, _ := br.Peek(n)
			w, _ := s.Write(b)
			t.up.Add(int64(w))
			_, _ = br.Discard(n)
		}
		_, _ = io.Copy(&countingWriter{w: s, n: &t.up}, c)
		s.Close()
	}()
	go func() {
		_, _ = io.Copy(&countingWriter{w: c, n: &t.down}, s)
		c.Close()
	}()
}

// countingWriter counts bytes as they are forwarded, not when the tunnel closes.
type countingWriter struct {
	w io.Writer
	n *atomic.Int64
}

func (cw *countingWriter) Write(b []byte) (int, error) {
	n, err := cw.w.Write(b)
	cw.n.Add(int64(n))
	return n, err
}

// forPort returns the tunnels whose CONNECT target used the given port, so
// scenarios that run concurrently do not count each other's traffic.
func (p *forwardProxy) forPort(port int) []*tunnel {
	suffix := ":" + strconv.Itoa(port)
	var out []*tunnel
	for _, t := range p.snapshot() {
		if strings.HasSuffix(t.target, suffix) {
			out = append(out, t)
		}
	}
	return out
}

func (p *forwardProxy) snapshot() []*tunnel {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]*tunnel(nil), p.tunnels...)
}

// ---------- PKI ----------

type pki struct {
	caPEM, clientCertPEM, clientKeyPEM []byte
	caPool                             *x509.CertPool
	serverCert                         tls.Certificate
}

func newPKI() (*pki, error) {
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "probe-ca"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(24 * time.Hour),
		IsCA:                  true,
		BasicConstraintsValid: true,
		KeyUsage:              x509.KeyUsageCertSign,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, err
	}
	caCert, _ := x509.ParseCertificate(caDER)

	issue := func(cn string, usage x509.ExtKeyUsage, dns []string) (certPEM, keyPEM []byte, err error) {
		k, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
		if err != nil {
			return nil, nil, err
		}
		tmpl := &x509.Certificate{
			SerialNumber: big.NewInt(time.Now().UnixNano()),
			Subject:      pkix.Name{CommonName: cn},
			NotBefore:    time.Now().Add(-time.Hour),
			NotAfter:     time.Now().Add(24 * time.Hour),
			KeyUsage:     x509.KeyUsageDigitalSignature,
			ExtKeyUsage:  []x509.ExtKeyUsage{usage},
			DNSNames:     dns,
		}
		der, err := x509.CreateCertificate(rand.Reader, tmpl, caCert, &k.PublicKey, caKey)
		if err != nil {
			return nil, nil, err
		}
		kb, err := x509.MarshalECPrivateKey(k)
		if err != nil {
			return nil, nil, err
		}
		return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
			pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: kb}), nil
	}

	srvCertPEM, srvKeyPEM, err := issue(fakeHost, x509.ExtKeyUsageServerAuth, []string{fakeHost})
	if err != nil {
		return nil, err
	}
	serverCert, err := tls.X509KeyPair(srvCertPEM, srvKeyPEM)
	if err != nil {
		return nil, err
	}
	cliCertPEM, cliKeyPEM, err := issue("device-probe", x509.ExtKeyUsageClientAuth, nil)
	if err != nil {
		return nil, err
	}
	pool := x509.NewCertPool()
	pool.AddCert(caCert)
	return &pki{
		caPEM:         pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		clientCertPEM: cliCertPEM,
		clientKeyPEM:  cliKeyPEM,
		caPool:        pool,
		serverCert:    serverCert,
	}, nil
}

// ---------- server (mirrors the agent listener: TLS 1.3, required client cert, HTTP + gRPC mux) ----------

type routerSrv struct {
	grpcv1.UnimplementedRouterServiceServer
}

type server struct {
	port     int
	newConns atomic.Int64
	mu       sync.Mutex
	protos   map[string][]string
	srv      *http.Server
}

func (s *server) record(path, proto string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.protos[path] = append(s.protos[path], proto)
}

func startServer(p *pki, allowH2 bool) (*server, error) {
	s := &server{protos: map[string][]string{}}

	gs := grpc.NewServer(
		grpc.KeepaliveParams(keepalive.ServerParameters{
			MaxConnectionIdle: 15 * time.Minute,
			Time:              2 * time.Minute,
			Timeout:           20 * time.Second,
		}),
		grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{
			MinTime:             30 * time.Second,
			PermitWithoutStream: true,
		}),
	)
	grpcv1.RegisterRouterServiceServer(gs, &routerSrv{})

	upgrader := websocket.Upgrader{
		Subprotocols: []string{"flightctl.probe.v1"},
		CheckOrigin:  func(*http.Request) bool { return true },
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/devices/probe/rendered", func(w http.ResponseWriter, r *http.Request) {
		s.record("rendered", r.Proto)
		hold, _ := strconv.Atoi(r.URL.Query().Get("holdMs"))
		time.Sleep(time.Duration(hold) * time.Millisecond)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/v1/devices/probe/status", func(w http.ResponseWriter, r *http.Request) {
		s.record("status", r.Proto)
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"ok":true}`)
	})
	mux.HandleFunc("/ws/probe", func(w http.ResponseWriter, r *http.Request) {
		s.record("ws", r.Proto)
		c, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer c.Close()
		for {
			mt, b, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(mt, b); err != nil {
				return
			}
		}
	})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && strings.HasPrefix(r.Header.Get("Content-Type"), "application/grpc") {
			s.record("grpc", r.Proto)
			gs.ServeHTTP(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})

	tlsCfg := &tls.Config{
		Certificates: []tls.Certificate{p.serverCert},
		ClientCAs:    p.caPool,
		ClientAuth:   tls.RequireAndVerifyClientCert,
		MinVersion:   tls.VersionTLS13,
	}
	s.srv = &http.Server{
		Handler:   handler,
		TLSConfig: tlsCfg,
		ConnState: func(_ net.Conn, st http.ConnState) {
			if st == http.StateNew {
				s.newConns.Add(1)
			}
		},
	}
	if !allowH2 {
		tlsCfg.NextProtos = []string{"http/1.1"}
		s.srv.TLSNextProto = map[string]func(*http.Server, *tls.Conn, http.Handler){}
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s.port = ln.Addr().(*net.TCPAddr).Port
	go func() { _ = s.srv.ServeTLS(ln, "", "") }()
	return s, nil
}

// ---------- helpers ----------

func agentConfig(p *pki, port int) *client.Config {
	return &client.Config{
		Service: client.Service{
			Server:                   fmt.Sprintf("https://%s:%d", fakeHost, port),
			CertificateAuthorityData: p.caPEM,
		},
		AuthInfo: client.AuthInfo{
			ClientCertificateData: p.clientCertPEM,
			ClientKeyData:         p.clientKeyPEM,
		},
	}
}

func do(c *http.Client, method, url string, body []byte) (string, int, error) {
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return "", 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, resp.Body)
	return resp.Proto, resp.StatusCode, nil
}

func sumTunnels(ts []*tunnel) int64 {
	var n int64
	for _, t := range ts {
		n += t.total()
	}
	return n
}

func section(title string) { fmt.Printf("\n=== %s ===\n", title) }

// ---------- scenarios ----------

// httpScenario runs the agent HTTP client (internal/client.NewHTTPClientFromConfig,
// the constructor the agent uses for the management API) through the proxy.
func httpScenario(p *pki, px *forwardProxy, allowH2 bool) error {
	srv, err := startServer(p, allowH2)
	if err != nil {
		return err
	}
	defer srv.srv.Close()
	cfg := agentConfig(p, srv.port)
	hc, err := client.NewHTTPClientFromConfig(cfg)
	if err != nil {
		return err
	}
	url := cfg.Service.Server + "/api/v1/devices/probe"

	// Warm the connection with one status update, as a running agent would have.
	proto, code, err := do(hc, http.MethodPut, url+"/status", []byte(`{}`))
	if err != nil {
		return fmt.Errorf("first request: %w", err)
	}
	fmt.Printf("first request: %s %d\n", proto, code)
	firstBytes := sumTunnels(px.forPort(srv.port))
	fmt.Printf("bytes for TLS 1.3 mutual handshake + first small request: %d\n", firstBytes)

	// One long poll held 3s by the server, with 3 status updates issued while it is held.
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		pr, c, err := do(hc, http.MethodGet, url+"/rendered?knownRenderedVersion=5&holdMs=3000", nil)
		fmt.Printf("long poll: %s %d err=%v\n", pr, c, err)
	}()
	time.Sleep(300 * time.Millisecond)
	body := bytes.Repeat([]byte("x"), 1024)
	for i := 0; i < 3; i++ {
		pr, c, err := do(hc, http.MethodPut, url+"/status", []byte(`{"pad":"`+string(body)+`"}`))
		fmt.Printf("status update %d during long poll: %s %d err=%v\n", i+1, pr, c, err)
	}
	wg.Wait()

	// Steady-state cost of one idle long-poll cycle (server answers 204 at once).
	before := sumTunnels(px.forPort(srv.port))
	if _, _, err := do(hc, http.MethodGet, url+"/rendered?knownRenderedVersion=5&holdMs=0", nil); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	cycle := sumTunnels(px.forPort(srv.port)) - before

	before = sumTunnels(px.forPort(srv.port))
	if _, _, err := do(hc, http.MethodPut, url+"/status", []byte(`{"pad":"`+string(body)+`"}`)); err != nil {
		return err
	}
	time.Sleep(200 * time.Millisecond)
	statusBytes := sumTunnels(px.forPort(srv.port)) - before

	fmt.Printf("CONNECT tunnels opened through the proxy: %d\n", len(px.forPort(srv.port)))
	fmt.Printf("TCP connections accepted by the server: %d\n", srv.newConns.Load())
	srv.mu.Lock()
	fmt.Printf("protocols seen by server: rendered=%v status=%v\n", srv.protos["rendered"], srv.protos["status"])
	srv.mu.Unlock()
	fmt.Printf("bytes for one idle long-poll cycle on a warm connection (request + 204): %d\n", cycle)
	fmt.Printf("bytes for one status PUT with a ~1 KiB JSON body on a warm connection: %d (body %d)\n", statusBytes, len(body)+10)
	return nil
}

// grpcScenario runs the agent gRPC client (internal/client.NewGRPCClientFromConfig,
// used for console streams) through the proxy, then idles to observe keepalive cost.
func grpcScenario(p *pki, px *forwardProxy, idle time.Duration, out *strings.Builder) error {
	srv, err := startServer(p, true)
	if err != nil {
		return err
	}
	defer srv.srv.Close()
	cfg := agentConfig(p, srv.port)
	rc, err := client.NewGRPCClientFromConfig(cfg, "")
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	stream, err := rc.Stream(ctx)
	if err == nil {
		_, err = stream.Recv()
	}
	st, _ := status.FromError(err)
	fmt.Fprintf(out, "gRPC Stream result: code=%s (Unimplemented means the RPC reached the server over HTTP/2)\n", st.Code())
	fmt.Fprintf(out, "CONNECT tunnels opened through the proxy: %d\n", len(px.forPort(srv.port)))
	srv.mu.Lock()
	fmt.Fprintf(out, "protocols seen by server: grpc=%v\n", srv.protos["grpc"])
	srv.mu.Unlock()

	before := sumTunnels(px.forPort(srv.port))
	time.Sleep(idle)
	fmt.Fprintf(out, "bytes on an idle gRPC connection over %s (client keepalive 30s, server 2m): %d\n", idle, sumTunnels(px.forPort(srv.port))-before)
	return nil
}

// wsScenario dials a WebSocket with the agent's mTLS config, restricted to
// http/1.1 ALPN as the upgrade requires. It dials once with Proxy nil (no
// proxy support) and once with http.ProxyFromEnvironment, which is what
// gorilla's DefaultDialer uses.
func wsScenario(p *pki, px *forwardProxy, out *strings.Builder) error {
	srv, err := startServer(p, true)
	if err != nil {
		return err
	}
	defer srv.srv.Close()
	cfg := agentConfig(p, srv.port)
	baseTLS, err := client.CreateTLSConfigFromConfig(cfg)
	if err != nil {
		return err
	}
	wsTLS := baseTLS.Clone()
	wsTLS.NextProtos = []string{"http/1.1"}
	wsTLS.ServerName = fakeHost
	wsURL := fmt.Sprintf("wss://%s:%d/ws/probe", fakeHost, srv.port)

	noProxyDialer := &websocket.Dialer{
		Proxy:            nil,
		TLSClientConfig:  wsTLS,
		HandshakeTimeout: 10 * time.Second,
		Subprotocols:     []string{"flightctl.probe.v1"},
	}
	_, _, err = noProxyDialer.Dial(wsURL, nil)
	fmt.Fprintf(out, "WebSocket dialer without proxy support (Proxy: nil): err=%v\n", err)
	fmt.Fprintf(out, "CONNECT tunnels opened by that dial: %d\n", len(px.forPort(srv.port)))

	envDialer := *noProxyDialer
	envDialer.Proxy = http.ProxyFromEnvironment
	conn, _, err := envDialer.Dial(wsURL, nil)
	if err != nil {
		fmt.Fprintf(out, "same dialer with Proxy: http.ProxyFromEnvironment: err=%v\n", err)
		return nil
	}
	defer conn.Close()
	fmt.Fprintf(out, "same dialer with Proxy: http.ProxyFromEnvironment: connected, subprotocol=%q, CONNECT tunnels=%d\n", conn.Subprotocol(), len(px.forPort(srv.port)))
	handshake := sumTunnels(px.forPort(srv.port))
	fmt.Fprintf(out, "bytes for TLS 1.3 mutual handshake + WebSocket upgrade: %d\n", handshake)

	pong := make(chan struct{}, 1)
	conn.SetPongHandler(func(string) error { pong <- struct{}{}; return nil })
	go func() {
		for {
			if _, _, err := conn.ReadMessage(); err != nil {
				return
			}
		}
	}()
	before := sumTunnels(px.forPort(srv.port))
	_ = conn.WriteControl(websocket.PingMessage, []byte("12345678"), time.Now().Add(5*time.Second))
	select {
	case <-pong:
	case <-time.After(5 * time.Second):
	}
	time.Sleep(200 * time.Millisecond)
	fmt.Fprintf(out, "bytes for one WebSocket Ping/Pong (8-byte payload): %d\n", sumTunnels(px.forPort(srv.port))-before)

	before = sumTunnels(px.forPort(srv.port))
	msg := bytes.Repeat([]byte("n"), 200)
	_ = conn.WriteMessage(websocket.TextMessage, msg)
	time.Sleep(300 * time.Millisecond)
	fmt.Fprintf(out, "bytes for one 200-byte text message echoed back: %d\n", sumTunnels(px.forPort(srv.port))-before)

	return nil
}

func main() {
	p, err := newPKI()
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var srvMu sync.Mutex
	backends := map[string]string{}
	pxLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	px := &forwardProxy{ln: pxLn, backend: func(hostport string) (string, bool) {
		host, port, err := net.SplitHostPort(hostport)
		if err != nil || host != fakeHost {
			return "", false
		}
		srvMu.Lock()
		defer srvMu.Unlock()
		if a, ok := backends[port]; ok {
			return a, true
		}
		return "127.0.0.1:" + port, true
	}}
	go px.serve()

	// Must be set before the first use of http.ProxyFromEnvironment, which caches it.
	_ = os.Setenv("HTTPS_PROXY", "http://"+pxLn.Addr().String())
	_ = os.Unsetenv("NO_PROXY")
	_ = os.Unsetenv("no_proxy")
	fmt.Printf("HTTPS_PROXY=%s; service addressed as %s (not resolvable without the proxy)\n", os.Getenv("HTTPS_PROXY"), fakeHost)
	fmt.Printf("go: %s\n", strings.TrimSpace(goVersion()))

	idle := 65 * time.Second
	var grpcOut, wsOut strings.Builder
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		if err := grpcScenario(p, px, idle, &grpcOut); err != nil {
			fmt.Fprintf(&grpcOut, "error: %v\n", err)
		}
	}()

	section("Agent HTTP client, server offers h2 + http/1.1 (as the agent listener does)")
	if err := httpScenario(p, px, true); err != nil {
		fmt.Println("error:", err)
	}
	section("Agent HTTP client, server path offers http/1.1 only (for example an h2-unaware middlebox)")
	if err := httpScenario(p, px, false); err != nil {
		fmt.Println("error:", err)
	}
	section("WebSocket dial with the agent mTLS config: no proxy support vs HTTPS_PROXY")
	if err := wsScenario(p, px, &wsOut); err != nil {
		fmt.Fprintf(&wsOut, "error: %v\n", err)
	}
	fmt.Print(wsOut.String())

	wg.Wait()
	section("Agent gRPC client (console path)")
	fmt.Print(grpcOut.String())
}

func goVersion() string { return runtime.Version() }
