package fleetd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/eclipse/paho.golang/paho"

	"github.com/txsvc/fleetctl/internal/fleets"
	"github.com/txsvc/fleetctl/internal/uplink"
)

// uplinkFilter is the topic filter of every message a device sends the fleet
// service: <did>/fleet.
const uplinkFilter = "+/" + uplink.FleetAuthority

// eventMessageDropped is the "event" of the line the fleet service logs for
// a publication it does nothing with.
const eventMessageDropped = "message-dropped"

// eventHeldChangesNotKept is the "event" of the line the fleet service logs
// for a report that was kept while the changes it holds back were not.
const eventHeldChangesNotKept = "held-changes-not-kept"

// auditForced is the action of the audit entry of a change a device reports
// as forced.
const auditForced = "approval.forced"

// maxInventory is the size of the largest inventory the fleet service keeps,
// in bytes: 256 KiB.
const maxInventory = 256 << 10

// uplinkHandleTimeout bounds working one message in.
const uplinkHandleTimeout = 10 * time.Second

// The reasons the fleet service drops a message for, beyond those of
// internal/uplink for a publication that is no message.
const (
	// reasonUnknownSink: the message is for something else than the fleet
	// service's own entity.
	reasonUnknownSink = "unknown-sink"
	// reasonUnexpectedType: nothing takes a message of this type at the
	// resource it is for, or the message is a response nothing waits for.
	reasonUnexpectedType = "unexpected-type"
	// reasonUnknownSource: the notification is from a resource the fleet
	// service takes none from.
	reasonUnknownSource = "unknown-source"
	// The reasons an inventory is not kept: it is larger than maxInventory,
	// it is no JSON object, its did is not the DID it was sent under, or no
	// device has that DID.
	reasonTooLarge      = "too-large"
	reasonNotAnObject   = "not-an-object"
	reasonDIDMismatch   = "did-mismatch"
	reasonUnknownDevice = "unknown-device"
	// reasonNotStored: the database did not take the inventory.
	reasonNotStored = "not-stored"
	// reasonNoFeature: the request for a feature names none.
	reasonNoFeature = "no-feature"
)

// uplinkRoute names what a message is for: a resource of the fleet service
// and the type of message it takes there.
type uplinkRoute struct {
	resource uint16
	kind     uplink.Type
}

// uplinkHandler works in a message of its route. A message it does nothing
// with is dropped for the reason it returns, with err saying what is wrong
// with it; "" for a message that was worked in.
type uplinkHandler func(ctx context.Context, m uplink.Message) (reason string, err error)

// uplinkRoutes are the messages the fleet service takes, each with what
// works it in. A message for any other resource, or of another type, is
// dropped.
func (c *brokerClient) uplinkRoutes() map[uplinkRoute]uplinkHandler {
	return map[uplinkRoute]uplinkHandler{
		{uplink.ResourceResponse, uplink.Notification}: c.keepInventory,
		{uplink.MethodDesiredState, uplink.Request}:    c.answerDesired,
		{uplink.MethodFeature, uplink.Request}:         c.answerFeature,
		{uplink.MethodRenewal, uplink.Request}:         c.answerRenewal,
		{uplink.ResourceResponse, uplink.Response}:     c.nudgeAnswered,
	}
}

// receive works in a publication of uplinkFilter: it reads the uProtocol
// message, checks that it is for the fleet service, and hands it to what
// takes its type at its resource: an inventory is kept, a request for the
// desired state, for a feature or for a new certificate is answered, and the
// response to a nudge is told to whoever waits for it. A publication that is no such message is dropped: nothing is
// stored, nothing is answered, and one line says why.
// stopped is done once the fleet service stops. It runs where the
// connection reads, one publication after the other, so
// the messages of a device are worked in in their order.
func (c *brokerClient) receive(stopped context.Context, p *paho.Publish) {
	if _, to, _ := strings.Cut(p.Topic, "/"); to != uplink.FleetAuthority {
		return
	}
	ctx, cancel := context.WithTimeout(stopped, uplinkHandleTimeout)
	defer cancel()

	m, err := uplink.Parse(p)
	if err != nil {
		reason := uplink.ReasonInvalidAttributes
		var refused *uplink.Error
		if errors.As(err, &refused) {
			reason, err = refused.Reason, refused.Err
		}
		c.drop(p.Topic, reason, err)
		return
	}
	if m.Sink != uplink.Fleet(m.Sink.Resource) {
		c.drop(p.Topic, reasonUnknownSink, fmt.Errorf("the sink %s is not the fleet service's", m.Sink))
		return
	}
	handle, ok := c.routes[uplinkRoute{m.Sink.Resource, m.Type}]
	if !ok {
		c.drop(p.Topic, reasonUnexpectedType, fmt.Errorf("%s takes no %s", m.Sink, m.Type))
		return
	}
	// A message that was not worked in because the fleet service is stopping
	// has nothing wrong with it: the device sends its next one to the fleet
	// service that is started then.
	if reason, err := handle(ctx, m); reason != "" && stopped.Err() == nil {
		c.drop(p.Topic, reason, err)
	}
}

