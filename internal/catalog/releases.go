package catalog

import (
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/labstack/echo/v4"
	"github.com/rhadp/fleetctl/internal/apierr"
	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/txsvc/apikit"
)

// The classes an app of a release may have. A platform-bound app comes with
// the OS image and has no image of its own; the others have one.
const (
	ClassPlatformBound   = "platform-bound"
	ClassIndependent     = "independent"
	ClassFeatureOnDemand = "feature-on-demand"
)

// The activation modes of an app: what happens to it when it changes.
const (
	ActivationRestart = "restart"
	ActivationReload  = "reload"
	ActivationNone    = "none"
)

// How a pinned OS image and a pinned app image are written, for messages.
const (
	pinnedDigestTemplate = "sha256:<64 hexadecimal characters>"
	pinnedImageTemplate  = "<reference>@sha256:<64 hexadecimal characters>"
)

var (
	// digestPattern is a pinned OS image: sha256: and 64 lowercase
	// hexadecimal characters.
	digestPattern = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	// didPattern is what a DID is: 32 lowercase hexadecimal characters.
	didPattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
	// tagPattern is an image tag, which is what an OS image given by tag
	// instead of by digest looks like.
	tagPattern = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
	// referencePattern is an image reference: an optional registry host with
	// an optional port, a path of lowercase components, an optional tag and an
	// optional sha256 digest, which is its submatch 1.
	referencePattern = regexp.MustCompile(
		`^(?:(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9])(?:\.(?:[a-zA-Z0-9]|[a-zA-Z0-9][a-zA-Z0-9-]*[a-zA-Z0-9]))*(?::[0-9]+)?/)?` +
			`[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*` +
			`(?::[A-Za-z0-9_][A-Za-z0-9_.-]{0,127})?` +
			`(@sha256:[0-9a-f]{64})?$`)
)

// ValidDigest reports whether s is a digest, sha256: and 64 lowercase
// hexadecimal characters.
func ValidDigest(s string) bool { return digestPattern.MatchString(s) }

// ValidDID reports whether did is a DID, 32 lowercase hexadecimal
// characters. It is here, beside the digest, so that every part of the fleet
// service that is handed a DID reads it the same way.
func ValidDID(did string) bool { return didPattern.MatchString(did) }

// SplitReference reads an image reference in the grammar of a release's
// image: the registry host with its port, "" for a reference that names
// none, the path of the repository, the tag without its colon, "" for none,
// and the digest as sha256:<hex>, "" for a reference that is not pinned. ok
// is false for what is no such reference. The first part of a reference is
// its registry host only when it holds a dot or a colon or is localhost, as
// the tools that pull read it: acme/app is the repository acme/app of no
// named registry.
func SplitReference(reference string) (host, path, tag, digest string, ok bool) {
	if !referencePattern.MatchString(reference) {
		return "", "", "", "", false
	}
	rest := reference
	if at := strings.LastIndex(rest, "@"); at >= 0 {
		rest, digest = rest[:at], rest[at+1:]
	}
	if first, after, found := strings.Cut(rest, "/"); found && (strings.ContainsAny(first, ".:") || first == "localhost") {
		host, rest = first, after
	}
	if colon := strings.LastIndex(rest, ":"); colon > strings.LastIndex(rest, "/") {
		rest, tag = rest[:colon], rest[colon+1:]
	}
	return host, rest, tag, digest, true
}

// releaseBody is the body of POST /releases; a field that is nil was not
// given.
type releaseBody struct {
	Name          *string    `json:"name"`
	DeviceType    *string    `json:"device_type"`
	OSImageDigest *string    `json:"os_image_digest"`
	Apps          *[]appBody `json:"apps"`
}

// appBody is one app of a release's body.
type appBody struct {
	Name         *string           `json:"name"`
	Class        *string           `json:"class"`
	Image        *string           `json:"image"`
	ConfigFiles  *[]configFileBody `json:"config_files"`
	Activation   *string           `json:"activation"`
	MinOSVersion *string           `json:"min_os_version"`
	Signal       *string           `json:"signal"`
}

// configFileBody is one config file of an app's body.
type configFileBody struct {
	Path    *string `json:"path"`
	Content *string `json:"content"`
}

// notPinnedError is a release whose body is valid but names an image by a
// tag, or by no tag, instead of by its digest.
type notPinnedError struct{ msg string }

