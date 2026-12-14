package features

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/labstack/echo/v4"
	"github.com/sirupsen/logrus"
	"github.com/txsvc/apikit"

	"github.com/rhadp/fleetctl/internal/audit"
	"github.com/rhadp/fleetctl/internal/catalog"
	"github.com/rhadp/fleetctl/internal/fleets"
)

// The error types of the refusals this package answers.
const (
	errorTypeInvalidRequest     = "invalid-request"
	errorTypeUnknownFeature     = "unknown-feature"
	errorTypeUnknownFleet       = "unknown-fleet"
	errorTypeUnknownDevice      = "unknown-device"
	errorTypeUnknownEntitlement = "unknown-entitlement"
	errorTypeUnavailable        = "unavailable"
	errorTypeInternal           = "internal"
)

// entitlementList names the list of entitlements. A cursor carries the name
// of the list that issued it.
const entitlementList = "entitlements"

// adminTokenUser is who granted an entitlement with the admin token, which
// belongs to no user; the audit log names it so too.
const adminTokenUser = "admin-token"

// Register adds the features of fleets and of devices and the entitlements
// to the authenticated API group: PUT and DELETE
// /fleets/:name/features/:feature and /devices/:did/features/:feature, PUT
// and DELETE /devices/:did/entitlements/:feature, and GET /entitlements.
// store is attached to fl, where the fleets and the devices are read, and
// cat holds the releases an add is checked against. Every change they answer
// is already worked into the desired state of each device it concerns.
func Register(api *echo.Group, store *Store, fl *fleets.Store, cat *catalog.Store) {
	h := &handlers{store: store, fleets: fl, catalog: cat}
	api.PUT("/fleets/:name/features/:feature", h.add(aFleet))
	api.DELETE("/fleets/:name/features/:feature", h.remove(aFleet))
	api.PUT("/devices/:did/features/:feature", h.add(aDevice))
	api.DELETE("/devices/:did/features/:feature", h.remove(aDevice))
	api.PUT("/devices/:did/entitlements/:feature", h.grant)
	api.DELETE("/devices/:did/entitlements/:feature", h.revoke)
	api.GET("/entitlements", h.list)
}

// handlers serves the features and the entitlements from their store.
type handlers struct {
	store   *Store
	fleets  *fleets.Store
	catalog *catalog.Store
}

// addBody is the body of an add: whether the feature is to be pre-staged,
// nil when the body does not say, which is no.
type addBody struct {
	Prestage *bool `json:"prestage"`
}

// added is the answer of an add: the feature as it is stored for the fleet
// or the device.
type added struct {
	Feature  string `json:"feature"`
	Prestage bool   `json:"prestage"`
}

// removed is the answer of a remove: the feature that is not added to the
// fleet or the device, whether it was before or not.
type removed struct {
	Feature string `json:"feature"`
}

// revoked is the answer of a revoke: the device and the feature it is no
// longer entitled to.
type revoked struct {
	DID     string `json:"did"`
	Feature string `json:"feature"`
}

// page is the answer of GET /entitlements: a page of the entitlements in
// force, with the cursor of the next page when more remain.
type page struct {
	Entitlements []Entitlement `json:"entitlements"`
	NextCursor   string        `json:"next_cursor,omitempty"`
}

// place is where a feature is added, a fleet or a device, as the routes of
// the two differ: the resource of the permission a caller needs, the
// parameter of the path that names the one meant, the scope the add is
// stored under, the release in force for it, how a message names it, the
// error and the answer of one that does not exist, what a failed read of it
// is logged as, and the audit resource of a feature of it.
type place struct {
	permission string
	param      string
	scope      string
	release    func(h *handlers, c echo.Context, name string) (*string, error)
	whom       func(name string) string
	unknownErr error
	unknown    func(c echo.Context, name string) error
	readFailed string
	resource   func(name, feature string) string
}

// aFleet is the place of the routes under /fleets/:name: the release in
// force is the fleet's own.
var aFleet = place{
	permission: "fleets", param: "name", scope: scopeFleet,
	release: func(h *handlers, c echo.Context, name string) (*string, error) {
		f, err := h.fleets.Fleet(c.Request().Context(), name)
		return f.Release, err
	},
	whom:       func(name string) string { return fmt.Sprintf("the fleet %q", name) },
	unknownErr: fleets.ErrUnknownFleet, unknown: unknownFleet,
	readFailed: "fleet read failed",
	resource:   fleetResource,
}

