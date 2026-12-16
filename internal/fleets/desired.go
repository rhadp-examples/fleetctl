package fleets

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"text/template"

	"github.com/rhadp/fleetctl/internal/catalog"
)

// DesiredRelease returns the release a device should run: the override's
// release where the override o names one, else the release of its fleet f
// where f names one, else its device type's default release defaultRelease,
// else none (nil). o and f are nil when the device has none.
func DesiredRelease(o *Override, f *Fleet, defaultRelease *string) *string {
	switch {
	case o != nil && o.Release != nil:
		return o.Release
	case f != nil && f.Release != nil:
		return f.Release
	default:
		return defaultRelease
	}
}

// DesiredUpdateMode returns the update mode a device should run in: the
// override's where the override o names one, else that of its fleet f, else
// automatic. o and f are nil when the device has none.
func DesiredUpdateMode(o *Override, f *Fleet) string {
	switch {
	case o != nil && o.UpdateMode != nil:
		return *o.UpdateMode
	case f != nil && f.UpdateMode != "":
		return f.UpdateMode
	default:
		return UpdateModeAutomatic
	}
}

// DesiredMetrics returns the metrics setting a device should have: its own
// setting m where it has one, else that of its fleet f, else
// DefaultMetrics. m and f are nil when the device has none.
func DesiredMetrics(m *Metrics, f *Fleet) Metrics {
	switch {
	case m != nil:
		return m.orDefault()
	case f != nil:
		return f.Metrics.orDefault()
	default:
		return DefaultMetrics()
	}
}

// RenderError is a config file of an app that cannot be rendered: App and
// File name them, Reference is the reference that failed (such as
// .labels.zone), empty when the file is not a valid template, and Err is
// why.
type RenderError struct {
	App       string
	File      string
	Reference string
	Err       error
}

// Error names the app, the file and the reference that failed.
func (e RenderError) Error() string {
	if e.Reference == "" {
		return fmt.Sprintf("app %q, file %q: not a valid template: %v", e.App, e.File, e.Err)
	}
	return fmt.Sprintf("app %q, file %q: cannot render %s: %v", e.App, e.File, e.Reference, e.Err)
}

// execReference finds the reference an error of executing a template names,
// and what follows it, the cause.
var execReference = regexp.MustCompile(`at <([^>]*)>: (.*)$`)

// RenderApps returns a copy of apps whose config files are rendered as Go
// templates over .labels, the device's labels, and .values, its fleet's
// config values (nil for none). A reference to a key that is missing fails,
// as does a file that is not a valid template; every other field of the apps
// is copied as it is. It returns every file that fails, in the order of the
// apps and their files; the copy is meant to be used only when there is
// none.
func RenderApps(apps []catalog.App, labels, values map[string]string) ([]catalog.App, []RenderError) {
	if labels == nil {
		labels = map[string]string{}
	}
	if values == nil {
		values = map[string]string{}
	}
	data := map[string]map[string]string{"labels": labels, "values": values}
	rendered := make([]catalog.App, 0, len(apps))
	var failures []RenderError
	for _, a := range apps {
		files := make([]catalog.ConfigFile, 0, len(a.ConfigFiles))
		for _, f := range a.ConfigFiles {
			content, err := render(f, data)
			if err != nil {
				err.App = a.Name
				failures = append(failures, *err)
				continue
			}
			files = append(files, catalog.ConfigFile{Path: f.Path, Content: content})
		}
		a.ConfigFiles = files
		rendered = append(rendered, a)
	}
	return rendered, failures
}

// render returns the content of f rendered as a template over data, or the
// RenderError, without the app, of why it cannot be.
func render(f catalog.ConfigFile, data map[string]map[string]string) (string, *RenderError) {
	tmpl, err := template.New(f.Path).Option("missingkey=error").Parse(f.Content)
	if err != nil {
		return "", &RenderError{File: f.Path, Err: err}
	}
	var out strings.Builder
	if err := tmpl.Execute(&out, data); err != nil {
		re := &RenderError{File: f.Path, Err: err}
		var exec template.ExecError
		if errors.As(err, &exec) {
			if m := execReference.FindStringSubmatch(exec.Err.Error()); m != nil {
				re.Reference, re.Err = m[1], errors.New(m[2])
			}
		}
		if re.Reference == "" {
			// An error that names no reference still names the file; the
			// whole template is what failed.
			re.Reference = "the template"
		}
		return "", re
	}
	return out.String(), nil
}