// Error says which image is not pinned and how to pin it.
func (e *notPinnedError) Error() string { return e.msg }

// createRelease serves POST /releases for credentials with releases:write:
// it creates the release the body describes and answers it with 201.
func (h *handlers) createRelease(c echo.Context) error {
	if err := apikit.RequirePermission(c, "releases", "write"); err != nil {
		return err
	}
	var body releaseBody
	if err := DecodeBody(c.Request().Body, &body); err != nil {
		return InvalidRequest(c, err)
	}
	r, err := body.release()
	var notPinned *notPinnedError
	if errors.As(err, &notPinned) {
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict, notPinned.Error(), errorTypeNotPinned)
	}
	if err != nil {
		return InvalidRequest(c, err)
	}

	created, err := h.store.CreateRelease(c.Request().Context(), r)
	switch {
	case errors.Is(err, ErrUnknownDeviceType):
		return unknownDeviceType(c, r.DeviceType)
	case errors.Is(err, ErrReleaseExists):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict,
			fmt.Sprintf("release %q exists already", r.Name), apierr.TypeAlreadyExists)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "release.create", releaseResource(created.Name))
	return c.JSON(http.StatusCreated, created)
}

// listReleases serves GET /releases for credentials with releases:read: a
// page of the releases in the order of their names, as limit and cursor ask,
// of the device type type names alone when it is given. A device type that
// does not exist has no releases.
func (h *handlers) listReleases(c echo.Context) error {
	if err := apikit.RequirePermission(c, "releases", "read"); err != nil {
		return err
	}
	q, err := ParseListQuery(c.QueryParams(), releaseList)
	if err != nil {
		return InvalidRequest(c, err)
	}
	releases, err := h.store.ListReleases(c.Request().Context(), c.QueryParam("type"), q.After, q.Limit+1)
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, NewPage(releaseList, q, releases, func(r Release) string { return r.Name }))
}

// showRelease serves GET /releases/:name for credentials with
// releases:read.
func (h *handlers) showRelease(c echo.Context) error {
	if err := apikit.RequirePermission(c, "releases", "read"); err != nil {
		return err
	}
	name := c.Param("name")
	r, err := h.store.Release(c.Request().Context(), name)
	if errors.Is(err, ErrUnknownRelease) {
		return UnknownRelease(c, name)
	}
	if err != nil {
		return readFailed(c, err)
	}
	return c.JSON(http.StatusOK, r)
}

// deleteRelease serves DELETE /releases/:name for credentials with
// releases:write, and answers 204 with no body; a release something refers
// to is refused with 409 in-use.
func (h *handlers) deleteRelease(c echo.Context) error {
	if err := apikit.RequirePermission(c, "releases", "write"); err != nil {
		return err
	}
	name := c.Param("name")
	err := h.store.DeleteRelease(c.Request().Context(), name)
	var inUse *InUseError
	switch {
	case errors.Is(err, ErrUnknownRelease):
		return UnknownRelease(c, name)
	case errors.As(err, &inUse):
		return apikit.WriteAPIErrorWithType(c, http.StatusConflict, inUse.Error(), errorTypeInUse)
	case err != nil:
		return writeFailed(c, err)
	}
	audit.Name(c, "release.delete", releaseResource(name))
	return c.NoContent(http.StatusNoContent)
}

