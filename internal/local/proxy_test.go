package local

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/txsvc/fleetctl/internal/pki"
)

// startTestProxy starts the proxy on a free loopback port in front of
// upstream, under a fresh CA, and returns its address and the CA's pool.
func startTestProxy(t *testing.T, upstream string) (string, *x509.CertPool) {
	t.Helper()
	now := time.Now()
	ca, err := pki.NewCA(now)
	if err != nil {
		t.Fatalf("NewCA: %v", err)
	}
	cert, err := pki.NewServerCert(ca, now, []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("NewServerCert: %v", err)
	}
	dir := t.TempDir()
	certFile, keyFile := filepath.Join(dir, "server.crt"), filepath.Join(dir, "server.key")
	if err := cert.Write(certFile, keyFile); err != nil {
		t.Fatalf("write server certificate: %v", err)
	}

	p, err := ListenProxy(ProxyOptions{
		Listen:   "127.0.0.1:0",
		Upstream: upstream,
		CertFile: certFile,
		KeyFile:  keyFile,
	})
	if err != nil {
		t.Fatalf("ListenProxy: %v", err)
	}
	done := make(chan error, 1)
	go func() { done <- p.Serve() }()
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.Shutdown(ctx); err != nil {
			t.Errorf("proxy Shutdown: %v", err)
		}
		if err := <-done; err != nil {
			t.Errorf("proxy Serve: %v", err)
		}
	})

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	return p.Addr(), pool
}

func TestProxyRefusesPlainHTTPWithoutPassingItOn(t *testing.T) {
	var count atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		count.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"status":"ok"}`)
	}))
	defer upstream.Close()

	addr, pool := startTestProxy(t, strings.TrimPrefix(upstream.URL, "http://"))

	// Plain HTTP on the TLS port.
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	conn.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(conn, "GET /healthz HTTP/1.1\r\nHost: localhost\r\nConnection: close\r\n\r\n"); err != nil {
		t.Fatalf("write plain request: %v", err)
	}
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err == nil {
		resp.Body.Close()
		if resp.StatusCode == http.StatusOK {
			t.Errorf("plain HTTP request on the TLS port answered 200")
		}
	}
	conn.Close()
	if n := count.Load(); n != 0 {
		t.Fatalf("upstream received %d requests after a plain HTTP request, want 0", n)
	}

	// The same request over TLS, trusting the CA.
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}},
	}
	resp, err = client.Get("https://" + addr + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz over TLS: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /healthz over TLS = %d %s, want 200", resp.StatusCode, body)
	}
	if string(body) != `{"status":"ok"}` {
		t.Errorf("body over TLS = %q, want the upstream's", body)
	}
	if n := count.Load(); n != 1 {
		t.Fatalf("upstream received %d requests, want 1", n)
	}
}

func TestProxyTellsUpstreamTheRequestCameOverTLS(t *testing.T) {
	var proto, host atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proto.Store(r.Header.Get("X-Forwarded-Proto"))
		host.Store(r.Host)
	}))
	defer upstream.Close()

	addr, pool := startTestProxy(t, strings.TrimPrefix(upstream.URL, "http://"))
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}},
	}
	_, port, _ := net.SplitHostPort(addr)
	req, _ := http.NewRequest(http.MethodGet, "https://"+addr+"/version", nil)
	req.Host = "localhost:" + port
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("GET over TLS: %v", err)
	}
	resp.Body.Close()
	if got := proto.Load(); got != "https" {
		t.Errorf("X-Forwarded-Proto = %v, want https", got)
	}
	if got := host.Load(); got != "localhost:"+port {
		t.Errorf("upstream Host = %v, want the caller's localhost:%s", got, port)
	}
}

func TestListenProxyRefusesMissingCertificate(t *testing.T) {
	dir := t.TempDir()
	_, err := ListenProxy(ProxyOptions{
		Listen:   "127.0.0.1:0",
		Upstream: "127.0.0.1:1",
		CertFile: filepath.Join(dir, "server.crt"),
		KeyFile:  filepath.Join(dir, "server.key"),
	})
	if err == nil {
		t.Fatalf("ListenProxy started without a certificate")
	}
}

func TestProxyAnswersTheErrorEnvelopeWhenTheFleetServiceDoesNotAnswer(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	closed := ln.Addr().String()
	ln.Close()

	addr, pool := startTestProxy(t, closed)
	client := &http.Client{
		Timeout:   5 * time.Second,
		Transport: &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "localhost"}},
	}
	resp, err := client.Get("https://" + addr + "/api/v1/ca")
	if err != nil {
		t.Fatalf("GET over TLS: %v", err)
	}
	defer resp.Body.Close()
	var env struct {
		Error struct {
			Code      int    `json:"code"`
			Message   string `json:"message"`
			ErrorType string `json:"error_type"`
		} `json:"error"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&env); err != nil {
		t.Fatalf("answer %d is not an error envelope: %v", resp.StatusCode, err)
	}
	if resp.StatusCode != http.StatusBadGateway || env.Error.Code != http.StatusBadGateway ||
		env.Error.ErrorType != "unavailable" || env.Error.Message == "" {
		t.Errorf("answer = %d %+v, want 502 with error_type unavailable and a message", resp.StatusCode, env.Error)
	}
}
