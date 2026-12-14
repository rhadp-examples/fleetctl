// Package bootstrap is `fleetd bootstrap`: the fleet service's first start
// in a cluster, run once by a Job on the fleet service's volume, which leaves
// the admin token in the Secret fleetd-admin-token of the namespace and
// nowhere else.
//
// A run decides from what it finds, in this order: the Secret exists, so
// there is nothing to do but remove a token file an earlier run left once the
// Secret held its token; a token file an earlier, unfinished run left on
// the volume is there, so that token is published; the database went through
// its first start without leaving a token, so it fails rather than make a
// second admin token; else it does apikit's first start and publishes the
// token it made. The token's file is removed only once the Secret holds the
// token, so a run that could not store the Secret leaves the token for the
// next one.
package bootstrap

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"strings"

	"github.com/txsvc/apikit"
	"github.com/rhadp/fleetctl/internal/kube"
)

// SecretName is the Secret of the namespace that holds the admin token.
const SecretName = "fleetd-admin-token"

// SecretKey is the key of the admin token in the Secret.
const SecretKey = "admin-token"

// tokenFileName is the file in apikit's configuration directory that its
// first start writes the admin token to, mode 0600.
const tokenFileName = "admin_token"

// Options says what Run works on. An empty field falls back to its
// environment variable, as `fleetd serve` does.
type Options struct {
	// DBPath is the fleet service's database; else FLEETD_DB, else
	// apikit's database.path.
	DBPath string
	// AdminEmail is the admin's email for the first start; else
	// ADMIN_EMAIL. Only a first start needs it.
	AdminEmail string
	// Kube is where the Kubernetes API and the service account are; the
	// pod's when zero.
	Kube kube.Config
	// Log receives a line on what the run did; nothing when nil. It never
	// receives the token.
	Log io.Writer
}

// Run does what the state of the Secret, the volume and the database call
// for, as the package says, and returns nil when the Secret holds the admin
// token at the end. The token's file is apikit's admin_token in its
// configuration directory, $XDG_CONFIG_HOME, which the Job sets to the
// volume. No error carries the token.
func Run(ctx context.Context, opts Options) error {
	w := opts.Log
	if w == nil {
		w = io.Discard
	}
	logger := log.New(w, "fleetd bootstrap: ", 0)
	client := kube.New(opts.Kube)

	ns, err := client.Namespace()
	if err != nil {
		return err
	}
	secrets := "/api/v1/namespaces/" + url.PathEscape(ns) + "/secrets"
	tokenFile := filepath.Join(apikit.ConfigDir(), tokenFileName)
	var existing struct {
		Data map[string]string `json:"data"`
	}
	err = client.Get(ctx, secrets+"/"+SecretName, &existing)
	switch {
	case err == nil:
		return settle(logger, ns, tokenFile, existing.Data[SecretKey])
	case !kube.IsNotFound(err):
		return fmt.Errorf("looking up the Secret %s: %w", SecretName, err)
	}

	token, err := readToken(tokenFile)
	switch {
	case err == nil:
		logger.Printf("publishing the admin token an earlier run left in %s", tokenFile)
		return publish(ctx, client, logger, secrets, ns, tokenFile, token)
	case !errors.Is(err, fs.ErrNotExist):
		return err
	}

	dbPath, err := databasePath(opts.DBPath)
	if err != nil {
		return err
	}
	started, err := firstStartDone(ctx, dbPath)
	if err != nil {
		return err
	}
	if started {
		return fmt.Errorf("the database %s went through its first start and the Secret %s is missing in namespace %s: "+
			"no second admin token is made; rotate the admin token deliberately and store it in the Secret", dbPath, SecretName, ns)
	}

	email := firstOf(opts.AdminEmail, os.Getenv("ADMIN_EMAIL"))
	if email == "" {
		return errors.New("ADMIN_EMAIL is not set: the first start needs the admin's email")
	}
	if err := firstStart(ctx, dbPath, email); err != nil {
		return err
	}
	if token, err = readToken(tokenFile); err != nil {
		return fmt.Errorf("the first start left no admin token: %w", err)
	}
	logger.Printf("first start of %s done; the admin token is in %s until the Secret holds it", dbPath, tokenFile)
	return publish(ctx, client, logger, secrets, ns, tokenFile, token)
}

// settle finishes a run that found the Secret, whose admin-token is encoded,
// in namespace ns. With no token file there is nothing to do. A token file an
// earlier run left after the Secret was stored, which `fleetd serve` would
// not start beside, is removed when the Secret holds its token; when they
// disagree, both are left and the run fails. It changes nothing at the API
// and in the database.
func settle(logger *log.Logger, ns, tokenFile, encoded string) error {
	token, err := readToken(tokenFile)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		logger.Printf("the Secret %s exists in namespace %s: nothing to do", SecretName, ns)
		return nil
	case err != nil:
		return err
	}
	stored, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || strings.TrimSpace(string(stored)) != token {
		return fmt.Errorf("the admin token in %s and the Secret %s of namespace %s disagree: "+
			"both are left as they are; find out which token the database holds, keep that one in the Secret and remove %s",
			tokenFile, SecretName, ns, tokenFile)
	}
	if err := os.Remove(tokenFile); err != nil {
		return fmt.Errorf("the Secret %s holds the admin token, but removing %s failed: %w", SecretName, tokenFile, err)
	}
	logger.Printf("the Secret %s of namespace %s holds the admin token an earlier run left in %s: removed the file", SecretName, ns, tokenFile)
	return nil
}

