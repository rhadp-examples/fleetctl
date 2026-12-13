package broker

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/txsvc/fleetctl/internal/pki"
)

// reasonNotYourTopic is why a device's publication, subscription or will is
// refused.
const reasonNotYourTopic = "not-your-topic"

// reasonInvalidList is why a list of the fleet service is refused.
const reasonInvalidList = "invalid-device-list"

// reasonTooManyClients is why a device is refused while as many clients
// are connected as the broker takes.
const reasonTooManyClients = "too-many-clients"

// reasonPacketTooLarge is why a connection was closed whose client sent a
// packet over MaxPacketSize.
const reasonPacketTooLarge = "packet-too-large"

// hook decides who is admitted and what a client may publish and subscribe
// to, and keeps the list of enrolled DIDs.
type hook struct {
	mqtt.HookBase
	server *mqtt.Server
	log    *logger
	// maxClients is how many clients may be connected at once.
	maxClients int64
	// caFile holds the CA certificates a client's certificate must be under,
	// read anew for each client that connects.
	caFile string

	mu sync.Mutex
	// listed says that the fleet service has published a list since the
	// broker was started.
	listed  bool
	devices map[string]struct{}
}

func (h *hook) ID() string { return "fleet" }

func (h *hook) Provides(b byte) bool {
	switch b {
	case mqtt.OnConnect, mqtt.OnConnectAuthenticate, mqtt.OnSessionEstablish, mqtt.OnSessionEstablished,
		mqtt.OnDisconnect, mqtt.OnACLCheck, mqtt.OnPublish, mqtt.OnPacketEncode:
		return true
	}
	return false
}

// commonName is the common name of the certificate cl connected with.
// OnConnect verified the certificate, before anything else of the client was
// taken.
func commonName(cl *mqtt.Client) (string, bool) {
	conn, ok := cl.Net.Conn.(*tls.Conn)
	if !ok {
		return "", false
	}
	certs := conn.ConnectionState().PeerCertificates
	if len(certs) == 0 {
		return "", false
	}
	return certs[0].Subject.CommonName, true
}

// who names a client in a log line: a device by its DID as well.
func who(e entry, commonName string) entry {
	e.CommonName = commonName
	if commonName != FleetService {
		e.DID = commonName
	}
	return e
}

