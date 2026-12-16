package broker

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	mqtt "github.com/mochi-mqtt/server/v2"
	"github.com/mochi-mqtt/server/v2/packets"

	"github.com/rhadp/fleetctl/internal/pki"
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

// unverified is what hook.trusted holds in place of the names of CA
// certificates when the connections were not verified under those of the last
// list: no names are equal to it.
const unverified = "unverified"

// hook decides who is admitted and what a client may publish and subscribe
// to, and keeps the list of enrolled DIDs.
type hook struct {
	mqtt.HookBase
	server *mqtt.Server
	log    *logger
	// maxClients is how many clients may be connected at once.
	maxClients int64
	// caFile holds CA certificates a client's certificate may be under, read
	// anew for each client that connects; cas are the others.
	caFile string

	mu sync.Mutex
	// listed says that the fleet service has published a list since the
	// broker was started.
	listed  bool
	devices map[string]struct{}
	// cas are the CA certificates of the fleet service's last list: a
	// client's certificate may be under one of them as well as under one of
	// the CA file. None before the first list and after one without CAs.
	cas []*x509.Certificate
	// trusted names the CA certificates of the file and of the list as they
	// were when the last list arrived, and is unverified when the file could
	// not be read then; distrusted holds, for each connection the broker is
	// closing because its certificate is under none of them any more, why.
	trusted    string
	distrusted map[*mqtt.Client]string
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
	if !ofTheFleet(commonName) {
		e.DID = commonName
	}
	return e
}

