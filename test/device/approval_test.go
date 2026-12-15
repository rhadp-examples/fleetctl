package device_test

// A device in safe mode and its two approvals: the app agent holds an app's
// restart until the operator has approved the change with fleetctl and the
// device's signal safe-to-update is true, and the fleet service lists the
// change while it waits.

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/rhadp/fleetctl/internal/testutil"
)

// heldChange is a change a device holds back, as `fleetctl approval list`
// prints it.
type heldChange struct {
	DID       string  `json:"did"`
	ID        string  `json:"id"`
	Kind      string  `json:"kind"`
	Target    string  `json:"target"`
	Summary   string  `json:"summary"`
	State     string  `json:"state"`
	Reason    string  `json:"reason"`
	Decision  *string `json:"decision"`
	DecidedBy *string `json:"decided_by"`
}

// fleetctlAs runs the built fleetctl with the credential token against the
// fleet service's TLS endpoint, and returns its stdout and its exit code.
func (c *cloud) fleetctlAs(t *testing.T, token string, args ...string) (string, int) {
	t.Helper()
	args = append(args, "--endpoint-url", c.Endpoint, "--ca-file", c.CAFile, "--api-key", token)
	stdout, _, exit := testutil.Run(t, built.fleetctl, testutil.FleetctlEnv(t.TempDir()), nil, fleetctlTimeout, args...)
	return stdout, exit
}

// held returns the changes `fleetctl approval list --did <did>` prints for
// the credential token.
func (c *cloud) held(t *testing.T, token, did string) []heldChange {
	t.Helper()
	stdout, exit := c.fleetctlAs(t, token, "approval", "list", "--did", did)
	if exit != 0 {
		t.Fatalf("fleetctl approval list --did %s: exit %d: %s", did, exit, stdout)
	}
	var printed struct {
		Approvals []heldChange `json:"approvals"`
	}
	testutil.DecodeOneJSON(t, stdout, &printed)
	return printed.Approvals
}

