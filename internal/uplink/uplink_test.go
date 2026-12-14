package uplink_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/google/uuid"

	"github.com/rhadp/fleetctl/internal/uplink"
)

// did is the DID of the tests' device.
const did = "0123456789abcdef0123456789abcdef"

// The ids of the tests' messages, version 7 as uProtocol asks.
const (
	messageID = "0193b2c8-7a10-7abc-8def-0123456789ab"
	requestID = "0193b2c8-7a0f-7123-9abc-ba9876543210"
)

// requestIDBytes are the 16 bytes of requestID.
var requestIDBytes = []byte{0x01, 0x93, 0xb2, 0xc8, 0x7a, 0x0f, 0x71, 0x23, 0x9a, 0xbc, 0xba, 0x98, 0x76, 0x54, 0x32, 0x10}

// user is the user properties of a publication, in their order.
func user(pairs ...string) paho.UserProperties {
	var u paho.UserProperties
	for i := 0; i < len(pairs); i += 2 {
		u.Add(pairs[i], pairs[i+1])
	}
	return u
}

// seconds is a Message Expiry Interval.
func seconds(n uint32) *uint32 { return &n }

// written is a message and the publication the device's transport writes
// for it.
type written struct {
	name    string
	message uplink.Message
	want    paho.Publish
}

// writtenMessages are a message of each kind the fleet service and a device
// exchange, each with its publication.
func writtenMessages() []written {
	id, reqID := uuid.MustParse(messageID), uuid.MustParse(requestID)
	payload := []byte(`{"did":"` + did + `"}`)
	return []written{
		{
			name: "a notification",
			message: uplink.Message{
				ID: id, Type: uplink.Notification, Source: uplink.Device(did, 0x8001), Sink: uplink.Fleet(0),
				Format: uplink.FormatJSON, Payload: payload,
			},
			want: paho.Publish{
				QoS: 1, Topic: did + "/fleet", Payload: payload,
				Properties: &paho.PublishProperties{
					ContentType: "3",
					User: user("uP", "1", "1", messageID, "2", "up-not.v1",
						"3", "//"+did+"/2/1/8001", "4", "//fleet/1/1/0"),
				},
			},
		},
		{
			name: "a request that lives whole seconds",
			message: uplink.Message{
				ID: id, Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, 1),
				Priority: uplink.PriorityCS4, TTL: 5000 * time.Millisecond,
			},
			want: paho.Publish{
				QoS: 1, Topic: "fleet/" + did,
				Properties: &paho.PublishProperties{
					MessageExpiry: seconds(5),
					User: user("uP", "1", "1", messageID, "2", "up-req.v1",
						"3", "//fleet/1/1/0", "4", "//"+did+"/2/1/1", "5", "CS4"),
				},
			},
		},
		{
			name: "a request that lives a second and a half",
			message: uplink.Message{
				ID: id, Type: uplink.Request, Source: uplink.Device(did, 0), Sink: uplink.Fleet(1),
				Priority: uplink.PriorityCS4, TTL: 1500 * time.Millisecond,
			},
			want: paho.Publish{
				QoS: 1, Topic: did + "/fleet",
				Properties: &paho.PublishProperties{
					MessageExpiry: seconds(2),
					User: user("uP", "1", "6", "1500", "1", messageID, "2", "up-req.v1",
						"3", "//"+did+"/2/1/0", "4", "//fleet/1/1/1", "5", "CS4"),
				},
			},
		},
		{
			name: "a response",
			message: uplink.Message{
				ID: id, Type: uplink.Response, Source: uplink.Fleet(1), Sink: uplink.Device(did, 0),
				Priority: uplink.PriorityCS4, TTL: 5000 * time.Millisecond, RequestID: reqID,
				Format: uplink.FormatJSON, Payload: []byte(`{"change":7}`),
			},
			want: paho.Publish{
				QoS: 1, Topic: "fleet/" + did, Payload: []byte(`{"change":7}`),
				Properties: &paho.PublishProperties{
					MessageExpiry:   seconds(5),
					CorrelationData: requestIDBytes,
					ContentType:     "3",
					User: user("uP", "1", "1", messageID, "2", "up-res.v1",
						"3", "//fleet/1/1/1", "4", "//"+did+"/2/1/0", "5", "CS4"),
				},
			},
		},
		{
			name: "a failed response",
			message: uplink.Message{
				ID: id, Type: uplink.Response, Source: uplink.Device(did, 1), Sink: uplink.Fleet(0),
				Priority: uplink.PriorityCS4, RequestID: reqID, Status: 14,
			},
			want: paho.Publish{
				QoS: 1, Topic: did + "/fleet",
				Properties: &paho.PublishProperties{
					CorrelationData: requestIDBytes,
					User: user("uP", "1", "1", messageID, "2", "up-res.v1",
						"3", "//"+did+"/2/1/1", "4", "//fleet/1/1/0", "5", "CS4", "8", "14"),
				},
			},
		},
	}
}