// release checks every field of b and returns the release it describes. Its
// error names the first field it cannot use; when every field is valid but
// an image is not pinned by its digest, it is a *notPinnedError naming that
// image.
func (b releaseBody) release() (Release, error) {
	if b.Name == nil {
		return Release{}, errors.New("missing name: a release needs a name")
	}
	if err := ValidateName("name", *b.Name); err != nil {
		return Release{}, err
	}
	if b.DeviceType == nil {
		return Release{}, errors.New("missing device_type: a release needs the device type it is for")
	}
	if err := ValidateName("device_type", *b.DeviceType); err != nil {
		return Release{}, err
	}

	var notPinned error
	if b.OSImageDigest == nil {
		return Release{}, errors.New("missing os_image_digest: a release needs the digest of its OS image, " + pinnedDigestTemplate)
	}
	switch d := *b.OSImageDigest; {
	case ValidDigest(d):
	case tagPattern.MatchString(d):
		notPinned = &notPinnedError{fmt.Sprintf("os_image_digest %q is a tag, not a digest: give the OS image as %s", d, pinnedDigestTemplate)}
	default:
		return Release{}, fmt.Errorf("invalid os_image_digest: %q is not %s", d, pinnedDigestTemplate)
	}

	if b.Apps == nil {
		return Release{}, errors.New("missing apps: a release needs a list of apps, [] for none")
	}
	r := Release{Name: *b.Name, DeviceType: *b.DeviceType, OSImageDigest: *b.OSImageDigest, Apps: []App{}}
	seen := map[string]int{}
	for i, ab := range *b.Apps {
		a, pinErr, err := ab.app(i)
		if err != nil {
			return Release{}, err
		}
		if first, ok := seen[a.Name]; ok {
			return Release{}, fmt.Errorf("invalid apps[%d].name: %q is the name of apps[%d] too", i, a.Name, first)
		}
		seen[a.Name] = i
		if notPinned == nil {
			notPinned = pinErr
		}
		r.Apps = append(r.Apps, a)
	}
	if notPinned != nil {
		return Release{}, notPinned
	}
	return r, nil
}

// app checks every field of b, the app at index i of a release, and returns
// the app it describes. err names the first field it cannot use; notPinned,
// when err is nil, names an image that is a reference without a digest.
func (b appBody) app(i int) (a App, notPinned, err error) {
	field := func(name string) string { return fmt.Sprintf("apps[%d].%s", i, name) }

	if b.Name == nil {
		return App{}, nil, fmt.Errorf("missing %s: every app needs a name", field("name"))
	}
	if strings.TrimSpace(*b.Name) == "" {
		return App{}, nil, fmt.Errorf("invalid %s: must not be empty", field("name"))
	}
	if !usableAppName(*b.Name) {
		return App{}, nil, fmt.Errorf("invalid %s: %q is not %s", field("name"), *b.Name, appNameRule)
	}
	a = App{Name: *b.Name, ConfigFiles: []ConfigFile{}}

	if b.Class == nil {
		return App{}, nil, fmt.Errorf("missing %s: app %q needs a class, %s, %s or %s", field("class"), a.Name, ClassPlatformBound, ClassIndependent, ClassFeatureOnDemand)
	}
	switch c := *b.Class; c {
	case ClassPlatformBound:
		if b.Image != nil {
			return App{}, nil, fmt.Errorf("invalid %s: app %q is %s and comes with the OS image, so it has no image", field("image"), a.Name, c)
		}
	case ClassIndependent, ClassFeatureOnDemand:
		if b.Image == nil {
			return App{}, nil, fmt.Errorf("missing %s: app %q is %s and needs an image, %s", field("image"), a.Name, c, pinnedImageTemplate)
		}
		m := referencePattern.FindStringSubmatch(*b.Image)
		if m == nil {
			return App{}, nil, fmt.Errorf("invalid %s: %q is not an image reference, %s", field("image"), *b.Image, pinnedImageTemplate)
		}
		if m[1] == "" {
			notPinned = &notPinnedError{fmt.Sprintf("app %q (%s): image %q is not pinned by a digest: give it as %s", a.Name, field("image"), *b.Image, pinnedImageTemplate)}
		}
		image := *b.Image
		a.Image = &image
	default:
		return App{}, nil, fmt.Errorf("invalid %s: %q is not %s, %s or %s", field("class"), c, ClassPlatformBound, ClassIndependent, ClassFeatureOnDemand)
	}
	a.Class = *b.Class

	if b.ConfigFiles != nil {
		for j, f := range *b.ConfigFiles {
			path := fmt.Sprintf("apps[%d].config_files[%d].path", i, j)
			if f.Path == nil {
				return App{}, nil, fmt.Errorf("missing %s: every config file needs a path", path)
			}
			if strings.TrimSpace(*f.Path) == "" {
				return App{}, nil, fmt.Errorf("invalid %s: must not be empty", path)
			}
			if !usableConfigPath(*f.Path) {
				return App{}, nil, fmt.Errorf("invalid %s: %q is not %s", path, *f.Path, configPathRule)
			}
			cf := ConfigFile{Path: *f.Path}
			if f.Content != nil {
				cf.Content = *f.Content
			}
			a.ConfigFiles = append(a.ConfigFiles, cf)
		}
	}

	if b.Activation == nil {
		return App{}, nil, fmt.Errorf("missing %s: app %q needs an activation mode, %s, %s or %s", field("activation"), a.Name, ActivationRestart, ActivationReload, ActivationNone)
	}
	switch m := *b.Activation; m {
	case ActivationRestart, ActivationReload, ActivationNone:
		a.Activation = m
	default:
		return App{}, nil, fmt.Errorf("invalid %s: %q is not %s, %s or %s", field("activation"), m, ActivationRestart, ActivationReload, ActivationNone)
	}

	if b.MinOSVersion != nil {
		if strings.TrimSpace(*b.MinOSVersion) == "" {
			return App{}, nil, fmt.Errorf("invalid %s: must not be empty; leave it out for any OS version", field("min_os_version"))
		}
		v := *b.MinOSVersion
		a.MinOSVersion = &v
	}

	if b.Signal != nil {
		if a.Class != ClassFeatureOnDemand {
			return App{}, nil, fmt.Errorf("invalid %s: app %q is %s, and only an app of the class %s has a signal", field("signal"), a.Name, a.Class, ClassFeatureOnDemand)
		}
		if !usableSignal(*b.Signal) {
			return App{}, nil, fmt.Errorf("invalid %s: the signal %q of app %q is not %s", field("signal"), *b.Signal, a.Name, signalRule)
		}
		v := *b.Signal
		a.Signal = &v
	}
	return a, notPinned, nil
}

