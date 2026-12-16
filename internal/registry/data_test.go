package registry_test

import (
	"slices"
	"strings"
	"testing"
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
