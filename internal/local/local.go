// Package local runs the fleet service on a developer machine: `fleetd serve`
// on the loopback address behind `fleetd proxy`, which ends TLS under a
// certificate authority of the machine's own, and `fleetd broker`, the MQTT
// broker between the devices and the fleet service, under the same authority:
// three background processes whose state lives in one directory.
package local

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/pki"
)

// The default ports of the fleet service's plain HTTP, of the TLS proxy and
// of the broker.
const (
	DefaultPlainPort  = 8080
	DefaultTLSPort    = 8443
	DefaultBrokerPort = 8883
)

// DefaultDeviceAddress is the address devices reach this machine by unless
// Options.DeviceAddress says otherwise: the one a device in QEMU, on QEMU's
// user networking, calls the machine that runs it. No interface of the
// machine has it, so the certificates name it beside the machine's own
// addresses: a device trusts only a certificate that names the address it
// called.
const DefaultDeviceAddress = "10.0.2.2"

// fleetServiceName is the common name of the fleet service's client
// certificate, by which the broker knows it.
const fleetServiceName = broker.FleetService

// The files of the state directory.
const (
	DBFile         = "fleetd.db"
	AdminTokenFile = "admin-token"
	CACertFile     = "ca.crt"
	CAKeyFile      = "ca.key"
	ServerCertFile = "server.crt"
	ServerKeyFile  = "server.key"
	// BrokerCertFile and BrokerKeyFile are the broker's server certificate.
	BrokerCertFile = "broker.crt"
	BrokerKeyFile  = "broker.key"
	// ClientCertFile and ClientKeyFile are the certificate the fleet service
	// connects to the broker with.
	ClientCertFile = "fleet-service.crt"
	ClientKeyFile  = "fleet-service.key"
	FleetdPIDFile  = "fleetd.pid"
	ProxyPIDFile   = "proxy.pid"
	BrokerPIDFile  = "broker.pid"
	FleetdLogFile  = "fleetd.log"
	ProxyLogFile   = "proxy.log"
	BrokerLogFile  = "broker.log"
)

// apikitTokenFile is where apikit's first start writes the admin token, in
// its configuration directory, which is the state directory. apikit refuses
// to start while it exists, so the first start moves it to AdminTokenFile.
const apikitTokenFile = "admin_token"

const (
	// readyTimeout bounds the wait for /readyz through the proxy.
	readyTimeout = 30 * time.Second
	// firstStartTimeout bounds apikit's first start.
	firstStartTimeout = 60 * time.Second
	// stopTimeout is how long a process has to exit after SIGTERM before it
	// gets SIGKILL.
	stopTimeout = 15 * time.Second
	// renewBefore is how long before it expires a certificate is issued
	// anew.
	renewBefore = 30 * 24 * time.Hour
)

// Options says where the local fleet service keeps its state and listens.
type Options struct {
	// StateDir holds the database, the admin token, the CA, the
	// certificates, the process ids and the logs.
	StateDir string
	// FleetdPath is the fleetd binary to start; empty means the running one.
	FleetdPath string
	// PlainPort is the fleet service's plain HTTP port on 127.0.0.1; zero
	// means DefaultPlainPort.
	PlainPort int
	// TLSPort is the TLS proxy's port on every interface; zero means
	// DefaultTLSPort.
	TLSPort int
	// BrokerPort is the broker's port on every interface; zero means
	// DefaultBrokerPort.
	BrokerPort int
	// DeviceAddress is the name or address devices reach this machine by,
	// which the fleet service tells an approved device as the broker's;
	// empty means DefaultDeviceAddress. The certificates name it.
	DeviceAddress string
	// AdminEmail is the admin's email for the first start; else ADMIN_EMAIL.
	AdminEmail string
	// Log receives what Up and Down do; nil discards it.
	Log io.Writer
}

// Endpoint is how to reach the local fleet service and its broker from this
// machine: what `fleetd local up` prints.
type Endpoint struct {
	EndpointURL    string `json:"endpoint_url"`
	AdminTokenFile string `json:"admin_token_file"`
	CAFile         string `json:"ca_file"`
	// BrokerURL is the broker's address, tls://localhost:<port>. A device
	// is told the address of Options.DeviceAddress instead.
	BrokerURL string `json:"broker_url"`
}

