// Package fleetd is the fleet service: apikit's server with the fleet's
// permissions, a readiness check that writes to the database, and one error
// format for every refusal.
package fleetd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/approvals"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/enrollment"
	"github.com/rhadp/fleetctl/internal/features"
	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/kube"
	"github.com/rhadp/fleetctl/internal/mcpserver"
	"github.com/txsvc/apikit"
)

// DefaultAddr is where the fleet service listens when neither Options.Addr
// nor FLEETD_ADDR names an address: the loopback interface only.
const DefaultAddr = "127.0.0.1:8080"

// healthCheckTimeout bounds the database round trip of one readiness check.
const healthCheckTimeout = 2 * time.Second

// Options says where the fleet service keeps its data and listens. An empty
// field falls back to its environment variable, then to a default.
type Options struct {
	// DBPath is the SQLite database file; else FLEETD_DB, else apikit's
	// database.path.
	DBPath string
	// Addr is the host:port to listen on; else FLEETD_ADDR, else
	// DefaultAddr. It overrides apikit's server.bind and server.port.
	Addr string
	// AdminEmail is the admin's email for apikit's first start; else
	// ADMIN_EMAIL. It is ignored once the database has an admin token.
	AdminEmail string
	// Now is the clock enrollment reads, for the creation and the expiry of
	// enrollment tokens and the validity of device certificates, and the
	// clock of the fleets and the devices: their creation times, the time a
	// device's report arrived, and so whether a device is Online, and the
	// clock an operator's decision on a held change is timed by. time.Now
	// when nil.
	Now func() time.Time
	// Signer issues the certificates of approved devices; else the signer
	// FLEETD_SIGNER names, the local signer when it is unset or "local".
	Signer enrollment.Signer
	// SignTimeout is how long an approval waits for the signer;
	// enrollment.DefaultSignTimeout, 30 s, when 0.
	SignTimeout time.Duration
	// CACertFile and CAKeyFile hold the CA certificates the fleet service
	// runs under and the CA's private key, PEM; else the files
	// FLEETD_CA_CERT_FILE and FLEETD_CA_KEY_FILE name when they are read,
	// which is at each use.
	CACertFile string
	CAKeyFile  string
	// BrokerPublicURL is the address devices reach the MQTT broker at, which
	// an approved device is told; else FLEETD_BROKER_PUBLIC_URL, read at
	// each answer.
	BrokerPublicURL string
	// BrokerURL is the MQTT broker the fleet service connects to,
	// tls://host:port; else FLEETD_BROKER_URL. Without one the fleet service
	// runs without a broker.
	BrokerURL string
	// BrokerClientCertFile and BrokerClientKeyFile hold the certificate the
	// fleet service shows the broker and its private key, PEM; else
	// FLEETD_BROKER_CLIENT_CERT_FILE and FLEETD_BROKER_CLIENT_KEY_FILE.
	BrokerClientCertFile string
	BrokerClientKeyFile  string
	// BrokerRetryCap is the longest wait between two attempts to connect to
	// the broker; DefaultBrokerRetryCap, 60 s, when 0.
	BrokerRetryCap time.Duration
	// NoNudges keeps the fleet service from telling a device that its desired
	// state changed. Only tests set it, to see a device find a change by
	// itself.
	NoNudges bool
	// EntitlementPassInterval is how often the fleet service looks for
	// entitlements that ended, by Now, and works the desired state of their
	// devices out again; DefaultEntitlementPassInterval, 60 s, when 0.
	EntitlementPassInterval time.Duration
	// RenewalSignTimeout is how long the renewal of a device's certificate
	// waits for the signer before the device is answered that it cannot be
	// issued now; DefaultRenewalSignTimeout, 60 s, when 0.
	RenewalSignTimeout time.Duration
	// RegistryPublicURL and RegistryCredentialURL are the two public
	// addresses of the registry front, https://host[:port] each: the
	// registry endpoint devices pull from and the credential endpoint a
	// device asks for its pull credential. The environment's
	// FLEETD_REGISTRY_PUBLIC_URL and FLEETD_REGISTRY_CREDENTIAL_URL when "";
	// without both there is no front.
	RegistryPublicURL     string
	RegistryCredentialURL string
	// CAOverlap is how long the overlap lasts that starts when the CA is
	// replaced, in which certificates under the old and the new CA both
	// count; else FLEETD_CA_OVERLAP, a duration such as 720h, else
	// DefaultCAOverlap, 30 days.
	CAOverlap time.Duration
	// CAPollInterval is how often the fleet service reads the file of the CA
	// certificates to see whether its first certificate, the CA, was
	// replaced; DefaultCAPollInterval, 60 s, when 0.
	CAPollInterval time.Duration
	// Kube is the Kubernetes API through which the fleet service asks
	// cert-manager to issue its server certificates anew when an overlap
	// ends; the pod's own when nil and FLEETD_SIGNER names cert-manager, and
	// none otherwise: then nothing is asked of anyone.
	Kube *kube.Config
	// ServerCertificates are the names of the cert-manager Certificates, in
	// the fleet service's namespace, that are issued anew when an overlap
	// ends; else those FLEETD_SERVER_CERTIFICATES names, separated by
	// commas, else DefaultServerCertificates.
	ServerCertificates []string
	// Route is the name of the fleet service's Route, whose certificate
	// cert-manager's openshift-routes controller writes: when an overlap
	// ends, its Certificate is issued anew with the others, and the Route is
	// then filled anew; else the one FLEETD_ROUTE names, else DefaultRoute.
	Route string
	// BrokerClientCertificate is the name of the cert-manager Certificate of
	// the fleet service's certificate as the broker's client, which is
	// issued anew when the broker refuses the fleet service during an
	// overlap; else the one FLEETD_BROKER_CLIENT_CERTIFICATE names, else
	// DefaultBrokerClientCertificate.
	BrokerClientCertificate string
	// Extensions are parts of the fleet service beyond its own, each with
	// its permissions, its routes and the MCP tools of its actions.
	Extensions []Extension
	// Commands are the names of fleetctl's commands that every MCP tool must
	// have one of, as mcpserver.FleetctlCommands gives them; that when nil.
	Commands []string
}

