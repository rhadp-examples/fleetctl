// Package uplink is the fleet service's side of uProtocol over MQTT 5: the
// messages a device and the fleet service exchange, and their translation to
// and from MQTT publications exactly as the device's transport,
// up-transport-mqtt5 0.4.0 in its off-vehicle mode, writes and reads them.
//
// A message is published on the topic <source authority>/<sink authority>.
// Its attributes are user properties, named as that transport names them:
//
//	uP  the uProtocol version, 1
//	1   the message id, a lower-case hyphenated UUID of version 7
//	2   the type: up-not.v1, up-req.v1 or up-res.v1
//	3   the source and
//	4   the sink, each //<authority>/<entity>/<version>/<resource> with the
//	    numbers in upper-case hex without padding
//	5   the priority code, where the message has one
//	6   the time-to-live in ms, where it is not whole seconds
//	8   the status code of a failed response, which may carry a payload that
//	    says why it failed
//
// The time-to-live is also the Message Expiry Interval, in seconds rounded
// up; the id of the request a response answers is its Correlation Data, 16
// bytes; and the payload's format is the Content Type, 3 for JSON.
//
// Both directions hold a message to what the device's library holds it to
// before it sends and after it receives: a message this package writes is one
// the device reads, and one it reads is one the device could have written.
// Whether a message has outlived its time-to-live is not checked here.
package uplink

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/eclipse/paho.golang/paho"
	"github.com/google/uuid"
)

// Type is the type of a message, as its name in a publication.
type Type string

// The types of the messages a device and the fleet service exchange. A
// notification goes from a resource of its source to the sink, a request to
// a method of the sink, and a response from that method back to the source
// of its request.
const (
	Notification Type = "up-not.v1"
	Request      Type = "up-req.v1"
	Response     Type = "up-res.v1"
)

// Priority is the priority code of a message, CS0 to CS6, and "" for none.
type Priority string

// PriorityCS4 is the lowest priority a request and a response may have.
const PriorityCS4 Priority = "CS4"

// FormatJSON is the payload format of JSON.
const FormatJSON = 3

// FleetAuthority is the authority of the fleet service. A device's authority
// is its DID.
const FleetAuthority = "fleet"

// The entities of the two ends, each in its version 1: the fleet service is
// entity 1, and the app agent of a device entity 2, as on the device's local
// link.
const (
	fleetEntity  = 1
	deviceEntity = 2
	version      = 1
)

// The resources of an entity that are no method. Methods are the resources
// between them.
const (
	// ResourceResponse is the resource a request comes from and its response
	// goes back to, and the one a notification is sent to.
	ResourceResponse uint16 = 0
	// resourceMinEvent is the first resource a notification can come from.
	resourceMinEvent uint16 = 0x8000
	// ResourceInventory is the resource of a device its inventory comes
	// from.
	ResourceInventory uint16 = 0x8001
	// ResourceRenew is the resource of the fleet service the notification
	// comes from that tells a device to renew its certificate.
	ResourceRenew uint16 = 0x8002
)

// The methods the two ends ask each other.
const (
	// MethodDesiredState is the method of the fleet service a device asks
	// for its desired state.
	MethodDesiredState uint16 = 1
	// MethodFeature is the method of the fleet service a device asks for a
	// feature it does not have, when the feature's signal turns on.
	MethodFeature uint16 = 2
	// MethodRenewal is the method of the fleet service a device asks for a
	// new certificate, with a signing request for a new key.
	MethodRenewal uint16 = 3
	// MethodReconcile is the method of a device the fleet service nudges:
	// the device answers at once and asks for its desired state.
	MethodReconcile uint16 = 1
)

// The status codes of uProtocol the fleet service answers a request with
// that failed.
const (
	// StatusInvalidArgument: the request cannot be read.
	StatusInvalidArgument = 3
	// StatusNotFound: what the request is about does not exist.
	StatusNotFound = 5
	// StatusPermissionDenied: who asks may not have what the request asks
	// for.
	StatusPermissionDenied = 7
	// StatusInternal: the request could not be worked on.
	StatusInternal = 13
	// StatusUnavailable: what the request needs cannot be had now; the same
	// request may be granted later.
	StatusUnavailable = 14
)

// maxFormat is the highest payload format uProtocol defines.
const maxFormat = 6

// maxStatus is the highest status code uProtocol defines.
const maxStatus = 16

