package devicestate

import (
	"encoding/json"
	"time"
)

// PollInterval is how long a wait pauses between two passes over the
// devices, so that it reads them at most once a second.
const PollInterval = time.Second

// WaitPageLimit is the page size a wait lists devices with: the most a list
// gives, so that a pass takes as few requests as it can.
const WaitPageLimit = 1000

// WaitDevice is one device as a wait gives it: its DID, its state, the
// release of its desired state (null for none), whether the wait is done with
// it (Listed.Waited), and the update of the OS image and of each app of its
// last report that has one, never null.
type WaitDevice struct {
	DID            string       `json:"did"`
	State          string       `json:"state"`
	DesiredRelease *string      `json:"desired_release"`
	Done           bool         `json:"done"`
	Updates        []WaitUpdate `json:"updates"`
}

// WaitUpdate is the update of the OS image or of one app of a device as a
// wait gives it: targetOS or the app's name, the state of the update, and
// why it failed or waits, null when the device gives no reason.
type WaitUpdate struct {
	Target string  `json:"target"`
	State  string  `json:"state"`
	Reason *string `json:"reason"`
}

// The states of a device that reports nothing a wait could wait for: one
// that never reported, and one that is away.
const (
	stateEnrolled = "enrolled"
	stateOffline  = "offline"
)

// restingStates are the states of an app's update in which nothing more
// happens to the app until the desired state changes or somebody acts.
// AwaitingApproval and Denied are the two of a change held back in safe
// mode: it waits for an approval, or the operator denied it.
var restingStates = map[string]bool{
	"updated": true, "rolled-back": true, "failed": true, "blocked": true, "awaiting-approval": true, "denied": true,
}

// restingOSStates are the states of the OS update in which nothing more
// happens to the OS image until the desired state changes or somebody acts.
// Blocked is not one of them: only an app waits for a newer OS image.
var restingOSStates = map[string]bool{
	"updated": true, "rolled-back": true, "failed": true, "awaiting-approval": true, "denied": true,
}

// activatingState is the state of an OS update whose device reboots into the
// image, or checks it after the reboot: a device that is Offline with it is
// away for the update and comes back with its end, so it does not rest.
const activatingState = "activating"

// targetOS is the target of the OS update among a device's updates; no app
// has that name on a device that names its OS update.
const targetOS = "os"

// Listed is what a wait reads of a device as GET /devices lists it. Actual
// is the device's last report as the device sent it, null before the first.
type Listed struct {
	DID     string `json:"did"`
	State   string `json:"state"`
	Desired struct {
		Release *string `json:"release"`
		Change  int64   `json:"change"`
	} `json:"desired"`
	Actual json.RawMessage `json:"actual"`
}

// Waited returns the device as a wait for change gives it: the one rule of
// fleetctl's --wait and of the MCP tools that wait. The device is done when
// its desired state was worked out under change or a later change and the
// device rests: it is Enrolled, or Offline with a last report whose OS update
// is not activatingState, or its report names the change of its desired
// state, or a later one, its OS update is null or in one of restingOSStates,
// and every app's update in it is null or in one of restingStates. The OS
// update is the first of the updates. A report that is not of the shape of
// an inventory, as the fleet service keeps whatever a device sends, lists no
// updates and does not rest.
func (d Listed) Waited(change int64) WaitDevice {
	out := WaitDevice{DID: d.DID, State: d.State, DesiredRelease: d.Desired.Release, Updates: []WaitUpdate{}}
	var report struct {
		DesiredChange int64 `json:"desired_change"`
		OSUpdate      *struct {
			State  string  `json:"state"`
			Reason *string `json:"reason"`
		} `json:"os_update"`
		Apps []struct {
			Name   string `json:"name"`
			Update *struct {
				State  string  `json:"state"`
				Reason *string `json:"reason"`
			} `json:"update"`
		} `json:"apps"`
	}
	reported := len(d.Actual) != 0 && string(d.Actual) != "null"
	readable := reported && json.Unmarshal(d.Actual, &report) == nil
	rests := readable && report.DesiredChange >= d.Desired.Change
	rebooting := false
	if readable {
		if os := report.OSUpdate; os != nil {
			os.State = Normalize(os.State)
			out.Updates = append(out.Updates, WaitUpdate{Target: targetOS, State: os.State, Reason: os.Reason})
			rests = rests && restingOSStates[os.State]
			rebooting = os.State == activatingState
		}
		for _, app := range report.Apps {
			if app.Update == nil {
				continue
			}
			app.Update.State = Normalize(app.Update.State)
			out.Updates = append(out.Updates, WaitUpdate{Target: app.Name, State: app.Update.State, Reason: app.Update.Reason})
			rests = rests && restingStates[app.Update.State]
		}
	}
	away := d.State == stateEnrolled || (d.State == stateOffline && !rebooting)
	out.Done = d.Desired.Change >= change && (away || rests)
	return out
}