// Extension is a part of the fleet service beyond its own: the permissions a
// personal access token may carry for it, its routes, and the actions of its
// MCP tools, each of which needs a fleetctl command of its name.
type Extension struct {
	// Permissions are the permissions of the part's resources.
	Permissions []apikit.Permission
	// Register adds the part's routes to the group under /api/v1, behind
	// apikit's auth middleware; nothing when nil.
	Register func(api *echo.Group)
	// Actions are the part's actions, offered as MCP tools.
	Actions []mcpserver.Action
}

// BootstrapCompleteError is what New returns when apikit's first start made
// the admin token: the fleet service does not serve, and the operator saves
// the token from TokenFile and removes the file before the next start. It
// wraps apikit.ErrBootstrapComplete.
type BootstrapCompleteError struct {
	TokenFile string
}

func (e *BootstrapCompleteError) Error() string {
	return fmt.Sprintf("admin token written to %s: save it and delete the file before the next start", e.TokenFile)
}

func (e *BootstrapCompleteError) Unwrap() error { return apikit.ErrBootstrapComplete }

// Server is the fleet service on its open database.
type Server struct {
	api        *apikit.Server
	db         *apikit.DB
	cfg        *apikit.Config
	audit      *auditRecorder
	purger     *purger
	catalog    *catalog.Store
	fleets     *fleets.Store
	enrollment *enrollment.Store
	approvals  *approvals.Store
	features   *features.Store
	// entitlements ends the entitlements whose time has come.
	entitlements *entitlementPass
	// broker is the connection to the MQTT broker; nil without one.
	broker *brokerClient
	// overlap watches the CA of the fleet service's file and runs the
	// overlap when it is replaced.
	overlap *overlapPass
}