// Inputs is everything a device's working-out rests on besides the device
// itself: the device types, with their default releases, the releases, the
// fleets, the features operators added to fleets and to devices, and the
// entitlements in force. Their order does not matter.
type Inputs struct {
	DeviceTypes  []catalog.DeviceType
	Releases     []catalog.Release
	Fleets       []Fleet
	FeatureAdds  []FeatureAdd
	Entitlements []FeatureEntitlement
	// Registry is the registry front devices pull through, when one is set.
	Registry Registry
}

// Registry is the two public addresses of the registry front: the registry
// endpoint devices pull from and the credential endpoint a device asks for
// its pull credential. The zero value is no front.
type Registry struct {
	PublicURL     string
	CredentialURL string
}

// Set reports whether there is a front: both addresses are there.
func (r Registry) Set() bool { return r.PublicURL != "" && r.CredentialURL != "" }

// Host is the front's host as it stands before an image reference that goes
// through it: the host of the registry endpoint's address, with its port
// when the address names one. It is "" for an address that is no URL.
func (r Registry) Host() string {
	u, err := url.Parse(r.PublicURL)
	if err != nil {
		return ""
	}
	return u.Host
}

// through returns the image reference as a device pulls it through the
// front whose host is host: the reference with the host and, for one that
// names no registry, docker.io before it, as the front reads the first part
// of a repository as the upstream registry. A reference of a registry with a
// port has no such form and is returned as it is, as is what is no reference
// in the grammar of a release's image.
func through(host, reference string) string {
	upstream, path, _, _, ok := catalog.SplitReference(reference)
	switch {
	case !ok || strings.Contains(upstream, ":"):
		return reference
	case upstream != "":
		return host + "/" + reference
	case strings.Contains(path, "/"):
		return host + "/docker.io/" + reference
	default:
		return host + "/docker.io/library/" + reference
	}
}

// portOf returns whether the image reference names a registry with a port,
// which no front serves.
func portOf(reference string) bool {
	upstream, _, _, _, ok := catalog.SplitReference(reference)
	return ok && strings.Contains(upstream, ":")
}

// FeatureAdd is a feature an operator added to a fleet, for its members, or
// to one device: exactly one of Fleet and DID names which. Prestage asks for
// a feature with a signal to be installed before its signal turns on.
type FeatureAdd struct {
	Fleet    string
	DID      string
	Feature  string
	Prestage bool
}

// FeatureEntitlement is the right of the device DID to the feature Feature,
// in force when the device is worked out: whoever keeps the entitlements
// takes one that ended out of a working-out's inputs.
type FeatureEntitlement struct {
	DID     string
	Feature string
}

