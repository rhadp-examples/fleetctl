package fleetd_test

import (
	"encoding/json"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
)

// metricsSetting is a metrics setting as the fleet service shows it.
type metricsSetting struct {
	Enabled         bool  `json:"enabled"`
	IntervalSeconds int64 `json:"interval_seconds"`
}

// shownMetrics is what the fleet service shows of a fleet's or a device's
// metrics: the fleet's setting, the device's override and its override of
// release and update mode, the change number, and the desired state's
// metrics and change number; raw is the whole answer.
type shownMetrics struct {
	Metrics         *metricsSetting `json:"metrics"`
	MetricsOverride *metricsSetting `json:"metrics_override"`
	Override        *struct {
		Release *string `json:"release"`
	} `json:"override"`
	Change  int64 `json:"change"`
	Desired struct {
		Metrics *metricsSetting `json:"metrics"`
		Change  int64           `json:"change"`
	} `json:"desired"`
	raw []byte
}

// metricsOf decodes raw, a fleet or a device as the fleet service answers
// it, and fails the test unless it has every key of keys.
func metricsOf(t *testing.T, raw []byte, keys ...string) shownMetrics {
	t.Helper()
	var object map[string]json.RawMessage
	fleetdtest.Decode(t, raw, &object)
	for _, key := range keys {
		if _, ok := object[key]; !ok {
			t.Fatalf("the answer has no %q: %s", key, raw)
		}
	}
	m := shownMetrics{raw: raw}
	fleetdtest.Decode(t, raw, &m)
	return m
}

// setMetrics sends PUT path with body, a metrics setting, with the admin
// token, fails the test unless it is answered 200, and returns the answer,
// which has every key of keys.
func setMetrics(t *testing.T, svc *fleetdtest.Service, path, body string, keys ...string) shownMetrics {
	t.Helper()
	return metricsOf(t, mustDo(t, svc, http.MethodPut, path, []byte(body), http.StatusOK), keys...)
}

// fleetMetrics returns the fleet name as GET shows it.
func fleetMetrics(t *testing.T, svc *fleetdtest.Service, name string) shownMetrics {
	t.Helper()
	return metricsOf(t, mustDo(t, svc, http.MethodGet, "/api/v1/fleets/"+name, nil, http.StatusOK), "metrics")
}

// deviceMetrics returns the device did as GET shows it.
func deviceMetrics(t *testing.T, svc *fleetdtest.Service, did string) shownMetrics {
	t.Helper()
	return metricsOf(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices/"+did, nil, http.StatusOK), "metrics_override", "override")
}

// sameAnswer fails the test unless the answer to a change shows what GET
// shows after it.
func sameAnswer(t *testing.T, what string, answered, shown shownMetrics) {
	t.Helper()
	var a, s map[string]any
	fleetdtest.Decode(t, answered.raw, &a)
	fleetdtest.Decode(t, shown.raw, &s)
	if !reflect.DeepEqual(a, s) {
		t.Errorf("%s is answered as %s, want it as GET shows it: %s", what, answered.raw, shown.raw)
	}
}

// wantDesiredMetrics fails the test unless the device did shows the desired
// metrics want under the change after or a later one.
func wantDesiredMetrics(t *testing.T, svc *fleetdtest.Service, did string, want metricsSetting, after int64) shownMetrics {
	t.Helper()
	d := deviceMetrics(t, svc, did)
	if d.Desired.Metrics == nil || *d.Desired.Metrics != want || d.Desired.Change < after {
		t.Errorf("the device %s has the desired metrics %+v under the change %d, want %+v under %d or later", did, d.Desired.Metrics, d.Desired.Change, want, after)
	}
	return d
}

// startTwoMembers starts a broker and a fleet service beside it with the
// release r1 and the fleet all of the devices firstApproved and
// secondApproved, whose clients first and second are subscribed to their
// nudges and have taken the one for the fleet.
func startTwoMembers(t *testing.T) (svc *fleetdtest.Service, first, second *fleetdtest.Client) {
	t.Helper()
	b, svc, first := startWithDevice(t, fleetdtest.Config{})
	approve(t, svc, secondApproved)
	createRelease(t, svc, "r1", osDigest("a"))
	first.Subscribe(t, "fleet/"+firstApproved)
	second = b.Connect(t, secondApproved)
	second.Subscribe(t, "fleet/"+secondApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "all", "device_type": "demo-a", "config_values": map[string]string{"level": "1"},
	}, http.StatusCreated)
	expectBothNudged(t, first, second, "after the fleet was created")
	return svc, first, second
}

