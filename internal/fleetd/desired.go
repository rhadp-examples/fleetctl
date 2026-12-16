package fleetd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/eclipse/paho.golang/autopaho"
	"github.com/google/uuid"

	"github.com/rhadp/fleetctl/internal/fleets"
	"github.com/rhadp/fleetctl/internal/uplink"
)

// How a device comes to know its desired state: it asks the fleet service's
// method uplink.MethodDesiredState and is answered the desired state of its
// own DID, and the fleet service nudges it, with a request to the device's
// method uplink.MethodReconcile, whenever that desired state got another
// change number. The device's response to a nudge is its acknowledgement.
// Everything the fleet service sends goes through the outbox, so that
// neither a change of the store nor the connection's reader waits for the
// broker.

// nudgeTTL is how long a nudge lives that tells a device of a change of its
// desired state.
const nudgeTTL = 300 * time.Second

// eventMessageNotSent is the "event" of the line the fleet service logs for
// a message the broker did not take.
const eventMessageNotSent = "message-not-sent"

// The reasons a request for the desired state is dropped for.
const (
	// reasonNotRead: the database did not give the device's desired state.
	// The device is answered that the request failed.
	reasonNotRead = "not-read"
)

// nudgePruneEvery is how often, at most, the nudges whose time-to-live ended
// without a response are forgotten.
const nudgePruneEvery = time.Second

// sentNudge is a nudge whose response may still come.
type sentNudge struct {
	did string
	// expires is when the nudge's time-to-live ends.
	expires time.Time
	// answered takes the device's response, if anyone waits for it.
	answered chan uplink.Message
}

// nudges are the nudges the fleet service sent and whose responses may still
// come, by the id of their request.
type nudges struct {
	mu     sync.Mutex
	sent   map[uuid.UUID]*sentNudge
	pruned time.Time
}

// add keeps a nudge that is about to be sent, and forgets those that expired.
func (n *nudges) add(id uuid.UUID, nudge *sentNudge, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.sent == nil {
		n.sent = map[uuid.UUID]*sentNudge{}
	}
	if now.Sub(n.pruned) >= nudgePruneEvery {
		n.pruned = now
		for old, sent := range n.sent {
			if !sent.expires.After(now) {
				delete(n.sent, old)
			}
		}
	}
	n.sent[id] = nudge
}

// take returns the nudge id that was sent to the device did, and forgets it;
// nil when there is none, any more or ever.
func (n *nudges) take(id uuid.UUID, did string) *sentNudge {
	n.mu.Lock()
	defer n.mu.Unlock()
	nudge := n.sent[id]
	if nudge == nil || nudge.did != did {
		return nil
	}
	delete(n.sent, id)
	return nudge
}

// forget forgets the nudge id, whose response nobody wants any more.
func (n *nudges) forget(id uuid.UUID) {
	n.mu.Lock()
	defer n.mu.Unlock()
	delete(n.sent, id)
}

// outgoing is a message that waits to be sent, with what is done when the
// broker did not take it; nothing when notSent is nil.
type outgoing struct {
	message uplink.Message
	notSent func()
}

// outbox holds the messages that wait to be sent. A response goes before
// everything else that waits, and each of the two kinds in its order: the
// device that asked waits seconds for its answer, and the nudges of one
// change of a large fleet are many. Putting one in never blocks.
type outbox struct {
	mu        sync.Mutex
	responses []outgoing
	others    []outgoing
	// ready holds one token while messages wait.
	ready chan struct{}
}

func newOutbox() *outbox { return &outbox{ready: make(chan struct{}, 1)} }

// put adds messages to those that wait.
func (o *outbox) put(messages ...outgoing) {
	o.mu.Lock()
	for _, out := range messages {
		if out.message.Type == uplink.Response {
			o.responses = append(o.responses, out)
		} else {
			o.others = append(o.others, out)
		}
	}
	o.mu.Unlock()
	select {
	case o.ready <- struct{}{}:
	default:
	}
}

// next takes the message that is sent next out of those that wait; false
// when none waits.
func (o *outbox) next() (outgoing, bool) {
	o.mu.Lock()
	defer o.mu.Unlock()
	from := &o.responses
	if len(*from) == 0 {
		from = &o.others
	}
	if len(*from) == 0 {
		return outgoing{}, false
	}
	out := (*from)[0]
	// The array that held it is let go once it is empty.
	if *from = (*from)[1:]; len(*from) == 0 {
		*from = nil
	}
	return out, true
}

// sendWaiting sends what is put into the outbox, one message after the
// other, until ctx is done. A message the broker does not take is not sent
// again: a response is of no use later, and a device that missed a nudge
// asks by itself when it connects.
func (c *brokerClient) sendWaiting(ctx context.Context, conn *autopaho.ConnectionManager, done chan<- struct{}) {
	defer close(done)
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.outbox.ready:
		}
		for {
			out, waits := c.outbox.next()
			if !waits {
				break
			}
			err := c.send(ctx, conn, out.message)
			if err == nil {
				continue
			}
			if out.notSent != nil {
				out.notSent()
			}
			// Without a connection there is nobody to send to, which the
			// log says already; a fleet service that stops says nothing.
			if ctx.Err() != nil || errors.Is(err, autopaho.ConnectionDownError) {
				continue
			}
			c.log(eventMessageNotSent).
				WithField("topic", out.message.Source.Authority+"/"+out.message.Sink.Authority).
				WithField("error", err.Error()).
				Warn("a message was not sent")
		}
	}
}

