package router

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"time"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// profileDefaultContext is the catalogue's per-use context_default
// (research/first-run/DECISION.md §3): 32,768 tokens for chat, 8,192 for
// embed, and 0 for a profile without a context window. Its decided home is
// abstraction.model catalogue@1; the router holds the two numbers until that
// document exists.
func profileDefaultContext(profile string) int64 {
	switch profile {
	case ProfileChat:
		return 32768
	case ProfileEmbed:
		return 8192
	}
	return 0
}

// validPlacement reports whether p is a placement an offer request may name.
func validPlacement(p string) bool {
	return p == PlacementLocal || p == PlacementHosted || p == PlacementAny
}

// admits reports whether placement counts h: local counts servers on this
// machine, hosted counts hosted servers and remote runtimes, any counts both.
func admits(placement string, h *Host) bool {
	switch placement {
	case PlacementLocal:
		return !h.Hosted
	case PlacementHosted:
		return h.Hosted
	}
	return true
}

// sourceRank orders context sources for a tie between two equal bounds: a
// server's report outranks a maximum, which outranks a default.
func sourceRank(source string) int {
	switch source {
	case ContextEffective:
		return 0
	case ContextMaximum:
		return 1
	}
	return 2
}

// offerFold accumulates one family's offer.
type offerFold struct {
	names   map[string]bool
	local   map[string]bool
	remote  map[string][]string
	unknown []string
	// windowUnknown is true once a counted alias's server fixes its window
	// at load and reported none.
	windowUnknown bool
	bound         int64
	source        string
	// output is the smallest output limit a counted alias states, 0 while
	// none states one.
	output int64
	// reasoning is what every counted alias so far states; reasoningGap is
	// true once one of them states none.
	reasoning    *ReasoningSupport
	reasoningSet bool
	reasoningGap bool
}

// countReasoning narrows the fold's reasoning to what r shares with it: the
// levels both have, budget when both take one, and a default both state.
func (f *offerFold) countReasoning(r *ReasoningSupport) {
	if f.reasoningGap {
		return
	}
	if r == nil {
		f.reasoningGap, f.reasoning = true, nil
		return
	}
	if !f.reasoningSet {
		c := cloneReasoning(r)
		f.reasoning, f.reasoningSet = c, true
		return
	}
	kept := f.reasoning.Efforts[:0]
	for _, e := range f.reasoning.Efforts {
		if slices.Contains(r.Efforts, e) {
			kept = append(kept, e)
		}
	}
	f.reasoning.Efforts = kept
	f.reasoning.Budget = f.reasoning.Budget && r.Budget
	if f.reasoning.DefaultEffort != nil && (r.DefaultEffort == nil || *r.DefaultEffort != *f.reasoning.DefaultEffort) {
		f.reasoning.DefaultEffort = nil
	}
}

// offerReasoning is the fold's reasoning in ReasoningEffort order, with a
// default only when it is among the levels.
func (f *offerFold) offerReasoning() *ReasoningSupport {
	if f.reasoningGap || f.reasoning == nil {
		return nil
	}
	r := &ReasoningSupport{Efforts: []ReasoningEffort{}, Budget: f.reasoning.Budget}
	for _, e := range wire.ReasoningEffortValues() {
		if slices.Contains(f.reasoning.Efforts, e) {
			r.Efforts = append(r.Efforts, e)
		}
	}
	if d := f.reasoning.DefaultEffort; d != nil && slices.Contains(r.Efforts, *d) {
		v := *d
		r.DefaultEffort = &v
	}
	return r
}

func cloneReasoning(r *ReasoningSupport) *ReasoningSupport {
	c := &ReasoningSupport{Efforts: slices.Clone(r.Efforts), Budget: r.Budget}
	if r.DefaultEffort != nil {
		v := *r.DefaultEffort
		c.DefaultEffort = &v
	}
	return c
}

// countOutput keeps the smaller of the fold's output limit and limit; a
// limit of 0 states none.
func (f *offerFold) countOutput(limit int64) {
	if limit > 0 && (f.output == 0 || limit < f.output) {
		f.output = limit
	}
}

func (f *offerFold) count(bound int64, source string) {
	if f.source == "" || bound < f.bound || (bound == f.bound && sourceRank(source) < sourceRank(f.source)) {
		f.bound, f.source = bound, source
	}
}

// aliasBound is one alias's bound under its own server (ROUTE-D8): its valid
// effective length, else its maximum, else the profile's default. ok is
// false for an alias on a server that fixes its window at load and reported
// no valid effective length.
func aliasBound(a Alias, h *Host, fallback int64) (bound int64, source string, ok bool) {
	if effective := validEffective(a.EffectiveContextLength, a.ContextLength); effective > 0 {
		return effective, ContextEffective, true
	}
	if h.windowAtLoad {
		return 0, ContextUnknown, false
	}
	if a.ContextLength > 0 {
		return a.ContextLength, ContextMaximum, true
	}
	return fallback, ContextDefault, true
}

