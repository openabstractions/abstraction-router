package router

import (
	"context"
	"reflect"
)

// Who holds the machine's accelerator memory is a resource question, and it
// moved out of this package on 2026-09-22 into abstraction.resource/table@1
// (research/architecture-review-2026-09-22.md R4). The router measured the
// card because nothing else did; the table measures it now, attributes each
// hold to a program and an account through the evidence rights uses, and
// carries claimed rows the router never had. The router reads it.

// A ResidencySource says who holds this machine's accelerator memory. The
// runtime satisfies it from the resource table; a router with no source
// reports no holders and says why, which is what routerd does on its own.
type ResidencySource interface {
	// Holders returns the current rows. fresh asks the source to measure
	// again rather than stand on the sample it holds.
	Holders(fresh bool) ([]Holder, error)
}

type residencyOccurrence struct {
	source ResidencySource
	flight *residencyRead // guarded by Router.residencyMu
}

type residencyRead struct {
	done     chan struct{}
	ctx      context.Context
	holders  []Holder
	why      string
	complete bool
}

// SetResidency replaces where this router reads holders. A nil source leaves
// the residency answer empty with a reason, and never an invented zero.
func (r *Router) SetResidency(source ResidencySource) {
	r.residencyMu.Lock()
	defer r.residencyMu.Unlock()
	if source == nil {
		r.residency = nil
		return
	}
	if r.residency != nil && reflect.ValueOf(source).Comparable() && r.residency.source == source {
		return
	}
	r.residency = &residencyOccurrence{source: source}
}

// noResidencySource is what a residency answer says when nothing reads the
// table for this router.
const noResidencySource = "no resource table is wired to this router; who holds the card is not read here"

// surveyHolders keeps the last reported rows when collection expires. One
// operation per occurrence owns the source until it really exits.
func (r *Router) surveyHolders(ctx context.Context, prior []Holder, priorWhy string) ([]Holder, string) {
	if ctx.Err() != nil {
		return prior, priorWhy
	}
	r.residencyMu.Lock()
	occurrence := r.residency
	if occurrence == nil {
		r.residencyMu.Unlock()
		return nil, noResidencySource
	}
	work := occurrence.flight
	if work != nil && work.ctx.Err() != nil {
		r.residencyMu.Unlock()
		return prior, priorWhy
	}
	if work == nil {
		work = &residencyRead{done: make(chan struct{}), ctx: ctx}
		occurrence.flight = work
		go func() {
			if ctx.Err() == nil {
				holders, err := occurrence.source.Holders(false)
				if ctx.Err() == nil {
					work.complete = true
					if err != nil {
						work.why = err.Error()
					} else {
						work.holders = holders
					}
				}
			}
			r.residencyMu.Lock()
			occurrence.flight = nil
			close(work.done)
			r.residencyMu.Unlock()
		}()
	}
	r.residencyMu.Unlock()
	select {
	case <-work.done:
		r.residencyMu.Lock()
		current := occurrence == r.residency
		r.residencyMu.Unlock()
		if current && work.complete && ctx.Err() == nil {
			return work.holders, work.why
		}
	case <-ctx.Done():
	}
	return prior, priorWhy
}
