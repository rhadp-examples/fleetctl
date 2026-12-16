package registry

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

// entry is one line of the front's log. Time, Level and Event are always
// there; a field that does not apply to the event is left out. No field ever
// holds a password, a token or the signing key.
type entry struct {
	Time  string `json:"time"`
	Level string `json:"level"`
	Event string `json:"event"`
	// Version and the two addresses are those of the line started.
	Version           string `json:"version,omitempty"`
	RegistryAddress   string `json:"registry_address,omitempty"`
	CredentialAddress string `json:"credential_address,omitempty"`
	// Broker is the broker's URL, and Topic the topic of a payload the front
	// could not read.
	Broker string `json:"broker,omitempty"`
	Topic  string `json:"topic,omitempty"`
	// Kind is what a request under /v2/ asked for: ping, manifest, blob or
	// other.
	Kind string `json:"kind,omitempty"`
	// Status is the status of the answer.
	Status int `json:"status,omitempty"`
	// DID is the device a request or a credential is of.
	DID string `json:"did,omitempty"`
	// Repository is the upstream repository, <upstream host>/<path>, that
	// the requested path was found in, or the path as it was asked for when
	// it was found in none; Digest is the reference as it was asked for.
	Repository string `json:"repository,omitempty"`
	Digest     string `json:"digest,omitempty"`
	// Reason is why a request was not served, and Detail what an upstream
	// failure was.
	Reason string `json:"reason,omitempty"`
	Detail string `json:"detail,omitempty"`
	Error  string `json:"error,omitempty"`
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