// New loads apikit's configuration, picks the signer of device certificates,
// opens the database and runs apikit's first start. A FLEETD_SIGNER that
// names no signer is an error naming it, returned before the database is
// opened, and so is a broker (FLEETD_BROKER_URL) that is not tls://host:port
// or whose client certificate (FLEETD_BROKER_CLIENT_CERT_FILE,
// FLEETD_BROKER_CLIENT_KEY_FILE) is not set or cannot be read. When that
// start made the admin token, New returns a
// *BootstrapCompleteError and no server. Otherwise it returns the fleet
// service, ready to Start: apikit's REST API under /api/v1 with the fleet's
// permissions, the probes, an error_type on every error answer, and the
// audit log: every change an operator makes is recorded, and GET /api/v1/audit
// lists the entries; the catalog of device types and releases under /api/v1;
// the fleets under /api/v1; the enrollment tokens and the operator's
// decisions on enrollment requests under /api/v1; the changes devices hold
// back in the update mode safe and the operator's decisions on them under
// /api/v1/approvals; the device's
// enrollment endpoints under /enroll; the routes of opts.Extensions; and the
// MCP server at /mcp, with a tool for each action. With a broker, the
// started fleet service keeps it told of the devices it holds and keeps the
// inventory each device sends as the device's last report, with the changes
// it holds back, answers a device that asks for its desired state, with the
// operator's decisions on those changes, issues a device that asks for it a
// new certificate without an operator, and nudges a device whose desired
// state changed or for which a decision was stored; GET
// /api/v1/status says whether the broker is connected and counts the devices
// of each state, and POST /api/v1/devices/<did>/update and POST
// /api/v1/fleets/<name>/update nudge a device or a fleet's members on demand
// and answer what became of each nudge. Nothing else it answers waits for the
// broker, and nothing needs it. A tool registered twice,
// or without a fleetctl command of its name, is an error naming it, and the
// fleet service does not start.
func New(opts Options) (*Server, error) {
	cfg, err := apikit.LoadConfig()
	if err != nil {
		return nil, fmt.Errorf("loading configuration: %w", err)
	}

	host, port, err := listenAddr(opts.Addr)
	if err != nil {
		return nil, err
	}
	cfg.Server.Bind = host
	cfg.Server.Port = port
	cfg.Database.Path = cmp.Or(opts.DBPath, os.Getenv("FLEETD_DB"), cfg.Database.Path)

	settings := enrollment.Settings{
		CACertFile: opts.CACertFile, CAKeyFile: opts.CAKeyFile, BrokerPublicURL: opts.BrokerPublicURL,
	}
	signer := opts.Signer
	if signer == nil {
		if signer, err = enrollment.NewSigner(os.Getenv(enrollment.SignerEnv), settings, opts.Now); err != nil {
			return nil, err
		}
	}

	brokerCfg, err := newBrokerConfig(opts)
	if err != nil {
		return nil, err
	}
	overlapLength, err := overlapLengthOf(opts)
	if err != nil {
		return nil, err
	}
	registry, err := registryOf(opts)
	if err != nil {
		return nil, err
	}

	db, err := apikit.OpenDatabase(cfg.Database.Path)
	if err != nil {
		return nil, fmt.Errorf("opening database: %w", err)
	}

	srv, err := newServer(cfg, db, cmp.Or(opts.AdminEmail, os.Getenv("ADMIN_EMAIL")), opts.Now, signer, opts.SignTimeout, settings, opts.Extensions, opts.Commands, brokerCfg, opts.EntitlementPassInterval, overlapLength, opts.CAPollInterval, certManagerOf(opts), serverCertificatesOf(opts), routeOf(opts), brokerClientCertificateOf(opts), registry)
	if err != nil {
		_ = db.Close()
		return nil, err
	}
	return srv, nil
}

