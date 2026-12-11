package fleetd_test

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/packets"
	"github.com/eclipse/paho.golang/paho"

	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
)

// The DIDs of the tests' devices: the one approved first sorts last.
const (
	firstApproved  = "fedcba9876543210fedcba9876543210"
	secondApproved = "0123456789abcdef0123456789abcdef"
)

// listPatience is how long the fleet service has to publish the list after
// what causes it.
const listPatience = 5 * time.Second

// publishedList is one publication on the broker's list topic as a
// subscriber that asked for the retain flag as published received it.
type publishedList struct {
	payload string
	retain  bool
	qos     byte
}

// listWatch is a second client with the fleet service's name that follows
// the list topic: only that name may subscribe to it.
type listWatch struct {
	lists chan publishedList
	last  string
}

// watchList connects to the running broker b and subscribes to the list
// topic with QoS 1, keeping the retain flag of what is published.
func watchList(t *testing.T, b *fleetdtest.Broker) *listWatch {
	t.Helper()
	conn, err := tls.DialWithDialer(&net.Dialer{Timeout: listPatience}, "tcp", b.Addr, b.ClientTLS(b.ClientCert(t, broker.FleetService)))
	if err != nil {
		t.Fatalf("connect to the broker: %v", err)
	}
	w := &listWatch{lists: make(chan publishedList, 64)}
	client := paho.NewClient(paho.ClientConfig{
		// The client's keep-alive writes beside the test's calls.
		Conn:          packets.NewThreadSafeConn(conn),
		PacketTimeout: listPatience,
		OnPublishReceived: []func(paho.PublishReceived) (bool, error){
			func(r paho.PublishReceived) (bool, error) {
				if r.Packet.Topic == broker.ListTopic {
					w.lists <- publishedList{string(r.Packet.Payload), r.Packet.Retain, r.Packet.QoS}
				}
				return true, nil
			},
		},
	})
	ctx, cancel := context.WithTimeout(context.Background(), listPatience)
	defer cancel()
	if _, err := client.Connect(ctx, &paho.Connect{ClientID: "list-watch-" + t.Name(), KeepAlive: 30, CleanStart: true}); err != nil {
		conn.Close()
		t.Fatalf("connect to the broker as %s: %v", broker.FleetService, err)
	}
	t.Cleanup(func() { _ = client.Disconnect(&paho.Disconnect{}) })
	if _, err := client.Subscribe(ctx, &paho.Subscribe{Subscriptions: []paho.SubscribeOptions{
		{Topic: broker.ListTopic, QoS: 1, RetainAsPublished: true},
	}}); err != nil {
		t.Fatalf("subscribe to %s: %v", broker.ListTopic, err)
	}
	return w
}

// expect fails the test unless the next list that differs from the last one
// arrives within listPatience, retained and with QoS 1, as the JSON object
// {"devices": [...]} holding exactly want in this order. The same list
// published again, as every new connection of the fleet service does, is
// passed over.
func (w *listWatch) expect(t *testing.T, want ...string) {
	t.Helper()
	deadline := time.After(listPatience)
	for {
		select {
		case got := <-w.lists:
			if got.payload == w.last {
				continue
			}
			w.last = got.payload
			if !got.retain || got.qos != 1 {
				t.Errorf("the list %s was published with retain %v and QoS %d, want retained with QoS 1", got.payload, got.retain, got.qos)
			}
			var object map[string]json.RawMessage
			if err := json.Unmarshal([]byte(got.payload), &object); err != nil || len(object) != 1 {
				t.Fatalf("the list %q is not a JSON object with devices alone", got.payload)
			}
			var devices []string
			if err := json.Unmarshal(object["devices"], &devices); err != nil || devices == nil {
				t.Fatalf("the list %q does not hold an array of DIDs as devices", got.payload)
			}
			if !slices.Equal(devices, want) {
				t.Fatalf("the list holds %v, want %v", devices, want)
			}
			return
		case <-deadline:
			t.Fatalf("no list with %v within %s", want, listPatience)
		}
	}
}

// mustDo sends a request with the admin token and fails the test unless the
// fleet service answers want.
func mustDo(t *testing.T, svc *fleetdtest.Service, method, path string, body any, want int) []byte {
	t.Helper()
	status, raw := svc.Do(t, method, path, svc.AdminToken, body)
	if status != want {
		t.Fatalf("%s %s: status %d, want %d: %s", method, path, status, want, raw)
	}
	return raw
}

// createDeviceType creates the device type demo-a, which the tests' devices
// enroll as.
func createDeviceType(t *testing.T, svc *fleetdtest.Service) {
	t.Helper()
	mustDo(t, svc, http.MethodPost, "/api/v1/device-types", map[string]any{
		"name": "demo-a", "os_image_repository": "quay.io/ns/os", "architecture": "aarch64",
	}, http.StatusCreated)
}