// Up starts the broker, the fleet service and the TLS proxy, and returns once
// the broker accepts a TLS connection and the fleet service answers /readyz
// through the proxy. On the first run, when the state directory holds no
// database, it does apikit's first start with the admin's email, keeps the
// admin token in AdminTokenFile, and creates the CA and the certificates;
// later runs reuse them. It starts nothing while one of the three ports is in
// use, and when a step fails after a process was started it stops what it
// started.
func Up(ctx context.Context, opts Options) (*Endpoint, error) {
	o, err := opts.resolve()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(o.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating state directory: %w", err)
	}
	// The directory holds the database and the logs: keep it the owner's,
	// also when it existed before.
	if err := os.Chmod(o.StateDir, 0o700); err != nil {
		return nil, fmt.Errorf("setting the mode of the state directory: %w", err)
	}

	firstRun := !exists(o.path(DBFile))
	if firstRun && o.AdminEmail == "" {
		return nil, errors.New("the first start needs the admin's email: set ADMIN_EMAIL")
	}
	if !firstRun {
		if err := o.recoverAdminToken(); err != nil {
			return nil, err
		}
	}

	if err := checkPortFree(o.TLSPort, "the TLS proxy's port", ":"+strconv.Itoa(o.TLSPort), loopbackAddr(o.TLSPort)); err != nil {
		return nil, err
	}
	if err := checkPortFree(o.PlainPort, "the fleet service's port", loopbackAddr(o.PlainPort)); err != nil {
		return nil, err
	}
	if err := checkPortFree(o.BrokerPort, "the broker's port", ":"+strconv.Itoa(o.BrokerPort), loopbackAddr(o.BrokerPort)); err != nil {
		return nil, err
	}

	if firstRun {
		if err := o.firstStart(ctx); err != nil {
			o.removeDatabase()
			return nil, err
		}
	}
	ca, err := o.ensureCerts(time.Now())
	if err != nil {
		return nil, err
	}

	brokerProc, serve, proxy, err := o.startAll(ctx, ca)
	if err != nil {
		return nil, err
	}
	ep := &Endpoint{
		EndpointURL:    "https://localhost:" + strconv.Itoa(o.TLSPort),
		AdminTokenFile: o.path(AdminTokenFile),
		CAFile:         o.path(CACertFile),
		BrokerURL:      "tls://localhost:" + strconv.Itoa(o.BrokerPort),
	}
	if err := o.waitReady(ctx, ep.EndpointURL, ca, serve, proxy, brokerProc); err != nil {
		o.stop(proxy)
		o.stop(serve)
		o.stop(brokerProc)
		return nil, err
	}
	return ep, nil
}

// startAll starts the broker, the fleet service and the TLS proxy, in that
// order, and returns once the broker accepts a TLS connection under ca. When
// one of them does not start it stops those it started before.
func (o Options) startAll(ctx context.Context, ca *pki.KeyPair) (brokerProc, serve, proxy *child, err error) {
	// The broker comes first, so that the fleet service finds it at its
	// first attempt and a device that is approved is not kept waiting.
	brokerProc, err = o.start("fleetd broker", BrokerLogFile, BrokerPIDFile,
		[]string{
			"FLEETD_BROKER_ADDR=:" + strconv.Itoa(o.BrokerPort),
			"FLEETD_BROKER_CERT_FILE=" + o.path(BrokerCertFile),
			"FLEETD_BROKER_KEY_FILE=" + o.path(BrokerKeyFile),
			"FLEETD_CA_CERT_FILE=" + o.path(CACertFile),
		},
		"broker")
	if err != nil {
		return nil, nil, nil, err
	}
	if err := o.waitBroker(ctx, ca, brokerProc); err != nil {
		o.stop(brokerProc)
		return nil, nil, nil, err
	}

	devicePort := net.JoinHostPort(o.DeviceAddress, strconv.Itoa(o.BrokerPort))
	serve, err = o.start("fleetd serve", FleetdLogFile, FleetdPIDFile,
		[]string{
			"FLEETD_CA_CERT_FILE=" + o.path(CACertFile),
			"FLEETD_CA_KEY_FILE=" + o.path(CAKeyFile),
			// The fleet service reaches the broker on this machine; a
			// device is told the address it reaches the machine by.
			"FLEETD_BROKER_URL=tls://" + loopbackAddr(o.BrokerPort),
			"FLEETD_BROKER_CLIENT_CERT_FILE=" + o.path(ClientCertFile),
			"FLEETD_BROKER_CLIENT_KEY_FILE=" + o.path(ClientKeyFile),
			"FLEETD_BROKER_PUBLIC_URL=tls://" + devicePort,
		},
		"serve", "--db", o.path(DBFile), "--addr", loopbackAddr(o.PlainPort))
	if err != nil {
		o.stop(brokerProc)
		return nil, nil, nil, err
	}
	proxy, err = o.start("fleetd proxy", ProxyLogFile, ProxyPIDFile, nil,
		"proxy", "--listen", ":"+strconv.Itoa(o.TLSPort), "--upstream", loopbackAddr(o.PlainPort),
		"--cert", o.path(ServerCertFile), "--key", o.path(ServerKeyFile))
	if err != nil {
		o.stop(serve)
		o.stop(brokerProc)
		return nil, nil, nil, err
	}
	return brokerProc, serve, proxy, nil
}

