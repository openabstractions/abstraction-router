package router

import (
	"context"
	"slices"
	"sync"
	"sync/atomic"
	"time"
)

type surveySourceKey struct {
	name, binding, endpoint, wire, credential string
	hosted                                    bool
	occurrence                                *Host
}

func surveyKey(h *Host) surveySourceKey {
	key := surveySourceKey{name: h.Name, binding: h.BindingID, endpoint: h.Base, wire: h.Wire, credential: h.Credential, hosted: h.Hosted}
	if h.BindingID == "" {
		key.occurrence = h
	}
	return key
}

// recordSurveySources records only an actual source attempt from a committed
// survey of the current roster. The caller holds Router.mu. Static and kept
// readings cannot replace the last source observation. A router-owned refresh
// can record a failure, but leaves its recovery for an outside observation.
func (r *Router) recordSurveySources(hosts []*Host, reads []uint32, outsideRead bool) (observed, recovered bool) {
	for i, h := range hosts {
		outcome := reads[i]
		if outcome == surveySourceUnobserved {
			continue
		}
		observed = true
		key := surveyKey(h)
		if outcome == surveySourceAnswered {
			if outsideRead {
				recovered = recovered || r.failedSurveySources[key]
				delete(r.failedSurveySources, key)
			}
		} else {
			if r.failedSurveySources == nil {
				r.failedSurveySources = make(map[surveySourceKey]bool)
			}
			r.failedSurveySources[key] = true
		}
	}
	return observed, recovered
}

// Read bounds per host kind (CONTRACT.md ROUTE-D12).
const (
	DefaultReadingEvery  = time.Minute
	HostedListingEvery   = 15 * time.Minute
	FailedReadBackoffMax = 15 * time.Minute
)

// failedReadBackoff holds a hosted listing or paired runtime after failures
// for 2, 4, 8 and then 15 minutes.
func failedReadBackoff(failures int) time.Duration {
	if failures <= 0 {
		return 0
	}
	if failures >= 4 {
		return FailedReadBackoffMax
	}
	return time.Minute << failures
}

type cachedRead struct {
	gen      uint64
	read     hostRead
	at       time.Time // last attempt used by cadence
	readAt   time.Time // age of the preserved observation
	failures int
}

// cadence keeps each host's last read, keyed by name.
// hostsGen is the host-change count the records belong to: a survey started
// under an earlier host list records nothing.
type cadence struct {
	mu       sync.Mutex
	hostsGen uint64
	reads    map[string]cachedRead
}

// reset forgets every host's read for the host list numbered hostsGen.
func (c *cadence) reset(hostsGen uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hostsGen > c.hostsGen {
		c.hostsGen = hostsGen
	}
	c.reads = nil
}

// advance moves to the host list numbered hostsGen, so a survey started
// before it records nothing, and forgets the named hosts; every other host
// keeps its last reading.
func (c *cadence) advance(hostsGen uint64, names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hostsGen > c.hostsGen {
		c.hostsGen = hostsGen
	}
	for _, name := range names {
		delete(c.reads, name)
	}
}

// kept returns the last read and whether it is still within its bound.
// A due read keeps its prior observation available in case the new read is late.
func (c *cadence) kept(h *Host, now time.Time, readingEvery time.Duration) (cachedRead, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.reads[h.Name]
	if !ok {
		return cachedRead{}, false
	}
	bound := readingEvery
	if h.Hosted && last.failures > 0 {
		bound = failedReadBackoff(last.failures)
	} else if h.Hosted && h.remote == nil {
		bound = HostedListingEvery
	}
	return last, now.Sub(last.at) < bound
}

// backingOff reports whether a hosted listing or paired runtime is still
// inside the failure bound.
func (c *cadence) backingOff(h *Host, now time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	last, ok := c.reads[h.Name]
	return ok && h.Hosted && last.failures > 0 && now.Sub(last.at) < failedReadBackoff(last.failures)
}

// record keeps read as h's last unless a later survey already recorded one
// or the survey started under an earlier host list.
func (c *cadence) record(h *Host, read hostRead, gen, hostsGen uint64, at time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if hostsGen < c.hostsGen {
		return false
	}
	last, ok := c.reads[h.Name]
	if ok && last.gen > gen {
		return false
	}
	failures := 0
	if h.Hosted && !read.state.Up {
		failures = last.failures + 1
	}
	if c.reads == nil {
		c.reads = map[string]cachedRead{}
	}
	c.reads[h.Name] = cachedRead{gen: gen, read: read, at: at, readAt: at, failures: failures}
	return true
}