// The reasons a publication is not a message, each the Reason of an Error.
const (
	// ReasonNotUProtocol: the publication does not say it is of uProtocol's
	// version 1.
	ReasonNotUProtocol = "not-uprotocol"
	// ReasonInvalidID, ReasonInvalidType, ReasonInvalidSource and
	// ReasonInvalidSink: the attribute is missing, cannot be read, or is not
	// one a message of the type may have.
	ReasonInvalidID     = "invalid-id"
	ReasonInvalidType   = "invalid-type"
	ReasonInvalidSource = "invalid-source"
	ReasonInvalidSink   = "invalid-sink"
	// ReasonSourceMismatch and ReasonSinkMismatch: the authority of the
	// source or the sink is not the one the publication's topic names. The
	// broker lets a device publish under its own DID alone, so the topic is
	// what says who sent a message.
	ReasonSourceMismatch = "source-mismatch"
	ReasonSinkMismatch   = "sink-mismatch"
	// ReasonInvalidAttributes: another attribute cannot be read or is not
	// one a message of the type may have.
	ReasonInvalidAttributes = "invalid-attributes"
)

// Error is why a publication is not a message, or a message cannot be
// published: Reason is one of the reasons above, and Err says what is wrong.
type Error struct {
	Reason string
	Err    error
}

func (e *Error) Error() string { return e.Reason + ": " + e.Err.Error() }

func (e *Error) Unwrap() error { return e.Err }

// refuse is an Error of reason with a message.
func refuse(reason, format string, args ...any) *Error {
	return &Error{Reason: reason, Err: fmt.Errorf(format, args...)}
}

// URI names a resource of an entity of an authority:
// //<authority>/<entity>/<version>/<resource>.
type URI struct {
	Authority string
	Entity    uint32
	Version   uint8
	Resource  uint16
}

// Fleet is the resource of the fleet service: //fleet/1/1/<resource>.
func Fleet(resource uint16) URI {
	return URI{Authority: FleetAuthority, Entity: fleetEntity, Version: version, Resource: resource}
}

// Device is the resource of the app agent of the device did:
// //<did>/2/1/<resource>.
func Device(did string, resource uint16) URI {
	return URI{Authority: did, Entity: deviceEntity, Version: version, Resource: resource}
}

// String is the URI as a publication carries it, its numbers in upper-case
// hex without padding.
func (u URI) String() string {
	return fmt.Sprintf("//%s/%X/%X/%X", u.Authority, u.Entity, u.Version, u.Resource)
}

// ParseURI reads a URI as a publication carries it. The authority must be
// there: a message between a device and the fleet service names both ends.
func ParseURI(s string) (URI, error) {
	rest, ok := strings.CutPrefix(s, "//")
	if !ok {
		return URI{}, fmt.Errorf("%q does not start with //<authority>", s)
	}
	parts := strings.Split(rest, "/")
	if len(parts) != 4 {
		return URI{}, fmt.Errorf("%q is not //<authority>/<entity>/<version>/<resource>", s)
	}
	if parts[0] == "" || strings.ContainsAny(parts[0], "*?#@: ") {
		return URI{}, fmt.Errorf("%q names no authority", s)
	}
	numbers := [3]uint64{}
	for i, part := range []struct {
		name string
		bits int
	}{{"entity", 32}, {"version", 8}, {"resource", 16}} {
		text := parts[i+1]
		// ParseUint takes an underscore and a sign for nothing, and the
		// device's library neither.
		if text == "" || strings.ContainsAny(text, "_+-") {
			return URI{}, fmt.Errorf("%q has no %s in hex", s, part.name)
		}
		n, err := strconv.ParseUint(text, 16, part.bits)
		if err != nil {
			return URI{}, fmt.Errorf("%q has no %s in hex of %d bits", s, part.name, part.bits)
		}
		numbers[i] = n
	}
	return URI{Authority: parts[0], Entity: uint32(numbers[0]), Version: uint8(numbers[1]), Resource: uint16(numbers[2])}, nil
}

// wildcard says why u is no address of one resource, or nil: the values that
// stand for "any" in a subscription name nothing a message goes to or comes
// from.
func (u URI) wildcard() error {
	switch {
	case u.Authority == "" || u.Authority == "*":
		return errors.New("it names no authority")
	case u.Entity&0xFFFF == 0xFFFF || u.Entity>>16 == 0xFFFF:
		return errors.New("its entity is a wildcard")
	case u.Version == 0xFF:
		return errors.New("its version is a wildcard")
	case u.Resource == 0xFFFF:
		return errors.New("its resource is a wildcard")
	}
	return nil
}