func newServer(cfg *apikit.Config, db *apikit.DB, adminEmail string, now func() time.Time, signer enrollment.Signer, signTimeout time.Duration, settings enrollment.Settings, extensions []Extension, commands []string, brokerCfg *brokerConfig, entitlementPassInterval, overlapLength, caPollInterval time.Duration, certManager *kube.Client, serverCertificates []string, route, brokerClientCertificate string, registry fleets.Registry) (*Server, error) {
	err := apikit.Bootstrap(context.Background(), db, apikit.BootstrapOptions{AdminEmail: adminEmail})
	if errors.Is(err, apikit.ErrBootstrapComplete) {
		return nil, &BootstrapCompleteError{TokenFile: tokenFile()}
	}
	if err != nil {
		return nil, fmt.Errorf("first start: %w", err)
	}

	check, err := newHealthCheck(db)
	if err != nil {
		return nil, err
	}

	store, err := audit.NewStore(db.SqlDB, time.Now)
	if err != nil {
		return nil, err
	}
	recorder := &auditRecorder{store: store}

	cat, err := catalog.NewStore(db, time.Now)
	if err != nil {
		return nil, err
	}

	// The fleets store reads the features when it works devices out, the
	// first time as it is made; the features store changes through the
	// fleets store's transactions.
	feat, err := features.NewStore(db, now)
	if err != nil {
		return nil, err
	}
	fl, err := fleets.NewStore(db, cat, now, fleets.WithFeatures(feat.Read, feat.Added), fleets.WithRegistry(registry))
	if err != nil {
		return nil, err
	}
	feat.Attach(fl)
	appr, err := approvals.NewStore(db, now)
	if err != nil {
		return nil, err
	}
	// The changes kept of a device's reports go with the device, in the
	// transaction that deletes it.
	fl.OnDeviceDelete(appr.DeviceDeleted)
	enroll, err := enrollment.NewStore(db, fl, now, signer, signTimeout, settings)
	if err != nil {
		return nil, err
	}
	var broker *brokerClient
	// decided is told the device a decision was stored for; without a
	// broker nothing reaches a device, which finds the decision when it
	// asks for its desired state.
	var decided func(did string)
	if brokerCfg != nil {
		// The broker's certificate is verified under the CAs the fleet
		// service trusts when it connects.
		brokerCfg.trusted = enroll.TrustedCAs
		// The broker is told the same ones with the list of the devices, and
		// the recorded CA until a replacement of it has been seen.
		brokerCfg.admitted = enroll.AdmittedCAs
		broker = newBrokerClient(brokerCfg, fl, appr, recorder, enroll)
		decided = broker.approvalDecided
		// The store tells of a device added or deleted once the change is
		// committed, so the list published then holds it.
		fl.OnDevicesChanged(broker.devicesChanged)
		// Likewise of the devices whose desired state changed, each of which
		// is nudged.
		fl.OnDesiredChange(broker.desiredChanged)
	}
	// A start with another registry front than the last gives every device
	// a new change number: its image references are other ones now. No
	// device is reached yet, so each is nudged once the broker has the list.
	moved, err := fl.ApplyRegistry(context.Background())
	if err != nil {
		return nil, fmt.Errorf("applying the registry settings: %w", err)
	}
	if moved && broker != nil {
		broker.nudgeAll.Store(true)
	}
	// The CA is watched with or without a broker: the overlap is what GET
	// /api/v1/ca shows and what approved devices are answered. With one, the
	// broker is told the CAs and the devices are told to renew. With
	// cert-manager, the server certificates are issued anew when an overlap
	// ends, and the fleet service's own as the broker's client when the
	// broker refuses it during one.
	overlap := newOverlapPass(enroll, fl, broker, now, overlapLength, caPollInterval, certManager, serverCertificates, route, brokerClientCertificate)
	// A certificate that tells of a CA not seen in the file yet has the file
	// looked at at once, not at the next poll.
	enroll.OnUnseenCA(overlap.pass)
	if broker != nil {
		broker.overlap = overlap
	}

	api := apikit.NewServer(cfg, check)
	// The audit middleware runs outside the error-type middleware, which
	// answers returned errors, so that it sees the status that was sent.
	api.Echo().Use(recorder.middleware())
	api.Echo().Use(errorTypeMiddleware())
	permissions := Permissions()
	var extraActions []mcpserver.Action
	for _, ext := range extensions {
		permissions = append(permissions, ext.Permissions...)
		extraActions = append(extraActions, ext.Actions...)
	}
	if err := api.MountHandlers(db, permissions...); err != nil {
		return nil, fmt.Errorf("mounting handlers: %w", err)
	}
	// Routes added after MountHandlers run behind apikit's auth middleware.
	registerCA(api.APIGroup(), enroll, fl)
	registerStatus(api.APIGroup(), fl, broker)
	registerUpdates(api.APIGroup(), fl, broker, appr, recorder)
	registerAudit(api.APIGroup(), store)
	catalog.Register(api.APIGroup(), cat)
	fleets.Register(api.APIGroup(), fl)
	enrollment.Register(api.APIGroup(), enroll)
	enrollment.RegisterDecisions(api.APIGroup(), enroll)
	approvals.Register(api.APIGroup(), appr, decided)
	features.Register(api.APIGroup(), feat, fl, cat)
	// The device's endpoints are outside /api/v1: a device has no operator
	// credential.
	if err := enrollment.RegisterDevice(api.Echo(), enroll, settings); err != nil {
		return nil, err
	}
	for _, ext := range extensions {
		if ext.Register != nil {
			ext.Register(api.APIGroup())
		}
	}
	// The MCP server is outside /api/v1 and checks the credential itself; its
	// tools send their REST requests to this server's own handlers.
	mcpHandler, err := mcpserver.NewHandler(mcpserver.Config{
		API: api.Echo(), DB: db, Version: apikit.Version, Actions: extraActions, Commands: commands,
	})
	if err != nil {
		return nil, err
	}
	api.Echo().Any("/mcp", echo.WrapHandler(mcpHandler))
	srv := &Server{
		api: api, db: db, cfg: cfg, audit: recorder, purger: newPurger(store, purgeInterval),
		catalog: cat, fleets: fl, enrollment: enroll, approvals: appr, broker: broker,
		features: feat, entitlements: newEntitlementPass(feat, entitlementPassInterval),
		overlap: overlap,
	}
	return srv, nil
}