// aDevice is the place of the routes under /devices/:did: the release in
// force is that of the device's desired state.
var aDevice = place{
	permission: "devices", param: "did", scope: scopeDevice,
	release: func(h *handlers, c echo.Context, did string) (*string, error) {
		d, err := h.fleets.Device(c.Request().Context(), did)
		return d.Desired.Release, err
	},
	whom:       func(did string) string { return "the device " + did },
	unknownErr: fleets.ErrUnknownDevice, unknown: unknownDevice,
	readFailed: "device read failed",
	resource:   func(did, feature string) string { return deviceResource(did, "features", feature) },
}

// add serves PUT /fleets/:name/features/:feature for credentials with
// fleets:write, and PUT /devices/:did/features/:feature for credentials with
// devices:write, as p says: it adds the feature to the fleet, for its
// members, or to the device, in place of an earlier add of it, names the
// audit entry feature.add on fleets/<name>/features/<feature> or
// devices/<did>/features/<feature>, and answers the add. The feature must be
// one the release in force lists: the fleet's own, or that of the device's
// desired state. The permission is checked before anything is read, so that
// a refusal tells nothing of the fleets or the devices.
func (h *handlers) add(p place) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, p.permission, "write"); err != nil {
			return err
		}
		prestage, err := readAdd(c)
		if err != nil {
			return invalidRequest(c, err)
		}
		name, feature := c.Param(p.param), c.Param("feature")
		release, err := p.release(h, c, name)
		switch {
		case errors.Is(err, p.unknownErr):
			return p.unknown(c, name)
		case err != nil:
			return failed(c, http.StatusInternalServerError, p.readFailed, err)
		}
		if refusal, err := h.unlisted(c, feature, release, p.whom(name)); refusal || err != nil {
			return err
		}
		// A release that changes between the check and the add gives the
		// devices a condition that names the feature, as any add does whose
		// release no longer lists it.
		err = h.store.add(c.Request().Context(), target{p.scope, name}, feature, prestage)
		switch {
		case errors.Is(err, p.unknownErr):
			return p.unknown(c, name)
		case err != nil:
			return failed(c, http.StatusServiceUnavailable, "feature add not stored", err)
		}
		audit.Name(c, "feature.add", p.resource(name, feature))
		return c.JSON(http.StatusOK, added{Feature: feature, Prestage: prestage})
	}
}

// remove serves DELETE /fleets/:name/features/:feature for credentials with
// fleets:write, and DELETE /devices/:did/features/:feature for credentials
// with devices:write, as p says: it takes back the add of the feature to the
// fleet or the device and answers the feature. A feature that was not added
// there is answered the same way. Only a remove that removed one is named
// feature.remove on fleets/<name>/features/<feature> or
// devices/<did>/features/<feature> for the audit log; the other is recorded
// as the request it was, which removed nothing.
func (h *handlers) remove(p place) echo.HandlerFunc {
	return func(c echo.Context) error {
		if err := apikit.RequirePermission(c, p.permission, "write"); err != nil {
			return err
		}
		name, feature := c.Param(p.param), c.Param("feature")
		was, err := h.store.remove(c.Request().Context(), target{p.scope, name}, feature)
		switch {
		case errors.Is(err, p.unknownErr):
			return p.unknown(c, name)
		case err != nil:
			return failed(c, http.StatusServiceUnavailable, "feature remove not stored", err)
		}
		if was {
			audit.Name(c, "feature.remove", p.resource(name, feature))
		}
		return c.JSON(http.StatusOK, removed{Feature: feature})
	}
}