// WorkOut returns d with its fleet, its conditions and its desired state
// worked out from its device type, labels and override and from in, by the
// change numbered change. It rests on nothing else: no clock and no
// database.
//
// A device in a fleet conflict, or one whose desired release has a config
// file that cannot be rendered, keeps the desired state d has, with its
// change number; only its conditions are new. Every other device's desired
// state is its desired release (DesiredRelease) with that release's apps,
// their config files rendered (RenderApps), none without a release, its
// update mode (DesiredUpdateMode) and its metrics setting (DesiredMetrics),
// under change.
//
// The release's apps of the class feature-on-demand are not among the
// desired state's apps. Its features are those of them that an add for the
// device or for its fleet names, or an entitlement of the device does, in the
// order of their names: Prestage is true when one of those adds asked for
// it, and Entitled when an entitlement names the feature. Every other
// feature of the release is among its available features, by name and
// signal, and its config files are not rendered. An added feature the release does not list, or any without a
// release, is left out and named in a condition of the type
// ConditionUnknownFeature; an entitlement for one is no fault, since it may
// come before the release that lists the feature.
func WorkOut(d Device, in Inputs, change int64) Device {
	fleet, conditions := Membership(d, in.Fleets)
	d.Fleet = nil
	if fleet != nil {
		name := fleet.Name
		d.Fleet = &name
	}
	d.Conditions = conditions
	if len(conditionsOfType(conditions, ConditionFleetConflict)) > 0 {
		return d
	}

	var defaultRelease *string
	repository := ""
	for _, dt := range in.DeviceTypes {
		if dt.Name == d.DeviceType {
			defaultRelease, repository = dt.DefaultRelease, dt.OSImageRepository
			break
		}
	}
	desired := Desired{
		Release:           DesiredRelease(d.Override, fleet, defaultRelease),
		UpdateMode:        DesiredUpdateMode(d.Override, fleet),
		Apps:              []catalog.App{},
		Features:          []Feature{},
		AvailableFeatures: []AvailableFeature{},
		Metrics:           DesiredMetrics(d.MetricsOverride, fleet),
		Change:            change,
	}
	wanted := wantedFeatures(d, in)
	if desired.Release != nil {
		release, ok := findRelease(in.Releases, *desired.Release)
		if !ok {
			// The release is gone: what refers to a release keeps it from
			// being deleted, so this is a fault, shown like a file that
			// cannot be rendered.
			d.Conditions = append(d.Conditions, Condition{
				Type:    ConditionRenderError,
				Message: fmt.Sprintf("release %q does not exist", *desired.Release),
			})
			return d
		}
		var values map[string]string
		if fleet != nil {
			values = fleet.ConfigValues
		}
		// A feature the device does not get is named and not rendered: a
		// config file of it that cannot be rendered for this device is no
		// fault of the device's desired state.
		var delivered []catalog.App
		for _, a := range release.Apps {
			if _, ok := wanted[a.Name]; ok || a.Class != catalog.ClassFeatureOnDemand {
				delivered = append(delivered, a)
				continue
			}
			desired.AvailableFeatures = append(desired.AvailableFeatures, AvailableFeature{Name: a.Name, Signal: a.Signal})
		}
		apps, failures := RenderApps(delivered, d.Labels, values)
		if len(failures) > 0 {
			for _, f := range failures {
				d.Conditions = append(d.Conditions, Condition{
					Type:    ConditionRenderError,
					Message: fmt.Sprintf("release %q: %v; the previous desired state stays in force", *desired.Release, f),
				})
			}
			return d
		}
		if in.Registry.Set() {
			// Behind a front every image is pulled as <front>/<registry>/…,
			// which a registry with a port cannot be written as.
			images := []string{repository + "@" + release.OSImageDigest}
			for _, a := range apps {
				if a.Image != nil {
					images = append(images, *a.Image)
				}
			}
			held := false
			for _, image := range images {
				if portOf(image) {
					held = true
					d.Conditions = append(d.Conditions, Condition{
						Type: ConditionUpstreamPort,
						Message: fmt.Sprintf("release %q: image %s names a registry with a port, which a registry front cannot serve; the previous desired state stays in force",
							*desired.Release, image),
					})
				}
			}
			if held {
				return d
			}
		}
		for _, a := range apps {
			if a.Class != catalog.ClassFeatureOnDemand {
				desired.Apps = append(desired.Apps, a)
				continue
			}
			w := wanted[a.Name]
			delete(wanted, a.Name)
			revision, configDigest := AppRevision(a)
			desired.Features = append(desired.Features, Feature{
				App: a, Revision: revision, ConfigDigest: configDigest, Prestage: w.prestage, Entitled: w.entitled,
			})
		}
		slices.SortFunc(desired.Features, func(a, b Feature) int { return strings.Compare(a.Name, b.Name) })
		slices.SortFunc(desired.AvailableFeatures, func(a, b AvailableFeature) int { return strings.Compare(a.Name, b.Name) })
	}
	// What is still wanted is listed by no release of the device.
	for _, name := range slices.Sorted(maps.Keys(wanted)) {
		if !wanted[name].added {
			continue
		}
		message := fmt.Sprintf("the feature %q was added, and the device has no release; it is left out", name)
		if desired.Release != nil {
			message = fmt.Sprintf("the feature %q was added, and the release %q does not list it; it is left out", name, *desired.Release)
		}
		d.Conditions = append(d.Conditions, Condition{Type: ConditionUnknownFeature, Message: message})
	}
	d.Desired = desired
	return d
}

// want is why a device should have a feature: an operator added it, to the
// device or to its fleet, one of those adds asked for it to be pre-staged,
// or the device is entitled to it.
type want struct {
	added, prestage, entitled bool
}

