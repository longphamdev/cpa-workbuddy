package workbuddy_test

import (
	"bufio"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"cpa-workbuddy/internal/workbuddy"
)

type testCertificate struct {
	tlsConfig *tls.Config
	roots     *x509.CertPool
}

func newTestCertificate(t *testing.T) testCertificate {
	t.Helper()
	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	caTemplate := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: "WorkBuddy Proxy Test CA"},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		IsCA:                  true,
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTemplate, caTemplate, &caKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	caCert, err := x509.ParseCertificate(caDER)
	if err != nil {
		t.Fatal(err)
	}
	leafKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	leafTemplate := &x509.Certificate{
		SerialNumber: big.NewInt(2),
		Subject:      pkix.Name{CommonName: "copilot.tencent.com"},
		DNSNames: []string{
			"copilot.tencent.com", "www.workbuddy.ai",
			"www.workbuddy.cn", "www.codebuddy.cn", "www.codebuddy.ai",
		},
		NotBefore:   time.Now().Add(-time.Hour),
		NotAfter:    time.Now().Add(time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	leafDER, err := x509.CreateCertificate(rand.Reader, leafTemplate, caCert, &leafKey.PublicKey, caKey)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(caCert)
	return testCertificate{
		roots: roots,
		tlsConfig: &tls.Config{
			Certificates: []tls.Certificate{{
				Certificate: [][]byte{leafDER, caDER},
				PrivateKey:  leafKey,
			}},
			NextProtos: []string{"http/1.1"},
		},
	}
}

type targetRecorder struct {
	mu      sync.Mutex
	paths   map[string]int
	headers []http.Header
	auth    []string
}

func newTargetRecorder() *targetRecorder {
	return &targetRecorder{paths: make(map[string]int)}
}

func (r *targetRecorder) record(req *http.Request) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paths[req.URL.Path]++
	r.headers = append(r.headers, req.Header.Clone())
	r.auth = append(r.auth, req.Header.Get("Authorization"))
}

func (r *targetRecorder) count(path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.paths[path]
}

func (r *targetRecorder) authorizations() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.auth...)
}

type testTarget struct {
	listener net.Listener
	server   *http.Server
	rec      *targetRecorder
	total    atomic.Int64
	active   atomic.Int64
}

type countingListener struct {
	net.Listener
	total  *atomic.Int64
	active *atomic.Int64
}

func (l countingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	l.total.Add(1)
	l.active.Add(1)
	return &countingConn{Conn: conn, active: l.active}, nil
}

type countingConn struct {
	net.Conn
	active *atomic.Int64
	once   sync.Once
}

func (c *countingConn) Close() error {
	c.once.Do(func() { c.active.Add(-1) })
	return c.Conn.Close()
}

