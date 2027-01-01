// Package peers is how the pods of one krm-foyer tell each other that a session's open
// responses end. The pod that handles a logout, or a new login in the same browser, sends a
// notice to every other pod, which ends what it has open of that session.
//
// A notice holds the session's handle, a hash that signs nobody in, and the time. It is
// sealed with a key derived from the session keys, so only a pod that has those can write
// or read one, and it goes over plain HTTP to a listener that is not the origin's. It
// revokes nothing, and a pod that receives one does not pass it on.
// docs/design.md, "Telling the other pods", is the contract.
package peers

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Path is where a pod receives notices, with POST: the listener's only route.
const Path = "/notice"

const (
	// maxNotice is the most bytes a notice may have. A genuine one is 120.
	maxNotice = 512
	// maxAge is how old a notice may be, and how far ahead: what it may take to arrive, and
	// what two pods' clocks may differ.
	maxAge = time.Minute
	// noticeVersion is the format of a notice. One of another version, or with a field that
	// this one does not know, is refused. In a rollout pods of two releases tell each other,
	// so a change of format takes two: first receive the new one, then send it.
	noticeVersion = 1
	// noticeContext is what a notice is sealed for, beside its purpose.
	noticeContext = "logout notice"
)

// notice is what one pod tells another, sealed.
type notice struct {
	Version int `json:"v"`
	// Handle is the session.Session.Handle of the session whose responses end.
	Handle string `json:"handle"`
	// Sent is when it was sealed, in Unix milliseconds.
	Sent int64 `json:"sent"`
}

// Service is where the other pods are found: a DNS name that lists every pod, as a headless
// Service's does, and the port they receive notices on.
type Service struct {
	Host string
	Port uint16
}

// ParseService reads a Service written as host:port.
func ParseService(s string) (Service, error) {
	host, port, err := net.SplitHostPort(s)
	if err != nil {
		return Service{}, err
	}
	if host == "" || strings.ContainsAny(host, "/ ") {
		return Service{}, fmt.Errorf("%q has no host name", s)
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return Service{}, errors.New("the port must be a number from 1 to 65535")
	}
	return Service{Host: host, Port: uint16(n)}, nil
}

// quiet logs what others can cause as often as they like: once per quietFor, with how many
// more there were. The metrics count each.
type quiet struct {
	mu      sync.Mutex
	next    time.Time
	skipped int
}

const quietFor = 10 * time.Second

func (q *quiet) warn(logger *slog.Logger, msg string, args ...any) {
	q.mu.Lock()
	defer q.mu.Unlock()
	now := time.Now()
	if now.Before(q.next) {
		q.skipped++
		return
	}
	logger.Warn(msg, append(args, "notLoggedSinceTheLast", q.skipped)...)
	q.next, q.skipped = now.Add(quietFor), 0
}