// Down stops the TLS proxy, the fleet service and the broker from their
// recorded process ids and keeps the state directory. It succeeds when none
// of them runs.
func Down(opts Options) error {
	o, err := opts.resolve()
	if err != nil {
		return err
	}
	var errs []error
	for _, p := range []struct{ name, pidFile string }{
		{"fleetd proxy", ProxyPIDFile},
		{"fleetd serve", FleetdPIDFile},
		{"fleetd broker", BrokerPIDFile},
	} {
		if err := o.stopRecorded(p.name, p.pidFile); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// resolve fills in the defaults and makes the state directory absolute.
func (opts Options) resolve() (Options, error) {
	o := opts
	if o.StateDir == "" {
		return o, errors.New("no state directory")
	}
	abs, err := filepath.Abs(o.StateDir)
	if err != nil {
		return o, fmt.Errorf("state directory %q: %w", o.StateDir, err)
	}
	o.StateDir = abs
	if o.PlainPort == 0 {
		o.PlainPort = DefaultPlainPort
	}
	if o.TLSPort == 0 {
		o.TLSPort = DefaultTLSPort
	}
	if o.BrokerPort == 0 {
		o.BrokerPort = DefaultBrokerPort
	}
	for _, port := range []int{o.PlainPort, o.TLSPort, o.BrokerPort} {
		if port < 1 || port > 65535 {
			return o, fmt.Errorf("port %d: must be a number from 1 to 65535", port)
		}
	}
	if o.PlainPort == o.TLSPort {
		return o, fmt.Errorf("the fleet service and the TLS proxy cannot share port %d", o.PlainPort)
	}
	if o.BrokerPort == o.PlainPort || o.BrokerPort == o.TLSPort {
		return o, fmt.Errorf("the broker cannot share port %d with the fleet service or the TLS proxy", o.BrokerPort)
	}
	if o.DeviceAddress == "" {
		o.DeviceAddress = DefaultDeviceAddress
	}
	if strings.ContainsAny(o.DeviceAddress, " \t/:@") && net.ParseIP(o.DeviceAddress) == nil {
		return o, fmt.Errorf("device address %q: must be a host name or an IP address", o.DeviceAddress)
	}
	if o.FleetdPath == "" {
		exe, err := os.Executable()
		if err != nil {
			return o, fmt.Errorf("finding the fleetd binary: %w", err)
		}
		o.FleetdPath = exe
	}
	if o.AdminEmail == "" {
		o.AdminEmail = os.Getenv("ADMIN_EMAIL")
	}
	if o.Log == nil {
		o.Log = io.Discard
	}
	return o, nil
}

func (o Options) path(name string) string { return filepath.Join(o.StateDir, name) }

func (o Options) logf(format string, args ...any) {
	fmt.Fprintf(o.Log, "fleetd local: "+format+"\n", args...)
}

// firstStart runs apikit's first start on a new database in the state
// directory and moves the admin token it wrote to AdminTokenFile.
func (o Options) firstStart(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, firstStartTimeout)
	defer cancel()

	logFile, err := openLog(o.path(FleetdLogFile))
	if err != nil {
		return err
	}
	defer logFile.Close()

	cmd := exec.CommandContext(ctx, o.FleetdPath, "serve",
		"--db", o.path(DBFile), "--addr", loopbackAddr(o.PlainPort), "--admin-email", o.AdminEmail)
	cmd.Env = o.childEnv(nil)
	cmd.Dir = o.StateDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("first start: %w; see %s", err, o.path(FleetdLogFile))
	}

	written := o.path(apikitTokenFile)
	if !exists(written) {
		return fmt.Errorf("first start wrote no admin token to %s; see %s", written, o.path(FleetdLogFile))
	}
	if err := moveToken(written, o.path(AdminTokenFile)); err != nil {
		return err
	}
	o.logf("first start done; admin token in %s", o.path(AdminTokenFile))
	return nil
}