// Offer answers ROUTE-D8 from the latest survey, surveying first when
// req.Fresh asks.
func (r *Router) Offer(req Request) ([]Offer, time.Time, error) {
	return r.OfferContext(context.Background(), req)
}

// OfferContext lists every family a caller may ask for req.Profile on the
// servers req.Placement counts, one name each and the conservative context
// after req.Reserve (ROUTE-D8). A remote runtime's families come from its
// own router@1 Offer, folded into the local family by the minimum context;
// a remote that answers unknown_method is folded from the aliases its Models
// listed. A paired deadline can keep that peer's prior projected reading
// (ROUTE-D12), while other Offer failures count nothing (ROUTE-S4). The fold
// reads the survey in memory and asks no server on this machine.
func (r *Router) OfferContext(ctx context.Context, req Request) ([]Offer, time.Time, error) {
	offerDeadline := time.Now().Add(freshSurveyBound)
	if deadline, ok := ctx.Deadline(); ok && deadline.Add(-observeReplyMargin).Before(offerDeadline) {
		offerDeadline = deadline.Add(-observeReplyMargin)
	}
	offerCtx, cancelOffer := context.WithDeadline(ctx, offerDeadline)
	defer cancelOffer()
	readCtx := ctx
	if req.Fresh {
		readCtx = offerCtx
	}
	s, err := r.latest(r.listingRead(readCtx), req.Fresh, "")
	if err != nil {
		return nil, time.Time{}, err
	}
	var pairedWaitErr error
	offers, at, err := r.offerSnapshot(ctx, req, s, func(h *Host) remoteOfferReading {
		remoteCtx, cancel := context.WithTimeout(offerCtx, 15*time.Second)
		defer cancel()
		answer, err := r.readPairedOffer(remoteCtx, h, wire.OfferRequest{Profile: req.Profile, Placement: wire.PlacementAny, Reserve: req.Reserve, Fresh: req.Fresh})
		if err == nil && answer.Outcome == wire.OfferOutcomeOffered {
			return remoteOfferReading{offers: answer.Offers, at: time.UnixMilli(time.Now().UnixMilli() - max(answer.Observation.CacheAgeMs, 0)), accepted: true}
		}
		if errors.Is(err, errPeerSurveyInProgress) || errors.Is(err, errPairedOfferWait) {
			pairedWaitErr = errors.Join(pairedWaitErr, err)
		}
		var refused *wire.ServiceError
		serviceRefusal := errors.As(err, &refused)
		return remoteOfferReading{
			late:     errors.Is(err, errPairedOfferWait) && errors.Is(err, context.DeadlineExceeded),
			fallback: serviceRefusal && refused.Code == wire.ServiceErrorCodeUnknownMethod,
			withdraw: err == nil && (answer.Outcome == wire.OfferOutcomeNotPermitted || answer.Outcome == wire.OfferOutcomeForbidden) ||
				serviceRefusal && (refused.Code == wire.ServiceErrorCodeCallerRefused || refused.Code == wire.ServiceErrorCode("forbidden")),
		}
	})
	if req.Fresh && err == nil {
		err = errors.Join(pairedWaitErr, offerCtx.Err())
	}
	return offers, at, err
}