// send publishes m and returns when the broker has taken it.
func (c *brokerClient) send(ctx context.Context, conn *autopaho.ConnectionManager, m uplink.Message) error {
	p, err := m.Publication()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, brokerPublishTimeout)
	defer cancel()
	_, err = conn.Publish(ctx, p)
	return err
}

// answerDesired answers the request m, a device asking for its desired
// state, with the desired state of the device the request came from, as
// fleets.Delivered gives it, the operator's decisions on the changes the
// device holds back as its approvals, and force while an operator's forced
// update is for the change number the desired state has: a desired state
// that came after the command is not forced by it. The device is the authority of the request's
// source, which is the DID the broker let it publish under. A DID no device
// has is answered with the status NOT_FOUND. It stores nothing.
func (c *brokerClient) answerDesired(ctx context.Context, m uplink.Message) (string, error) {
	did := m.Source.Authority
	if m.Source != uplink.Device(did, uplink.ResourceResponse) {
		return reasonUnknownSource, fmt.Errorf("%s is not where a device asks from", m.Source)
	}
	delivered, err := c.fleets.Delivered(ctx, did)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusNotFound)})
		return "", nil
	case err != nil:
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return reasonNotRead, err
	}
	if delivered.Approvals, err = c.approvals.Decisions(ctx, did); err != nil {
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return reasonNotRead, err
	}
	if delivered.Force, err = c.approvals.Forced(ctx, did, delivered.Change); err != nil {
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return reasonNotRead, err
	}
	payload, err := json.Marshal(delivered)
	if err != nil {
		c.outbox.put(outgoing{message: m.Fail(uplink.StatusInternal)})
		return reasonNotRead, fmt.Errorf("encoding the desired state of device %s: %w", did, err)
	}
	c.outbox.put(outgoing{message: m.Respond(payload)})
	return "", nil
}

// desiredChanged nudges each of the devices dids, whose desired state got
// another change number. It is what the store tells once such a change is
// committed, and never blocks. While the fleet service is not connected to
// the broker it sends nothing, and nothing later: a device asks for its
// desired state when it connects.
func (c *brokerClient) desiredChanged(dids []string) {
	// What the devices may pull is told the registry front whether or not
	// they are nudged.
	c.imagesChanged(dids)
	if c.cfg.noNudges {
		return
	}
	for _, did := range dids {
		c.nudge(did, nudgeTTL, false)
	}
}

// approvalDecided nudges the device did, for which an operator's decision on
// a change it holds back was stored, so that it fetches its desired state
// and the decision with it. It never blocks. The nudge is sent whatever
// keeps the nudges of desired-state changes back: the device is not told of
// a change of its desired state but asked to read a decision an operator
// just made. While the fleet service is not connected to the broker it
// sends nothing: the device finds the decision when it connects.
func (c *brokerClient) approvalDecided(did string) {
	c.nudge(did, nudgeTTL, false)
}

// nudge sends the device did a nudge, a request to its method
// uplink.MethodReconcile that lives ttl, and returns at once. It returns the
// id of the request, which the device's response carries, and whether the
// nudge is on its way: it is not while the fleet service is not connected to
// the broker.
//
// With await, answered takes the device's response when it arrives within
// ttl, and is closed without one when the broker did not take the nudge.
// Whoever waits calls nudges.forget with the id when it stops waiting before
// either. Without await answered is nil, and the response is taken and
// dropped.
func (c *brokerClient) nudge(did string, ttl time.Duration, await bool) (id uuid.UUID, answered <-chan uplink.Message, sent bool) {
	if !c.reachesDevices() {
		return uuid.Nil, nil, false
	}
	m := uplink.NewRequest(uplink.Fleet(uplink.ResourceResponse), uplink.Device(did, uplink.MethodReconcile), ttl, nil)
	nudge := &sentNudge{did: did, expires: time.Now().Add(ttl)}
	if await {
		// Room for the one response, so that taking it never waits.
		nudge.answered = make(chan uplink.Message, 1)
	}
	c.nudges.add(m.ID, nudge, time.Now())
	c.outbox.put(outgoing{message: m, notSent: func() {
		if c.nudges.take(m.ID, did) != nil && nudge.answered != nil {
			close(nudge.answered)
		}
	}})
	return m.ID, nudge.answered, true
}

// nudgeAnswered takes the response m of a device to a nudge: it tells
// whoever waits for it, and forgets the nudge. A response to no nudge the
// fleet service sent that device, or to one whose time-to-live has ended and
// that was forgotten since, is dropped.
func (c *brokerClient) nudgeAnswered(_ context.Context, m uplink.Message) (string, error) {
	did := m.Source.Authority
	if m.Source != uplink.Device(did, uplink.MethodReconcile) {
		return reasonUnknownSource, fmt.Errorf("%s is no method the fleet service asks", m.Source)
	}
	nudge := c.nudges.take(m.RequestID, did)
	if nudge == nil {
		return reasonUnexpectedType, fmt.Errorf("nothing waits for the response to the request %s", m.RequestID)
	}
	if nudge.answered != nil {
		nudge.answered <- m
	}
	return "", nil
}