// grant serves PUT /devices/:did/entitlements/:feature for credentials with
// entitlements:write: it gives the device the entitlement for the feature,
// until the body's until or for good, in place of one it holds already, with
// the caller as who granted it, names the audit entry entitlement.grant on
// devices/<did>/entitlements/<feature>, and answers the entitlement. The
// feature is a name of the catalog and need not be one of any release.
func (h *handlers) grant(c echo.Context) error {
	if err := apikit.RequirePermission(c, "entitlements", "write"); err != nil {
		return err
	}
	var body struct {
		Until json.RawMessage `json:"until"`
	}
	if err := decodeOptional(c, &body); err != nil {
		return invalidRequest(c, err)
	}
	until, err := parseUntil(body.Until, h.store.now())
	if err != nil {
		return invalidRequest(c, err)
	}
	did, feature := c.Param("did"), c.Param("feature")
	if err := catalog.ValidateName("feature", feature); err != nil {
		return invalidRequest(c, err)
	}
	by := adminTokenUser
	if info := apikit.GetAuthInfo(c); info != nil && info.UserID != "" {
		by = info.UserID
	}
	e, err := h.store.Grant(c.Request().Context(), did, feature, until, by)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		return unknownDevice(c, did)
	case err != nil:
		return failed(c, http.StatusServiceUnavailable, "entitlement not stored", err)
	}
	audit.Name(c, "entitlement.grant", deviceResource(did, entitlementList, feature))
	return c.JSON(http.StatusOK, e)
}

// revoke serves DELETE /devices/:did/entitlements/:feature for credentials
// with entitlements:write: it takes the entitlement from the device, names
// the audit entry entitlement.revoke on devices/<did>/entitlements/<feature>,
// and answers the device and the feature. An entitlement the device does not
// hold, or one that has ended, is 404 unknown-entitlement.
func (h *handlers) revoke(c echo.Context) error {
	if err := apikit.RequirePermission(c, "entitlements", "write"); err != nil {
		return err
	}
	did, feature := c.Param("did"), c.Param("feature")
	err := h.store.Revoke(c.Request().Context(), did, feature)
	switch {
	case errors.Is(err, ErrUnknownEntitlement):
		return apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown entitlement: the device %q holds none for the feature %q", did, feature), errorTypeUnknownEntitlement)
	case err != nil:
		return failed(c, http.StatusServiceUnavailable, "entitlement revoke not stored", err)
	}
	audit.Name(c, "entitlement.revoke", deviceResource(did, entitlementList, feature))
	return c.JSON(http.StatusOK, revoked{DID: did, Feature: feature})
}

// list serves GET /entitlements for credentials with entitlements:read: a
// page of the entitlements in force, those of the device did alone when the
// query names one, in the order of their DIDs and then their features, as
// limit and cursor ask. One that has ended is not listed.
func (h *handlers) list(c echo.Context) error {
	if err := apikit.RequirePermission(c, "entitlements", "read"); err != nil {
		return err
	}
	params := c.QueryParams()
	q, err := catalog.ParseListQuery(params, entitlementList)
	if err != nil {
		return invalidRequest(c, err)
	}
	// A cursor names the entitlement the page before ended with,
	// <did>/<feature>; neither part holds a slash.
	var afterDID, afterFeature string
	if q.After != "" {
		var ok bool
		if afterDID, afterFeature, ok = strings.Cut(q.After, "/"); !ok || afterDID == "" || afterFeature == "" {
			return invalidRequest(c, errors.New("invalid cursor: not a cursor the fleet service issued for this list"))
		}
	}
	entries, err := h.store.List(c.Request().Context(), params.Get("did"), afterDID, afterFeature, q.Limit+1)
	if err != nil {
		return failed(c, http.StatusInternalServerError, "entitlements read failed", err)
	}
	p := catalog.NewPage(entitlementList, q, entries, func(e Entitlement) string { return e.DID + "/" + e.Feature })
	return c.JSON(http.StatusOK, page{Entitlements: p.Items, NextCursor: p.NextCursor})
}

// unlisted answers 404 unknown-feature, and reports that it did, unless
// release, the release in force for whom, a fleet or a device, lists
// feature as a feature: nil is no release, which lists none. An app of the
// release that is no feature is not one either.
func (h *handlers) unlisted(c echo.Context, feature string, release *string, whom string) (refused bool, err error) {
	if release == nil {
		return true, apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
			fmt.Sprintf("unknown feature %q: %s has no release in force that could list it", feature, whom), errorTypeUnknownFeature)
	}
	r, err := h.catalog.Release(c.Request().Context(), *release)
	if err != nil && !errors.Is(err, catalog.ErrUnknownRelease) {
		return true, failed(c, http.StatusInternalServerError, "release read failed", err)
	}
	for _, app := range r.Apps {
		if app.Name == feature && app.Class == catalog.ClassFeatureOnDemand {
			return false, nil
		}
	}
	return true, apikit.WriteAPIErrorWithType(c, http.StatusNotFound,
		fmt.Sprintf("unknown feature %q: the release %q, in force for %s, lists no feature of this name", feature, *release, whom),
		errorTypeUnknownFeature)
}