// refusal is why a client with commonName is not admitted, "" when it is.
func (h *hook) refusal(commonName string) string {
	if ofTheFleet(commonName) {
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
// does: under no CA of the CA file as it is now and under none of the fleet
// service's last list, or not valid at this time. The error is the CA
// file's, when it cannot be read.
func (h *hook) distrust(cl *mqtt.Client) (string, error) {
	roots, _, err := h.roots()
	if err != nil {
		return "", err
	}
	return distrustUnder(cl, roots), nil
}

// distrustUnder is why the certificate cl showed does not admit it under
// roots at this time, "" when it does.
func distrustUnder(cl *mqtt.Client, roots *x509.CertPool) string {
	conn, ok := cl.Net.Conn.(*tls.Conn)
	if !ok {
		return reasonNoCertificate
	}
	_, reason := verifyClient(conn.ConnectionState(), roots, time.Now())
	return reason
}

// roots returns the CA certificates a client's certificate may be under: those
// of the CA file as it is now and those of the fleet service's last list.
// names tells one such set from another. The error is the CA file's, when it
// cannot be read.
func (h *hook) roots() (roots *x509.CertPool, names string, err error) {
	file, err := pki.ReadCertificates(h.caFile)
	if err != nil {
		return nil, "", fmt.Errorf("reading the CA certificates: %w", err)
	}
	h.mu.Lock()
	all := append(file, h.cas...)
	h.mu.Unlock()
	roots = x509.NewCertPool()
	prints := make([]string, 0, len(all))
	for _, ca := range all {
		roots.AddCert(ca)
		prints = append(prints, pki.Fingerprint(ca))
	}
	slices.Sort(prints)
	return roots, strings.Join(slices.Compact(prints), " "), nil
}

// OnConnect admits a client or refuses it: by its certificate first, then by
// the list of enrolled devices. The library answers a refusal of
// OnConnectAuthenticate with "bad user name or password", so the CONNACK
// that says Not authorized is sent here, and the error ends the connection.
// While the CA file cannot be read no certificate can be verified: that is
// logged as ca-unreadable, and the connection is ended without a CONNACK.
func (h *hook) OnConnect(cl *mqtt.Client, _ packets.Packet) error {
	name, ok := commonName(cl)
	reason := reasonNoCertificate
	if ok {
		var err error
		if reason, err = h.distrust(cl); err != nil {
			// No CONNACK: whatever its reason, a client reads one that does
			// not admit it as a refusal of its certificate, and nothing was
			// found against the certificate. The error ends the connection,
			// which a client sees as one that failed.
			h.log.write(entry{Level: levelError, Event: "ca-unreadable", Remote: cl.Net.Remote, Error: err.Error()})
			return err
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
	if !ofTheFleet(name) && atomic.LoadInt64(&h.server.Info.ClientsConnected) >= h.maxClients {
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
	// The registry front publishes nothing, a will included.
	if will := &cl.Properties.Will; name != FleetService && atomic.LoadUint32(&will.Flag) == 1 && (name == FleetRegistry || will.TopicName != name+"/fleet") {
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
// arrival could not find it yet, and likewise a device whose certificate's
// CA left the list in that time.
func (h *hook) OnSessionEstablished(cl *mqtt.Client, _ packets.Packet) {
	name, ok := commonName(cl)
	if !ok || h.refusal(name) != "" {
		_ = h.server.DisconnectClient(cl, packets.ErrNotAuthorized)
		return
	}
	if ofTheFleet(name) {
		return
	}
	if reason, err := h.distrust(cl); err == nil && reason != "" {
		h.cut(cl, reason)
	}
}

// cut closes the connection of cl, whose certificate admits it no more, for
// reason; OnDisconnect logs it with that reason. The session stays: the
// device is enrolled still.
func (h *hook) cut(cl *mqtt.Client, reason string) {
	if cl.Closed() {
		return
	}
	h.mu.Lock()
	if h.distrusted == nil {
		h.distrusted = map[*mqtt.Client]string{}
	}
	h.distrusted[cl] = reason
	h.mu.Unlock()
	_ = h.server.DisconnectClient(cl, packets.ErrNotAuthorized)
}

// OnDisconnect logs the end of a connection, with the reason when the broker
// closed it: not-enrolled for a device that left the list, untrusted or
// expired for one whose certificate admits it no more. It forgets the session
// of a device that is not enrolled any more.
func (h *hook) OnDisconnect(cl *mqtt.Client, err error, _ bool) {
	name, ok := commonName(cl)
	e := who(entry{Level: levelInfo, Event: "disconnected", Remote: cl.Net.Remote}, name)
	h.mu.Lock()
	distrusted := h.distrusted[cl]
	delete(h.distrusted, cl)
	h.mu.Unlock()
	switch {
	case distrusted != "":
		// Closed for its certificate, not for its place in the list.
		e.Level, e.Reason = levelWarn, distrusted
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
	if name == FleetRegistry {
		// It reads the list and the devices' images and writes nothing.
		if !write && (topic == ListTopic || topic == ImagesTopicPrefix+"#" || isShard(strings.TrimPrefix(topic, ImagesTopicPrefix)) && strings.HasPrefix(topic, ImagesTopicPrefix)) {
			return true
		}
	} else if topic == own {
		return true
	}
	h.log.write(who(entry{Level: levelWarn, Event: "refused", Action: action, Topic: topic, Reason: reasonNotYourTopic}, name))
	return false
}

// OnPublish takes the list of enrolled DIDs, with the CA certificates the
// fleet service trusts, from the fleet service's publications on ListTopic. A list that cannot be read is refused and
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
	devices, cas, err := parseList(pk.Payload)
	if err != nil {
		h.log.write(entry{Level: levelError, Event: "refused", CommonName: FleetService, Action: "publish", Topic: ListTopic, Reason: reasonInvalidList, Error: err.Error()})
		return pk, refused(pk, packets.ErrPayloadFormatInvalid)
	}
	h.setList(devices, cas)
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

// ofTheFleet says whether commonName is the fleet service's or the registry
// front's: a client that is admitted whether or not the list names it, beyond
// the limit on clients, and whose connection no list closes.
func ofTheFleet(commonName string) bool {
	return commonName == FleetService || commonName == FleetRegistry
}

// ImagesShard is the shard of the device did: the part of ImagesTopicPrefix's
// topics its images are published under.
func ImagesShard(did string) string {
	if len(did) < 3 {
		return did
	}
	return did[:3]
}

// isShard says whether s is three lowercase hexadecimal characters.
func isShard(s string) bool {
	if len(s) != 3 {
		return false
	}
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// ParseList reads a payload of ListTopic as the broker does: the enrolled
// DIDs and the CA certificates the fleet service trusts.
func ParseList(payload []byte) (devices map[string]struct{}, cas []*x509.Certificate, err error) {
	return parseList(payload)
}

// parseList reads {"devices": ["<did>", ...], "cas": "<PEM>"}: the enrolled
// DIDs, and the CA certificates the fleet service trusts as one PEM text of
// certificates and nothing else. A list without cas, or with an empty one,
// names no CA: the broker then trusts those of its file alone. A cas that is
// no such text is an error, as a device that cannot be a DID is: the list is
// refused whole.
func parseList(payload []byte) (map[string]struct{}, []*x509.Certificate, error) {
	var list struct {
		Devices *[]string `json:"devices"`
		CAs     *string   `json:"cas"`
	}
	if err := json.Unmarshal(payload, &list); err != nil {
		return nil, nil, err
	}
	if list.Devices == nil {
		return nil, nil, errors.New(`no array "devices"`)
	}
	devices := make(map[string]struct{}, len(*list.Devices))
	for _, did := range *list.Devices {
		// A DID is a level of its device's topics.
		if did == "" || ofTheFleet(did) || strings.ContainsAny(did, "/+#") {
			return nil, nil, errors.New("a device is listed under a name that cannot be a DID")
		}
		devices[did] = struct{}{}
	}
	var cas []*x509.Certificate
	if list.CAs != nil {
		var err error
		if cas, err = parseCAs([]byte(*list.CAs)); err != nil {
			return nil, nil, fmt.Errorf(`"cas" is not PEM certificates alone: %w`, err)
		}
	}
	return devices, cas, nil
}

// parseCAs reads the certificates of the PEM text, which holds nothing else:
// what the broker trusts is not guessed from a text that is partly
// something else. An empty text holds none.
func parseCAs(text []byte) ([]*x509.Certificate, error) {
	// pki.ParseCertificates passes over a block that is no certificate and
	// over what follows the last block: both are refused here first.
	for rest := text; ; {
		block, after := pem.Decode(rest)
		if block == nil {
			if len(bytes.TrimSpace(rest)) != 0 {
				return nil, errors.New("text that is no PEM block")
			}
			break
		}
		if block.Type != "CERTIFICATE" {
			return nil, fmt.Errorf("a PEM block %q", block.Type)
		}
		rest = after
	}
	cas, err := pki.ParseCertificates(text)
	if errors.Is(err, pki.ErrNoCertificate) {
		return nil, nil
	}
	return cas, err
}

// setList makes devices the enrolled DIDs and cas the CA certificates a
// client's certificate may be under beside those of the CA file, for every
// connection from now on, disconnects every connected device that is not
// among the DIDs, and forgets what a device that left the list had at the
// broker: its sessions and the message retained on its topic.
//
// When the CA certificates of the file and of the list together are others
// than they were when the list before arrived, as they also are at the first
// list and after a list that arrived while the file could not be read, it
// also closes the connection of every device whose certificate is under none
// of them any more, with the reason untrusted: the end of an overlap, when
// the fleet service names the old CA no longer. A connection of the fleet
// service is never closed for its CA. The fleet service's own certificate is
// under the old CA until cert-manager has issued it anew, and cut off before
// that it could not come back to tell the broker its list; it is refused
// like anyone at its next connection.
func (h *hook) setList(devices map[string]struct{}, cas []*x509.Certificate) {
	h.mu.Lock()
	before := h.devices
	h.listed, h.devices, h.cas = true, devices, cas
	h.mu.Unlock()
	// A CA file that cannot be read leaves every connection as it is, which
	// is logged.
	var roots *x509.CertPool
	pool, names, err := h.roots()
	h.mu.Lock()
	switch {
	case err != nil:
		// Nobody was verified for this list: the next one verifies, whatever
		// its CAs are.
		h.trusted = unverified
	case h.trusted != names:
		h.trusted, roots = names, pool
	}
	h.mu.Unlock()
	if err != nil {
		h.log.write(entry{Level: levelError, Event: "ca-unreadable", Error: err.Error()})
	}
	count := len(devices)
	e := entry{Level: levelInfo, Event: "device-list", Devices: &count}
	if trusted := len(cas); trusted > 0 {
		e.CAs = &trusted
	}
	h.log.write(e)

	for _, cl := range h.server.Clients.GetAll() {
		name, ok := commonName(cl)
		if !ok || ofTheFleet(name) {
			continue
		}
		if _, listed := devices[name]; listed {
			if roots != nil && !cl.Closed() {
				if reason := distrustUnder(cl, roots); reason != "" {
					// OnDisconnect logs it with this reason.
					h.cut(cl, reason)
				}
			}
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