// noteLate advances hosted backoff without making a prior observation newer.
// A local server remains due after a late read.
func (c *cadence) noteLate(h *Host, unavailable hostRead, gen, hostsGen uint64, at time.Time) {
	if !h.Hosted {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	last := c.reads[h.Name]
	if hostsGen < c.hostsGen || last.gen > gen {
		return
	}
	if c.reads == nil {
		c.reads = map[string]cachedRead{}
	}
	if last.read.state.Host == "" {
		last.read = unavailable
	}
	last.gen, last.at, last.failures = gen, at, last.failures+1
	c.reads[h.Name] = last
}

// RereadHosts invalidates the named hosts, for example after storing a
// credential. An older roster cannot publish or accept more callers. The
// same pass also reads hosts past their own bound (CONTRACT.md ROUTE-D12).
func (r *Router) RereadHosts(ctx context.Context, names ...string) error {
	r.mu.Lock()
	r.hostsGen++
	for _, h := range r.Hosts() {
		if slices.Contains(names, h.Name) {
			if r.credentialEpoch == nil {
				r.credentialEpoch = map[string]uint64{}
			}
			r.credentialEpoch[h.Name] = r.hostsGen
		}
	}
	r.cadence.advance(r.hostsGen, names...)
	r.mu.Unlock()
	_, err := r.joinSurvey(ctx, false)
	return err
}

type hostReadOccurrence struct {
	source     surveySourceKey
	credential uint64
	scope      *surveyLifetime
}

type hostSurveyWork struct {
	done     chan struct{}
	ctx      context.Context
	hostsGen uint64
	started  time.Time
	read     hostRead
	source   uint32
	complete bool
	late     atomic.Bool
}

// claimLate reports whether the caller is the first to commit this read late.
func (w *hostSurveyWork) claimLate() bool { return w.late.CompareAndSwap(false, true) }

// hostReadKey requires Router.mu. A credential change for another host does
// not create a new worker allowance for this source. Each owner lifetime
// has its own occurrence: reads with different owners never share a result.
func (r *Router) hostReadKey(h *Host, scope *surveyLifetime) hostReadOccurrence {
	return hostReadOccurrence{source: surveyKey(h), credential: r.credentialEpoch[h.Name], scope: scope}
}

// otherOwnerReads reports a read of h in flight under another owner
// lifetime. A paired survey refuses to read a paired runtime then. Requires
// Router.mu.
func (r *Router) otherOwnerReads(h *Host, scope *surveyLifetime) bool {
	mine := r.hostReadKey(h, scope)
	for key := range r.hostReads {
		if key.source == mine.source && key.credential == mine.credential && key.scope != scope {
			return true
		}
	}
	return false
}

// startHostSurvey owns a read until the underlying operation returns. Its
// result becomes readable only when done closes. A newer credential receives
// its own occurrence, and different owner lifetimes never share a result.
func (r *Router) startHostSurvey(ctx context.Context, h *Host, flight *surveyFlight, observe bool) (*hostSurveyWork, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if ctx.Err() != nil || flight.hostsGen != r.hostsGen {
		return nil, false
	}
	if flight.remote && h.remote != nil && r.otherOwnerReads(h, flight.scope) {
		return nil, false
	}
	key := r.hostReadKey(h, flight.scope)
	if work := r.hostReads[key]; work != nil {
		if work.hostsGen != flight.hostsGen || work.ctx.Err() != nil {
			// A route can join the next generation once the older
			// owner releases this source. Its result stays private.
			if work.hostsGen != flight.hostsGen {
				flight.priorRead = work.done
			}
			return nil, false
		}
		return work, false
	}
	work := &hostSurveyWork{done: make(chan struct{}), ctx: ctx, hostsGen: flight.hostsGen, started: time.Now()}
	if r.hostReads == nil {
		r.hostReads = map[hostReadOccurrence]*hostSurveyWork{}
	}
	r.hostReads[key] = work
	go func() {
		var source atomic.Uint32
		var evidence *atomic.Uint32
		if observe {
			evidence = &source
		}
		if ctx.Err() == nil {
			read := r.readHost(ctx, h, evidence)
			if ctx.Err() == nil {
				work.read, work.source, work.complete = read, source.Load(), true
			}
		}
		r.mu.Lock()
		delete(r.hostReads, key)
		close(work.done)
		r.mu.Unlock()
	}()
	return work, true
}