// isMethod reports whether u is a method: a resource between the response
// address and the events.
func (u URI) isMethod() bool {
	return u.Resource > ResourceResponse && u.Resource < resourceMinEvent
}

// Message is one uProtocol message.
type Message struct {
	// ID is the message's id, a UUID of version 7.
	ID uuid.UUID
	// Type is the message's type.
	Type Type
	// Source and Sink are where the message comes from and goes to.
	Source URI
	Sink   URI
	// Priority is the message's priority, "" for none. A request and a
	// response have one of at least CS4.
	Priority Priority
	// TTL is how long the message lives from the time of its id, in whole
	// milliseconds; 0 for a message that does not expire. A request has one.
	TTL time.Duration
	// RequestID is the id of the request a response answers, and the zero
	// UUID in any other message.
	RequestID uuid.UUID
	// Status is the status code of a failed response, a uProtocol code such
	// as 5 for NOT_FOUND, and 0 otherwise.
	Status int
	// Format is the payload's format, FormatJSON for JSON and 0 for none
	// named.
	Format int
	// Payload is the message's payload, nil for none.
	Payload []byte
}

// NewID returns a new message id: a UUID of version 7, which holds the time
// it was made at, from which the receiver reads the message's age.
func NewID() uuid.UUID {
	// NewV7 fails only when the system gives no random bytes, and nothing
	// can be sent safely then.
	return uuid.Must(uuid.NewV7())
}

// NewNotification returns a notification from source to sink with a JSON
// payload, under a new id.
func NewNotification(source, sink URI, payload []byte) Message {
	return Message{ID: NewID(), Type: Notification, Source: source, Sink: sink, Format: FormatJSON, Payload: payload}
}

// NewRequest returns a request from source, where its response goes, to the
// method sink, that lives ttl, with a JSON payload (nil for none), under a
// new id.
func NewRequest(source, sink URI, ttl time.Duration, payload []byte) Message {
	m := Message{ID: NewID(), Type: Request, Source: source, Sink: sink, Priority: PriorityCS4, TTL: ttl, Payload: payload}
	if payload != nil {
		m.Format = FormatJSON
	}
	return m
}

// Respond returns the response to the request m with a JSON payload (nil for
// none), under a new id: from the method back to where the request came
// from, with the request's priority and time-to-live.
func (m Message) Respond(payload []byte) Message {
	r := Message{
		ID: NewID(), Type: Response, Source: m.Sink, Sink: m.Source,
		Priority: m.Priority, TTL: m.TTL, RequestID: m.ID, Payload: payload,
	}
	if payload != nil {
		r.Format = FormatJSON
	}
	return r
}

// Fail returns the response to the request m that says it failed with the
// status code status, such as 5 for NOT_FOUND.
func (m Message) Fail(status int) Message {
	return m.Refuse(status, nil)
}

// Refuse returns the response to the request m that says it failed with the
// status code status and why: a JSON payload, nil for none. The device's
// transport hands its agent the payload of a failed response beside the
// status.
func (m Message) Refuse(status int, payload []byte) Message {
	r := m.Respond(payload)
	r.Status = status
	return r
}

// isV7 reports whether id is what uProtocol takes as an id: a UUID of
// version 7 in the variant of RFC 4122.
func isV7(id uuid.UUID) bool {
	return id.Version() == 7 && id.Variant() == uuid.RFC4122
}

// atLeastCS4 reports whether p is a priority a request or a response may
// have.
func atLeastCS4(p Priority) bool {
	return p == "CS4" || p == "CS5" || p == "CS6"
}

// validPriority reports whether p is a priority code.
func validPriority(p Priority) bool {
	return len(p) == 3 && p[:2] == "CS" && p[2] >= '0' && p[2] <= '6'
}