func (r *Router) offerSnapshot(ctx context.Context, req Request, s snapshot, readRemote func(*Host) remoteOfferReading) ([]Offer, time.Time, error) {
	if err := ctx.Err(); err != nil {
		return nil, time.Time{}, err
	}
	remoteKey := offerRequestKey{req.Profile, req.Placement, req.Reserve}
	r.mu.Lock()
	roster, hostsGen := r.Hosts(), r.hostsGen
	r.mu.Unlock()
	committed, sequence := r.beginRemoteOffer(remoteKey, readRemote != nil)
	paired := pairedOfferSources(roster, req.Placement)
	if readRemote == nil {
		if committed.invalidated || !maps.Equal(committed.paired, paired) {
			return nil, time.Time{}, errOfferProjectionUnavailable
		}
		for key := range paired {
			if !committed.reads[key].accepted {
				return nil, time.Time{}, errOfferProjectionUnavailable
			}
		}
	}
	var observed map[surveySourceKey]remoteOfferReading
	if readRemote != nil {
		observed = map[surveySourceKey]remoteOfferReading{}
	}
	at := s.at
	profile := req.Profile
	if profile == "" {
		profile = ProfileChat
	}
	fallback := profileDefaultContext(profile)
	windowed := fallback > 0
	hosts := slices.DeleteFunc(roster, func(h *Host) bool {
		if readRemote == nil {
			return !s.offerable[surveyKey(h)]
		}
		return h.UnavailableReasonContext(ctx) != ""
	})
	byName := make(map[string]*Host, len(hosts))
	for _, h := range hosts {
		byName[h.Name] = h
	}

	folds := map[string]*offerFold{}
	fold := func(family string) *offerFold {
		f := folds[family]
		if f == nil {
			f = &offerFold{names: map[string]bool{}, local: map[string]bool{}, remote: map[string][]string{}}
			folds[family] = f
		}
		return f
	}

	answered := map[string]bool{}
	for _, h := range hosts {
		if h.remote == nil || !h.Servable() || !admits(req.Placement, h) {
			continue
		}
		// A paired runtime inside its failure bound contributes nothing.
		if readRemote != nil && !req.Fresh && r.cadence.backingOff(h, time.Now()) {
			answered[h.Name] = true
			continue
		}
		key := surveyKey(h)
		reading := committed.reads[key]
		if readRemote != nil {
			reading = readRemote(h)
			observed[key] = reading
			if reading.late && !req.Fresh && !reading.withdraw {
				if prior, ok := r.retainedRemoteOffer(remoteKey, key, hostsGen); ok {
					reading = prior
				}
			}
		}
		if reading.fallback {
			// A remote older than Offer is folded from its listed aliases.
			continue
		}
		answered[h.Name] = true
		if !reading.at.IsZero() && (at.IsZero() || reading.at.Before(at)) {
			at = reading.at
		}
		for _, o := range reading.offers {
			f := fold(o.Family)
			for _, name := range o.Names {
				f.names[name] = true
			}
			for _, server := range o.Servers {
				if !has(f.remote[h.Name], server) {
					f.remote[h.Name] = append(f.remote[h.Name], server)
				}
			}
			for _, alias := range o.Unknown {
				f.unknown = append(f.unknown, h.Name+"/"+alias)
			}
			f.countOutput(o.Output)
			f.countReasoning(o.Reasoning)
			switch source := string(o.ContextSource); source {
			case ContextEffective, ContextMaximum, ContextDefault:
				f.count(o.Context, source)
			case ContextNone:
			default:
				f.windowUnknown = true
			}
		}
	}

	for _, family := range s.families {
		for _, a := range family.Names {
			h := byName[a.Host]
			if h == nil || !a.Servable || !h.Servable() || answered[h.Name] || !admits(req.Placement, h) || !s.serves(h, a.Name, profile) {
				continue
			}
			f := fold(family.Family)
			f.names[a.Name] = true
			f.local[h.Name] = true
			f.countOutput(a.OutputLength)
			var reasoning *ReasoningSupport
			if a.Capabilities != nil {
				reasoning = a.Capabilities.Reasoning
			}
			f.countReasoning(reasoning)
			if !windowed {
				continue
			}
			bound, source, ok := aliasBound(a, h, fallback)
			if !ok {
				f.windowUnknown = true
				f.unknown = append(f.unknown, h.Name+"/"+a.Name)
				continue
			}
			f.count(bound, source)
		}
	}

	offers := make([]Offer, 0, len(folds))
	for family, f := range folds {
		o := Offer{Family: family, Title: r.familyTitle(family), Output: f.output, Reasoning: f.offerReasoning()}
		for name := range f.names {
			o.Names = append(o.Names, name)
		}
		sort.Strings(o.Names)
		for _, h := range hosts {
			if f.local[h.Name] {
				o.Servers = append(o.Servers, h.Name)
			}
			for _, server := range f.remote[h.Name] {
				o.Servers = append(o.Servers, h.Name+"/"+server)
			}
		}
		switch {
		case !windowed || (!f.windowUnknown && f.source == ""):
			o.ContextSource = ContextNone
		case f.windowUnknown:
			o.ContextSource = ContextUnknown
			o.Unknown = append([]string(nil), f.unknown...)
			sort.Strings(o.Unknown)
		default:
			o.Context, o.ContextSource = f.bound, f.source
			o.Input = max(o.Context-req.Reserve, 0)
		}
		offers = append(offers, o)
	}
	sort.Slice(offers, func(i, j int) bool { return offers[i].Family < offers[j].Family })
	if err := ctx.Err(); err != nil {
		return nil, time.Time{}, err
	}
	if readRemote == nil {
		r.mu.Lock()
		current, _ := r.beginRemoteOffer(remoteKey, false)
		moved := r.hostsGen == hostsGen && current.invalidated == committed.invalidated && current.sequence != committed.sequence
		unchanged := r.hostsGen == hostsGen && current.sequence == committed.sequence && current.invalidated == committed.invalidated
		r.mu.Unlock()
		if moved {
			return nil, time.Time{}, errOfferMoved
		}
		if !unchanged {
			return nil, time.Time{}, errOfferProjectionUnavailable
		}
	}
	if readRemote != nil && (len(paired) != 0 || len(committed.paired) != 0) {
		r.rememberRemoteOffers(remoteKey, hostsGen, sequence, paired, observed)
	}
	return offers, at, nil
}