func defaultWorkBuddyTargetHandler(rec *targetRecorder) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		rec.record(req)
		_, _ = io.ReadAll(req.Body)
		w.Header().Set("Content-Type", "application/json")
		path := req.URL.Path
		switch {
		case strings.HasSuffix(path, "/v2/plugin/auth/token/refresh"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"access-next","refreshToken":"refresh-next","expiresIn":3600,"refreshExpiresIn":7200,"domain":"copilot.tencent.com","tokenType":"Bearer"}}`)
		case strings.HasSuffix(path, "/v3/config"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		case strings.HasSuffix(path, "/billing/meter/get-user-resource-summary"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"IsPaidUser":false,"SubscriptionPackageName":"Free","CreditGroups":[{"Kind":"plan_base","CycleTotalCapacity":"500","CycleUsedCapacity":"100","CycleRemainCapacity":"400"}]}}`)
		case strings.HasSuffix(path, "/billing/meter/get-user-resource-paid-packages"), strings.HasSuffix(path, "/billing/meter/get-user-resource-free-packages"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"Accounts":[],"TotalCount":0}}`)
		case strings.HasSuffix(path, "/v2/billing/meter/checkin-activity-status"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"active":true,"today_checked_in":false}}`)
		case strings.HasSuffix(path, "/v2/billing/meter/daily-checkin"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"credit":100,"streak_days":1}}`)
		case strings.HasSuffix(path, "/v2/plugin/auth/state"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"state":"upstream-state","authUrl":"https://www.workbuddy.cn/login?state=upstream-state"}}`)
		case strings.HasSuffix(path, "/v2/plugin/auth/token"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"accessToken":"browser-access","refreshToken":"browser-refresh","expiresAt":1893456000000,"refreshExpiresAt":1924992000000,"domain":"account.workbuddy","tokenType":"Bearer"}}`)
		case strings.HasSuffix(path, "/v2/plugin/login/account"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"uid":"person","nickname":"Person","type":"personal"}}`)
		default:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"code":404,"message":"not found"}`)
		}
	}
}

func newTestTarget(t *testing.T, cert testCertificate, handler http.HandlerFunc) *testTarget {
	t.Helper()
	raw, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	rec := newTargetRecorder()
	if handler == nil {
		handler = defaultWorkBuddyTargetHandler(rec)
	}
	target := &testTarget{rec: rec}
	target.listener = countingListener{Listener: tls.NewListener(raw, cert.tlsConfig), total: &target.total, active: &target.active}
	target.server = &http.Server{Handler: handler}
	go func() { _ = target.server.Serve(target.listener) }()
	t.Cleanup(func() {
		_ = target.server.Close()
		_ = raw.Close()
	})
	return target
}

func (t *testTarget) addr() string { return t.listener.Addr().String() }

// useLocalTestTransport makes fixed WorkBuddy HTTPS endpoints trust the test
// certificate and resolve to the local direct target. Proxy addresses remain
// untouched, so any direct connection is recorded by directDials and the
// direct target instead of reaching the network.
func useLocalTestTransport(t *testing.T, cert testCertificate, directAddr string) *atomic.Int64 {
	t.Helper()
	directDials := &atomic.Int64{}
	old := http.DefaultTransport
	base, ok := old.(*http.Transport)
	if ok && base != nil {
		base = base.Clone()
	} else {
		base = &http.Transport{}
	}
	base.Proxy = nil
	base.TLSClientConfig = &tls.Config{RootCAs: cert.roots}
	dialer := &net.Dialer{Timeout: 5 * time.Second, KeepAlive: 30 * time.Second}
	base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(addr)
		if err == nil {
			switch host {
			case "copilot.tencent.com", "www.workbuddy.ai", "www.workbuddy.cn", "www.codebuddy.cn", "www.codebuddy.ai":
				directDials.Add(1)
				return dialer.DialContext(ctx, network, directAddr)
			}
		}
		return dialer.DialContext(ctx, network, addr)
	}
	http.DefaultTransport = base
	t.Cleanup(func() { http.DefaultTransport = old })
	return directDials
}

type httpProxyServer struct {
	listener net.Listener
	target   string
	username string
	password string
	mu       sync.Mutex
	targets  []string
	total    atomic.Int64
	active   atomic.Int64
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
	closed   chan struct{}
	once     sync.Once
}

func newHTTPProxy(t *testing.T, targetAddr, username, password string) *httpProxyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &httpProxyServer{
		listener: ln, target: targetAddr, username: username, password: password,
		conns: make(map[net.Conn]struct{}), closed: make(chan struct{}),
	}
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *httpProxyServer) addr() string { return p.listener.Addr().String() }

func (p *httpProxyServer) URL() string {
	host := p.addr()
	if p.username != "" || p.password != "" {
		return "http://" + p.username + ":" + p.password + "@" + host
	}
	return "http://" + host
}

func (p *httpProxyServer) Close() {
	p.once.Do(func() {
		close(p.closed)
		_ = p.listener.Close()
		p.mu.Lock()
		for conn := range p.conns {
			_ = conn.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
}

func (p *httpProxyServer) acceptLoop() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.total.Add(1)
		p.active.Add(1)
		p.mu.Lock()
		p.conns[conn] = struct{}{}
		p.mu.Unlock()
		p.wg.Go(func() {
			defer func() {
				_ = conn.Close()
				p.mu.Lock()
				delete(p.conns, conn)
				p.mu.Unlock()
				p.active.Add(-1)
			}()
			p.handle(conn)
		})
	}
}

func (p *httpProxyServer) handle(conn net.Conn) {
	reader := bufio.NewReader(conn)
	req, err := http.ReadRequest(reader)
	if err != nil {
		return
	}
	if req.Method != http.MethodConnect {
		_, _ = io.WriteString(conn, "HTTP/1.1 405 Method Not Allowed\r\n\r\n")
		return
	}
	if p.username != "" || p.password != "" {
		want := "Basic " + base64.StdEncoding.EncodeToString([]byte(p.username+":"+p.password))
		if req.Header.Get("Proxy-Authorization") != want {
			_, _ = io.WriteString(conn, "HTTP/1.1 407 Proxy Authentication Required\r\nProxy-Authenticate: Basic realm=\"test\"\r\n\r\n")
			return
		}
	}
	target := req.Host
	if target == "" {
		target = req.URL.Host
	}
	p.mu.Lock()
	p.targets = append(p.targets, target)
	p.mu.Unlock()
	upstream, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		_, _ = io.WriteString(conn, "HTTP/1.1 502 Bad Gateway\r\n\r\n")
		return
	}
	defer func() { _ = upstream.Close() }()
	_, _ = io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, reader)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, upstream)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
}

type socks5ProxyServer struct {
	listener net.Listener
	target   string
	username string
	password string
	mu       sync.Mutex
	targets  []string
	total    atomic.Int64
	active   atomic.Int64
	conns    map[net.Conn]struct{}
	wg       sync.WaitGroup
	closed   chan struct{}
	once     sync.Once
}

func newSOCKS5Proxy(t *testing.T, targetAddr, username, password string) *socks5ProxyServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	p := &socks5ProxyServer{
		listener: ln, target: targetAddr, username: username, password: password,
		conns: make(map[net.Conn]struct{}), closed: make(chan struct{}),
	}
	go p.acceptLoop()
	t.Cleanup(p.Close)
	return p
}

func (p *socks5ProxyServer) URL(scheme string) string {
	host := p.listener.Addr().String()
	if p.username != "" || p.password != "" {
		return scheme + "://" + p.username + ":" + p.password + "@" + host
	}
	return scheme + "://" + host
}

func (p *socks5ProxyServer) Close() {
	p.once.Do(func() {
		close(p.closed)
		_ = p.listener.Close()
		p.mu.Lock()
		for conn := range p.conns {
			_ = conn.Close()
		}
		p.mu.Unlock()
		p.wg.Wait()
	})
}

func (p *socks5ProxyServer) acceptLoop() {
	for {
		conn, err := p.listener.Accept()
		if err != nil {
			return
		}
		p.total.Add(1)
		p.active.Add(1)
		p.mu.Lock()
		p.conns[conn] = struct{}{}
		p.mu.Unlock()
		p.wg.Go(func() {
			defer func() {
				_ = conn.Close()
				p.mu.Lock()
				delete(p.conns, conn)
				p.mu.Unlock()
				p.active.Add(-1)
			}()
			p.handle(conn)
		})
	}
}

func (p *socks5ProxyServer) handle(conn net.Conn) {
	reader := bufio.NewReader(conn)
	version, err := reader.ReadByte()
	if err != nil || version != 5 {
		return
	}
	nMethods, err := reader.ReadByte()
	if err != nil {
		return
	}
	methods := make([]byte, nMethods)
	if _, err := io.ReadFull(reader, methods); err != nil {
		return
	}
	wantAuth := p.username != "" || p.password != ""
	if wantAuth {
		_, _ = conn.Write([]byte{5, 2})
		authVersion, err := reader.ReadByte()
		if err != nil || authVersion != 1 {
			return
		}
		ulen, err := reader.ReadByte()
		if err != nil {
			return
		}
		user := make([]byte, ulen)
		if _, err := io.ReadFull(reader, user); err != nil {
			return
		}
		plen, err := reader.ReadByte()
		if err != nil {
			return
		}
		pass := make([]byte, plen)
		if _, err := io.ReadFull(reader, pass); err != nil {
			return
		}
		if string(user) != p.username || string(pass) != p.password {
			_, _ = conn.Write([]byte{1, 1})
			return
		}
		_, _ = conn.Write([]byte{1, 0})
	} else {
		found := false
		for _, method := range methods {
			if method == 0 {
				found = true
			}
		}
		if !found {
			_, _ = conn.Write([]byte{5, 0xff})
			return
		}
		_, _ = conn.Write([]byte{5, 0})
	}
	header := make([]byte, 4)
	if _, err := io.ReadFull(reader, header); err != nil || header[0] != 5 || header[1] != 1 {
		return
	}
	var host string
	switch header[3] {
	case 1:
		addr := make([]byte, 4)
		if _, err := io.ReadFull(reader, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	case 3:
		length, err := reader.ReadByte()
		if err != nil {
			return
		}
		name := make([]byte, length)
		if _, err := io.ReadFull(reader, name); err != nil {
			return
		}
		host = string(name)
	case 4:
		addr := make([]byte, 16)
		if _, err := io.ReadFull(reader, addr); err != nil {
			return
		}
		host = net.IP(addr).String()
	default:
		return
	}
	port := make([]byte, 2)
	if _, err := io.ReadFull(reader, port); err != nil {
		return
	}
	p.mu.Lock()
	p.targets = append(p.targets, net.JoinHostPort(host, fmt.Sprint(int(port[0])<<8|int(port[1]))))
	p.mu.Unlock()
	upstream, err := net.DialTimeout("tcp", p.target, 5*time.Second)
	if err != nil {
		_, _ = conn.Write([]byte{5, 1, 0, 1, 0, 0, 0, 0, 0, 0})
		return
	}
	defer func() { _ = upstream.Close() }()
	_, _ = conn.Write([]byte{5, 0, 0, 1, 0, 0, 0, 0, 0, 0})
	done := make(chan struct{}, 2)
	go func() {
		_, _ = io.Copy(upstream, reader)
		if tcp, ok := upstream.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		_, _ = io.Copy(conn, upstream)
		if tcp, ok := conn.(*net.TCPConn); ok {
			_ = tcp.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
}

func (p *socks5ProxyServer) targetList() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.targets...)
}

func proxyAuth(t *testing.T, s *workbuddy.Service, site, uid, proxyURL string) workbuddy.AuthData {
	t.Helper()
	fields := map[string]any{
		"provider": "workbuddy", "type": "workbuddy", "credential_type": "browser", "version": 1,
		"site": site, "uid": uid, "enterprise_id": "", "display_name": "Proxy " + uid,
		"access_token": "access-" + uid, "refresh_token": "refresh-" + uid,
		"expires_at":         time.Now().Add(2 * time.Hour).UTC().Format(time.RFC3339Nano),
		"refresh_expires_at": time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano),
		"domain":             "copilot.tencent.com", "token_type": "Bearer",
	}
	if proxyURL != "" {
		fields["proxy_url"] = proxyURL
	}
	raw, err := json.Marshal(fields)
	if err != nil {
		t.Fatal(err)
	}
	result, err := invoke(s, context.Background(), "auth.parse", map[string]any{"Provider": "workbuddy", "RawJSON": raw}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return result.(workbuddy.ParseResponse).Auth
}

func hostCallWithoutHTTP(t *testing.T, h *fakeHostHarness) (hostCall, *atomic.Int64) {
	t.Helper()
	var calls atomic.Int64
	call := func(method string, raw []byte) ([]byte, error) {
		switch method {
		case "host.http.do", "host.http.operation_open", "host.http.cancel":
			calls.Add(1)
			return nil, errors.New("host HTTP callback must not run for a proxied account")
		}
		return h.call(method, raw)
	}
	return call, &calls
}

func TestProxyRoutesEveryNonChatRequest(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "proxy-user", "proxy-pass")
	auth := proxyAuth(t, s, "workbuddy", "route-all", proxy.URL())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)

	if _, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), call); err != nil {
		t.Fatalf("refresh through proxy: %v", err)
	}
	models, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
		"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
		"Metadata": auth.Metadata, "host_callback_id": "proxy-model",
	}, call)
	if err != nil || len(models.(workbuddy.ModelResponse).Models) == 0 {
		t.Fatalf("model discovery through proxy: %v", err)
	}
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "proxy-quota",
	}, call); err != nil {
		t.Fatalf("quota through proxy: %v", err)
	}
	res, err := s.RunAccountCheckin(context.Background(), "proxy-checkin", call, "workbuddy-a")
	if err != nil || res.Outcome != "claimed" {
		t.Fatalf("check-in through proxy: %+v err=%v", res, err)
	}
	if proxyTarget.rec.count("/v2/plugin/auth/token/refresh") == 0 ||
		proxyTarget.rec.count("/v3/config") == 0 ||
		proxyTarget.rec.count("/billing/meter/get-user-resource-summary") == 0 ||
		proxyTarget.rec.count("/v2/billing/meter/checkin-activity-status") == 0 ||
		proxyTarget.rec.count("/v2/billing/meter/daily-checkin") == 0 {
		t.Fatalf("proxy target paths = %v", proxyTarget.rec.paths)
	}
	if hostHTTP.Load() != 0 {
		t.Fatalf("host HTTP callback ran %d time(s) for proxied account", hostHTTP.Load())
	}
	if directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("direct connections = dials %d target %d, want 0", directDials.Load(), directTarget.total.Load())
	}
	if proxy.total.Load() == 0 {
		t.Fatal("local proxy saw no connections")
	}
}

func TestProxyPanelPaths(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	auth := proxyAuth(t, s, "workbuddy", "panel-scheduler", proxy.URL())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)

	res, err := s.HandleManagement(context.Background(), "panel-proxy", call, http.MethodPost,
		"/v0/management/plugins/cpa-workbuddy/credits", nil, []byte(`{"auth_index":"workbuddy-a"}`), "test")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("panel credits through proxy: status=%d err=%v", res.StatusCode, err)
	}
	if proxyTarget.rec.count("/billing/meter/get-user-resource-summary") == 0 ||
		proxyTarget.rec.count("/v2/billing/meter/checkin-activity-status") == 0 {
		t.Fatalf("panel did not use proxy paths: %v", proxyTarget.rec.paths)
	}

	if _, err := s.RunAccountCheckin(context.Background(), "checkin-proxy", call, "workbuddy-a"); err != nil {
		t.Fatal(err)
	}
	if proxyTarget.rec.count("/v2/billing/meter/daily-checkin") == 0 {
		t.Fatal("check-in did not go through proxy")
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestTwoAccountsUseDifferentProxiesConcurrently(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	targetA := newTestTarget(t, cert, nil)
	targetB := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxyA := newHTTPProxy(t, targetA.addr(), "", "")
	proxyB := newSOCKS5Proxy(t, targetB.addr(), "socks-user", "socks-pass")
	authA := proxyAuth(t, s, "workbuddy", "account-a", proxyA.URL())
	authB := proxyAuth(t, s, "workbuddy-ai", "account-b", proxyB.URL("socks5h"))
	h := newFakeHostHarness(t, []workbuddy.AuthData{authA, authB})
	call, hostHTTP := hostCallWithoutHTTP(t, h)

	// Both proxies must receive their request before either response is sent.
	release := make(chan struct{})
	var arrived sync.WaitGroup
	arrived.Add(2)
	blocking := func(next http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/v3/config") {
				arrived.Done()
				<-release
			}
			next(w, r)
		}
	}
	targetA.server.Handler = blocking(defaultWorkBuddyTargetHandler(targetA.rec))
	targetB.server.Handler = blocking(defaultWorkBuddyTargetHandler(targetB.rec))

	results := make(chan error, 2)
	for _, tc := range []struct {
		auth workbuddy.AuthData
	}{
		{authA}, {authB},
	} {
		go func(auth workbuddy.AuthData) {
			_, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
				"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
				"Metadata": auth.Metadata,
			}, call)
			results <- err
		}(tc.auth)
	}
	done := make(chan struct{})
	go func() { arrived.Wait(); close(done) }()
	select {
	case <-done:
		close(release)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("both accounts did not reach their proxies concurrently")
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Fatalf("concurrent proxied discovery failed: %v", err)
		}
	}
	authsA := targetA.rec.authorizations()
	authsB := targetB.rec.authorizations()
	if len(authsA) == 0 || len(authsB) == 0 {
		t.Fatalf("proxy targets saw auth A=%v B=%v", authsA, authsB)
	}
	for _, got := range authsA {
		if got != "Bearer access-account-a" {
			t.Fatalf("proxy A saw another account's credential: %q", got)
		}
	}
	for _, got := range authsB {
		if got != "Bearer access-account-b" {
			t.Fatalf("proxy B saw another account's credential: %q", got)
		}
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestChangedProxyURLAppliesToNextRequest(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	targetA := newTestTarget(t, cert, nil)
	targetB := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxyA := newHTTPProxy(t, targetA.addr(), "", "")
	proxyB := newHTTPProxy(t, targetB.addr(), "", "")
	auth := proxyAuth(t, s, "workbuddy", "changing-proxy", proxyA.URL())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, _ := hostCallWithoutHTTP(t, h)

	discoverWith := func(proxyURL string) {
		t.Helper()
		auth.Metadata["proxy_url"] = proxyURL
		auth.ProxyURL = proxyURL
		if _, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
			"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
			"Metadata": auth.Metadata,
		}, call); err != nil {
			t.Fatalf("discover with %s: %v", proxyURL, err)
		}
	}
	discoverWith(proxyA.URL())
	if targetA.rec.count("/v3/config") != 1 || targetB.rec.count("/v3/config") != 0 {
		t.Fatalf("first request target counts A=%d B=%d", targetA.rec.count("/v3/config"), targetB.rec.count("/v3/config"))
	}
	discoverWith(proxyB.URL())
	if targetA.rec.count("/v3/config") != 1 || targetB.rec.count("/v3/config") != 1 {
		t.Fatalf("second request target counts A=%d B=%d", targetA.rec.count("/v3/config"), targetB.rec.count("/v3/config"))
	}
	if directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("direct connections occurred: dials=%d target=%d", directDials.Load(), directTarget.total.Load())
	}
}

func TestInvalidAndUnreachableProxyNeverFallBackDirect(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedListener.Addr().String()
	_ = closedListener.Close()

	for _, tc := range []struct {
		name     string
		proxyURL string
	}{
		{"invalid", "not-a-proxy"},
		{"unsupported", "ftp://leakuser:leakpass@127.0.0.1:21"},
		{"unreachable", "http://leakuser:leakpass@" + closedAddr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := proxyAuth(t, s, "workbuddy", "bad-"+tc.name, tc.proxyURL)
			h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
			call, hostHTTP := hostCallWithoutHTTP(t, h)
			check := func(label string, err error) {
				t.Helper()
				if err == nil {
					t.Fatalf("%s with %s proxy unexpectedly succeeded", label, tc.name)
				}
				message := err.Error()
				if strings.Contains(message, "leakuser") || strings.Contains(message, "leakpass") {
					t.Fatalf("%s leaked proxy credentials: %v", label, err)
				}
				if !strings.Contains(strings.ToLower(message), "proxy") {
					t.Fatalf("%s error is not clear about the proxy: %v", label, err)
				}
			}

			_, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), call)
			check("refresh", err)
			modelResult, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
				"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
				"Metadata": auth.Metadata,
			}, call)
			if err != nil {
				t.Fatalf("model discovery without snapshot with %s proxy returned error %v; want unavailable without error", tc.name, err)
			}
			if response := modelResult.(workbuddy.ModelResponse); len(response.Models) != 0 || response.AuthUpdate.ID != "" {
				t.Fatalf("model discovery without snapshot with %s proxy = %+v", tc.name, response)
			}
			_, err = invoke(s, context.Background(), "quota.fetch", map[string]any{
				"auth_index": "workbuddy-a", "host_callback_id": "bad-proxy-quota",
			}, call)
			check("quota", err)
			res, err := s.RunAccountCheckin(context.Background(), "bad-proxy-checkin", call, "workbuddy-a")
			if err != nil {
				check("check-in", err)
			} else if res.Outcome != "failed" || !strings.Contains(strings.ToLower(res.Message), "proxy") {
				t.Fatalf("check-in with %s proxy = %+v", tc.name, res)
			}
			if hostHTTP.Load() != 0 {
				t.Fatalf("%s proxy used host HTTP %d time(s)", tc.name, hostHTTP.Load())
			}
			if directDials.Load() != 0 || directTarget.total.Load() != 0 {
				t.Fatalf("%s proxy fell back to direct: dials=%d target=%d", tc.name, directDials.Load(), directTarget.total.Load())
			}
		})
	}
	if proxyTarget.total.Load() != 0 {
		t.Fatalf("bad proxies sent traffic to target through %s: %d", proxy.addr(), proxyTarget.total.Load())
	}
}

func storedProxySnapshotAuth(t *testing.T, proxyURL string, expiring bool) workbuddy.AuthData {
	t.Helper()
	auth := guardTestAuth(t, "workbuddy", "stored-snapshot", []map[string]any{
		{"id": "kept-model", "name": "Kept Model", "credit_rate": 1, "free": false},
	})
	var raw map[string]any
	if err := json.Unmarshal(auth.StorageJSON, &raw); err != nil {
		t.Fatal(err)
	}
	raw["proxy_url"] = proxyURL
	if expiring {
		raw["expires_at"] = time.Now().Add(time.Minute).UTC().Format(time.RFC3339Nano)
		raw["refresh_token"] = "refresh-snapshot"
		raw["refresh_expires_at"] = time.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parseRefreshAuth(t, encoded)
}

func TestProxyDiscoveryFailureKeepsStoredSnapshot(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	closedListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := closedListener.Addr().String()
	_ = closedListener.Close()

	for _, tc := range []struct {
		name     string
		proxyURL string
		expiring bool
	}{
		{"invalid", "not-a-proxy", false},
		{"unreachable", "http://" + closedAddr, false},
		{"invalid-renewal", "not-a-proxy", true},
		{"unreachable-renewal", "http://" + closedAddr, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			auth := storedProxySnapshotAuth(t, tc.proxyURL, tc.expiring)
			var diagnostics []map[string]any
			var hostHTTP atomic.Int64
			call := func(method string, raw []byte) ([]byte, error) {
				switch method {
				case "host.http.do", "host.http.operation_open", "host.http.cancel":
					hostHTTP.Add(1)
					return nil, errors.New("host HTTP callback must not run for a proxied account")
				case "host.log":
					var entry struct {
						Fields map[string]any `json:"fields"`
					}
					if json.Unmarshal(raw, &entry) == nil && entry.Fields != nil {
						diagnostics = append(diagnostics, entry.Fields)
					}
					return []byte(`{"ok":true,"result":{}}`), nil
				default:
					return nil, errors.New("unexpected callback " + method)
				}
			}
			result, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
				"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
				"Metadata": auth.Metadata,
			}, call)
			if err != nil {
				t.Fatalf("discovery with stored snapshot and %s proxy returned error: %v", tc.name, err)
			}
			response := result.(workbuddy.ModelResponse)
			if len(response.Models) != 1 || response.Models[0].ID != "wb/kept-model" {
				t.Fatalf("models = %+v, want stored snapshot wb/kept-model", response.Models)
			}
			if response.AuthUpdate.ID != "" {
				t.Fatalf("temporary proxy failure overwrote credential: %+v", response.AuthUpdate)
			}
			if len(diagnostics) == 0 {
				t.Fatal("proxy discovery failure did not emit a diagnostic")
			}
			fields := diagnostics[len(diagnostics)-1]
			if fields["status"] != "snapshot" || fields["reason"] != "temporary_failure" {
				t.Fatalf("discovery diagnostic = %v, want snapshot/temporary_failure", fields)
			}
			if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
				t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
			}
		})
	}
	if proxyTarget.total.Load() != 0 || proxy.total.Load() != 0 {
		t.Fatalf("failed proxy discovery sent traffic: target=%d proxy=%d", proxyTarget.total.Load(), proxy.total.Load())
	}
}

func TestPanelProxyDiscoveryFailureKeepsStoredSnapshot(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	auth := storedProxySnapshotAuth(t, proxy.URL(), false)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	// Force the panel's live refresh through a proxy that accepts connections
	// and then fails before answering.
	proxyTarget.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proxyTarget.rec.record(req)
		if hijacker, ok := w.(http.Hijacker); ok {
			if conn, _, err := hijacker.Hijack(); err == nil {
				_ = conn.Close()
			}
		}
	})
	call, hostHTTP := hostCallWithoutHTTP(t, h)
	res, err := s.HandleManagement(context.Background(), "panel-fail", call, http.MethodGet,
		"/v0/management/plugins/cpa-workbuddy/models", map[string][]string{"auth_index": {"workbuddy-a"}, "refresh": {"1"}}, nil, "test")
	if err == nil && res.StatusCode == http.StatusOK {
		t.Fatal("panel model refresh with failing proxy unexpectedly succeeded")
	}
	h.mu.Lock()
	stored := h.authMap["workbuddy-a"]["json"].(map[string]any)
	h.mu.Unlock()
	snapshot, ok := stored["model_snapshot"].(map[string]any)
	if !ok || snapshot == nil {
		t.Fatalf("panel proxy failure removed stored model snapshot: %v", stored["model_snapshot"])
	}
	models, _ := snapshot["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("panel proxy failure changed stored snapshot models: %v", snapshot["models"])
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestRefreshSaveProxyFailureKeepsStoredSnapshot(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	auth := storedProxySnapshotAuth(t, proxy.URL(), true)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)
	proxyTarget.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proxyTarget.rec.record(req)
		if strings.HasSuffix(req.URL.Path, "/v3/config") {
			if hijacker, ok := w.(http.Hijacker); ok {
				if conn, _, err := hijacker.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
			return
		}
		defaultWorkBuddyTargetHandler(proxyTarget.rec)(w, req)
	})
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "refresh-save-snapshot",
	}, call); err != nil {
		t.Fatalf("quota with refresh and failed snapshot discovery: %v", err)
	}
	h.mu.Lock()
	stored := h.authMap["workbuddy-a"]["json"].(map[string]any)
	h.mu.Unlock()
	if stored["access_token"] != "access-next" {
		t.Fatalf("refresh save did not persist rotated token: %v", stored["access_token"])
	}
	snapshot, ok := stored["model_snapshot"].(map[string]any)
	if !ok || snapshot == nil {
		t.Fatalf("refresh save removed stored model snapshot: %v", stored["model_snapshot"])
	}
	models, _ := snapshot["models"].([]any)
	if len(models) != 1 {
		t.Fatalf("refresh save changed stored snapshot models: %v", snapshot["models"])
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestProxyCancellationAndCloseReleaseConnections(t *testing.T) {
	s := workbuddy.New()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	auth := proxyAuth(t, s, "workbuddy", "cancel-close", proxy.URL())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)

	entered := make(chan struct{})
	release := make(chan struct{})
	var once, enteredOnce sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	defer unblock()
	proxyTarget.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proxyTarget.rec.record(req)
		if strings.HasSuffix(req.URL.Path, "/billing/meter/get-user-resource-summary") {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
		defaultWorkBuddyTargetHandler(proxyTarget.rec)(w, req)
	})

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.FetchAccountQuota(ctx, "cancel-proxy", call, "workbuddy-a", nil)
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy request did not reach target")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancelled proxy request returned success")
		}
		var detail *workbuddy.Error
		if !errors.As(err, &detail) || detail.Code != "request_cancelled" || detail.HTTPStatus != 408 {
			t.Fatalf("cancelled proxy request = %#v %v, want request_cancelled/408", detail, err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("cancelled proxy request did not return")
	}
	unblock()

	// A successful request closes its idle connection before returning.
	if _, err := s.FetchAccountQuota(context.Background(), "close-proxy", call, "workbuddy-a", nil); err != nil {
		t.Fatalf("quota before Close: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for proxy.active.Load() != 0 || proxyTarget.active.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("idle proxy connections remain: proxy=%d target=%d", proxy.active.Load(), proxyTarget.active.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}

	// Close waits for an in-flight proxy request and releases its connection.
	entered2 := make(chan struct{})
	release2 := make(chan struct{})
	var once2, enteredOnce2 sync.Once
	unblock2 := func() { once2.Do(func() { close(release2) }) }
	defer unblock2()
	proxyTarget.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proxyTarget.rec.record(req)
		if strings.HasSuffix(req.URL.Path, "/billing/meter/get-user-resource-summary") {
			enteredOnce2.Do(func() { close(entered2) })
			<-release2
		}
		defaultWorkBuddyTargetHandler(proxyTarget.rec)(w, req)
	})
	requestDone := make(chan struct{})
	go func() {
		_, _ = invoke(s, context.Background(), "quota.fetch", map[string]any{
			"auth_index": "workbuddy-a", "host_callback_id": "close-inflight",
		}, call)
		close(requestDone)
	}()
	select {
	case <-entered2:
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not reach target")
	}
	closeDone := make(chan struct{})
	go func() { s.Close(); close(closeDone) }()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not finish after cancelling in-flight proxy request")
	}
	select {
	case <-requestDone:
	default:
		t.Fatal("Close returned before in-flight request finished")
	}
	unblock2()
	deadline = time.Now().Add(5 * time.Second)
	for proxy.active.Load() != 0 || proxyTarget.active.Load() != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("connections remain after Close: proxy=%d target=%d", proxy.active.Load(), proxyTarget.active.Load())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestProxyURLSurvivesRefreshSaveReloginAndImport(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	proxyURL := proxy.URL()
	auth := proxyAuth(t, s, "workbuddy", "keep-proxy", proxyURL)
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)

	refreshed, err := invoke(s, context.Background(), "auth.refresh", refreshWire(auth), call)
	if err != nil {
		t.Fatal(err)
	}
	got := refreshed.(workbuddy.RefreshResponse).Auth
	if got.ProxyURL != proxyURL || got.Metadata["proxy_url"] != proxyURL {
		t.Fatalf("refresh lost proxy_url: ProxyURL=%q Metadata=%v", got.ProxyURL, got.Metadata["proxy_url"])
	}

	// Model refresh through the panel saves a new snapshot via host.auth.save.
	res, err := s.HandleManagement(context.Background(), "save-proxy", call, http.MethodGet,
		"/v0/management/plugins/cpa-workbuddy/models", map[string][]string{"auth_index": {"workbuddy-a"}, "refresh": {"1"}}, nil, "test")
	if err != nil || res.StatusCode != http.StatusOK {
		t.Fatalf("model refresh/save through proxy: status=%d err=%v", res.StatusCode, err)
	}
	h.mu.Lock()
	var saved map[string]any
	if raw, ok := h.saved["workbuddy-a.json"]; ok {
		_ = json.Unmarshal(raw, &saved)
	}
	h.mu.Unlock()
	if saved == nil {
		saved = h.authMap["workbuddy-a"]["json"].(map[string]any)
	}
	if saved["proxy_url"] != proxyURL {
		t.Fatalf("save lost proxy_url: %v", saved["proxy_url"])
	}

	// A token refresh followed by save must also keep the host-managed proxy_url.
	h.mu.Lock()
	stored := h.authMap["workbuddy-a"]["json"].(map[string]any)
	stored["expires_at"] = time.Now().Add(-time.Minute).UTC().Format(time.RFC3339Nano)
	stored["refresh_token"] = "refresh-keep-proxy"
	h.mu.Unlock()
	if _, err := invoke(s, context.Background(), "quota.fetch", map[string]any{
		"auth_index": "workbuddy-a", "host_callback_id": "refresh-save-proxy",
	}, call); err != nil {
		t.Fatalf("quota after token refresh save: %v", err)
	}
	h.mu.Lock()
	refreshedStored := h.authMap["workbuddy-a"]["json"].(map[string]any)
	h.mu.Unlock()
	if refreshedStored["proxy_url"] != proxyURL || refreshedStored["access_token"] != "access-next" {
		t.Fatalf("token refresh save lost proxy_url or token: proxy=%v token=%v", refreshedStored["proxy_url"], refreshedStored["access_token"])
	}

	// New login of the same identity must keep the host-managed proxy_url.
	loginHost := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	loginHost.handler = func(_, reqURL string, _ []byte) (int, []byte) {
		switch {
		case strings.Contains(reqURL, "/v2/plugin/auth/state"):
			return 200, []byte(`{"code":0,"data":{"state":"upstream-workbuddy","authUrl":"https://www.workbuddy.cn/login?state=upstream-workbuddy"}}`)
		case strings.Contains(reqURL, "/v2/plugin/auth/token"):
			return 200, []byte(`{"code":0,"data":{"accessToken":"browser-access","refreshToken":"browser-refresh","expiresAt":1893456000000,"refreshExpiresAt":1924992000000,"domain":"account.workbuddy","tokenType":"Bearer"}}`)
		case strings.Contains(reqURL, "/v2/plugin/login/account"):
			return 200, []byte(`{"code":0,"data":{"uid":"keep-proxy","nickname":"Relogin","type":"personal"}}`)
		default:
			return 404, []byte(`{}`)
		}
	}
	flow := begin(t, s, "workbuddy", loginHost.call)
	polled := poll(t, s, context.Background(), flow.State, loginHost.call)
	if polled.Status != "success" || polled.Auth.ProxyURL != proxyURL || polled.Auth.Metadata["proxy_url"] != proxyURL {
		t.Fatalf("relogin lost proxy_url: status=%q ProxyURL=%q Metadata=%v", polled.Status, polled.Auth.ProxyURL, polled.Auth.Metadata["proxy_url"])
	}

	// Importing over the account must keep its host-managed proxy_url.
	importBody := `{"text":"[{\"access_token\":\"imported-access\",\"refresh_token\":\"imported-refresh\",\"uid\":\"keep-proxy\",\"domain\":\"copilot.tencent.com\",\"expiresAt\":1893456000000}]","indexes":[0]}`
	importRes, err := s.HandleManagement(context.Background(), "import-proxy", call, http.MethodPost,
		"/v0/management/plugins/cpa-workbuddy/transfer/import", nil, []byte(importBody), "test")
	if err != nil || importRes.StatusCode != http.StatusOK {
		t.Fatalf("import over proxy account: status=%d err=%v", importRes.StatusCode, err)
	}
	h.mu.Lock()
	imported := h.authMap["workbuddy-a"]["json"].(map[string]any)
	h.mu.Unlock()
	if imported["proxy_url"] != proxyURL || imported["access_token"] != "imported-access" {
		t.Fatalf("import lost proxy_url or token: %v %v", imported["proxy_url"], imported["access_token"])
	}
	if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestExplicitDirectProxySettingAndNoProxyAccount(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	directAuth := proxyAuth(t, s, "workbuddy", "explicit-direct", "direct")
	hostAuth := proxyAuth(t, s, "workbuddy", "no-proxy", "")
	h := newFakeHostHarness(t, []workbuddy.AuthData{directAuth, hostAuth})
	call, hostHTTP := hostCallWithoutHTTP(t, h)
	// The no-proxy account must keep using the host callback.
	h.handler = func(_, reqURL string, _ []byte) (int, []byte) {
		if strings.HasSuffix(reqURL, "/v3/config") {
			return 200, []byte(`{"code":0,"data":{"agents":[{"name":"cli","models":["hy4flash"]}],"models":[{"id":"hy4flash"}]}}`)
		}
		return 404, []byte(`{}`)
	}

	if _, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
		"AuthID": directAuth.ID, "AuthProvider": directAuth.Provider, "StorageJSON": directAuth.StorageJSON,
		"Metadata": directAuth.Metadata,
	}, call); err != nil {
		t.Fatalf("explicit direct discovery: %v", err)
	}
	if directTarget.rec.count("/v3/config") != 1 || directDials.Load() == 0 {
		t.Fatalf("explicit direct setting did not dial directly: target=%d dials=%d", directTarget.rec.count("/v3/config"), directDials.Load())
	}
	if proxyTarget.total.Load() != 0 || proxy.total.Load() != 0 {
		t.Fatalf("explicit direct setting used proxy: target=%d proxy=%d", proxyTarget.total.Load(), proxy.total.Load())
	}

	// Account without proxy_url keeps the host path exactly as before.
	auth := proxyAuth(t, s, "workbuddy", "host-path", "")
	hostHarness := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	hostHarness.handler = h.handler
	if _, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
		"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
		"Metadata": auth.Metadata,
	}, hostHarness.call); err != nil {
		t.Fatalf("host-path discovery: %v", err)
	}
	hostHarness.mu.Lock()
	hostRequests := len(hostHarness.requests)
	hostHarness.mu.Unlock()
	if hostRequests == 0 {
		t.Fatal("account without proxy_url did not use host HTTP")
	}
	if hostHTTP.Load() != 0 {
		t.Fatalf("unexpected host HTTP rejection for account without proxy_url: %d", hostHTTP.Load())
	}
}

func TestChatRejectsInvalidProxyBeforeHostAndKeepsValidProxyOnHost(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")

	invalid := proxyAuth(t, s, "workbuddy", "chat-invalid", "not-a-proxy")
	req := chatWireRequest(invalid, false)
	req["AuthMetadata"] = invalid.Metadata
	var hostCalls atomic.Int64
	_, err := invoke(s, context.Background(), "executor.execute", req, func(method string, _ []byte) ([]byte, error) {
		hostCalls.Add(1)
		return nil, errors.New("host must not be called")
	})
	var detail *workbuddy.Error
	if !errors.As(err, &detail) || detail.Code != "invalid_proxy" || detail.HTTPStatus != 400 {
		t.Fatalf("invalid chat proxy error = %#v %v, want invalid_proxy/400", detail, err)
	}
	if hostCalls.Load() != 0 {
		t.Fatalf("invalid chat proxy called host %d time(s)", hostCalls.Load())
	}

	valid := proxyAuth(t, s, "workbuddy", "chat-valid", proxy.URL())
	req = chatWireRequest(valid, false)
	req["AuthMetadata"] = valid.Metadata
	host := &responseStreamHost{chunks: responseChunks(translationUpstream("openai", "OK"), 7), closed: make(chan struct{})}
	var streamCalls atomic.Int64
	call := func(method string, raw []byte) ([]byte, error) {
		if method == "host.http.do_stream" {
			streamCalls.Add(1)
		}
		return host.call(method, raw)
	}
	if _, err := invoke(s, context.Background(), "executor.execute", req, call); err != nil {
		t.Fatalf("valid chat proxy failed: %v", err)
	}
	if streamCalls.Load() == 0 {
		t.Fatal("valid chat did not use host HTTP")
	}
	if proxy.total.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("chat unexpectedly used local proxy/direct path: proxy=%d dials=%d target=%d", proxy.total.Load(), directDials.Load(), directTarget.total.Load())
	}
}

func TestCheckinUnknownProxyOutcomeIsNotSentTwice(t *testing.T) {
	s := workbuddy.New()
	defer s.Close()
	cert := newTestCertificate(t)
	proxyTarget := newTestTarget(t, cert, nil)
	directTarget := newTestTarget(t, cert, nil)
	directDials := useLocalTestTransport(t, cert, directTarget.addr())
	proxy := newHTTPProxy(t, proxyTarget.addr(), "", "")
	auth := proxyAuth(t, s, "workbuddy", "uncertain-checkin", proxy.URL())
	h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
	call, _ := hostCallWithoutHTTP(t, h)

	var daily atomic.Int64
	proxyTarget.server.Handler = http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		proxyTarget.rec.record(req)
		if strings.HasSuffix(req.URL.Path, "/v2/billing/meter/daily-checkin") {
			daily.Add(1)
			hijacker, ok := w.(http.Hijacker)
			if !ok {
				t.Error("test target cannot hijack response")
				return
			}
			conn, _, err := hijacker.Hijack()
			if err == nil {
				_ = conn.Close()
			}
			return
		}
		defaultWorkBuddyTargetHandler(proxyTarget.rec)(w, req)
	})
	res, err := s.RunAccountCheckin(context.Background(), "uncertain-proxy", call, "workbuddy-a")
	if err != nil {
		t.Fatal(err)
	}
	if daily.Load() != 1 || res.Outcome != "failed" {
		t.Fatalf("ambiguous proxy check-in outcome=%+v daily=%d", res, daily.Load())
	}
	if directDials.Load() != 0 || directTarget.total.Load() != 0 {
		t.Fatalf("ambiguous check-in fell back to direct: dials=%d target=%d", directDials.Load(), directTarget.total.Load())
	}
}

func TestSOCKS5ProxyVariants(t *testing.T) {
	for _, tc := range []struct {
		name     string
		scheme   string
		username string
		password string
	}{
		{"socks5-no-auth", "socks5", "", ""},
		{"socks5-with-auth", "socks5", "user5", "pass5"},
		{"socks5h-with-auth", "socks5h", "user5h", "pass5h"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := workbuddy.New()
			defer s.Close()
			cert := newTestCertificate(t)
			proxyTarget := newTestTarget(t, cert, nil)
			directTarget := newTestTarget(t, cert, nil)
			directDials := useLocalTestTransport(t, cert, directTarget.addr())
			proxy := newSOCKS5Proxy(t, proxyTarget.addr(), tc.username, tc.password)
			auth := proxyAuth(t, s, "workbuddy", "socks-"+tc.name, proxy.URL(tc.scheme))
			h := newFakeHostHarness(t, []workbuddy.AuthData{auth})
			call, hostHTTP := hostCallWithoutHTTP(t, h)
			if _, err := invoke(s, context.Background(), "model.for_auth", map[string]any{
				"AuthID": auth.ID, "AuthProvider": auth.Provider, "StorageJSON": auth.StorageJSON,
				"Metadata": auth.Metadata,
			}, call); err != nil {
				t.Fatalf("model discovery through %s: %v", tc.name, err)
			}
			targets := proxy.targetList()
			if len(targets) == 0 || targets[0] != "copilot.tencent.com:443" {
				t.Fatalf("SOCKS5 target list = %v", targets)
			}
			if proxyTarget.rec.count("/v3/config") == 0 {
				t.Fatal("SOCKS5 proxy did not carry model discovery")
			}
			if hostHTTP.Load() != 0 || directDials.Load() != 0 || directTarget.total.Load() != 0 {
				t.Fatalf("hostHTTP=%d directDials=%d directTarget=%d, want all 0", hostHTTP.Load(), directDials.Load(), directTarget.total.Load())
			}
		})
	}
}