// check says why m is no message the device's library would send or take,
// or nil. It is the rules of that library for each type of message.
func (m Message) check() *Error {
	if !isV7(m.ID) {
		return refuse(ReasonInvalidID, "the id %s is no UUID of version 7", m.ID)
	}
	if m.Source.wildcard() != nil {
		return refuse(ReasonInvalidSource, "the source %s is no address: %v", m.Source, m.Source.wildcard())
	}
	if m.Sink.wildcard() != nil {
		return refuse(ReasonInvalidSink, "the sink %s is no address: %v", m.Sink, m.Sink.wildcard())
	}
	if m.Priority != "" && !validPriority(m.Priority) {
		return refuse(ReasonInvalidAttributes, "the priority %q is no priority code", m.Priority)
	}
	if m.TTL < 0 || m.TTL%time.Millisecond != 0 || m.TTL/time.Millisecond > math.MaxUint32 {
		return refuse(ReasonInvalidAttributes, "the time-to-live %s is not whole milliseconds of 32 bits", m.TTL)
	}
	if m.Status < 0 || m.Status > maxStatus {
		return refuse(ReasonInvalidAttributes, "the status %d is no status code", m.Status)
	}
	if m.Format < 0 || m.Format > maxFormat {
		return refuse(ReasonInvalidAttributes, "the payload format %d is no format", m.Format)
	}
	rpc := func() *Error {
		if !atLeastCS4(m.Priority) {
			return refuse(ReasonInvalidAttributes, "a %s has a priority of at least CS4, not %q", m.Type, m.Priority)
		}
		return nil
	}
	switch m.Type {
	case Notification:
		if m.Source.Resource == ResourceResponse {
			return refuse(ReasonInvalidSource, "a notification does not come from the response address %s", m.Source)
		}
		if m.Sink.Resource != ResourceResponse {
			return refuse(ReasonInvalidSink, "a notification goes to resource 0, not to %s", m.Sink)
		}
	case Request:
		if m.Source.Resource != ResourceResponse {
			return refuse(ReasonInvalidSource, "a request comes from resource 0, where its response goes, not from %s", m.Source)
		}
		if !m.Sink.isMethod() {
			return refuse(ReasonInvalidSink, "a request goes to a method, which %s is not", m.Sink)
		}
		if m.TTL <= 0 {
			return refuse(ReasonInvalidAttributes, "a request has a time-to-live")
		}
		return rpc()
	case Response:
		if !m.Source.isMethod() {
			return refuse(ReasonInvalidSource, "a response comes from a method, which %s is not", m.Source)
		}
		if m.Sink.Resource != ResourceResponse {
			return refuse(ReasonInvalidSink, "a response goes to resource 0, not to %s", m.Sink)
		}
		if !isV7(m.RequestID) {
			return refuse(ReasonInvalidAttributes, "a response carries the id of its request, and %s is no UUID of version 7", m.RequestID)
		}
		return rpc()
	default:
		return refuse(ReasonInvalidType, "%q is not a notification, a request or a response", m.Type)
	}
	return nil
}

// The user properties of a publication, as the device's transport names
// them.
const (
	keyVersion  = "uP"
	keyID       = "1"
	keyType     = "2"
	keySource   = "3"
	keySink     = "4"
	keyPriority = "5"
	keyTTL      = "6"
	keyStatus   = "8"
)

// protocolVersion is the uProtocol version of every message.
const protocolVersion = "1"

// Publication is the MQTT publication of m, with QoS 1, as the device's
// transport writes one and in its order of properties. A message the
// device's library would not take is an *Error and no publication.
func (m Message) Publication() (*paho.Publish, error) {
	if err := m.check(); err != nil {
		return nil, err
	}
	props := &paho.PublishProperties{}
	props.User.Add(keyVersion, protocolVersion)
	if ms := uint32(m.TTL / time.Millisecond); ms > 0 {
		// Rounded up without overflowing: a second that has begun counts.
		expiry := ms/1000 + min(ms%1000, 1)
		props.MessageExpiry = &expiry
		if ms%1000 > 0 {
			// The expiry interval is whole seconds, so the receiver could
			// not tell the time-to-live from it.
			props.User.Add(keyTTL, strconv.FormatUint(uint64(ms), 10))
		}
	}
	props.User.Add(keyID, m.ID.String())
	props.User.Add(keyType, string(m.Type))
	props.User.Add(keySource, m.Source.String())
	props.User.Add(keySink, m.Sink.String())
	if m.Priority != "" {
		props.User.Add(keyPriority, string(m.Priority))
	}
	if m.Status != 0 {
		props.User.Add(keyStatus, strconv.Itoa(m.Status))
	}
	if m.Type == Response {
		props.CorrelationData = append([]byte(nil), m.RequestID[:]...)
	}
	if m.Format != 0 {
		props.ContentType = strconv.Itoa(m.Format)
	}
	return &paho.Publish{
		QoS:        1,
		Topic:      m.Source.Authority + "/" + m.Sink.Authority,
		Properties: props,
		Payload:    m.Payload,
	}, nil
}

