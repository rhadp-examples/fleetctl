package broker

import (
	"crypto/tls"
	"errors"
	"log/slog"
	"net"
	"sync"
	"time"

	"github.com/mochi-mqtt/server/v2/listeners"
)

// connectTimeout is how long a client has for the TLS handshake and its
// CONNECT. From the CONNECT on, the client's keep-alive is the limit.
const connectTimeout = 10 * time.Second

// acceptRetry is how long the listener waits before it accepts again after
// an error that is not its own closing, such as too many open files.
const acceptRetry = 100 * time.Millisecond

// listener accepts the broker's TLS connections. It does what the library's
// TCP listener does, and differs in how it stops, so that a stop leaves
// nothing behind and always ends:
//
//   - It knows every connection it accepted, also one whose client has not
//     sent its CONNECT, and closes them all when it is closed.
//   - Its Close returns only when the server is done with each of them. The
//     library's listener returns earlier, while the server still counts a
//     connection in that it is about to wait for.
//   - It tells the clients that the server is shutting down with disconnect
//     instead of the function the server hands to Close. That one looks the
//     clients up with Clients.GetByListener of v2.7.9, which takes a read
//     lock it already holds and so never returns when a client disconnects
//     at the same moment.
type listener struct {
	id      string
	address string
	config  *tls.Config
	// disconnect disconnects every client the server knows.
	disconnect func()
	ln         net.Listener

	mu     sync.Mutex
	closed bool
	conns  map[net.Conn]struct{}
	// served counts the connections the server has not finished with.
	served sync.WaitGroup
}

func newListener(id, address string, config *tls.Config, disconnect func()) *listener {
	return &listener{id: id, address: address, config: config, disconnect: disconnect, conns: map[net.Conn]struct{}{}}
}

func (l *listener) ID() string { return l.id }

func (l *listener) Protocol() string { return "tcp" }

// Address is the address the listener was given, and the one it listens on
// once Init has opened it.
func (l *listener) Address() string {
	if l.ln != nil {
		return l.ln.Addr().String()
	}
	return l.address
}

func (l *listener) Init(*slog.Logger) error {
	ln, err := tls.Listen("tcp", l.address, l.config)
	if err != nil {
		return err
	}
	l.ln = ln
	return nil
}

func (l *listener) Serve(establish listeners.EstablishFn) {
	for {
		conn, err := l.ln.Accept()
		if errors.Is(err, net.ErrClosed) {
			return
		}
		if err != nil {
			time.Sleep(acceptRetry)
			continue
		}
		if !l.add(conn) {
			conn.Close()
			return
		}
		go func() {
			defer l.served.Done()
			defer l.remove(conn)
			_ = conn.SetDeadline(time.Now().Add(connectTimeout))
			// The server's hooks log why a connection ended.
			_ = establish(l.id, conn)
		}()
	}
}

// add notes a connection the server is about to be given, unless the
// listener is closed.
func (l *listener) add(conn net.Conn) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return false
	}
	l.conns[conn] = struct{}{}
	l.served.Add(1)
	return true
}

func (l *listener) remove(conn net.Conn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	delete(l.conns, conn)
}

func (l *listener) Close(listeners.CloseFn) {
	l.mu.Lock()
	if l.closed {
		l.mu.Unlock()
		return
	}
	l.closed = true
	conns := make([]net.Conn, 0, len(l.conns))
	for conn := range l.conns {
		conns = append(conns, conn)
	}
	l.mu.Unlock()

	if l.ln != nil {
		_ = l.ln.Close()
	}
	l.disconnect()
	for _, conn := range conns {
		_ = conn.Close()
	}
	l.served.Wait()
}