// drop logs the one line of a publication on topic that was dropped for
// reason.
func (c *brokerClient) drop(topic, reason string, err error) {
	entry := c.log(eventMessageDropped).WithField("topic", topic).WithField("reason", reason)
	if err != nil {
		entry = entry.WithField("error", err.Error())
	}
	entry.Warn("dropped a message")
}

// keepInventory keeps the payload of the notification m, a device's
// inventory, as the last report of the device it came from, as it is, with
// the time it arrived. The device is the authority of the message's source,
// which is the DID the broker let it publish under. An inventory that is
// larger than maxInventory, is no JSON object, names another DID than its
// device's as its did, or is of no device the fleet service holds is not
// kept.
//
// The changes a kept inventory lists as held back are then worked in
// (approvals.Store.Observe): those are the changes an operator decides. A
// failure of that is logged and leaves the report kept; the device's next
// report is worked in again. A change the inventory shows as forced, in an
// app's update or in the OS update, that was not recorded for the device
// yet is recorded in the audit log, once, as approval.forced on
// approvals/<did>/<change>: by the device, not by an operator.
//
// While an overlap runs, a device whose inventory was kept and whose
// recorded certificate is under the old CA is told to renew
// (overlapPass.reported). That is no change and no audit entry either.
func (c *brokerClient) keepInventory(ctx context.Context, m uplink.Message) (string, error) {
	did := m.Source.Authority
	if m.Source != uplink.Device(did, uplink.ResourceInventory) {
		return reasonUnknownSource, fmt.Errorf("%s is not the inventory of a device", m.Source)
	}
	if len(m.Payload) > maxInventory {
		return reasonTooLarge, fmt.Errorf("the inventory is %d bytes, more than %d", len(m.Payload), maxInventory)
	}
	// encoding/json reads bytes that are no UTF-8 as if they were, and the
	// inventory is shown as it was sent.
	var inventory map[string]json.RawMessage
	if err := json.Unmarshal(m.Payload, &inventory); err != nil || inventory == nil || !utf8.Valid(m.Payload) {
		return reasonNotAnObject, errors.New("the inventory is no JSON object")
	}
	var reported string
	if err := json.Unmarshal(inventory["did"], &reported); err != nil || reported != did {
		return reasonDIDMismatch, fmt.Errorf("the inventory's did is not %s, the DID it was sent under", did)
	}
	_, err := c.fleets.KeepReport(ctx, did, m.Payload)
	switch {
	case errors.Is(err, fleets.ErrUnknownDevice):
		return reasonUnknownDevice, fmt.Errorf("no device has the DID %s", did)
	case err != nil:
		return reasonNotStored, err
	}
	forced, err := c.approvals.Observe(ctx, did, m.Payload)
	for _, id := range forced {
		c.audit.recordReported(ctx, did, auditForced, auditForceResource+"/"+did+"/"+id)
	}
	if err != nil && ctx.Err() == nil {
		c.log(eventHeldChangesNotKept).WithField("did", did).WithField("error", err.Error()).
			Warn("the changes a report holds back were not kept")
	}
	// An inventory is how the fleet service learns that a device is there:
	// one that is still under the old CA of an overlap is told to renew.
	if c.overlap != nil {
		c.overlap.reported(ctx, did)
	}
	return "", nil
}
