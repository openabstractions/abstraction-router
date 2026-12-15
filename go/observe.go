package router

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	watch "github.com/openabstractions/abstraction-watch/go"
)

// ObserveOffer waits for a committed Offer to change. Its initial read can
// survey. A cursor wait repeats only the projection on publication signals.

// OfferReading is one Offer answer with its cursor, a digest of the offers.
type OfferReading struct {
	Offers []Offer
	At     time.Time
	Cursor string
}

// MaxOfferWait bounds one ObserveOffer wait (router.thrift ObserveOffer).
const MaxOfferWait = 30 * time.Second

// observeReplyMargin is the part of a caller's deadline a wait leaves for the
// reply.
const observeReplyMargin = time.Second

// ErrInvalidOffer is an Offer request whose placement or reserve the router
// cannot answer.
var ErrInvalidOffer = errors.New("router: invalid offer request")

// observed is one request's reading for a generation. ready closes when the
// first observer to ask has computed it; the others wait for that reading.
type observed struct {
	gen     uint64
	ready   chan struct{}
	reading OfferReading
	err     error
}

type offerObservers struct {
	mu           sync.Mutex
	gen          uint64
	renewed      chan struct{}
	readings     map[string]*observed
	remoteOffers map[offerRequestKey]remoteOfferView
	remoteRead   uint64
	pairingEpoch uint64
	cursorOnce   sync.Once
	cursorReady  atomic.Bool
	cursorKey    [32]byte
}

// renew starts a new generation: every waiter reads again.
func (r *Router) renew() {
	o := &r.observers
	o.mu.Lock()
	defer o.mu.Unlock()
	o.renewLocked()
}

func (o *offerObservers) renewLocked() {
	o.gen++
	o.readings = nil
	if o.renewed != nil {
		close(o.renewed)
		o.renewed = nil
	}
}

// Renewed is closed at the router's next renewal: a SetHosts or a committed
// survey. A follower takes the next channel before it acts on this one, so a
// renewal while it acts closes that next channel.
func (r *Router) Renewed() <-chan struct{} {
	o := &r.observers
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.renewed == nil {
		o.renewed = make(chan struct{})
	}
	return o.renewed
}

func validOffer(req Request) error {
	if !validPlacement(req.Placement) {
		return fmt.Errorf("%w: placement %q is none of %q, %q and %q", ErrInvalidOffer, req.Placement, PlacementLocal, PlacementHosted, PlacementAny)
	}
	if req.Reserve < 0 {
		return fmt.Errorf("%w: reserve %d is negative", ErrInvalidOffer, req.Reserve)
	}
	return nil
}

// The token carries the folded digest plus a proof of its complete request
// and pairing epoch. Database eviction cannot change that dependency.
const offerDigestBytes = 16

func (r *Router) offerCursorScope(req Request) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(pairedOfferSources(r.Hosts(), req.Placement)) == 0 {
		return 0
	}
	o := &r.observers
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.pairingEpoch + 1
}

func (r *Router) offerCursorMAC(req Request, scope uint64, digest []byte) []byte {
	o := &r.observers
	data, _ := json.Marshal([]any{req.Profile, req.Placement, req.Reserve, scope})
	mac := hmac.New(sha256.New, o.cursorKey[:])
	mac.Write(data)
	mac.Write(digest)
	return mac.Sum(nil)[:offerDigestBytes]
}

func (r *Router) offerCursor(req Request, scope uint64, offers []Offer) string {
	data, err := json.Marshal(offers)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(data)
	digest := sum[:offerDigestBytes]
	o := &r.observers
	o.cursorOnce.Do(func() {
		_, _ = rand.Read(o.cursorKey[:])
		o.cursorReady.Store(true)
	})
	return hex.EncodeToString(digest) + hex.EncodeToString(r.offerCursorMAC(req, scope, digest))
}

func (r *Router) validOfferCursor(req Request, scope uint64, cursor string) bool {
	if len(cursor) != 4*offerDigestBytes || !r.observers.cursorReady.Load() {
		return false
	}
	raw, err := hex.DecodeString(cursor)
	return err == nil && hex.EncodeToString(raw) == cursor &&
		hmac.Equal(raw[offerDigestBytes:], r.offerCursorMAC(req, scope, raw[:offerDigestBytes]))
}