// WaitedAll returns each of listed as the wait for change gives it
// (Listed.Waited), in the same order.
func WaitedAll(listed []Listed, change int64) []WaitDevice {
	devices := make([]WaitDevice, 0, len(listed))
	for _, d := range listed {
		devices = append(devices, d.Waited(change))
	}
	return devices
}

// CountDone returns how many of devices are done.
func CountDone(devices []WaitDevice) int {
	n := 0
	for _, d := range devices {
		if d.Done {
			n++
		}
	}
	return n
}

// MetricsDevice is one device as the wait for a change of a metrics setting
// gives it: its DID, its state, whether the wait is done with it
// (Listed.MetricsWaited), and the entry of the metrics collection in QM of
// its last report, null when the report has none.
type MetricsDevice struct {
	DID     string          `json:"did"`
	State   string          `json:"state"`
	Done    bool            `json:"done"`
	Metrics json.RawMessage `json:"metrics"`
}

// collectionStates are the states of the metrics collection in QM in which
// a device says where its collection stands: it records, it records
// nothing, or it could not do what its desired state says.
var collectionStates = map[string]bool{"active": true, "inactive": true, "failed": true}

// MetricsWaited returns the device as the wait for change of a metrics
// setting gives it: the one rule of the --wait of fleetctl's metrics commands
// and of the MCP metrics tools. The device is done when its desired state was
// worked out under change or a later change and it is Enrolled or Offline, as
// it cannot report, or its last report names the change of its desired state,
// or a later one, and carries metrics.qm with a state of collectionStates.
// The updates of its apps and of its OS image are not looked at: switching
// the collection restarts nothing. A report that is not an object, or has no
// metrics.qm, as one of an agent that does not report its collection, is not
// done and is given with the metrics null.
func (d Listed) MetricsWaited(change int64) MetricsDevice {
	out := MetricsDevice{DID: d.DID, State: d.State, Metrics: json.RawMessage("null")}
	var report struct {
		DesiredChange int64 `json:"desired_change"`
		Metrics       *struct {
			QM json.RawMessage `json:"qm"`
		} `json:"metrics"`
	}
	stands := false
	if json.Unmarshal(d.Actual, &report) == nil && report.Metrics != nil && len(report.Metrics.QM) != 0 && string(report.Metrics.QM) != "null" {
		out.Metrics = report.Metrics.QM
		var qm struct {
			State string `json:"state"`
		}
		stands = json.Unmarshal(report.Metrics.QM, &qm) == nil && collectionStates[Normalize(qm.State)] && report.DesiredChange >= d.Desired.Change
	}
	away := d.State == stateEnrolled || d.State == stateOffline
	out.Done = d.Desired.Change >= change && (away || stands)
	return out
}

// MetricsWaitedAll returns each of listed as the wait for change of a metrics
// setting gives it (Listed.MetricsWaited), in the same order.
func MetricsWaitedAll(listed []Listed, change int64) []MetricsDevice {
	devices := make([]MetricsDevice, 0, len(listed))
	for _, d := range listed {
		devices = append(devices, d.MetricsWaited(change))
	}
	return devices
}

// CountMetricsDone returns how many of devices are done.
func CountMetricsDone(devices []MetricsDevice) int {
	n := 0
	for _, d := range devices {
		if d.Done {
			n++
		}
	}
	return n
}