// Bootstrap runs apikit's first start on the database opts names and returns
// the admin token it made. It reads the token from the file apikit writes in
// its configuration directory and removes the file, so that New can start the
// fleet service on the same database next.
func Bootstrap(opts Options) (string, error) {
	srv, err := New(opts)
	if err == nil {
		_ = srv.Shutdown(context.Background())
		return "", errors.New("first start made no admin token: the database has one already, or no admin email was given")
	}
	var done *BootstrapCompleteError
	if !errors.As(err, &done) {
		return "", err
	}
	token, err := os.ReadFile(done.TokenFile)
	if err != nil {
		return "", fmt.Errorf("reading admin token: %w", err)
	}
	if err := os.Remove(done.TokenFile); err != nil {
		return "", fmt.Errorf("removing admin token file: %w", err)
	}
	return string(token), nil
}

// Start listens on ListenAddr and serves until Shutdown, SIGTERM or SIGINT.
// While it serves, audit entries past the retention are removed at once and
// every 24 hours, and an entitlement that ended is taken out of its device's
// desired state within Options.EntitlementPassInterval, and the CA of the
// file FLEETD_CA_CERT_FILE names is read at once and every
// Options.CAPollInterval: the first start records it, and when it is another
// than the one recorded an overlap of Options.CAOverlap starts, in which the
// old and the new CA both count, the broker is told both, and the devices
// under the old one are told to renew. Once the overlap's end is reached the
// old CA counts no more, the broker is told the new one alone and closes the
// connections of certificates under the old one, and, where the fleet
// service runs with cert-manager, the Certificates Options.ServerCertificates
// names are asked to be issued anew, every minute until each is. With a broker, it connects to it in the background, with a
// wait between two attempts that grows to Options.BrokerRetryCap, and
// publishes the DIDs of the devices on every connection and after every
// device added or deleted, and subscribes on every connection to what the
// devices send it; a broker that cannot be reached changes nothing else. It returns nil after a clean shutdown.
func (s *Server) Start() error {
	s.purger.run()
	defer s.purger.halt()
	s.entitlements.run()
	defer s.entitlements.halt()
	if s.broker != nil {
		if err := s.broker.start(); err != nil {
			return err
		}
		defer s.broker.stop()
	}
	s.overlap.run()
	defer s.overlap.halt()
	return s.api.Start()
}

// Addr is the address the server listens on once Start has bound it, and
// empty before and after.
func (s *Server) Addr() string { return s.api.Addr() }

// listenAddress is the address Start binds.
func (s *Server) listenAddress() string {
	return net.JoinHostPort(s.cfg.Server.Bind, strconv.Itoa(s.cfg.Server.Port))
}