// recoverAdminToken moves an admin token that an interrupted first start
// left where apikit wrote it, and refuses a state directory whose admin
// token is gone.
func (o Options) recoverAdminToken() error {
	if exists(o.path(AdminTokenFile)) {
		return nil
	}
	if exists(o.path(apikitTokenFile)) {
		return moveToken(o.path(apikitTokenFile), o.path(AdminTokenFile))
	}
	return fmt.Errorf("%s holds a database but no %s: the admin token is lost; remove %s to start afresh",
		o.StateDir, AdminTokenFile, o.StateDir)
}

// removeDatabase removes a database a failed first start left, so that the
// next run is a first run again.
func (o Options) removeDatabase() {
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		_ = os.Remove(o.path(DBFile + suffix))
	}
}

// ensureCerts loads the CA and the three certificates under it from the
// state directory, creating the CA when there is none. The proxy's and the
// broker's server certificates are for the names and addresses of the
// machine, the address QEMU devices call and the device address; the fleet
// service's client certificate has the common name the broker knows it by.
// Each is issued when there is none, it is not under the CA, it is about to
// expire, or it misses a name or an address.
func (o Options) ensureCerts(now time.Time) (*pki.KeyPair, error) {
	caCert, caKey := o.path(CACertFile), o.path(CAKeyFile)
	var ca *pki.KeyPair
	switch {
	case exists(caCert) && exists(caKey):
		loaded, err := pki.Load(caCert, caKey)
		if err != nil {
			return nil, fmt.Errorf("loading the CA: %w", err)
		}
		ca = loaded
	case !exists(caCert) && !exists(caKey):
		created, err := pki.NewCA(now)
		if err != nil {
			return nil, err
		}
		if err := created.Write(caCert, caKey); err != nil {
			return nil, err
		}
		ca = created
		o.logf("created the CA %s", caCert)
	default:
		return nil, fmt.Errorf("%s needs both %s and %s, or neither", o.StateDir, CACertFile, CAKeyFile)
	}

	names, ips := machineAddresses()
	if !slices.ContainsFunc(ips, qemuHostAddress.Equal) {
		ips = append(ips, qemuHostAddress)
	}
	if ip := net.ParseIP(o.DeviceAddress); ip != nil {
		if !slices.ContainsFunc(ips, ip.Equal) {
			ips = append(ips, ip)
		}
	} else if o.DeviceAddress != "" && !slices.Contains(names, o.DeviceAddress) {
		names = append(names, o.DeviceAddress)
	}
	for _, server := range []struct{ what, certFile, keyFile string }{
		{"the server certificate", ServerCertFile, ServerKeyFile},
		{"the broker's server certificate", BrokerCertFile, BrokerKeyFile},
	} {
		certFile, keyFile := o.path(server.certFile), o.path(server.keyFile)
		if exists(certFile) && exists(keyFile) {
			if cur, err := pki.Load(certFile, keyFile); err == nil && issuedBy(cur, ca, now) && covers(cur, names, ips) {
				continue
			}
		}
		cert, err := pki.NewServerCert(ca, now, names, ips)
		if err != nil {
			return nil, err
		}
		if err := cert.Write(certFile, keyFile); err != nil {
			return nil, err
		}
		o.logf("issued %s %s", server.what, certFile)
	}

	certFile, keyFile := o.path(ClientCertFile), o.path(ClientKeyFile)
	if exists(certFile) && exists(keyFile) {
		if cur, err := pki.Load(certFile, keyFile); err == nil && issuedBy(cur, ca, now) && cur.Cert.Subject.CommonName == fleetServiceName {
			return ca, nil
		}
	}
	cert, err := pki.NewClientCert(ca, now, fleetServiceName)
	if err != nil {
		return nil, err
	}
	if err := cert.Write(certFile, keyFile); err != nil {
		return nil, err
	}
	o.logf("issued the fleet service's client certificate %s", certFile)
	return ca, nil
}

