package registry_test

import (
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"

	"github.com/rhadp/fleetctl/internal/broker"
	"github.com/rhadp/fleetctl/internal/fleetd/fleetdtest"
	"github.com/rhadp/fleetctl/internal/registry"
	"github.com/rhadp/fleetctl/internal/registry/registrytest"
)

// digest is a digest of an image.
func digest(of string) string { return "sha256:" + strings.Repeat(of, 64) }

func TestIgnoresAPayloadOfTheBrokerItCannotReadAndKeepsWhatItHad(t *testing.T) {
	good := "ghcr.io/acme/app@" + digest("1")
	for _, tc := range []struct {
		name, topic, payload string
	}{
		{"a shard that is no JSON", "registry/images/abc", `{`},
		{"a device whose images are no array", "registry/images/abc", `{"devices":{"` + deviceA + `":"x"}}`},
		{"an image by tag", "registry/images/abc", `{"devices":{"` + deviceA + `":["ghcr.io/a:tag"]}}`},
		{"an image with a tag beside its digest", "registry/images/abc", `{"devices":{"` + deviceA + `":["ghcr.io/a/b:1.0@` + digest("2") + `"]}}`},
		{"an image without a registry host", "registry/images/abc", `{"devices":{"` + deviceA + `":["acme/app@` + digest("2") + `"]}}`},
		{"a device that is no DID", "registry/images/abc", `{"devices":{"NOT-A-DID":[]}}`},
		{"a device of another shard", "registry/images/abc", `{"devices":{"` + deviceB + `":[]}}`},
		{"a shard without devices", "registry/images/abc", `{}`},
		{"a list whose CAs are no certificates", "fleet/broker", `{"devices":["` + deviceA + `"],"cas":"junk"}`},
		{"a list with a device that is no DID", "fleet/broker", `{"devices":["NOT-A-DID"]}`},
		{"a list that is no JSON", "fleet/broker", `[`},
		{"a topic that is no shard", "registry/images/zzzz", `{"devices":{}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := startFront(t, nil)
			f.Deliver("fleet/broker", list(t, "", deviceA))
			f.Deliver("registry/images/abc", shard(t, map[string][]string{deviceA: {good}}))

			f.Deliver(tc.topic, []byte(tc.payload))

			if !f.Enrolled(deviceA) || f.Enrolled(deviceB) || f.Enrolled("NOT-A-DID") {
				t.Errorf("the front does not hold the list it had, of %s alone", deviceA)
			}
			if set, known := f.Images(deviceA); !known || !slices.Equal(set, []string{good}) {
				t.Errorf("the front holds the images %v (known %v) of %s, want what it had, %s", set, known, deviceA, good)
			}
			lines := f.log.with(t, map[string]any{"event": "invalid-front-data", "topic": tc.topic})
			if len(lines) != 1 {
				t.Errorf("the log holds %d lines invalid-front-data with the topic %s, want 1: %s", len(lines), tc.topic, f.log)
			}
		})
	}
}

func TestKeepsAShardThatArrivesBeforeItsListAndForgetsOneThatIsPublishedEmpty(t *testing.T) {
	f := startFront(t, nil)
	image := "ghcr.io/acme/app@" + digest("1")
	f.Deliver("registry/images/abc", shard(t, map[string][]string{deviceA: {image}}))
	if set, known := f.Images(deviceA); !known || !slices.Equal(set, []string{image}) {
		t.Errorf("the images of %s before the list are %v (known %v), want %s", deviceA, set, known, image)
	}
	f.Deliver("fleet/broker", list(t, "", deviceA))
	if set, known := f.Images(deviceA); !f.Enrolled(deviceA) || !known || !slices.Equal(set, []string{image}) {
		t.Errorf("the images of %s after the list are %v (known %v), want %s", deviceA, set, known, image)
	}

	f.Deliver("registry/images/abc", nil)
	if set, known := f.Images(deviceA); known {
		t.Errorf("the images of %s after its shard was published empty are %v, want none known", deviceA, set)
	}
	if lines := f.log.with(t, map[string]any{"event": "invalid-front-data"}); len(lines) != 0 {
		t.Errorf("an empty shard was logged as a fault: %v", lines)
	}
}

// waitUntil waits until ok holds, and fails the test with what when it does
// not inside patience.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * patience)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("%s: not inside %s", what, 2*patience)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestServesFromWhatItLastReceivedWhileTheBrokerIsGoneAndReadsItAgainWhenItIsBack(t *testing.T) {
	b := fleetdtest.StartBroker(t)
	up := registrytest.Start(t, registrytest.Options{})
	first, second := addApp(up, "acme/app", "one"), addApp(up, "acme/app", "two")
	publish := func(image string) {
		t.Helper()
		fleet := b.Connect(t, broker.FleetService)
		fleet.Publish(t, &paho.Publish{Topic: broker.ListTopic, QoS: 1, Retain: true, Payload: list(t, "", deviceA)})
		fleet.Publish(t, &paho.Publish{Topic: broker.ImagesTopicPrefix + "abc", QoS: 1, Retain: true,
			Payload: shard(t, map[string][]string{deviceA: {image}})})
	}
	publish(first.image())

	// Two fronts at one broker, each with a client id of its own.
	var fronts []*testFront
	for range 2 {
		dir := t.TempDir()
		certFile, keyFile := filepath.Join(dir, "client.crt"), filepath.Join(dir, "client.key")
		if err := b.ClientCert(t, broker.FleetRegistry).Write(certFile, keyFile); err != nil {
			t.Fatalf("write the broker client certificate: %v", err)
		}
		fronts = append(fronts, startFront(t, func(o *registry.Options) {
			withUpstreams(t, nil, up)(o)
			o.CAFile = b.CAFile
			o.BrokerURL, o.BrokerClientCertFile, o.BrokerClientKeyFile = b.URL, certFile, keyFile
			o.BrokerRetryCap = 200 * time.Millisecond
		}))
	}
	served := func(f *testFront, a app) bool {
		return f.manifest(t, deviceA, a.path, a.digest).status == http.StatusOK
	}
	for i, f := range fronts {
		waitUntil(t, fmt.Sprintf("front %d serves the manifest of the set the broker retained", i), func() bool { return served(f, first) })
	}
	// Neither took the other's connection over: both are still told.
	publish(first.image())
	time.Sleep(300 * time.Millisecond)
	for i, f := range fronts {
		if lines := f.log.with(t, map[string]any{"event": "disconnected"}); len(lines) != 0 {
			t.Errorf("front %d lost its connection while both were connected: %v", i, lines)
		}
		if lines := f.log.with(t, map[string]any{"event": "connected", "broker": b.URL}); len(lines) != 1 {
			t.Errorf("front %d logged %d connections, want 1: %s", i, len(lines), f.log)
		}
	}

	b.Stop(t)
	for i, f := range fronts {
		waitUntil(t, fmt.Sprintf("front %d logs that the broker is gone", i), func() bool {
			return len(f.log.with(t, map[string]any{"event": "disconnected"})) > 0
		})
		if !served(f, first) {
			t.Errorf("front %d does not serve from what it last received while the broker is gone", i)
		}
		if r := f.get(t, "/healthz"); r.status != http.StatusOK {
			t.Errorf("front %d answers /healthz with %d while the broker is gone, want 200", i, r.status)
		}
	}

	b.Start(t)
	publish(second.image())
	for i, f := range fronts {
		waitUntil(t, fmt.Sprintf("front %d serves the manifest of the new set", i), func() bool { return served(f, second) })
		if served(f, first) {
			t.Errorf("front %d still serves the manifest that left the set", i)
		}
	}
}