// Shutdown stops the removal of old audit entries, the pass over the
// entitlements, the watch of the CA, the connection to the
// broker and serving, waiting for requests in flight, and closes the
// database.
func (s *Server) Shutdown(ctx context.Context) error {
	s.purger.halt()
	s.entitlements.halt()
	s.overlap.halt()
	if s.broker != nil {
		s.broker.stop()
	}
	if err := s.api.Shutdown(ctx); err != nil {
		return err
	}
	return s.db.Close()
}

// AuditLog is the fleet service's audit log.
func (s *Server) AuditLog() *audit.Store { return s.audit.store }

// AuditWriteFailures is how many audit entries the fleet service could not
// write since it was made; each is also logged.
func (s *Server) AuditWriteFailures() int64 { return s.audit.failures.Load() }

// Catalog is the fleet service's catalog: the device types and their
// releases. Resources that refer to them register their references on it.
func (s *Server) Catalog() *catalog.Store { return s.catalog }

// Fleets is the fleet service's fleets, kept in the same database as the
// catalog.
func (s *Server) Fleets() *fleets.Store { return s.fleets }

// Enrollment is the fleet service's enrollment: the enrollment tokens and
// requests.
func (s *Server) Enrollment() *enrollment.Store { return s.enrollment }

// Approvals is the changes the devices hold back and the operator's
// decisions on them.
func (s *Server) Approvals() *approvals.Store { return s.approvals }

// Features is the features operators added to fleets and devices, and the
// entitlements devices hold.
func (s *Server) Features() *features.Store { return s.features }

// DB is the fleet service's database.
func (s *Server) DB() *apikit.DB { return s.db }

// APIGroup is the route group under /api/v1. Routes added to it are
// authenticated: apikit's auth middleware runs before them.
func (s *Server) APIGroup() *echo.Group { return s.api.APIGroup() }

// Echo is the HTTP server, for middleware and routes outside /api/v1.
func (s *Server) Echo() *echo.Echo { return s.api.Echo() }

// listenAddr resolves the address to listen on and splits it for apikit.
func listenAddr(addr string) (string, int, error) {
	addr = cmp.Or(addr, os.Getenv("FLEETD_ADDR"), DefaultAddr)
	host, portStr, err := net.SplitHostPort(addr)
	if err != nil {
		return "", 0, fmt.Errorf("listen address %q: %w", addr, err)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 0 || port > 65535 {
		return "", 0, fmt.Errorf("listen address %q: port must be a number from 0 to 65535", addr)
	}
	if host == "" {
		host = "0.0.0.0"
	}
	return host, port, nil
}

// tokenFile is where apikit's first start writes the admin token.
func tokenFile() string {
	path := filepath.Join(apikit.ConfigDir(), "admin_token")
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// newHealthCheck makes the readiness check: it writes one row of its own
// table and reads it back, so a database that can be read but not written is
// not ready.
func newHealthCheck(db *apikit.DB) (apikit.HealthChecker, error) {
	if _, err := db.SqlDB.Exec(`CREATE TABLE IF NOT EXISTS fleetd_health (
		id         INTEGER PRIMARY KEY CHECK (id = 1),
		checked_at TEXT NOT NULL
	)`); err != nil {
		return nil, fmt.Errorf("creating health table: %w", err)
	}
	return func() error {
		ctx, cancel := context.WithTimeout(context.Background(), healthCheckTimeout)
		defer cancel()
		now := time.Now().UTC().Format(time.RFC3339Nano)
		if _, err := db.SqlDB.ExecContext(ctx,
			`INSERT INTO fleetd_health (id, checked_at) VALUES (1, ?)
			 ON CONFLICT (id) DO UPDATE SET checked_at = excluded.checked_at`, now); err != nil {
			return fmt.Errorf("writing health row: %w", err)
		}
		var checkedAt string
		if err := db.SqlDB.QueryRowContext(ctx, `SELECT checked_at FROM fleetd_health WHERE id = 1`).Scan(&checkedAt); err != nil {
			return fmt.Errorf("reading health row: %w", err)
		}
		return nil
	}, nil
}