// issuedBy says whether cert is signed by ca and valid for a while yet.
func issuedBy(cert, ca *pki.KeyPair, now time.Time) bool {
	return cert.Cert.CheckSignatureFrom(ca.Cert) == nil && now.Add(renewBefore).Before(cert.Cert.NotAfter)
}

// covers says whether cert is valid for every name and address.
func covers(cert *pki.KeyPair, names []string, ips []net.IP) bool {
	for _, name := range names {
		if !slices.Contains(cert.Cert.DNSNames, name) {
			return false
		}
	}
	for _, ip := range ips {
		if !slices.ContainsFunc(cert.Cert.IPAddresses, ip.Equal) {
			return false
		}
	}
	return true
}

// child is a process Up started.
type child struct {
	name    string
	pid     int
	pidFile string
	exited  chan struct{}
}

// start starts fleetd with args as a background process in a session of its
// own, with its output appended to logName and its process id in pidName.
func (o Options) start(name, logName, pidName string, env []string, args ...string) (*child, error) {
	logFile, err := openLog(o.path(logName))
	if err != nil {
		return nil, err
	}
	defer logFile.Close()

	// The process id file is locked and handed to the child, which holds the
	// lock as long as it runs: Down signals a recorded id only while the
	// file is locked, so never a later process that reused the id.
	pidFile, err := os.OpenFile(o.path(pidName), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return nil, fmt.Errorf("recording the process id of %s: %w", name, err)
	}
	defer pidFile.Close()
	if err := syscall.Flock(int(pidFile.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, fmt.Errorf("locking %s: %w", pidFile.Name(), err)
	}

	cmd := exec.Command(o.FleetdPath, args...)
	cmd.Env = o.childEnv(env)
	cmd.Dir = o.StateDir
	cmd.Stdout = logFile
	cmd.Stderr = logFile
	cmd.ExtraFiles = []*os.File{pidFile}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		_ = os.Remove(pidFile.Name())
		return nil, fmt.Errorf("starting %s: %w", name, err)
	}
	c := &child{name: name, pid: cmd.Process.Pid, pidFile: o.path(pidName), exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		close(c.exited)
	}()
	if _, err := pidFile.WriteString(strconv.Itoa(c.pid) + "\n"); err != nil {
		o.stop(c)
		return nil, fmt.Errorf("recording the process id of %s: %w", name, err)
	}
	o.logf("started %s (pid %d), log %s", name, c.pid, o.path(logName))
	return c, nil
}

// stop stops a process Up started and removes its process id file.
func (o Options) stop(c *child) {
	_ = syscall.Kill(c.pid, syscall.SIGTERM)
	select {
	case <-c.exited:
	case <-time.After(stopTimeout):
		_ = syscall.Kill(c.pid, syscall.SIGKILL)
		<-c.exited
	}
	_ = os.Remove(c.pidFile)
	o.logf("stopped %s (pid %d)", c.name, c.pid)
}

// stopRecorded stops the process whose id pidName records, when it still
// runs, and removes the file.
func (o Options) stopRecorded(name, pidName string) error {
	pidFile := o.path(pidName)
	f, err := os.Open(pidFile)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", pidFile, err)
	}
	defer f.Close()
	data, err := io.ReadAll(f)
	if err != nil {
		return fmt.Errorf("reading %s: %w", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil || pid <= 0 {
		_ = os.Remove(pidFile)
		return nil
	}
	if running(f) {
		_ = syscall.Kill(pid, syscall.SIGTERM)
		if !waitGone(pid, stopTimeout) {
			_ = syscall.Kill(pid, syscall.SIGKILL)
			if !waitGone(pid, stopTimeout) {
				return fmt.Errorf("%s (pid %d) did not stop", name, pid)
			}
		}
		o.logf("stopped %s (pid %d)", name, pid)
	}
	if err := os.Remove(pidFile); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("removing %s: %w", pidFile, err)
	}
	return nil
}

