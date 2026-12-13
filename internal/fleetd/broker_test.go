package fleetd_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/listeners"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/txsvc/fleetctl/internal/broker"
	"github.com/txsvc/fleetctl/internal/fleetd"
	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
	"github.com/txsvc/fleetctl/internal/pki"
	"github.com/txsvc/fleetctl/internal/testutil"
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
	// cas are the CA certificates of the list expect returned for last.
	cas []*x509.Certificate
}

// watchList connects to the running broker b and subscribes to the list
// topic with QoS 1, keeping the retain flag of what is published.
func watchList(t *testing.T, b *fleetdtest.Broker) *listWatch {
	t.Helper()
	w := &listWatch{lists: make(chan publishedList, 64)}
	client, _, err := fleetdtest.ConnectMQTT(b.Addr, b.ClientTLS(b.ClientCert(t, broker.FleetService)), listPatience,
		&paho.Connect{ClientID: "list-watch-" + t.Name(), KeepAlive: 30, CleanStart: true},
		paho.ClientConfig{
			OnPublishReceived: []func(paho.PublishReceived) (bool, error){
				func(r paho.PublishReceived) (bool, error) {
					if r.Packet.Topic == broker.ListTopic {
						w.lists <- publishedList{string(r.Packet.Payload), r.Packet.Retain, r.Packet.QoS}
					}
					return true, nil
				},
			},
		})
	if err != nil {
		t.Fatalf("connect to the broker as %s: %v", broker.FleetService, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), listPatience)
	defer cancel()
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
// {"devices": [...], "cas": <PEM>} whose devices are exactly want in this
// order and whose cas are one CA certificate or more, which it keeps as the
// watch's cas. The same list published again, as every new connection of the
// fleet service does, is passed over.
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
			if err := json.Unmarshal([]byte(got.payload), &object); err != nil || len(object) != 2 {
				t.Fatalf("the list %q is not a JSON object of devices and cas alone", got.payload)
			}
			var cas string
			if err := json.Unmarshal(object["cas"], &cas); err != nil {
				t.Fatalf("the list %q does not hold a PEM text as cas", got.payload)
			}
			if w.cas = certificatesIn(t, cas); len(w.cas) == 0 {
				t.Fatalf("the list %q holds no CA certificate as cas", got.payload)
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

// refusingBroker is a broker that admits every client and takes everything,
// until the test has it refuse: what internal/broker never does to the fleet
// service. Its connections stay up through a refusal.
type refusingBroker struct {
	// Broker names it for a fleet service and for the test's clients; the
	// broker of internal/broker it would start is never started.
	*fleetdtest.Broker
	*refusals
}

// refusals are what a refusingBroker refuses, asked by its server.
type refusals struct {
	mqtt.HookBase

	mu sync.Mutex
	// subscriptions says that a subscription to what the devices send the
	// fleet service is refused, and publications holds the topics a
	// publication on which is.
	subscriptions bool
	publications  map[string]bool
}

// startRefusingBroker starts a refusingBroker that refuses nothing yet, under
// a CA of its own, until the test ends.
func startRefusingBroker(t *testing.T) *refusingBroker {
	t.Helper()
	r := &refusingBroker{Broker: fleetdtest.NewBroker(t), refusals: &refusals{publications: map[string]bool{}}}
	cert, err := pki.NewServerCert(r.CA, time.Now(), nil, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatalf("make the refusing broker's server certificate: %v", err)
	}
	server := mqtt.New(&mqtt.Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err := server.AddHook(r.refusals, nil); err != nil {
		t.Fatalf("add the refusing broker's hook: %v", err)
	}
	err = testutil.ListenWhenFree(func() error {
		return server.AddListener(listeners.NewTCP(listeners.Config{ID: "tls", Address: r.Addr, TLSConfig: &tls.Config{
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{{Certificate: [][]byte{cert.Cert.Raw}, PrivateKey: cert.Key}},
		}}))
	})
	if err != nil {
		t.Fatalf("start the refusing broker on %s: %v", r.Addr, err)
	}
	if err := server.Serve(); err != nil {
		t.Fatalf("start the refusing broker on %s: %v", r.Addr, err)
	}
	t.Cleanup(func() { _ = server.Close() })
	return r
}

// refuseSubscriptions has the broker refuse, or grant again, a subscription
// to what the devices send the fleet service.
func (r *refusals) refuseSubscriptions(refuse bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.subscriptions = refuse
}

// refusePublications has the broker refuse every publication on topic from
// now on.
func (r *refusals) refusePublications(topic string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.publications[topic] = true
}

func (r *refusals) ID() string { return "refusing" }

func (r *refusals) Provides(b byte) bool {
	return b == mqtt.OnConnectAuthenticate || b == mqtt.OnACLCheck || b == mqtt.OnPublish
}

func (r *refusals) OnConnectAuthenticate(*mqtt.Client, packets.Packet) bool { return true }

// OnACLCheck is asked with a subscription's filter, and with a message's
// topic for every other reason.
func (r *refusals) OnACLCheck(_ *mqtt.Client, topic string, write bool) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return write || topic != "+/fleet" || !r.subscriptions
}

func (r *refusals) OnPublish(_ *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.publications[pk.TopicName] {
		return pk, packets.ErrNotAuthorized
	}
	return pk, nil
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
	// With the devices the broker is told the CAs the fleet service trusts.
	if len(lists.cas) != 1 || !lists.cas[0].Equal(b.CA.Cert) {
		t.Errorf("the list holds %d CA certificates as cas, want the one CA of the fleet service's file", len(lists.cas))
	}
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

// listTools asks the MCP server at /mcp for its tools with the admin's
// credential and returns the body of the answer, which must be 200.
func listTools(t *testing.T, svc *fleetdtest.Service) string {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, svc.URL+"/mcp",
		strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+svc.AdminToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST /mcp: %v", err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read the answer of /mcp: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /mcp without the broker: status %d, want 200: %s", resp.StatusCode, raw)
	}
	return string(raw)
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
	if tools := listTools(t, svc); !strings.Contains(tools, `"tools"`) {
		t.Errorf("the MCP server without the broker does not list its tools: %s", tools)
	}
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

func TestAnswersWithoutABrokerAndLogsNothingOfOneWhenNoBrokerIsNamed(t *testing.T) {
	// Not set at all, whatever the environment of the test run holds.
	t.Setenv(fleetd.BrokerURLEnv, "")
	if err := os.Unsetenv(fleetd.BrokerURLEnv); err != nil {
		t.Fatalf("unset %s: %v", fleetd.BrokerURLEnv, err)
	}
	log := fleetdtest.CaptureLog(t)
	svc := fleetdtest.Start(t)

	if status, raw := svc.Do(t, http.MethodGet, "/readyz", "", nil); status != http.StatusOK {
		t.Errorf("/readyz without a broker: status %d, want 200: %s", status, raw)
	}
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)
	if listed, want := listedDevices(t, svc), []string{firstApproved}; !slices.Equal(listed, want) {
		t.Errorf("the device list holds %v, want %v", listed, want)
	}
	mustDo(t, svc, http.MethodDelete, "/api/v1/devices/"+firstApproved, nil, http.StatusNoContent)
	if tools := listTools(t, svc); !strings.Contains(tools, `"tools"`) {
		t.Errorf("the MCP server without a broker does not list its tools: %s", tools)
	}

	// The approval and the deletion are what a fleet service with a broker
	// tells it of: one without says nothing of a broker.
	svc.Stop(t)
	for _, line := range log.Lines() {
		event, _ := line["event"].(string)
		if _, names := line["broker"]; names || strings.HasPrefix(event, "broker-") {
			t.Errorf("the fleet service without a broker logged %v", line)
		}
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