// wantedFeatures returns, by name, the features the inputs give the device
// d, whose fleet is worked out: those added to it or to its fleet, and those
// it is entitled to.
func wantedFeatures(d Device, in Inputs) map[string]want {
	wanted := map[string]want{}
	for _, add := range in.FeatureAdds {
		if (add.DID == "" || add.DID != d.DID) && (add.Fleet == "" || d.Fleet == nil || add.Fleet != *d.Fleet) {
			continue
		}
		w := wanted[add.Feature]
		w.added = true
		w.prestage = w.prestage || add.Prestage
		wanted[add.Feature] = w
	}
	for _, e := range in.Entitlements {
		if e.DID != d.DID {
			continue
		}
		w := wanted[e.Feature]
		w.entitled = true
		wanted[e.Feature] = w
	}
	return wanted
}

// findRelease returns the release name among releases.
func findRelease(releases []catalog.Release, name string) (catalog.Release, bool) {
	for _, r := range releases {
		if r.Name == name {
			return r, true
		}
	}
	return catalog.Release{}, false
}

// conditionsOfType returns the conditions of the type typ.
func conditionsOfType(conditions []Condition, typ string) []Condition {
	var found []Condition
	for _, c := range conditions {
		if c.Type == typ {
			found = append(found, c)
		}
	}
	return found
}

// DeliveredApp is an app of the desired state as a device is given it: the
// app as stored, with its revision and the digest of its config files
// (AppRevision).
type DeliveredApp struct {
	catalog.App
	Revision     string `json:"revision"`
	ConfigDigest string `json:"config_digest"`
}

// MarshalJSON writes the app as catalog.App writes itself, with the revision
// and the config digest after it.
func (a DeliveredApp) MarshalJSON() ([]byte, error) {
	return appWith(a.App, struct {
		Revision     string `json:"revision"`
		ConfigDigest string `json:"config_digest"`
	}{a.Revision, a.ConfigDigest})
}

// Feature is a feature of a device's desired state, stored and given to the
// device alike: the app as its release holds it, its config files rendered,
// with its signal (nil for none), its revision and the digest of its config
// files (AppRevision). Prestage says that an operator who added it asked for
// it to be installed before its signal turns on, and Entitled that the
// device holds an entitlement for it.
type Feature struct {
	catalog.App
	Revision     string `json:"revision"`
	ConfigDigest string `json:"config_digest"`
	Prestage     bool   `json:"prestage"`
	Entitled     bool   `json:"entitled"`
}

// MarshalJSON writes the app as catalog.App writes itself, with what a
// feature adds to it after it.
func (f Feature) MarshalJSON() ([]byte, error) {
	return appWith(f.App, struct {
		Revision     string `json:"revision"`
		ConfigDigest string `json:"config_digest"`
		Prestage     bool   `json:"prestage"`
		Entitled     bool   `json:"entitled"`
	}{f.Revision, f.ConfigDigest, f.Prestage, f.Entitled})
}

// appWith returns the JSON object a is written as, with the keys of more, a
// struct that has one or more, after its own.
func appWith(a catalog.App, more any) ([]byte, error) {
	app, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	rest, err := json.Marshal(more)
	if err != nil {
		return nil, err
	}
	// An app is an object with keys of its own, and so is more: the one's
	// closing brace and the other's opening one make way for a comma.
	out := append(app[:len(app)-1:len(app)-1], ',')
	return append(out, rest[1:]...), nil
}

// AvailableFeature is a feature of a device's release that is not in its
// desired state, which the device may ask for when its signal turns on: its
// name and its signal, nil for none.
type AvailableFeature struct {
	Name   string  `json:"name"`
	Signal *string `json:"signal"`
}

// DeliveredApproval is an operator's decision on a change the device holds
// back, as the device is given it: the id the device gave the change, and
// approved or denied.
type DeliveredApproval struct {
	ID       string `json:"id"`
	Decision string `json:"decision"`
}