// expectBothNudged fails the test unless first and second, the clients of
// firstApproved and secondApproved, are each sent a nudge after.
func expectBothNudged(t *testing.T, first, second *fleetdtest.Client, after string) {
	t.Helper()
	expectNudge(t, first, firstApproved, after)
	expectNudge(t, second, secondApproved, after)
}

// wantBothDesiredMetrics fails the test unless the devices firstApproved and
// secondApproved both show the desired metrics want under the change after
// or a later one.
func wantBothDesiredMetrics(t *testing.T, svc *fleetdtest.Service, want metricsSetting, after int64) {
	t.Helper()
	for _, did := range []string{firstApproved, secondApproved} {
		wantDesiredMetrics(t, svc, did, want, after)
	}
}

// keepsReleaseR1 fails the test unless the device d, as answered after
// what, still has the override of the release r1.
func keepsReleaseR1(t *testing.T, d shownMetrics, after string) {
	t.Helper()
	if d.Override == nil || d.Override.Release == nil || *d.Override.Release != "r1" {
		t.Errorf("the device's override is %s %s, want the release r1 as before", d.raw, after)
	}
}

func TestMetricsOfAFleetAndOfADeviceReachTheDesiredStatesConcernedUnderANewChangeWithANudge(t *testing.T) {
	t.Parallel()
	svc, first, second := startTwoMembers(t)
	const fleetPath, devicePath = "/api/v1/fleets/all/metrics", "/api/v1/devices/" + firstApproved + "/metrics"
	on5, on10, off10 := metricsSetting{true, 5}, metricsSetting{true, 10}, metricsSetting{false, 10}

	// A fleet's setting is stored and worked into every member's desired
	// state under one new change, and each member is nudged once.
	before := fleetMetrics(t, svc, "all")
	if before.Metrics == nil || *before.Metrics != off10 {
		t.Errorf("a new fleet has the metrics %+v, want %+v", before.Metrics, off10)
	}
	set := setMetrics(t, svc, fleetPath, `{"enabled": true, "interval_seconds": 5}`, "metrics")
	if set.Metrics == nil || *set.Metrics != on5 || set.Change <= before.Change {
		t.Errorf("the fleet is answered with the metrics %+v under the change %d, want %+v under a later change than %d", set.Metrics, set.Change, on5, before.Change)
	}
	sameAnswer(t, "the fleet's setting", set, fleetMetrics(t, svc, "all"))
	wantBothDesiredMetrics(t, svc, on5, set.Change)
	expectBothNudged(t, first, second, "after the fleet's metrics were set")
	expectNothing(t, first, "after the one nudge for the fleet's metrics")
	expectNothing(t, second, "after the one nudge for the fleet's metrics")
	if got := auditedAs(t, svc, "fleet.metrics-set"); len(got) != 1 || !strings.HasPrefix(got[0], "fleets/all by ") {
		t.Errorf("the audit log holds the fleet's settings %v, want the one of fleets/all", got)
	}

	// A setting without an interval is at 10 s, and one that changes nothing
	// takes a new change all the same.
	at10 := setMetrics(t, svc, fleetPath, `{"enabled": true}`, "metrics")
	if at10.Metrics == nil || *at10.Metrics != on10 || at10.Change <= set.Change {
		t.Errorf("a setting without an interval is answered with %+v under the change %d, want %+v under a later change than %d", at10.Metrics, at10.Change, on10, set.Change)
	}
	again := setMetrics(t, svc, fleetPath, `{"enabled": true}`, "metrics")
	if again.Metrics == nil || *again.Metrics != on10 || again.Change <= at10.Change {
		t.Errorf("the same setting again is answered with %+v under the change %d, want %+v under a later change than %d", again.Metrics, again.Change, on10, at10.Change)
	}
	wantBothDesiredMetrics(t, svc, on10, again.Change)
	set = setMetrics(t, svc, fleetPath, `{"enabled": true, "interval_seconds": 5}`, "metrics")
	for range 3 {
		expectBothNudged(t, first, second, "after another setting of the fleet's metrics")
	}

	// A device's override holds in place of its fleet's setting and leaves
	// its override of release and update mode as it was.
	mustDo(t, svc, http.MethodPut, "/api/v1/devices/"+firstApproved+"/override", map[string]any{"release": "r1"}, http.StatusOK)
	expectNudge(t, first, firstApproved, "after the device's override was set")
	overridden := setMetrics(t, svc, devicePath, `{"enabled": false}`, "metrics_override", "override")
	if overridden.MetricsOverride == nil || *overridden.MetricsOverride != off10 || overridden.Change <= set.Change {
		t.Errorf("the device is answered with the metrics override %+v under the change %d, want %+v under a later change than %d",
			overridden.MetricsOverride, overridden.Change, off10, set.Change)
	}
	keepsReleaseR1(t, overridden, "after its metrics were set")
	sameAnswer(t, "the device's setting", overridden, wantDesiredMetrics(t, svc, firstApproved, off10, overridden.Change))
	expectNudge(t, first, firstApproved, "after the device's metrics were set")
	wantDesiredMetrics(t, svc, secondApproved, on5, set.Change)
	if got := auditedAs(t, svc, "device.metrics-set"); len(got) != 1 || !strings.HasPrefix(got[0], "devices/"+firstApproved+" by ") {
		t.Errorf("the audit log holds the devices' settings %v, want the one of devices/%s", got, firstApproved)
	}

	// A later setting of the fleet reaches the other member, and the device
	// keeps what its override says.
	later := setMetrics(t, svc, fleetPath, `{"enabled": true, "interval_seconds": 5}`, "metrics")
	wantDesiredMetrics(t, svc, firstApproved, off10, later.Change)
	wantDesiredMetrics(t, svc, secondApproved, on5, later.Change)
	expectBothNudged(t, first, second, "after the fleet's metrics were set again")

	// The device's override is taken back, and it follows its fleet again;
	// taking back an override it has not is answered the same way.
	cleared := metricsOf(t, mustDo(t, svc, http.MethodDelete, devicePath, nil, http.StatusOK), "metrics_override", "override")
	if cleared.MetricsOverride != nil || cleared.Change <= later.Change {
		t.Errorf("the device is answered with the metrics override %+v under the change %d, want none under a later change than %d", cleared.MetricsOverride, cleared.Change, later.Change)
	}
	keepsReleaseR1(t, cleared, "after its metrics override was taken back")
	sameAnswer(t, "the device without its setting", cleared, wantDesiredMetrics(t, svc, firstApproved, on5, cleared.Change))
	expectNudge(t, first, firstApproved, "after the device's metrics override was taken back")
	twice := metricsOf(t, mustDo(t, svc, http.MethodDelete, devicePath, nil, http.StatusOK), "metrics_override")
	if twice.MetricsOverride != nil || twice.Change <= cleared.Change {
		t.Errorf("taking it back again is answered with the metrics override %+v under the change %d, want none under a later change than %d", twice.MetricsOverride, twice.Change, cleared.Change)
	}
	wantDesiredMetrics(t, svc, firstApproved, on5, twice.Change)
	expectNudge(t, first, firstApproved, "after the device's metrics override was taken back again")

	// Taking back the override of release and update mode leaves the
	// metrics override in place.
	setMetrics(t, svc, devicePath, `{"enabled": true, "interval_seconds": 7}`, "metrics_override")
	expectNudge(t, first, firstApproved, "after the device's metrics were set again")
	noRelease := metricsOf(t, mustDo(t, svc, http.MethodDelete, "/api/v1/devices/"+firstApproved+"/override", nil, http.StatusOK), "metrics_override", "override")
	if noRelease.Override != nil || noRelease.MetricsOverride == nil || *noRelease.MetricsOverride != (metricsSetting{true, 7}) {
		t.Errorf("after its override was taken back the device is %s, want no override and the metrics override on at 7", noRelease.raw)
	}
	wantDesiredMetrics(t, svc, firstApproved, metricsSetting{true, 7}, noRelease.Change)
	expectNudge(t, first, firstApproved, "after the device's override was taken back")
	if got := auditedAs(t, svc, "device.metrics-clear"); len(got) != 2 || !strings.HasPrefix(got[1], "devices/"+firstApproved+" by ") {
		t.Errorf("the audit log holds the devices' metrics overrides taken back %v, want two of devices/%s", got, firstApproved)
	}
}