// publish creates the Secret with token and then removes the token's file.
// When the Secret cannot be created, the file stays for the next run.
func publish(ctx context.Context, client *kube.Client, logger *log.Logger, secrets, ns, tokenFile, token string) error {
	encoded := base64.StdEncoding.EncodeToString([]byte(token))
	secret := map[string]any{
		"apiVersion": "v1",
		"kind":       "Secret",
		"metadata":   map[string]any{"name": SecretName},
		"type":       "Opaque",
		"data":       map[string]string{SecretKey: encoded},
	}
	if err := client.Post(ctx, secrets, secret, nil); err != nil {
		err = redact(err, token, encoded)
		return fmt.Errorf("storing the admin token in the Secret %s: %w; the token stays in %s for the next run", SecretName, err, tokenFile)
	}
	if err := os.Remove(tokenFile); err != nil {
		return fmt.Errorf("the Secret %s holds the admin token, but removing %s failed: %w", SecretName, tokenFile, err)
	}
	logger.Printf("the admin token is in the Secret %s of namespace %s, key %s", SecretName, ns, SecretKey)
	return nil
}

// readToken reads the admin token from its file. A file that is not there
// is an error of fs.ErrNotExist.
func readToken(path string) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("reading the admin token: %w", err)
	}
	token := strings.TrimSpace(string(raw))
	if token == "" {
		return "", fmt.Errorf("the admin token file %s is empty", path)
	}
	return token, nil
}

// databasePath resolves the database as `fleetd serve` does.
func databasePath(path string) (string, error) {
	if path = firstOf(path, os.Getenv("FLEETD_DB")); path != "" {
		return path, nil
	}
	cfg, err := apikit.LoadConfig()
	if err != nil {
		return "", fmt.Errorf("loading configuration: %w", err)
	}
	return cfg.Database.Path, nil
}

// firstStartDone reports whether the database at path went through apikit's
// first start: it holds the admin token's hash. A database that is not there
// did not. It opens the database read only and leaves the volume as it was.
// apikit registers the SQLite driver as "sqlite".
func firstStartDone(ctx context.Context, path string) (bool, error) {
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, fmt.Errorf("checking the database: %w", err)
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return false, fmt.Errorf("checking the database: %w", err)
	}
	// apikit keeps the database in WAL mode. One that no process has open has
	// no -wal file, and is read as immutable, which creates no -wal and -shm
	// file either. When the -wal file is there, another process may be
	// writing, and a read-only connection reads the WAL as well.
	mode := "immutable=1"
	if _, err := os.Stat(abs + "-wal"); err == nil {
		mode = "mode=ro"
	}
	db, err := sql.Open("sqlite", (&url.URL{Scheme: "file", OmitHost: true, Path: abs, RawQuery: mode}).String())
	if err != nil {
		return false, fmt.Errorf("opening the database %s: %w", path, err)
	}
	defer db.Close()

	var hasTable, hasHash bool
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = 'admin_config')`,
	).Scan(&hasTable); err != nil {
		return false, fmt.Errorf("reading the database %s: %w", path, err)
	}
	if !hasTable {
		return false, nil
	}
	if err := db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM admin_config WHERE key = 'admin_token_hash')`,
	).Scan(&hasHash); err != nil {
		return false, fmt.Errorf("reading the database %s: %w", path, err)
	}
	return hasHash, nil
}

// firstStart runs apikit's first start on the database at path, which
// stores the token's hash and writes the token to its file with mode 0600,
// and closes the database.
func firstStart(ctx context.Context, path, email string) error {
	db, err := apikit.OpenDatabase(path)
	if err != nil {
		return fmt.Errorf("opening the database: %w", err)
	}
	err = apikit.Bootstrap(ctx, db, apikit.BootstrapOptions{AdminEmail: email})
	if closeErr := db.Close(); closeErr != nil && (err == nil || errors.Is(err, apikit.ErrBootstrapComplete)) {
		return fmt.Errorf("closing the database: %w", closeErr)
	}
	switch {
	case errors.Is(err, apikit.ErrBootstrapComplete):
		return nil
	case err != nil:
		return fmt.Errorf("first start: %w", err)
	default:
		return errors.New("first start made no admin token")
	}
}

// redact returns err with every secret in its message replaced, or err
// itself when its message holds none.
func redact(err error, secrets ...string) error {
	msg := err.Error()
	for _, s := range secrets {
		msg = strings.ReplaceAll(msg, s, "[redacted]")
	}
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

// firstOf returns the first value that is not empty.
func firstOf(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}