// Delivered is the desired state as a device is given it: the stored one,
// with the OS image of its release as one reference, nil without a release,
// and each app with its revision and its config digest; the features and the
// available features are the stored ones, [] for none. Nothing of it is
// stored: it is worked out when a device asks.
//
// Approvals are the operator's decisions on the changes the device holds
// back, in the order of their ids. They are no part of the stored desired
// state and Deliver leaves them empty: whoever answers the device adds the
// decisions kept for it.
//
// Metrics is the metrics setting of the stored desired state, always
// there.
//
// Force tells the device to activate every change of this desired state
// that disturbs it without waiting for an approval, except a change an
// operator denied. The key is there only while it is true. It is no part of
// the stored desired state either: whoever answers the device sets it while
// an operator's forced update is for this change number.
type Delivered struct {
	Change            int64               `json:"change"`
	Release           *string             `json:"release"`
	UpdateMode        string              `json:"update_mode"`
	OSImage           *string             `json:"os_image"`
	Apps              []DeliveredApp      `json:"apps"`
	Features          []Feature           `json:"features"`
	AvailableFeatures []AvailableFeature  `json:"available_features"`
	Approvals         []DeliveredApproval `json:"approvals"`
	Metrics           Metrics             `json:"metrics"`
	Force             bool                `json:"force,omitempty"`
	// RegistryHost is the registry front's host as it stands before every
	// image reference that goes through it, and RegistryCredentialURL where
	// the device asks for its pull credential. Neither key is there without
	// a front.
	RegistryHost          string `json:"registry_host,omitempty"`
	RegistryCredentialURL string `json:"registry_credential_url,omitempty"`
}

// revised is what an app's revision is the digest of: its image, nil for an
// app without one, and its config files in the order of their paths.
type revised struct {
	Image       *string              `json:"image"`
	ConfigFiles []catalog.ConfigFile `json:"config_files"`
}

// AppRevision returns the revision of the app a and the digest of its config
// files, each "sha256:" and the SHA-256, in lowercase hex, of these bytes:
//
//	config digest  [{"path":"<path>","content":"<content>"},...]
//	revision       {"image":"<image>","config_files":<the same array>}
//
// with the files in the byte order of their paths, [] for none, and null for
// an app without an image. The bytes are JSON without white space, as
// encoding/json writes it when it does not escape for HTML: in a string, the
// quote and the backslash have a backslash before them, a line feed, a
// carriage return and a tab are \n, \r and \t, a backspace and a form feed
// are \b and \f, the other characters below U+0020 are \u00XX in lowercase
// hex, U+2028 and U+2029 are \u2028 and \u2029, and everything else, <, >
// and & included, is its UTF-8.
//
// A change of the image or of a config file is a new revision, and nothing
// else of an app is: what names a revision elsewhere rests on these bytes.
func AppRevision(a catalog.App) (revision, configDigest string) {
	files := slices.Clone(a.ConfigFiles)
	if files == nil {
		files = []catalog.ConfigFile{}
	}
	slices.SortStableFunc(files, func(x, y catalog.ConfigFile) int { return strings.Compare(x.Path, y.Path) })
	return digestOf(revised{Image: a.Image, ConfigFiles: files}), digestOf(files)
}

// digestOf is "sha256:" and the SHA-256 of v as compact JSON that is not
// escaped for HTML.
func digestOf(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	// Strings, nil pointers and slices of them always encode.
	if err := enc.Encode(v); err != nil {
		panic(fmt.Sprintf("encoding what a revision is of: %v", err))
	}
	// The encoder ends what it writes with a line feed, which is no part of
	// the JSON.
	return fmt.Sprintf("sha256:%x", sha256.Sum256(bytes.TrimSuffix(buf.Bytes(), []byte("\n"))))
}