// property returns the user property key of props and whether it is there.
func property(props *paho.PublishProperties, key string) (string, bool) {
	for _, p := range props.User {
		if p.Key == key {
			return p.Value, true
		}
	}
	return "", false
}

// Parse reads the message of the publication p. A publication that is none,
// by what the device's transport takes as one, is an *Error with the reason:
// one without the uProtocol version 1, with an id, a type, a source or a sink
// that is missing, malformed or not one its type may have, with a source or
// a sink of another authority than its topic names, or with another
// attribute that cannot be read.
func Parse(p *paho.Publish) (Message, error) {
	props := p.Properties
	if props == nil {
		return Message{}, refuse(ReasonNotUProtocol, "the publication has no properties")
	}
	if v, _ := property(props, keyVersion); v != protocolVersion {
		return Message{}, refuse(ReasonNotUProtocol, "the publication is of uProtocol version %q, not %s", v, protocolVersion)
	}

	var m Message
	id, ok := property(props, keyID)
	if !ok {
		return Message{}, refuse(ReasonInvalidID, "the message has no id")
	}
	// uuid.Parse takes other spellings than the 36 characters of the
	// hyphenated one, which the device's library does not.
	parsed, err := uuid.Parse(id)
	if err != nil || len(id) != 36 {
		return Message{}, refuse(ReasonInvalidID, "the id %q is no hyphenated UUID", id)
	}
	m.ID = parsed

	typ, ok := property(props, keyType)
	if !ok {
		return Message{}, refuse(ReasonInvalidType, "the message has no type")
	}
	switch m.Type = Type(typ); m.Type {
	case Notification, Request, Response:
	default:
		return Message{}, refuse(ReasonInvalidType, "%q is not a notification, a request or a response", typ)
	}

	source, ok := property(props, keySource)
	if !ok {
		return Message{}, refuse(ReasonInvalidSource, "the message has no source")
	}
	if m.Source, err = ParseURI(source); err != nil {
		return Message{}, &Error{Reason: ReasonInvalidSource, Err: err}
	}
	sink, ok := property(props, keySink)
	if !ok {
		return Message{}, refuse(ReasonInvalidSink, "the message has no sink")
	}
	if m.Sink, err = ParseURI(sink); err != nil {
		return Message{}, &Error{Reason: ReasonInvalidSink, Err: err}
	}

	if priority, ok := property(props, keyPriority); ok {
		m.Priority = Priority(priority)
		if !validPriority(m.Priority) {
			return Message{}, refuse(ReasonInvalidAttributes, "the priority %q is no priority code", priority)
		}
	}
	if ttl, ok := property(props, keyTTL); ok {
		ms, err := strconv.ParseUint(ttl, 10, 32)
		if err != nil {
			return Message{}, refuse(ReasonInvalidAttributes, "the time-to-live %q is no number of milliseconds", ttl)
		}
		m.TTL = time.Duration(ms) * time.Millisecond
	} else if props.MessageExpiry != nil {
		ms := min(uint64(*props.MessageExpiry)*1000, math.MaxUint32)
		m.TTL = time.Duration(ms) * time.Millisecond
	}
	if status, ok := property(props, keyStatus); ok {
		code, err := strconv.Atoi(status)
		if err != nil {
			return Message{}, refuse(ReasonInvalidAttributes, "the status %q is no status code", status)
		}
		m.Status = code
	}
	if data := props.CorrelationData; len(data) > 0 {
		if m.RequestID, err = uuid.FromBytes(data); err != nil || !isV7(m.RequestID) {
			return Message{}, refuse(ReasonInvalidAttributes, "the correlation data %x is no UUID of version 7", data)
		}
	}
	if props.ContentType != "" {
		if m.Format, err = strconv.Atoi(props.ContentType); err != nil {
			return Message{}, refuse(ReasonInvalidAttributes, "the content type %q is no payload format", props.ContentType)
		}
	}
	if len(p.Payload) > 0 {
		m.Payload = p.Payload
	}

	if refused := m.check(); refused != nil {
		return Message{}, refused
	}
	from, to, _ := strings.Cut(p.Topic, "/")
	if m.Source.Authority != from {
		return Message{}, refuse(ReasonSourceMismatch, "the source %s is not of %q, which the topic %s names", m.Source, from, p.Topic)
	}
	if m.Sink.Authority != to {
		return Message{}, refuse(ReasonSinkMismatch, "the sink %s is not of %q, which the topic %s names", m.Sink, to, p.Topic)
	}
	return m, nil
}