func TestADeviceInSafeModeRestartsAnAppOnlyOnceTheOperatorAndTheDeviceHaveBothApproved(t *testing.T) {
	const app = "ticker-extra"
	restart := "systemctl restart " + app + ".service"
	first, second := appImage(app, "a"), appImage(app, "b")
	c := startCloud(t)
	c.CreateReleaseOf(t, "r0", bakedApp("ticker", "reload", "message = \"zero\"\n"))
	c.CreateFleet(t, "r0")
	d, qm, _ := connectedDevice(t, c, "--health-timeout-seconds", "3")
	qm.Wait(t, 20*time.Second, "app-update", map[string]any{"app": "ticker", "state": "updated"})
	d.AnswerStandIn(t, inspectCall(first), 0, "sha256:"+strings.Repeat("a", 64)+" 1f0e9d2")
	d.AnswerStandIn(t, inspectCall(second), 0, "sha256:"+strings.Repeat("b", 64)+" 2a1b0c3")

	// The app runs at its first revision before the fleet turns to safe
	// mode, and the device says that it is not safe to disturb.
	c.CreateReleaseOf(t, "r1", independentApp(app, first, "message = \"one\"\n"), bakedApp("ticker", "reload", "message = \"zero\"\n"))
	if updates := c.SetAndWait(t, "r1", d.DID); updates[app] != "updated" {
		t.Fatalf("fleet set --release r1 --wait printed the updates %v, want %s Updated; the agent's log:\n%s", updates, app, qm.Log())
	}
	d.Set(t, "safe-to-update=false")
	c.Fleetctl(t, "fleet", "set", fleetName, "--update-mode", "safe")
	takenIn(t, c, d.DID, reconcileLimit)
	before := len(d.StandInCalls(t))
	restarts := func() int { return count(d.StandInCalls(t)[before:], restart) }
	user := c.Service.CreateLocalUser(t, "approver")
	approver := c.Service.CreateToken(t, user, "approvals:read", "approvals:write")

	// A release with a new image: the wait ends with the app's restart held.
	c.CreateReleaseOf(t, "r2", independentApp(app, second, "message = \"one\"\n"), bakedApp("ticker", "reload", "message = \"zero\"\n"))
	if updates := c.SetAndWait(t, "r2", d.DID); updates[app] != "awaiting-approval" {
		t.Fatalf("fleet set --release r2 --wait printed the updates %v, want %s AwaitingApproval; the agent's log:\n%s", updates, app, qm.Log())
	}
	if n := restarts(); n != 0 {
		t.Fatalf("the stand-ins' record holds %d restarts of %s since r2 was set, want none before any approval", n, app)
	}
	revisions, _ := desiredRevisions(t, c.Fleetctl(t, "device", "show", d.DID))
	short := strings.TrimPrefix(revisions[app], "sha256:")
	if len(short) < 12 {
		t.Fatalf("the desired revision of %s is %q, want a sha256 digest", app, revisions[app])
	}
	short = short[:12]
	change := "app-" + app + "-" + short
	var listed []heldChange
	eventually(t, 5*time.Second, func() string {
		listed = c.held(t, approver, d.DID)
		if len(listed) != 1 || listed[0].Reason != "device-not-safe" {
			return fmt.Sprintf("fleetctl approval list prints %+v, want one change that waits for device-not-safe", listed)
		}
		return ""
	})
	if got := listed[0]; got.DID != d.DID || got.ID != change || got.Kind != "app" || got.Target != app ||
		got.Summary != "restart "+app+" for revision "+short || got.State != "awaiting-approval" || got.Decision != nil {
		t.Fatalf("fleetctl approval list prints %+v, want the change %s of %s, 'restart %s for revision %s', AwaitingApproval, with no decision",
			got, change, d.DID, app, short)
	}

	// The operator approves: the decision is listed, and the device still
	// waits, because it has not said that it is safe.
	stdout, exit := c.fleetctlAs(t, approver, "approval", "approve", d.DID, change)
	var decided heldChange
	if exit == 0 {
		testutil.DecodeOneJSON(t, stdout, &decided)
	}
	if exit != 0 || decided.ID != change || text(decided.Decision) != "approved" || text(decided.DecidedBy) != user {
		t.Fatalf("fleetctl approval approve exited %d and printed %s, want exit 0 and the change %s approved by %s", exit, stdout, change, user)
	}
	if listed = c.held(t, approver, d.DID); len(listed) != 1 || text(listed[0].Decision) != "approved" {
		t.Fatalf("after the approval fleetctl approval list prints %+v, want the one change with the decision approved", listed)
	}
	time.Sleep(5 * time.Second)
	if n := restarts(); n != 0 {
		t.Fatalf("the stand-ins' record holds %d restarts of %s 5 s after the operator's approval alone, want none; the agent's log:\n%s", n, app, qm.Log())
	}
	if listed = c.held(t, approver, d.DID); len(listed) != 1 || listed[0].Reason != "device-not-safe" || text(listed[0].Decision) != "approved" {
		t.Errorf("5 s after the approval fleetctl approval list prints %+v, want the change still approved and waiting for device-not-safe", listed)
	}

	// The device says that it is safe: the restart follows within 10 s, and
	// the app ends Updated with nothing left to approve.
	d.Set(t, "safe-to-update=true")
	safe := time.Now()
	eventually(t, 10*time.Second, func() string {
		if n := restarts(); n != 1 {
			return fmt.Sprintf("the stand-ins' record holds %d restarts of %s %s after safe-to-update=true, want one within 10 s; the agent's log:\n%s",
				n, app, time.Since(safe).Round(time.Millisecond), qm.Log())
		}
		return ""
	})
	eventually(t, 10*time.Second, func() string {
		extra, _ := c.Show(t, d.DID).App(t, app)
		if extra.state() != "updated" || text(extra.Revision) != revisions[app] {
			return fmt.Sprintf("fleetctl device show prints %s as %+v, want Updated at the revision %s", app, extra, revisions[app])
		}
		if left := c.held(t, approver, d.DID); len(left) != 0 {
			return fmt.Sprintf("fleetctl approval list prints %+v, want no change once the app is Updated", left)
		}
		return ""
	})
	if n := restarts(); n != 1 {
		t.Errorf("the stand-ins' record holds %d restarts of %s since r2 was set, want exactly one", n, app)
	}
	if audited, want := c.audited(t, "approval.approve"), "approvals/"+d.DID+"/"+change; count(audited, want) != 1 {
		t.Errorf("the audit log holds approval.approve on %v, want once on %s", audited, want)
	}

	// The change is over: a decision on it is refused.
	stdout, exit = c.fleetctlAs(t, approver, "approval", "approve", d.DID, change)
	var refused struct {
		Error struct {
			Code      int    `json:"code"`
			ErrorType string `json:"error_type"`
		} `json:"error"`
	}
	if exit == 1 {
		testutil.DecodeOneJSON(t, stdout, &refused)
	}
	if exit != 1 || refused.Error.Code != 409 || refused.Error.ErrorType != "wrong-state" {
		t.Errorf("fleetctl approval approve for the change that is over exited %d and printed %s, want exit 1 with 409 wrong-state", exit, stdout)
	}
	noneDropped(t, c, qm)
}
