package local

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"time"

	"github.com/rhadp/fleetctl/internal/apierr"
)

// ProxyOptions says where the TLS proxy listens and where it passes requests.
type ProxyOptions struct {
	// Listen is the host:port the proxy accepts TLS connections on; an empty
	// host means every interface.
	Listen string
	// Upstream is the fleet service's plain HTTP address, host:port.
	Upstream string
	// CertFile and KeyFile are the server certificate and its key, PEM.
	CertFile string
	KeyFile  string
	// ErrorLog receives the proxy's errors (failed handshakes, an upstream
	// that does not answer); nil logs to the standard logger.
	ErrorLog *log.Logger
}

// Proxy ends TLS in front of the fleet service: it passes every request that
// arrives over TLS to the plain upstream, and nothing else. A request sent
// without TLS is answered by the TLS listener with 400 and never reaches the
// upstream.
type Proxy struct {
	ln  net.Listener
	srv *http.Server
}

// ListenProxy loads the server certificate and binds opts.Listen. Serve then
// accepts connections.
func ListenProxy(opts ProxyOptions) (*Proxy, error) {
	cert, err := tls.LoadX509KeyPair(opts.CertFile, opts.KeyFile)
	if err != nil {
		return nil, fmt.Errorf("loading server certificate: %w", err)
	}
	if _, _, err := net.SplitHostPort(opts.Upstream); err != nil {
		return nil, fmt.Errorf("upstream address %q: %w", opts.Upstream, err)
	}
	target := &url.URL{Scheme: "http", Host: opts.Upstream}

	rp := &httputil.ReverseProxy{
		Rewrite: func(r *httputil.ProxyRequest) {
			r.SetURL(target)
			// The fleet service sees the host the caller asked for.
			r.Out.Host = r.In.Host
			r.SetXForwarded()
		},
		// Pass streamed answers on as they come.
		FlushInterval: -1,
		ErrorLog:      opts.ErrorLog,
		// When the fleet service does not answer, say so in its own error
		// envelope, so that every answer under the endpoint carries one.
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
			if opts.ErrorLog != nil {
				opts.ErrorLog.Printf("fleetd proxy: upstream %s: %v", opts.Upstream, err)
			}
			apierr.Write(w, http.StatusBadGateway, "the fleet service does not answer", apierr.TypeFor(http.StatusServiceUnavailable))
		},
	}

	ln, err := net.Listen("tcp", opts.Listen)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", opts.Listen, err)
	}
	srv := &http.Server{
		Handler:           rp,
		TLSConfig:         &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12},
		ReadHeaderTimeout: 30 * time.Second,
		ErrorLog:          opts.ErrorLog,
	}
	return &Proxy{ln: ln, srv: srv}, nil
}

// Addr is the address the proxy listens on.
func (p *Proxy) Addr() string { return p.ln.Addr().String() }

// Serve accepts TLS connections until Shutdown, and returns nil after it.
func (p *Proxy) Serve() error {
	err := p.srv.ServeTLS(p.ln, "", "")
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}

// Shutdown stops accepting connections and waits for the requests in flight
// until ctx ends.
func (p *Proxy) Shutdown(ctx context.Context) error {
	return p.srv.Shutdown(ctx)
}