// Deliver returns the desired state d as a device is given it. repository is
// the OS image repository of the device's type and osImageDigest the digest
// of the OS image of d's release; without a release there is no OS image.
//
// With a front, every image reference is the one the device pulls through
// it (<front host>/<reference>, with docker.io for a reference that names no
// registry), and the desired state names the front's host and its credential
// endpoint. A reference of a registry with a port, and what is no reference,
// stay as they are. The revisions are those of the apps as stored: where an
// image is pulled from is no part of what runs.
func Deliver(d Desired, repository, osImageDigest string, front Registry) Delivered {
	out := Delivered{
		Change:     d.Change,
		Release:    d.Release,
		UpdateMode: d.UpdateMode,
		Apps:       make([]DeliveredApp, 0, len(d.Apps)),
		// A desired state that was not read from the store may hold nil for
		// none; a device is given [] all the same.
		Features:          append([]Feature{}, d.Features...),
		AvailableFeatures: append([]AvailableFeature{}, d.AvailableFeatures...),
		Approvals:         []DeliveredApproval{},
		// A desired state that was not read from the store may name no
		// interval; a device is given the setting of none all the same.
		Metrics: d.Metrics.orDefault(),
	}
	if d.Release != nil {
		image := repository + "@" + osImageDigest
		out.OSImage = &image
	}
	for _, a := range d.Apps {
		revision, configDigest := AppRevision(a)
		out.Apps = append(out.Apps, DeliveredApp{App: a, Revision: revision, ConfigDigest: configDigest})
	}
	if !front.Set() {
		return out
	}
	host := front.Host()
	out.RegistryHost, out.RegistryCredentialURL = host, front.CredentialURL
	// A copy of each reference is rewritten: the app's own belongs to d.
	rewrite := func(image *string) *string {
		if image == nil {
			return nil
		}
		rewritten := through(host, *image)
		return &rewritten
	}
	out.OSImage = rewrite(out.OSImage)
	for i := range out.Apps {
		out.Apps[i].Image = rewrite(out.Apps[i].Image)
	}
	for i := range out.Features {
		out.Features[i].Image = rewrite(out.Features[i].Image)
	}
	return out
}

// Delivered returns the desired state of the device did as the device is
// given it, read in one transaction with the device type and the release it
// names. A device that does not exist is ErrUnknownDevice. It stores
// nothing.
func (s *Store) Delivered(ctx context.Context, did string) (Delivered, error) {
	var out Delivered
	err := s.db.WithTx(ctx, func(tx *sql.Tx) error {
		d, err := scanDevice(tx.QueryRowContext(ctx, `SELECT `+deviceColumnsWithoutReport+` FROM devices WHERE did = ?`, did), s.now())
		if errors.Is(err, sql.ErrNoRows) {
			return ErrUnknownDevice
		}
		if err != nil {
			return fmt.Errorf("reading device %s: %w", did, err)
		}
		var repository, digest string
		if d.Desired.Release != nil {
			if err := tx.QueryRowContext(ctx, `SELECT os_image_repository FROM device_types WHERE name = ?`, d.DeviceType).Scan(&repository); err != nil {
				return fmt.Errorf("reading the device type of device %s: %w", did, err)
			}
			// What refers to a release keeps it from being deleted.
			if err := tx.QueryRowContext(ctx, `SELECT os_image_digest FROM releases WHERE name = ?`, *d.Desired.Release).Scan(&digest); err != nil {
				return fmt.Errorf("reading the release of device %s: %w", did, err)
			}
		}
		out = Deliver(d.Desired, repository, digest, s.registry)
		return nil
	})
	if err != nil {
		return Delivered{}, err
	}
	return out, nil
}

// DesiredFeature reports whether the desired state of the device did names
// the feature among its features. Like DesiredChange it reads the desired
// state alone. A device that does not exist is ErrUnknownDevice.
func (s *Store) DesiredFeature(ctx context.Context, did, feature string) (bool, error) {
	var stored string
	err := s.db.SqlDB.QueryRowContext(ctx, `SELECT desired FROM devices WHERE did = ?`, did).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return false, ErrUnknownDevice
	}
	if err != nil {
		return false, fmt.Errorf("reading the desired state of device %s: %w", did, err)
	}
	var desired struct {
		Features []struct {
			Name string `json:"name"`
		} `json:"features"`
	}
	if err := json.Unmarshal([]byte(stored), &desired); err != nil {
		return false, fmt.Errorf("decoding the desired state of device %s: %w", did, err)
	}
	for _, f := range desired.Features {
		if f.Name == feature {
			return true, nil
		}
	}
	return false, nil
}

// DesiredChange returns the number of the change that made the desired state
// of the device did. It reads the desired state alone, not the device's last
// report, which can be large. A device that does not exist is
// ErrUnknownDevice.
func (s *Store) DesiredChange(ctx context.Context, did string) (int64, error) {
	var stored string
	err := s.db.SqlDB.QueryRowContext(ctx, `SELECT desired FROM devices WHERE did = ?`, did).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, ErrUnknownDevice
	}
	if err != nil {
		return 0, fmt.Errorf("reading the desired state of device %s: %w", did, err)
	}
	var desired struct {
		Change int64 `json:"change"`
	}
	if err := json.Unmarshal([]byte(stored), &desired); err != nil {
		return 0, fmt.Errorf("decoding the desired state of device %s: %w", did, err)
	}
	return desired.Change, nil
}