type offerRequestKey struct {
	profile, placement string
	reserve            int64
}

// The published replies are exact observations by the paired runtime's
// admitted transport. They are keyed by both request and host occurrence.
type remoteOfferReading struct {
	offers   []wire.Offer
	at       time.Time
	fallback bool // foreground compatibility only
	accepted bool
	withdraw bool
	late     bool
}

var errOfferProjectionUnavailable = errors.New("router: no committed paired offer for this request")

// errOfferMoved is a passive read that a foreground read's commit overtook
// under the same roster: the projection exists, and reading it again sees
// the commit.
var errOfferMoved = fmt.Errorf("%w: a paired read committed during this one", errOfferProjectionUnavailable)

type remoteOfferView struct {
	sequence    uint64
	paired      map[surveySourceKey]bool
	reads       map[surveySourceKey]remoteOfferReading
	invalidated bool
}

func (r *Router) beginRemoteOffer(key offerRequestKey, read bool) (remoteOfferView, uint64) {
	o := &r.observers
	o.mu.Lock()
	defer o.mu.Unlock()
	if read {
		o.remoteRead++
	}
	return o.remoteOffers[key], o.remoteRead
}

// Recheck the roster and projection under the same lock order as publication.
// An answer withdrawn or evicted while the peer was late is unavailable.
func (r *Router) retainedRemoteOffer(key offerRequestKey, occurrence surveySourceKey, hostsGen uint64) (remoteOfferReading, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if hostsGen != r.hostsGen {
		return remoteOfferReading{}, false
	}
	view, _ := r.beginRemoteOffer(key, false)
	reading := view.reads[occurrence]
	return reading, !view.invalidated && view.paired[occurrence] && reading.accepted
}

func (r *Router) rememberRemoteOffers(key offerRequestKey, hostsGen, sequence uint64, paired map[surveySourceKey]bool, observed map[surveySourceKey]remoteOfferReading) {
	r.mu.Lock()
	if hostsGen != r.hostsGen {
		r.mu.Unlock()
		return
	}
	o := &r.observers
	o.mu.Lock()
	old, exists := o.remoteOffers[key]
	if len(paired) != 0 {
		answered := false
		for _, read := range observed {
			answered = answered || read.accepted || read.withdraw
		}
		if !answered {
			o.mu.Unlock()
			r.mu.Unlock()
			return
		}
	}
	if old.invalidated {
		old.reads = nil
	}
	if old.sequence > sequence {
		o.mu.Unlock()
		r.mu.Unlock()
		return
	}
	if !exists && len(o.remoteOffers) >= watch.DefaultWaiters {
		var oldest offerRequestKey
		var first uint64
		for request, view := range o.remoteOffers {
			if first == 0 || view.sequence < first {
				oldest, first = request, view.sequence
			}
		}
		delete(o.remoteOffers, oldest)
	}
	changed := old.invalidated || !maps.Equal(old.paired, paired)
	reads := map[surveySourceKey]remoteOfferReading{}
	for occurrence := range paired {
		read := observed[occurrence]
		switch {
		case read.accepted:
			reads[occurrence] = read
			changed = true
		case read.withdraw:
			changed = changed || old.reads[occurrence].accepted
		case old.reads[occurrence].accepted:
			reads[occurrence] = old.reads[occurrence]
		}
	}
	if o.remoteOffers == nil {
		o.remoteOffers = map[offerRequestKey]remoteOfferView{}
	}
	o.remoteOffers[key] = remoteOfferView{sequence: sequence, paired: paired, reads: reads}
	if changed {
		o.renewLocked()
	}
	o.mu.Unlock()
	r.mu.Unlock()
}

func pairedOfferSources(roster []*Host, placement string) map[surveySourceKey]bool {
	paired := map[surveySourceKey]bool{}
	for _, h := range roster {
		if h != nil && h.remote != nil && h.Servable() && admits(placement, h) {
			paired[surveyKey(h)] = true
		}
	}
	return paired
}

// SetHosts calls this before releasing the roster fence. Keep the invalidation
// until a foreground read commits, including if the old pairing comes back.
func (r *Router) invalidatePairedOffers(prior, hosts []*Host) {
	o := &r.observers
	o.mu.Lock()
	defer o.mu.Unlock()
	if !maps.Equal(pairedOfferSources(prior, PlacementAny), pairedOfferSources(hosts, PlacementAny)) {
		o.pairingEpoch++
	}
	for key, view := range o.remoteOffers {
		if !view.invalidated && !maps.Equal(view.paired, pairedOfferSources(hosts, key.placement)) {
			view.invalidated, view.reads = true, nil
			o.remoteOffers[key] = view
		}
	}
}