func TestAMessageBecomesThePublicationTheDevicesTransportWritesAndComesBackUnchanged(t *testing.T) {
	for _, tt := range writtenMessages() {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tt.message.Publication()
			if err != nil {
				t.Fatalf("Publication: %v", err)
			}
			if got.Topic != tt.want.Topic || got.QoS != tt.want.QoS || got.Retain {
				t.Errorf("published on %q with QoS %d, retained %v; want %q with QoS %d, not retained",
					got.Topic, got.QoS, got.Retain, tt.want.Topic, tt.want.QoS)
			}
			if string(got.Payload) != string(tt.want.Payload) {
				t.Errorf("payload %q, want %q", got.Payload, tt.want.Payload)
			}
			props, want := got.Properties, tt.want.Properties
			if props == nil {
				t.Fatal("the publication has no properties")
			}
			if !reflect.DeepEqual(props.User, want.User) {
				t.Errorf("user properties\n%v\nwant\n%v", props.User, want.User)
			}
			if !reflect.DeepEqual(props.MessageExpiry, want.MessageExpiry) {
				t.Errorf("Message Expiry Interval %v, want %v", deref(props.MessageExpiry), deref(want.MessageExpiry))
			}
			if !reflect.DeepEqual(props.CorrelationData, want.CorrelationData) {
				t.Errorf("Correlation Data %x, want %x", props.CorrelationData, want.CorrelationData)
			}
			if props.ContentType != want.ContentType {
				t.Errorf("Content Type %q, want %q", props.ContentType, want.ContentType)
			}

			back, err := uplink.Parse(got)
			if err != nil {
				t.Fatalf("Parse of the publication: %v", err)
			}
			if !reflect.DeepEqual(back, tt.message) {
				t.Errorf("read back\n%+v\nwant the message written\n%+v", back, tt.message)
			}
		})
	}
}

// deref is the value p points at, for a message; nil for none.
func deref(p *uint32) any {
	if p == nil {
		return nil
	}
	return *p
}

func TestAURIIsWrittenInUpperCaseHexWithoutPaddingAndReadBack(t *testing.T) {
	tests := []struct {
		uri  uplink.URI
		want string
	}{
		{uplink.Fleet(0), "//fleet/1/1/0"},
		{uplink.Fleet(1), "//fleet/1/1/1"},
		{uplink.Device(did, 0x8001), "//" + did + "/2/1/8001"},
		{uplink.URI{Authority: "a", Entity: 0x1a2b3c, Version: 0xfe, Resource: 0x7abc}, "//a/1A2B3C/FE/7ABC"},
	}
	for _, tt := range tests {
		if got := tt.uri.String(); got != tt.want {
			t.Errorf("%+v is written %q, want %q", tt.uri, got, tt.want)
		}
		back, err := uplink.ParseURI(tt.want)
		if err != nil || back != tt.uri {
			t.Errorf("%q is read as %+v, %v; want %+v", tt.want, back, err, tt.uri)
		}
	}
	for _, bad := range []string{"", "fleet/1/1/0", "//fleet/1/1", "//fleet/1/1/0/2", "//fleet/x/1/0", "//fleet/1/100/0", "//fleet/1/1/10000", "///1/1/0", "//fleet//1/0"} {
		if got, err := uplink.ParseURI(bad); err == nil {
			t.Errorf("%q is read as %+v, want an error", bad, got)
		}
	}
}

func TestANewIDIsAVersion7UUIDOfNow(t *testing.T) {
	before := time.Now().UnixMilli()
	id := uplink.NewID()
	if id.Version() != 7 || id.Variant() != uuid.RFC4122 {
		t.Fatalf("the id %s is of version %d and variant %v, want version 7 of RFC 4122", id, id.Version(), id.Variant())
	}
	// The first 48 bits are the milliseconds since the epoch, which the
	// device's library reads a message's age from.
	var ms int64
	for _, b := range id[:6] {
		ms = ms<<8 | int64(b)
	}
	if after := time.Now().UnixMilli(); ms < before || ms > after {
		t.Errorf("the id %s carries the time %d ms, want one from %d to %d", id, ms, before, after)
	}
	if other := uplink.NewID(); other == id {
		t.Errorf("two ids are the same, %s", id)
	}
}