// approve has the device did ask to enroll and the operator approve it.
func approve(t *testing.T, svc *fleetdtest.Service, did string) {
	t.Helper()
	svc.RequestEnrollment(t, did, "demo-a")
	mustDo(t, svc, http.MethodPost, "/api/v1/enrollments/"+did+"/approve", nil, http.StatusOK)
}

// listedDevices returns the DIDs the device list answers, which is what
// `fleetctl device list` prints.
func listedDevices(t *testing.T, svc *fleetdtest.Service) []string {
	t.Helper()
	var page struct {
		Items []struct {
			DID string `json:"did"`
		} `json:"items"`
	}
	fleetdtest.Decode(t, mustDo(t, svc, http.MethodGet, "/api/v1/devices", nil, http.StatusOK), &page)
	dids := []string{}
	for _, d := range page.Items {
		dids = append(dids, d.DID)
	}
	return dids
}

func TestPublishesTheDevicesItHoldsRetainedOnConnectingAndAfterEachApprovalAndDeletion(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	lists := watchList(t, b)
	log := fleetdtest.CaptureLog(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})

	lists.expect(t)
	log.Wait(t, listPatience, map[string]any{"event": "broker-connected"})
	createDeviceType(t, svc)

	approve(t, svc, firstApproved)
	lists.expect(t, firstApproved)

	approve(t, svc, secondApproved)
	lists.expect(t, secondApproved, firstApproved)
	if listed, want := listedDevices(t, svc), []string{secondApproved, firstApproved}; !slices.Equal(listed, want) {
		t.Errorf("the device list holds %v, want what was published, %v", listed, want)
	}

	mustDo(t, svc, http.MethodDelete, "/api/v1/devices/"+firstApproved, nil, http.StatusNoContent)
	lists.expect(t, secondApproved)
	if listed, want := listedDevices(t, svc), []string{secondApproved}; !slices.Equal(listed, want) {
		t.Errorf("the device list holds %v, want what was published, %v", listed, want)
	}

	// The broker keeps the last list for a client that subscribes later.
	watchList(t, b).expect(t, secondApproved)
}

func TestKeepsAnsweringWhileTheBrokerCannotBeReachedAndPublishesTheListOnceItCan(t *testing.T) {
	b := fleetdtest.NewBroker(t)
	log := fleetdtest.CaptureLog(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, BrokerRetryCap: 2 * time.Second})

	if status, raw := svc.Do(t, http.MethodGet, "/readyz", "", nil); status != http.StatusOK {
		t.Errorf("/readyz without the broker: status %d, want 200: %s", status, raw)
	}
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	unreachable := log.Wait(t, listPatience, map[string]any{"event": "broker-unreachable"})
	if unreachable["broker"] != b.URL || unreachable["error"] == nil {
		t.Errorf("the line %v does not name the broker %s and why it was not reached", unreachable, b.URL)
	}
	if connected := log.With(map[string]any{"event": "broker-connected"}); len(connected) != 0 {
		t.Errorf("the log says the broker is connected while nothing listens on %s: %v", b.Addr, connected)
	}

	// The wait between two attempts has grown to its cap, 2 s, by now or
	// will not grow beyond it.
	b.Start(t)
	lists := watchList(t, b)
	lists.expect(t, firstApproved)
	log.Wait(t, listPatience, map[string]any{"event": "broker-connected"})
	if status, raw := svc.Do(t, http.MethodGet, "/readyz", "", nil); status != http.StatusOK {
		t.Errorf("/readyz with the broker: status %d, want 200: %s", status, raw)
	}
}

func TestPublishesTheListAgainToABrokerThatWasStartedAgain(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	log := fleetdtest.CaptureLog(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, BrokerRetryCap: 2 * time.Second})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	watchList(t, b).expect(t, firstApproved)

	b.Stop(t)
	log.Wait(t, listPatience, map[string]any{"event": "broker-unreachable"})
	// A change the broker missed is in the list of the next connection.
	approve(t, svc, secondApproved)

	b.Start(t)
	watchList(t, b).expect(t, secondApproved, firstApproved)
	if connected := log.With(map[string]any{"event": "broker-connected"}); len(connected) != 2 {
		t.Errorf("the log holds %d lines broker-connected, want one for each connection, 2: %v", len(connected), connected)
	}
}

func TestStopsWithinTheShutdownWhileItStillTriesToReachTheBroker(t *testing.T) {
	b := fleetdtest.NewBroker(t)
	log := fleetdtest.CaptureLog(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b})
	log.Wait(t, listPatience, map[string]any{"event": "broker-unreachable"})

	stopped := make(chan struct{})
	go func() {
		svc.Stop(t)
		close(stopped)
	}()
	select {
	case <-stopped:
	case <-time.After(listPatience):
		t.Fatalf("the fleet service has not stopped after %s", listPatience)
	}
	lines := len(log.With(map[string]any{"event": "broker-unreachable"}))
	time.Sleep(2500 * time.Millisecond)
	if after := len(log.With(map[string]any{"event": "broker-unreachable"})); after != lines {
		t.Errorf("the fleet service still tried to reach the broker after it stopped: %d lines, then %d", lines, after)
	}
}
