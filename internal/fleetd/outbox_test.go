package fleetd

import (
	"testing"

	"github.com/rhadp/fleetctl/internal/uplink"
)

func TestTheOutboxGivesAResponseBeforeTheNudgesThatWaitAndEachKindInItsOrder(t *testing.T) {
	const did = "0123456789abcdef0123456789abcdef"
	nudge := func(resource uint16) outgoing {
		return outgoing{message: uplink.Message{Type: uplink.Request, Source: uplink.Fleet(0), Sink: uplink.Device(did, resource)}}
	}
	response := func(resource uint16) outgoing {
		return outgoing{message: uplink.Message{Type: uplink.Response, Source: uplink.Fleet(1), Sink: uplink.Device(did, resource)}}
	}
	o := newOutbox()
	o.put(nudge(1), nudge(2))
	o.put(response(3))
	o.put(nudge(4), response(5))

	var got []uint16
	for {
		out, ok := o.next()
		if !ok {
			break
		}
		got = append(got, out.message.Sink.Resource)
		if len(got) == 3 {
			// What is put in while others are sent keeps the same order.
			o.put(nudge(6), response(7))
		}
	}
	want := []uint16{3, 5, 1, 7, 2, 4, 6}
	if len(got) != len(want) {
		t.Fatalf("the outbox gave %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("the outbox gave %v, want %v: a device waits 5 s for a response, and a nudge lives minutes", got, want)
		}
	}
	if _, ok := o.next(); ok {
		t.Error("the outbox gave a message after its last")
	}
}