// reading answers req from the current generation, shared by its observers.
func (r *Router) reading(ctx context.Context, req Request, scope uint64, passive bool) (OfferReading, <-chan struct{}, error) {
	key := fmt.Sprintf("%s\x00%s\x00%d\x00%d\x00%t\x00%t", req.Profile, req.Placement, req.Reserve, scope, passive, req.Fresh)
	o := &r.observers
	o.mu.Lock()
	if o.renewed == nil {
		o.renewed = make(chan struct{})
	}
	gen, renewed := o.gen, o.renewed
	entry := o.readings[key]
	owner := entry == nil || entry.gen != gen
	if owner {
		if len(o.readings) >= watch.DefaultWaiters {
			for key, existing := range o.readings {
				select {
				case <-existing.ready:
					delete(o.readings, key)
				default:
				}
				if len(o.readings) < watch.DefaultWaiters {
					break
				}
			}
			if len(o.readings) >= watch.DefaultWaiters {
				o.mu.Unlock()
				return OfferReading{}, nil, errOfferProjectionUnavailable
			}
		}
		entry = &observed{gen: gen, ready: make(chan struct{})}
		if o.readings == nil {
			o.readings = map[string]*observed{}
		}
		o.readings[key] = entry
	}
	o.mu.Unlock()
	if !owner {
		select {
		case <-entry.ready:
			if entry.err != nil {
				// The reader's own failure, such as its cancellation, is not
				// this observer's: read again.
				return r.reading(ctx, req, scope, passive)
			}
			return entry.reading, renewed, nil
		case <-ctx.Done():
			return OfferReading{}, nil, ctx.Err()
		}
	}
	reading, err := r.readObservedOffer(ctx, req, scope, passive)
	entry.reading, entry.err = reading, err
	if !passive || err != nil {
		// Empty-cursor demand only shares its active read. A later caller
		// must check host age again, even if no renewal arrived.
		o.mu.Lock()
		if o.readings[key] == entry {
			delete(o.readings, key)
		}
		o.mu.Unlock()
	}
	close(entry.ready)
	return entry.reading, renewed, err
}

// readObservedOffer composes one view without consulting the waiter's cache.
// Passive reads use only committed observations and check their pairing scope.
func (r *Router) readObservedOffer(ctx context.Context, req Request, scope uint64, passive bool) (OfferReading, error) {
	var offers []Offer
	var at time.Time
	var err error
	if passive {
		// A commit that lands during the read moves the projection on; the
		// read starts again from the committed one until the caller's
		// context ends.
		for {
			if err := ctx.Err(); err != nil {
				return OfferReading{}, err
			}
			offers, at, err = r.offerSnapshot(ctx, req, r.committedSnapshot(), nil)
			if !errors.Is(err, errOfferMoved) {
				break
			}
		}
	} else {
		offers, at, err = r.OfferContext(ctx, req)
	}
	if err != nil {
		return OfferReading{}, err
	}
	if r.offerCursorScope(req) != scope {
		return OfferReading{}, errOfferProjectionUnavailable
	}
	return OfferReading{Offers: offers, At: at, Cursor: r.offerCursor(req, scope, offers)}, nil
}

// ObserveOffer answers req's offers once their cursor differs from cursor, or
// when wait ends. An empty cursor answers at once; req.Fresh surveys before
// the first reading only.
func (r *Router) ObserveOffer(ctx context.Context, req Request, cursor string, wait time.Duration) (OfferReading, error) {
	if err := validOffer(req); err != nil {
		return OfferReading{}, err
	}
	if wait < 0 || wait > MaxOfferWait {
		return OfferReading{}, fmt.Errorf("%w: wait %v is outside 0..%v", ErrInvalidOffer, wait, MaxOfferWait)
	}
	if cursor != "" {
		req.Fresh = false
	}
	// A caller's deadline shortens the wait: it gets the unchanged reading
	// with time left to receive it.
	if deadline, ok := ctx.Deadline(); ok {
		if left := time.Until(deadline) - observeReplyMargin; left < wait {
			wait = max(left, 0)
		}
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	if cursor != "" {
		// A wait starts with a listing read: a running live-models server's
		// current list renews the router before the wait parks.
		if _, err := r.latest(r.listingRead(ctx), false, ""); err != nil {
			return OfferReading{}, err
		}
	}
	for {
		scope := r.offerCursorScope(req)
		if cursor != "" && !r.validOfferCursor(req, scope, cursor) {
			return OfferReading{}, errOfferProjectionUnavailable
		}
		reading, renewed, err := r.reading(ctx, req, scope, cursor != "")
		if err != nil {
			return OfferReading{}, err
		}
		if r.offerCursorScope(req) != scope {
			return OfferReading{}, errOfferProjectionUnavailable
		}
		if cursor == "" {
			return reading, nil
		}
		if reading.Cursor != cursor {
			select {
			case <-renewed:
				continue
			default:
				return reading, nil
			}
		}
		select {
		case <-renewed:
		case <-timer.C:
			// Publication and timer can both be ready. Re-read the current
			// projection so a withdrawal cannot leave the cached offer alive.
			return r.readObservedOffer(ctx, req, scope, true)
		case <-ctx.Done():
			return OfferReading{}, ctx.Err()
		}
	}
}