func TestAPublicationThatIsNoMessageIsRefusedWithItsReason(t *testing.T) {
	good := func() *paho.Publish {
		return &paho.Publish{
			QoS: 1, Topic: did + "/fleet", Payload: []byte(`{}`),
			Properties: &paho.PublishProperties{
				User: user("uP", "1", "1", messageID, "2", "up-not.v1", "3", "//"+did+"/2/1/8001", "4", "//fleet/1/1/0"),
			},
		}
	}
	// with returns the good publication with the user property key set to
	// value, or without it when value is empty.
	with := func(key, value string) *paho.Publish {
		p := good()
		var u paho.UserProperties
		for _, prop := range p.Properties.User {
			if prop.Key != key {
				u.Add(prop.Key, prop.Value)
			}
		}
		if value != "" {
			u.Add(key, value)
		}
		p.Properties.User = u
		return p
	}
	if _, err := uplink.Parse(good()); err != nil {
		t.Fatalf("the good publication is refused: %v", err)
	}

	response := func(edit func(*paho.Publish)) *paho.Publish {
		p := good()
		p.Properties.User = user("uP", "1", "1", messageID, "2", "up-res.v1", "3", "//"+did+"/2/1/1", "4", "//fleet/1/1/0", "5", "CS4")
		p.Properties.CorrelationData = requestIDBytes
		edit(p)
		return p
	}
	if _, err := uplink.Parse(response(func(*paho.Publish) {})); err != nil {
		t.Fatalf("the good response is refused: %v", err)
	}

	tests := []struct {
		name        string
		publication *paho.Publish
		want        string
	}{
		{"no properties", &paho.Publish{Topic: did + "/fleet"}, "not-uprotocol"},
		{"no version", with("uP", ""), "not-uprotocol"},
		{"another version", with("uP", "2"), "not-uprotocol"},
		{"no id", with("1", ""), "invalid-id"},
		{"an id that is no UUID", with("1", "seven"), "invalid-id"},
		{"an id of version 4", with("1", "8c9e1f4e-3c4b-4d7a-9f67-2b1c0d9e8f7a"), "invalid-id"},
		{"no type", with("2", ""), "invalid-type"},
		{"a type that is none", with("2", "up-evt.v1"), "invalid-type"},
		{"a publish, which has no sink", with("2", "up-pub.v1"), "invalid-type"},
		{"no source", with("3", ""), "invalid-source"},
		{"a source that is no URI", with("3", "the device"), "invalid-source"},
		{"a notification from a response address", with("3", "//"+did+"/2/1/0"), "invalid-source"},
		{"no sink", with("4", ""), "invalid-sink"},
		{"a sink that is no URI", with("4", "//fleet/1/1"), "invalid-sink"},
		{"a notification to a method", with("4", "//fleet/1/1/1"), "invalid-sink"},
		{"a source of another authority than the topic's", with("3", "//fedcba9876543210fedcba9876543210/2/1/8001"), "source-mismatch"},
		{"a sink of another authority than the topic's", with("4", "//cloud/1/1/0"), "sink-mismatch"},
		{"a priority that is none", with("5", "high"), "invalid-attributes"},
		{"a time-to-live that is no number", with("6", "soon"), "invalid-attributes"},
		{"a response without the request's id", response(func(p *paho.Publish) { p.Properties.CorrelationData = nil }), "invalid-attributes"},
		{"a response with a request id of 15 bytes", response(func(p *paho.Publish) { p.Properties.CorrelationData = requestIDBytes[:15] }), "invalid-attributes"},
		{"a response below the priority of requests", response(func(p *paho.Publish) {
			p.Properties.User = user("uP", "1", "1", messageID, "2", "up-res.v1", "3", "//"+did+"/2/1/1", "4", "//fleet/1/1/0")
		}), "invalid-attributes"},
		{"a response with a status that is no code", response(func(p *paho.Publish) { p.Properties.User.Add("8", "99") }), "invalid-attributes"},
		{"a content type that is no format", func() *paho.Publish { p := good(); p.Properties.ContentType = "application/json"; return p }(), "invalid-attributes"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m, err := uplink.Parse(tt.publication)
			var refused *uplink.Error
			if !errors.As(err, &refused) {
				t.Fatalf("read as %+v with the error %v, want an *uplink.Error", m, err)
			}
			if refused.Reason != tt.want {
				t.Errorf("refused with the reason %q (%v), want %q", refused.Reason, err, tt.want)
			}
		})
	}
}

func TestAMessageThatTheDevicesTransportWouldRefuseIsNotWritten(t *testing.T) {
	id := uuid.MustParse(messageID)
	tests := []struct {
		name    string
		message uplink.Message
	}{
		{"no id", uplink.Message{Type: uplink.Notification, Source: uplink.Device(did, 0x8001), Sink: uplink.Fleet(0)}},
		{"a request without a time-to-live", uplink.Message{ID: id, Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, 1), Priority: uplink.PriorityCS4}},
		{"a request without a priority", uplink.Message{ID: id, Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, 1), TTL: time.Second}},
		{"a request to no method", uplink.Message{ID: id, Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, 0), Priority: uplink.PriorityCS4, TTL: time.Second}},
		{"a response without the request's id", uplink.Message{ID: id, Type: uplink.Response, Source: uplink.Fleet(1), Sink: uplink.Device(did, 0), Priority: uplink.PriorityCS4}},
		{"a time-to-live of half a millisecond", uplink.Message{ID: id, Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, 1), Priority: uplink.PriorityCS4, TTL: 500 * time.Microsecond}},
		{"no type", uplink.Message{ID: id, Source: uplink.Device(did, 0x8001), Sink: uplink.Fleet(0)}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if p, err := tt.message.Publication(); err == nil {
				t.Errorf("written as %+v, want an error", p)
			}
		})
	}
}