// signalRule says, in a refusal, what a feature's signal must be.
const signalRule = "<name>=<value>, the name a lower-case letter and up to 63 more of a-z, 0-9 and '-', the value 1 to 256 characters, none a control character"

// signalNamePattern is the name of a signal: a lower-case letter, then up to
// 63 lower-case letters, digits and hyphens.
var signalNamePattern = regexp.MustCompile(`^[a-z][a-z0-9-]{0,63}$`)

// The most characters the value of a signal may have.
const maxSignalValue = 256

// usableSignal reports whether signal is one pair of the device-state
// service, <name>=<value>, split at its first '=': a name of
// signalNamePattern, and a value of 1 to maxSignalValue characters without a
// control character, which may hold a '=' itself. The device-state service
// holds its pairs to the same rule.
func usableSignal(signal string) bool {
	name, value, found := strings.Cut(signal, "=")
	if !found || !signalNamePattern.MatchString(name) {
		return false
	}
	if n := utf8.RuneCountInString(value); n < 1 || n > maxSignalValue {
		return false
	}
	return !strings.ContainsFunc(value, unicode.IsControl)
}

// appNameRule and configPathRule say, in a refusal, what an app's name and
// a config file's path must be.
const (
	appNameRule    = "letters, digits, '.', '_' and '-', the first of them a letter, a digit or '_'"
	configPathRule = "an absolute path that names a file, without a '.' or '..' on its way, a control character, white space or any of : % $ \" ' \\"
)

// usableAppName reports whether a device can use name as an app's: it is the
// name of a directory and of a unit there, and an argument of podman and
// systemctl that must not read as an option. The app agent refuses any other
// name when it stages the app.
func usableAppName(name string) bool {
	if name == "" || name[0] == '.' || name[0] == '-' {
		return false
	}
	for _, c := range name {
		switch {
		case 'a' <= c && c <= 'z', 'A' <= c && c <= 'Z', '0' <= c && c <= '9', c == '.', c == '_', c == '-':
		default:
			return false
		}
	}
	return true
}

// usableConfigPath reports whether a device can use path as a config
// file's: it stands in a Volume= of the app's unit and below a directory of
// the app agent, which refuses a path that is not absolute, names nothing,
// leads through '.' or '..', or holds a control character, white space or
// ':'. A '%', a '$', a quote and a backslash are refused here as well:
// systemd and quadlet may read each of them specially in a unit.
func usableConfigPath(path string) bool {
	if !strings.HasPrefix(path, "/") {
		return false
	}
	named := false
	for _, part := range strings.Split(path, "/") {
		switch part {
		case ".", "..":
			return false
		case "":
		default:
			named = true
		}
	}
	if !named {
		return false
	}
	for _, c := range path {
		if unicode.IsControl(c) || unicode.IsSpace(c) || strings.ContainsRune(":%$\"'\\", c) {
			return false
		}
	}
	return true
}

// releaseResource is the resource the audit log names a release by.
func releaseResource(name string) string { return "releases/" + name }