func TestMetricsRequestsThatAreMalformedUnknownOrNotPermittedAreRefusedAndChangeNothing(t *testing.T) {
	t.Parallel()
	_, svc, member := startWithDevice(t, fleetdtest.Config{})
	member.Subscribe(t, "fleet/"+firstApproved)
	mustDo(t, svc, http.MethodPost, "/api/v1/fleets", map[string]any{
		"name": "all", "device_type": "demo-a", "config_values": map[string]string{"level": "1"},
	}, http.StatusCreated)
	expectNudge(t, member, firstApproved, "after the fleet was created")
	operator := svc.CreateLocalUser(t, "operator")
	fleetWriter := svc.CreateToken(t, operator, "fleets:write")
	deviceWriter := svc.CreateToken(t, operator, "devices:write")
	fleetPath, devicePath := "/api/v1/fleets/all/metrics", "/api/v1/devices/"+firstApproved+"/metrics"

	// unchanged fails the test unless the fleet, the device and the audit
	// log are as they were before the refused requests.
	unchanged := func(t *testing.T) func() {
		t.Helper()
		fleet, device, audited := fleetMetrics(t, svc, "all").raw, deviceMetrics(t, svc, firstApproved).raw, len(auditLog(t, svc))
		return func() {
			t.Helper()
			if now := fleetMetrics(t, svc, "all").raw; string(now) != string(fleet) {
				t.Errorf("the fleet is %s after the refused requests, want it as it was: %s", now, fleet)
			}
			if now := deviceMetrics(t, svc, firstApproved).raw; string(now) != string(device) {
				t.Errorf("the device is %s after the refused requests, want it as it was: %s", now, device)
			}
			if entries := auditLog(t, svc); len(entries) != audited {
				t.Errorf("the audit log holds %d entries after the refused requests, want %d as before: %+v", len(entries), audited, entries[audited:])
			}
		}
	}

	// Every body is sent for the fleet and for the device; firstApproved, the
	// one member, is concerned by both, and no refused body nudges it.
	t.Run("a body that is not a metrics setting is refused naming what is wrong", func(t *testing.T) {
		check := unchanged(t)
		for _, tt := range []struct {
			body, named string
		}{
			{`{"enabled": true, "interval_seconds": 0}`, "interval_seconds"},
			{`{"enabled": true, "interval_seconds": 11}`, "interval_seconds"},
			{`{"enabled": true, "interval_seconds": 2.5}`, "interval_seconds"},
			{`{"enabled": true, "interval_seconds": 5.0}`, "interval_seconds"},
			{`{"enabled": true, "interval_seconds": "5"}`, "interval_seconds"},
			{`{"enabled": true, "interval_seconds": null}`, "interval_seconds"},
			{`{"interval_seconds": 5}`, "enabled"},
			{`{"enabled": "yes"}`, "enabled"},
			{`{"enabled": null}`, "enabled"},
			{`{"enabled": true, "colour": "red"}`, "colour"},
			{`enabled`, "body"},
			{`[true]`, "body"},
			{``, "body"},
		} {
			for _, path := range []string{fleetPath, devicePath} {
				what := "PUT " + path + " " + tt.body
				status, raw := svc.Do(t, http.MethodPut, path, svc.AdminToken, []byte(tt.body))
				if message := refusedAs(t, what, status, raw, http.StatusBadRequest, "invalid-request"); !strings.Contains(message, tt.named) {
					t.Errorf("%s: the message %q does not name %s", what, message, tt.named)
				}
			}
		}
		check()
		expectNothing(t, member, "after the refused bodies")
	})

	t.Run("a request for an unknown fleet or device or without the permission is refused", func(t *testing.T) {
		check := unchanged(t)
		const setting = `{"enabled": true, "interval_seconds": 5}`
		for _, tt := range []struct {
			method, path, token string
			status              int
			errorType           string
		}{
			{http.MethodPut, "/api/v1/fleets/nope/metrics", svc.AdminToken, http.StatusNotFound, "not-found"},
			{http.MethodPut, "/api/v1/devices/" + neverEnrolled + "/metrics", svc.AdminToken, http.StatusNotFound, "not-found"},
			{http.MethodDelete, "/api/v1/devices/" + neverEnrolled + "/metrics", svc.AdminToken, http.StatusNotFound, "not-found"},
			{http.MethodPut, "/api/v1/devices/nope/metrics", svc.AdminToken, http.StatusNotFound, "not-found"},
			{http.MethodPut, fleetPath, deviceWriter, http.StatusForbidden, "forbidden"},
			{http.MethodPut, "/api/v1/fleets/nope/metrics", deviceWriter, http.StatusForbidden, "forbidden"},
			{http.MethodPut, devicePath, fleetWriter, http.StatusForbidden, "forbidden"},
			{http.MethodDelete, devicePath, fleetWriter, http.StatusForbidden, "forbidden"},
		} {
			var body any
			if tt.method == http.MethodPut {
				body = []byte(setting)
			}
			status, raw := svc.Do(t, tt.method, tt.path, tt.token, body)
			refusedAs(t, tt.method+" "+tt.path, status, raw, tt.status, tt.errorType)
		}
		check()
	})
}