// readAdd reads the body of an add, which is empty or a JSON object with at
// most the key prestage, and returns whether it asks for the feature to be
// pre-staged. Its error names what it cannot use.
func readAdd(c echo.Context) (prestage bool, err error) {
	var body addBody
	if err := decodeOptional(c, &body); err != nil {
		return false, err
	}
	return body.Prestage != nil && *body.Prestage, nil
}

// decodeOptional reads the body of c into v as catalog.DecodeBody does; no
// body at all leaves v as it is.
func decodeOptional(c echo.Context, v any) error {
	raw, err := io.ReadAll(c.Request().Body)
	if err != nil {
		return fmt.Errorf("invalid body: %w", err)
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	return catalog.DecodeBody(bytes.NewReader(raw), v)
}

// parseUntil returns the end raw names, the field until of a grant: nil for
// none, when the body has no until or null; an RFC 3339 time; or a date such
// as 2030-01-31, which is the last second of that day in UTC. An until that
// is neither, that is not after now, or that is after LatestEnd, is an error
// naming until.
func parseUntil(raw json.RawMessage, now time.Time) (*time.Time, error) {
	if raw == nil || string(raw) == "null" {
		return nil, nil
	}
	var text string
	if err := json.Unmarshal(raw, &text); err != nil {
		return nil, fmt.Errorf("invalid until: %s is not a string or null", raw)
	}
	until, err := time.Parse(time.RFC3339, text)
	if err != nil {
		day, err := time.Parse(time.DateOnly, text)
		if err != nil {
			return nil, fmt.Errorf("invalid until: %q is neither an RFC 3339 time nor a date such as 2030-01-31", text)
		}
		until = day.Add(24*time.Hour - time.Second)
	}
	until = until.UTC()
	if !until.After(now) {
		return nil, fmt.Errorf("invalid until: %s is in the past; an entitlement ends after it is granted", until.Format(time.RFC3339))
	}
	if until.After(LatestEnd) {
		return nil, fmt.Errorf("invalid until: %s is after %s, the latest end an entitlement can have; leave until out for one without an end",
			until.Format(time.RFC3339), LatestEnd.Format(time.RFC3339))
	}
	return &until, nil
}

// fleetResource is the audit resource of the feature of the fleet name.
func fleetResource(name, feature string) string {
	return "fleets/" + name + "/features/" + feature
}

// deviceResource is the audit resource of the feature of the device did
// among its kind, features or entitlements.
func deviceResource(did, kind, feature string) string {
	return "devices/" + did + "/" + kind + "/" + feature
}

// invalidRequest answers 400 invalid-request with err's message.
func invalidRequest(c echo.Context, err error) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusBadRequest, err.Error(), errorTypeInvalidRequest)
}

// unknownFleet answers 404 unknown-fleet naming name.
func unknownFleet(c echo.Context, name string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("unknown fleet %q", name), errorTypeUnknownFleet)
}

// unknownDevice answers 404 unknown-device naming did.
func unknownDevice(c echo.Context, did string) error {
	return apikit.WriteAPIErrorWithType(c, http.StatusNotFound, fmt.Sprintf("unknown device %q", did), errorTypeUnknownDevice)
}

// failed logs err under message and answers status, 503 for a change the
// database did not take and 500 for a read that failed, without the error's
// text.
func failed(c echo.Context, status int, message string, err error) error {
	logrus.WithFields(logrus.Fields{
		"request_id": c.Response().Header().Get(echo.HeaderXRequestID),
		"error":      err.Error(),
	}).Error(message)
	if status == http.StatusServiceUnavailable {
		return apikit.WriteAPIErrorWithType(c, status, "the change could not be written to the database; try again later", errorTypeUnavailable)
	}
	return apikit.WriteAPIErrorWithType(c, status, "internal server error", errorTypeInternal)
}