// running says whether the process that recorded pidFile still runs: it
// holds the file's lock as long as it does.
func running(pidFile *os.File) bool {
	err := syscall.Flock(int(pidFile.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
	if err == nil {
		_ = syscall.Flock(int(pidFile.Fd()), syscall.LOCK_UN)
		return false
	}
	return errors.Is(err, syscall.EWOULDBLOCK)
}

// waitGone waits until pid no longer runs, at most for d.
func waitGone(pid int, d time.Duration) bool {
	deadline := time.Now().Add(d)
	for {
		if syscall.Kill(pid, 0) != nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// waitBroker does TLS handshakes with the broker on the loopback address,
// trusting only ca and presenting the fleet service's client certificate,
// until one succeeds, the broker exits, or readyTimeout passes. With the
// certificate the broker has nothing to refuse, so the wait leaves no
// refusal in its log.
func (o Options) waitBroker(ctx context.Context, ca *pki.KeyPair, proc *child) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	client, err := tls.LoadX509KeyPair(o.path(ClientCertFile), o.path(ClientKeyFile))
	if err != nil {
		return fmt.Errorf("loading the fleet service's client certificate: %w", err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	dialer := &tls.Dialer{
		NetDialer: &net.Dialer{Timeout: 2 * time.Second},
		Config:    &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{client}},
	}
	addr := loopbackAddr(o.BrokerPort)
	var last error
	for {
		select {
		case <-proc.exited:
			return fmt.Errorf("%s exited while starting; see %s", proc.name, o.path(BrokerLogFile))
		default:
		}
		conn, err := dialer.DialContext(ctx, "tcp", addr)
		if err == nil {
			conn.Close()
			return nil
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("the broker did not accept a TLS connection on %s within %s: %v; see %s",
				addr, readyTimeout, last, o.path(BrokerLogFile))
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// waitReady polls endpoint's /readyz, trusting only ca, until it answers 200,
// a process exits, or readyTimeout passes.
func (o Options) waitReady(ctx context.Context, endpoint string, ca *pki.KeyPair, children ...*child) error {
	ctx, cancel := context.WithTimeout(ctx, readyTimeout)
	defer cancel()

	pool := x509.NewCertPool()
	pool.AddCert(ca.Cert)
	transport := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool}, DisableKeepAlives: true}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 2 * time.Second}

	url := endpoint + "/readyz"
	var last error
	for {
		for _, c := range children {
			select {
			case <-c.exited:
				return fmt.Errorf("%s exited while starting; see the logs in %s", c.name, o.StateDir)
			default:
			}
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return err
		}
		resp, err := client.Do(req)
		if err == nil {
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return nil
			}
			err = fmt.Errorf("status %d", resp.StatusCode)
		}
		last = err
		select {
		case <-ctx.Done():
			return fmt.Errorf("the fleet service did not answer %s within %s: %v; see the logs in %s",
				url, readyTimeout, last, o.StateDir)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// childEnv is this process's environment for a fleetd child: without the
// settings Up passes as flags, with apikit's configuration directory set to
// the state directory, and with extra added.
func (o Options) childEnv(extra []string) []string {
	var env []string
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		switch name {
		case "ADMIN_EMAIL", "FLEETD_ADDR", "FLEETD_DB", "FLEETD_CA_CERT_FILE", "XDG_CONFIG_HOME":
			continue
		}
		// The broker's settings and the fleet service's of the broker are
		// Up's to give: none is taken from the caller's environment.
		if strings.HasPrefix(name, "FLEETD_BROKER_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "XDG_CONFIG_HOME="+o.StateDir)
	return append(env, extra...)
}

// checkPortFree binds each of addrs once and releases it, and names port
// when one of them is in use.
func checkPortFree(port int, what string, addrs ...string) error {
	for _, addr := range addrs {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			return fmt.Errorf("port %d, %s, is in use: %w", port, what, err)
		}
		ln.Close()
	}
	return nil
}

func loopbackAddr(port int) string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) }

// moveToken moves the admin token from to to and leaves it readable by its
// owner alone.
func moveToken(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return fmt.Errorf("moving the admin token: %w", err)
	}
	if err := os.Chmod(to, 0o600); err != nil {
		return fmt.Errorf("setting the mode of %s: %w", to, err)
	}
	return nil
}

func openLog(path string) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("opening log %s: %w", path, err)
	}
	return f, nil
}

func exists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// machineAddresses is where the server certificates' names and addresses
// come from.
var machineAddresses = pki.MachineAddresses

// qemuHostAddress is DefaultDeviceAddress, which the server certificates name
// whatever the device address is: `make vm-up` gives it to its devices.
var qemuHostAddress = net.ParseIP(DefaultDeviceAddress).To4()