// LeftOutImage is an image of a device's desired state that ImageSets does
// not give, because it is no reference in the grammar of a release's image:
// the OS image of a device type whose repository is none.
type LeftOutImage struct {
	DID   string
	Image string
}

// PublishedImage writes the image reference of a desired state as the
// registry front is told it: <host>/<path>@sha256:<hex>, without the tag the
// reference may name, with docker.io for a reference without a registry host
// and docker.io/library for one of a single part. ok is false for what is no
// pinned reference in the grammar of a release's image.
func PublishedImage(reference string) (image string, ok bool) {
	host, path, _, digest, ok := catalog.SplitReference(reference)
	if !ok || digest == "" {
		return "", false
	}
	if host == "" {
		host = "docker.io"
		if !strings.Contains(path, "/") {
			path = "library/" + path
		}
	}
	return host + "/" + path + "@" + digest, true
}

// ImageSets returns, for every device whose DID begins with prefix, every
// device for the empty prefix, the images of its desired state as
// PublishedImage writes them: its OS image, the image of each of its apps and
// of each of its features, without duplicates, in ascending order, and none
// for a device whose desired state names no image. leftOut are the images it
// does not give. It stores nothing.
func (s *Store) ImageSets(ctx context.Context, prefix string) (sets map[string][]string, leftOut []LeftOutImage, err error) {
	sets = map[string][]string{}
	err = s.db.WithTx(ctx, func(tx *sql.Tx) error {
		// Every DID is lowercase hexadecimal, so "g" is past all that begin
		// with prefix.
		rows, err := tx.QueryContext(ctx, `SELECT did, device_type, desired FROM devices WHERE did >= ? AND did < ? ORDER BY did`, prefix, prefix+"g")
		if err != nil {
			return fmt.Errorf("reading the devices: %w", err)
		}
		type device struct {
			did, deviceType string
			desired         struct {
				Release *string `json:"release"`
				Apps    []struct {
					Image *string `json:"image"`
				} `json:"apps"`
				Features []struct {
					Image *string `json:"image"`
				} `json:"features"`
			}
		}
		var devices []device
		for rows.Next() {
			var d device
			var stored string
			if err := rows.Scan(&d.did, &d.deviceType, &stored); err != nil {
				rows.Close()
				return fmt.Errorf("reading the devices: %w", err)
			}
			if err := json.Unmarshal([]byte(stored), &d.desired); err != nil {
				rows.Close()
				return fmt.Errorf("decoding the desired state of device %s: %w", d.did, err)
			}
			devices = append(devices, d)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("reading the devices: %w", err)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("reading the devices: %w", err)
		}
		repositories, digests := map[string]string{}, map[string]string{}
		for _, d := range devices {
			var references []string
			if d.desired.Release != nil {
				repository, known := repositories[d.deviceType]
				if !known {
					if err := tx.QueryRowContext(ctx, `SELECT os_image_repository FROM device_types WHERE name = ?`, d.deviceType).Scan(&repository); err != nil {
						return fmt.Errorf("reading the device type of device %s: %w", d.did, err)
					}
					repositories[d.deviceType] = repository
				}
				digest, known := digests[*d.desired.Release]
				if !known {
					if err := tx.QueryRowContext(ctx, `SELECT os_image_digest FROM releases WHERE name = ?`, *d.desired.Release).Scan(&digest); err != nil {
						return fmt.Errorf("reading the release of device %s: %w", d.did, err)
					}
					digests[*d.desired.Release] = digest
				}
				references = append(references, repository+"@"+digest)
			}
			for _, a := range d.desired.Apps {
				if a.Image != nil {
					references = append(references, *a.Image)
				}
			}
			for _, f := range d.desired.Features {
				if f.Image != nil {
					references = append(references, *f.Image)
				}
			}
			set := []string{}
			for _, reference := range references {
				image, ok := PublishedImage(reference)
				if !ok {
					leftOut = append(leftOut, LeftOutImage{DID: d.did, Image: reference})
					continue
				}
				set = append(set, image)
			}
			slices.Sort(set)
			sets[d.did] = slices.Compact(set)
		}
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	return sets, leftOut, nil
}
