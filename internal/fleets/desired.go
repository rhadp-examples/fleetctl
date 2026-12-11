package fleets

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"text/template"

	"github.com/txsvc/fleetctl/internal/catalog"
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
// itself: the device types, with their default releases, the releases, and
// the fleets. Their order does not matter.
type Inputs struct {
	DeviceTypes []catalog.DeviceType
	Releases    []catalog.Release
	Fleets      []Fleet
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
// their config files rendered (RenderApps), none without a release, and its
// update mode (DesiredUpdateMode), under change.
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
	for _, dt := range in.DeviceTypes {
		if dt.Name == d.DeviceType {
			defaultRelease = dt.DefaultRelease
			break
		}
	}
	desired := Desired{
		Release:    DesiredRelease(d.Override, fleet, defaultRelease),
		UpdateMode: DesiredUpdateMode(d.Override, fleet),
		Apps:       []catalog.App{},
		Change:     change,
	}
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
		apps, failures := RenderApps(release.Apps, d.Labels, values)
		if len(failures) > 0 {
			for _, f := range failures {
				d.Conditions = append(d.Conditions, Condition{
					Type:    ConditionRenderError,
					Message: fmt.Sprintf("release %q: %v; the previous desired state stays in force", *desired.Release, f),
				})
			}
			return d
		}
		desired.Apps = apps
	}
	d.Desired = desired
	return d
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
