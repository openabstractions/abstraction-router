package router

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
	"unicode/utf8"

	watch "github.com/openabstractions/abstraction-watch/go"
	"github.com/openabstractions/abstraction-watch/go/cursor"
)

// ObserveHosts (router@1, ROUTE-D17) signals that Hosts would answer a caller
// differently. It carries no hosts. One gate wakes every waiter on what can
// change a Hosts answer: a survey commit that changed the hosts or the
// families loaded twice, a declaration or pairing change (SetHosts) and a new
// routing decision in the audit. It never starts a survey.

// HostsObservation outcome words (router.thrift HostsObservationOutcome).
const (
	HostsChanged     = "changed"
	HostsUnchanged   = "unchanged"
	HostsGap         = "gap"
	HostsUnavailable = "unavailable"
	HostsInvalid     = "invalid"
)

// HostsCaller is one ObserveHosts caller as its service sees it.
type HostsCaller struct {
	// Scope names the caller a cursor binds: a cursor issued under another
	// scope reads gap.
	Scope string
	// Stamp digests what Hosts answers this caller now, leaving out what
	// changes with every read, such as the answer's age. It reads the
	// router's snapshot and never surveys.
	Stamp func() (string, error)
	// Recheck confirms the caller may still be answered. It runs after every
	// read and wake; its error is the call's answer.
	Recheck func() error
}

// hostsObservers is ObserveHosts' gate and this router instance's epoch.
type hostsObservers struct {
	once  sync.Once
	gate  *watch.Gate
	epoch string
	// committed digests the hosts and doubled families of the last committed
	// survey; a commit that changes it wakes the waiters. Guarded by
	// Router.mu.
	committed [sha256.Size]byte
}

func (r *Router) hostsWatch() *hostsObservers {
	o := &r.hostsObservers
	o.once.Do(func() {
		var epoch [16]byte
		_, _ = rand.Read(epoch[:])
		o.epoch = hex.EncodeToString(epoch[:])
		o.gate = watch.NewGate(watch.DefaultWaiters)
	})
	return o
}

// hostsAdvanced wakes every ObserveHosts waiter to read again.
func (r *Router) hostsAdvanced() { r.hostsWatch().gate.Advance() }

// hostsCommitted records a committed snapshot's hosts digest under r.mu and
// reports whether it differs from the last commit's.
func (r *Router) hostsCommitted(s snapshot) bool {
	body, err := json.Marshal(struct {
		Hosts   []HostState
		Doubled []string
	}{s.hosts, doubled(s)})
	if err != nil {
		return true
	}
	sum := sha256.Sum256(body)
	o := &r.hostsObservers
	if sum == o.committed {
		return false
	}
	o.committed = sum
	return true
}

// HostsStamp is the payload of an ObserveHosts cursor: a digest of a Hosts
// answer's value.
func HostsStamp(value any) (string, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

var hostsCursor = cursor.Codec{Separator: ":", Scoped: true}

// ObserveHosts answers changed once caller's Hosts stamp differs from after,
// or unchanged when wait ends. An empty after answers changed at once. A
// cursor of another router instance or scope answers gap, a malformed one or
// a wait outside 0..30 s invalid, and a wait with every slot taken
// unavailable. A Stamp or Recheck error ends the
// call with that error and no cursor; so does ctx. A caller's deadline
// shortens the wait and leaves observeReplyMargin for the reply.
func (r *Router) ObserveHosts(ctx context.Context, caller HostsCaller, after string, wait time.Duration) (outcome, next string, err error) {
	if wait < 0 || wait > watch.MaxWait || len(after) > 256 || !utf8.ValidString(after) {
		return HostsInvalid, "", nil
	}
	if caller.Stamp == nil || caller.Recheck == nil {
		return HostsUnavailable, "", nil
	}
	o := r.hostsWatch()
	bound := sha256.Sum256([]byte(caller.Scope))
	binding := cursor.Envelope{Epoch: o.epoch, Scope: hex.EncodeToString(bound[:])}
	if after != "" {
		envelope, ok := hostsCursor.Parse(after)
		if !ok || !envelope.Hex(16, sha256.Size, sha256.Size) {
			return HostsInvalid, "", nil
		}
		if !envelope.Bound(binding.Epoch, binding.Scope) {
			return HostsGap, after, nil
		}
	}
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline) - observeReplyMargin; left < wait {
			wait = max(left, 0)
		}
	}
	var current string
	result, err := o.gate.Wait(ctx, wait, watch.Probe{
		Read: func() (bool, error) {
			stamp, err := caller.Stamp()
			if err != nil {
				return false, err
			}
			binding.Payload = stamp
			current = hostsCursor.Encode(binding)
			return current != after, nil
		},
		Recheck: caller.Recheck,
	})
	if err != nil {
		return "", "", err
	}
	switch result {
	case watch.Answered:
		return HostsChanged, current, nil
	case watch.Unchanged:
		return HostsUnchanged, current, nil
	}
	// Every waiter slot is taken, or the gate ended.
	return HostsUnavailable, "", nil
}
