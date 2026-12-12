package fleetd_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/txsvc/fleetctl/internal/fleetd/fleetdtest"
)

// The ids of the tests' own messages: one of version 7, as uProtocol asks,
// and one of version 4.
const (
	version7ID = "0193b2c8-7a10-7abc-8def-0123456789ab"
	version4ID = "8c9e1f4e-3c4b-4d7a-9f67-2b1c0d9e8f7a"
)

// withProperty returns the publication p with its user property key set to
// value, or without it when value is empty.
func withProperty(p *paho.Publish, key, value string) *paho.Publish {
	var user paho.UserProperties
	for _, prop := range p.Properties.User {
		if prop.Key != key {
			user.Add(prop.Key, prop.Value)
		}
	}
	if value != "" {
		user.Add(key, value)
	}
	p.Properties.User = user
	return p
}

func TestDropsAPublicationThatIsNoMessageForItAndWorksInTheDevicesNextOne(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b, svc, device := startWithDevice(t, fleetdtest.Config{})

	inventory := func() *paho.Publish {
		return fleetdtest.InventoryPublication(firstApproved, []byte(report(firstApproved, `"faulty":true`)))
	}
	tests := []struct {
		name   string
		faulty *paho.Publish
		reason string
	}{
		{"no properties at all", &paho.Publish{QoS: 1, Topic: firstApproved + "/fleet", Payload: []byte(report(firstApproved, `"faulty":true`))}, "not-uprotocol"},
		{"no uProtocol version", withProperty(inventory(), "uP", ""), "not-uprotocol"},
		{"another uProtocol version", withProperty(inventory(), "uP", "2"), "not-uprotocol"},
		{"no id", withProperty(inventory(), "1", ""), "invalid-id"},
		{"an id that is no UUID", withProperty(inventory(), "1", "the first"), "invalid-id"},
		{"an id of version 4", withProperty(inventory(), "1", version4ID), "invalid-id"},
		{"no type", withProperty(inventory(), "2", ""), "invalid-type"},
		{"a type that is none", withProperty(inventory(), "2", "inventory"), "invalid-type"},
		{"no source", withProperty(inventory(), "3", ""), "invalid-source"},
		{"a source that is no URI", withProperty(inventory(), "3", firstApproved), "invalid-source"},
		{"no sink", withProperty(inventory(), "4", ""), "invalid-sink"},
		{"a sink that is no URI", withProperty(inventory(), "4", "//fleet"), "invalid-sink"},
		{"a source of another device than the topic's", withProperty(inventory(), "3", "//"+secondApproved+"/2/1/8001"), "source-mismatch"},
		// A request is for a method, so one to the address of the
		// notifications names no sink it could have.
		{"a request where notifications go", withProperty(withProperty(withProperty(withProperty(inventory(),
			"2", "up-req.v1"), "3", "//"+firstApproved+"/2/1/0"), "5", "CS4"), "6", "1500"), "invalid-sink"},
		{"a response, which nothing waits for", func() *paho.Publish {
			p := withProperty(withProperty(withProperty(inventory(), "2", "up-res.v1"), "3", "//"+firstApproved+"/2/1/1"), "5", "CS4")
			p.Properties.CorrelationData = []byte{0x01, 0x93, 0xb2, 0xc8, 0x7a, 0x0f, 0x71, 0x23, 0x9a, 0xbc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}
			return p
		}(), "unexpected-type"},
		{"a notification that is no inventory", withProperty(inventory(), "3", "//"+firstApproved+"/2/1/8002"), "unknown-source"},
		{"a notification for another entity of the fleet's", withProperty(inventory(), "4", "//fleet/2/1/0"), "unknown-sink"},
	}
	for i, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			good := report(firstApproved, fmt.Sprintf(`"n":%d`, i))
			device.Publish(t, tt.faulty)
			device.Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(good)))

			// The device's publications arrive in their order, so once the
			// good one is kept the faulty one has been dealt with.
			waitForReport(t, svc, firstApproved, good)
			lines := waitForDrops(t, log, i+1)
			if line := lines[i]; line["reason"] != tt.reason || line["topic"] != firstApproved+"/fleet" || line["broker"] != b.URL {
				t.Errorf("the line %v, want the reason %s, the topic %s/fleet and the broker %s", line, tt.reason, firstApproved, b.URL)
			}
		})
	}
	if d := showDevice(t, svc, firstApproved); d.State != "Online" {
		t.Errorf("the device is shown %s after its good inventories, want Online", d.State)
	}
}

func TestTakesInventoriesAgainFromABrokerThatWasStartedAgain(t *testing.T) {
	log := fleetdtest.CaptureLog(t)
	b := fleetdtest.StartBroker(t)
	svc := fleetdtest.StartWith(t, fleetdtest.Config{Broker: b, BrokerRetryCap: 2 * time.Second})
	createDeviceType(t, svc)
	approve(t, svc, firstApproved)

	first := report(firstApproved, `"n":1`)
	b.Connect(t, firstApproved).Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(first)))
	waitForReport(t, svc, firstApproved, first)

	b.Stop(t)
	log.Wait(t, listPatience, map[string]any{"event": "broker-unreachable"})
	b.Start(t)

	// The new connection has no subscription of the one before: the device is
	// admitted once the fleet service has published its list again, and its
	// inventory is taken only if the fleet service subscribed again as well.
	second := report(firstApproved, `"n":2`)
	b.Connect(t, firstApproved).Publish(t, fleetdtest.InventoryPublication(firstApproved, []byte(second)))
	waitForReport(t, svc, firstApproved, second)
}