// refusal is why a client with commonName is not admitted, "" when it is.
func (h *hook) refusal(commonName string) string {
	if commonName == FleetService {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.listed {
		return reasonNoDeviceList
	}
	if _, ok := h.devices[commonName]; !ok {
		return reasonNotEnrolled
	}
	return ""
}

// distrust is why the certificate cl showed does not admit it, "" when it
// does: under no CA of the CA file as it is now, or not valid at this time.
// The error is the CA file's, when it cannot be read.
func (h *hook) distrust(cl *mqtt.Client) (string, error) {
	conn, ok := cl.Net.Conn.(*tls.Conn)
	if !ok {
		return reasonNoCertificate, nil
	}
	roots, err := pki.ReadCAs(h.caFile)
	if err != nil {
		return "", err
	}
	_, reason := verifyClient(conn.ConnectionState(), roots, time.Now())
	return reason, nil
}

// OnConnect admits a client or refuses it: by its certificate first, then by
// the list of enrolled devices. The library answers a refusal of
// OnConnectAuthenticate with "bad user name or password", so the CONNACK
// that says Not authorized is sent here, and the error ends the connection.
func (h *hook) OnConnect(cl *mqtt.Client, _ packets.Packet) error {
	name, ok := commonName(cl)
	reason := reasonNoCertificate
	if ok {
		var err error
		if reason, err = h.distrust(cl); err != nil {
			h.log.write(entry{Level: levelError, Event: "ca-unreadable", Remote: cl.Net.Remote, Error: err.Error()})
			_ = h.server.SendConnack(cl, packets.ErrServerUnavailable, false, nil)
			return packets.ErrServerUnavailable
		}
		if reason == "" {
			reason = h.refusal(name)
		}
	}
	if reason != "" {
		h.log.write(entry{Level: levelWarn, Event: "refused", CommonName: name, Reason: reason, Remote: cl.Net.Remote})
		_ = h.server.SendConnack(cl, packets.ErrNotAuthorized, false, nil)
		return packets.ErrNotAuthorized
	}
	// The library's own limit on clients is asked before this hook and
	// holds for every client: the devices could keep the fleet service
	// out, which is who takes a device off the list.
	if name != FleetService && atomic.LoadInt64(&h.server.Info.ClientsConnected) >= h.maxClients {
		h.log.write(entry{Level: levelWarn, Event: "refused", CommonName: name, Reason: reasonTooManyClients, Remote: cl.Net.Remote})
		_ = h.server.SendConnack(cl, packets.ErrServerBusy, false, nil)
		return packets.ErrServerBusy
	}

	// The library knows a client by its client id alone, and a client that
	// connects with the id of another takes its session over. With the
	// common name in front, a client can only take over a session of its
	// own certificate's.
	cl.ID = name + "/" + cl.ID

	// A will is a publication the broker makes for the client, and the
	// library does not ask whether the client may publish it.
	if will := &cl.Properties.Will; name != FleetService && atomic.LoadUint32(&will.Flag) == 1 && will.TopicName != name+"/fleet" {
		atomic.StoreUint32(&will.Flag, 0)
		h.log.write(who(entry{Level: levelWarn, Event: "refused", Action: "will", Topic: will.TopicName, Reason: reasonNotYourTopic}, name))
	}
	return nil
}

// OnConnectAuthenticate lets every client pass that OnConnect admitted.
func (h *hook) OnConnectAuthenticate(*mqtt.Client, packets.Packet) bool { return true }

func (h *hook) OnSessionEstablish(cl *mqtt.Client, _ packets.Packet) {
	name, _ := commonName(cl)
	h.log.write(who(entry{Level: levelInfo, Event: "connected", Remote: cl.Net.Remote}, name))
}

// OnSessionEstablished drops a device that left the list between its
// admission and the moment the server knew it as a client, when the list's
// arrival could not find it yet.
func (h *hook) OnSessionEstablished(cl *mqtt.Client, _ packets.Packet) {
	if name, ok := commonName(cl); !ok || h.refusal(name) != "" {
		_ = h.server.DisconnectClient(cl, packets.ErrNotAuthorized)
	}
}

// OnDisconnect logs the end of a connection, and forgets the session of a
// device that is not admitted any more.
func (h *hook) OnDisconnect(cl *mqtt.Client, err error, _ bool) {
	name, ok := commonName(cl)
	e := who(entry{Level: levelInfo, Event: "disconnected", Remote: cl.Net.Remote}, name)
	switch {
	case errors.Is(cl.StopCause(), packets.ErrNotAuthorized):
		e.Level, e.Reason = levelWarn, reasonNotEnrolled
	case errors.Is(err, packets.ErrPacketTooLarge):
		e.Level, e.Reason = levelWarn, reasonPacketTooLarge
	}
	h.log.write(e)
	if !ok || h.refusal(name) != "" {
		h.forget(cl)
	}
}

// forget removes the session of cl, whose connection has ended: its
// subscriptions and the messages kept for it. It is what the library does
// itself for a client that asked for no session to be kept.
func (h *hook) forget(cl *mqtt.Client) {
	if cl.IsTakenOver() {
		// Another connection has the session now, under the same id.
		return
	}
	cl.ClearInflights()
	h.server.UnsubscribeClient(cl)
	h.server.Clients.Delete(cl.ID)
}

// OnPacketEncode tells a client in the CONNACK the largest packet the
// broker reads, which the library enforces and does not tell.
func (h *hook) OnPacketEncode(_ *mqtt.Client, pk packets.Packet) packets.Packet {
	if pk.FixedHeader.Type == packets.Connack {
		pk.Properties.MaximumPacketSize = MaxPacketSize
	}
	return pk
}

// OnACLCheck says whether cl may publish on topic (write) or subscribe to
// the filter topic, and is asked again with a message's topic before the
// message is delivered to cl.
func (h *hook) OnACLCheck(cl *mqtt.Client, topic string, write bool) bool {
	name, ok := commonName(cl)
	if !ok {
		return false
	}
	if name == FleetService {
		return true
	}
	own, action := "fleet/"+name, "subscribe"
	if write {
		own, action = name+"/fleet", "publish"
	}
	if topic == own {
		return true
	}
	h.log.write(who(entry{Level: levelWarn, Event: "refused", Action: action, Topic: topic, Reason: reasonNotYourTopic}, name))
	return false
}

// OnPublish takes the list of enrolled DIDs from the fleet service's
// publications on ListTopic. A list that cannot be read is refused and
// neither retained nor delivered; the list before it stays.
func (h *hook) OnPublish(cl *mqtt.Client, pk packets.Packet) (packets.Packet, error) {
	if pk.TopicName != ListTopic {
		return pk, nil
	}
	// OnACLCheck let nobody else publish here; the list is too important
	// to rest on that alone.
	if name, _ := commonName(cl); name != FleetService {
		return pk, refused(pk, packets.ErrNotAuthorized)
	}
	devices, err := parseList(pk.Payload)
	if err != nil {
		h.log.write(entry{Level: levelError, Event: "refused", CommonName: FleetService, Action: "publish", Topic: ListTopic, Reason: reasonInvalidList, Error: err.Error()})
		return pk, refused(pk, packets.ErrPayloadFormatInvalid)
	}
	h.setList(devices)
	return pk, nil
}

// refused is what OnPublish returns for a publication that is neither
// retained nor delivered. The library answers one with QoS 1 or 2 with the
// reason, and has no answer to give to one with QoS 0, which it drops only
// for an error of its own.
func refused(pk packets.Packet, reason packets.Code) error {
	if pk.FixedHeader.Qos == 0 {
		return packets.ErrRejectPacket
	}
	return reason
}

// parseList reads {"devices": ["<did>", ...]}.
func parseList(payload []byte) (map[string]struct{}, error) {
	var list struct {
		Devices *[]string `json:"devices"`
	}
	if err := json.Unmarshal(payload, &list); err != nil {
		return nil, err
	}
	if list.Devices == nil {
		return nil, errors.New(`no array "devices"`)
	}
	devices := make(map[string]struct{}, len(*list.Devices))
	for _, did := range *list.Devices {
		// A DID is a level of its device's topics.
		if did == "" || did == FleetService || strings.ContainsAny(did, "/+#") {
			return nil, errors.New("a device is listed under a name that cannot be a DID")
		}
		devices[did] = struct{}{}
	}
	return devices, nil
}

// setList makes devices the enrolled DIDs, disconnects every connected
// device that is not among them, and forgets what a device that left the
// list had at the broker: its sessions and the message retained on its
// topic.
func (h *hook) setList(devices map[string]struct{}) {
	h.mu.Lock()
	before := h.devices
	h.listed, h.devices = true, devices
	h.mu.Unlock()
	count := len(devices)
	h.log.write(entry{Level: levelInfo, Event: "device-list", Devices: &count})

	for _, cl := range h.server.Clients.GetAll() {
		name, ok := commonName(cl)
		if !ok || name == FleetService {
			continue
		}
		if _, listed := devices[name]; listed {
			continue
		}
		if cl.Closed() {
			// The session of a connection that ended before.
			h.forget(cl)
			continue
		}
		// OnDisconnect logs it and forgets the session.
		_ = h.server.DisconnectClient(cl, packets.ErrNotAuthorized)
	}
	for did := range before {
		if _, listed := devices[did]; !listed {
			// A retained message without a payload removes the one before.
			h.server.Topics.RetainMessage(packets.Packet{TopicName: did + "/fleet"})
		}
	}
}
