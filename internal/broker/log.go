package broker

import (
	"encoding/json"
	"io"
	"sync"
	"time"
)

// The levels of a log line.
const (
	levelInfo  = "info"
	levelWarn  = "warn"
	levelError = "error"
)

// entry is one line of the broker's log. Level and Event are always there;
// a field that does not apply to the event is left out.
type entry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Event string `json:"event"`
	// CommonName is the common name of the client's certificate.
	CommonName string `json:"common_name,omitempty"`
	// DID is the common name again when the client is a device.
	DID string `json:"did,omitempty"`
	// Action is what a device was refused: "publish", "subscribe" or
	// "will".
	Action string `json:"action,omitempty"`
	// Topic is the topic of a publication, or the filter of a subscription.
	Topic  string `json:"topic,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Remote is the client's network address.
	Remote string `json:"remote,omitempty"`
	// Address is where the broker listens.
	Address string `json:"address,omitempty"`
	// Devices is how many DIDs a list holds, and CAs how many CA
	// certificates, when it holds any.
	Devices *int   `json:"devices,omitempty"`
	CAs     *int   `json:"cas,omitempty"`
	Error   string `json:"error,omitempty"`
}

// logger writes entries to w, one JSON object per line.
type logger struct {
	mu sync.Mutex
	w  io.Writer
}

func (l *logger) write(e entry) {
	if l.w == nil {
		return
	}
	e.Time = time.Now().UTC().Format(time.RFC3339Nano)
	line, err := json.Marshal(e)
	if err != nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	_, _ = l.w.Write(append(line, '\n'))
}
