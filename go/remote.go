package router

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-identity/remote"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// WireRemote is another runtime reached over the mutual-TLS remote transport
// (research/inference-registration/DECISION.md §5).
const WireRemote = "oa-remote@1"

// remoteFrameBytes bounds one remote frame; a router snapshot of a busy
// runtime fits.
const remoteFrameBytes = 8 << 20

// remoteRouter is the part of a remote runtime's router@1 this runtime reads.
type remoteRouter interface {
	Models(fresh bool) (wire.ModelsSnapshot, error)
	Hosts(fresh bool) (wire.HostsSnapshot, error)
	Offer(request wire.OfferRequest) (wire.OfferSnapshot, error)
}

// remoteLink is the transport to a remote runtime.
type remoteLink struct {
	transport listen.FrameClient
	// client is the remote's router@1 for one operation's ctx.
	client func(ctx context.Context) remoteRouter
	mu     sync.Mutex
	// contexts is each servable remote name's context observation from the
	// last listing, the smallest bound across the remote's own aliases of
	// that name.
	contexts map[string]modelContext
	// profiles is each servable remote name's profiles from the last
	// listing, the union across the remote's own aliases of that name. A name
	// one of whose aliases reports no profiles is absent: it is judged by the
	// profiles this runtime declared for the remote.
	profiles map[string][]string
	// capabilities is what each servable remote name takes and gives, as the
	// remote's own router reports it for that name. Two aliases of one name
	// keep the reasoning efforts both take.
	capabilities  map[string]*ModelCapabilities
	objects       map[string][]ModelObject
	objectAliases map[string][]string
	// resident is each servable remote name the remote's own router reported
	// held in its last listing; roundTrip is how long that listing took to
	// answer. Together they say a paired model is already loaded and how far
	// away it is.
	resident  []string
	roundTrip time.Duration
	// now reads the clock that times a listing; nil is time.Now.
	now func() time.Time
}

// pairedNearBound is the round trip at or under which a paired runtime that
// already holds a model outranks a server on this machine that would load it.
const pairedNearBound = 20 * time.Millisecond

func (l *remoteLink) clock() time.Time {
	if l.now != nil {
		return l.now()
	}
	return time.Now()
}

// heldNear is the remote's names held at its last listing when that
// listing's round trip was at most pairedNearBound, and the round trip.
func (l *remoteLink) heldNear() ([]string, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.roundTrip <= 0 || l.roundTrip > pairedNearBound {
		return nil, l.roundTrip
	}
	return slices.Clone(l.resident), l.roundTrip
}

func (l *remoteLink) residentNames() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.resident)
}

// NewRemote is a remote runtime under explicit trust: address is host:port,
// config carries the trusted roots, server name and this runtime's client
// certificate. credential names the credential the remote applies to the
// requests it performs for this runtime; it is never applied or carried here.
// admit checks the verified leaf key against the registration's live trust.
// The remote's router@1 Models and Hosts are read through the transport, and
// its hosts are listed as <name>/<host> in its domain. Its aliases carry the
// context the remote reports for them, and an offer asks the remote's own
// router@1 Offer (ROUTE-S4).
func NewRemote(name, address string, config *tls.Config, credential string, admit func(remote.Peer) error) (*Host, error) {
	return NewRemoteWithDialer(name, address, credential, remote.Dialer{TLS: config, Admit: admit})
}

// NewRemoteWithDialer retains the remote transport owner's per-call admission.
// Zero limits take this router's existing frame and operation bounds.
func NewRemoteWithDialer(name, address, credential string, dialer remote.Dialer) (*Host, error) {
	if dialer.Timeout == 0 {
		dialer.Timeout = 30 * time.Second
	}
	defaultReply := dialer.MaxFrame == 0
	transport, err := dialer.Client(address)
	if err != nil {
		return nil, err
	}
	if defaultReply {
		transport = transport.WithDefaults(dialer.Timeout, remoteFrameBytes)
	}
	h := remoteHost(name, address, credential, func(ctx context.Context) remoteRouter {
		return wire.NewRouterClient(transport.WithContext(ctx))
	})
	h.remote.transport = transport
	return h, nil
}

// remoteHost is a remote runtime host reading router@1 through client.
func remoteHost(name, address, credential string, client func(context.Context) remoteRouter) *Host {
	h := &Host{Name: name, Base: "tls://" + address, Chat: "abstraction.inference/chat@1", Hosted: true, Wire: WireRemote, Credential: credential, Domain: name,
		remote:   &remoteLink{client: client},
		resident: func(context.Context, *Host) ([]string, error) { return nil, nil }}
	h.listing = func(ctx context.Context, h *Host, _ map[string]string) ([]string, error) {
		started := h.remote.clock()
		models, err := h.remote.client(ctx).Models(false)
		roundTrip := max(h.remote.clock().Sub(started), time.Nanosecond)
		noteSurveySourceRead(ctx, err == nil)
		if err != nil {
			h.remote.mu.Lock()
			h.remote.objects = nil
			h.remote.objectAliases = nil
			h.remote.capabilities = nil
			h.remote.resident, h.remote.roundTrip = nil, 0
			h.remote.mu.Unlock()
			return nil, fmt.Errorf("remote %s: %w", address, err)
		}
		var out, resident []string
		contexts := map[string]modelContext{}
		profiles := map[string][]string{}
		unreported := map[string]bool{}
		capabilities := map[string]*ModelCapabilities{}
		stated := map[string]bool{}
		objects := map[string][]ModelObject{}
		objectAliases := map[string][]string{}
		for _, f := range models.Models {
			for _, object := range f.Objects {
				if object.Domain == "" {
					object.Domain = h.Name
				} else {
					object.Domain = h.Name + "/" + object.Domain
				}
				object.Engines = slices.Clone(object.Engines)
				for i := range object.Engines {
					object.Engines[i].Host = h.Name + "/" + object.Engines[i].Host
				}
				objects[f.Family] = append(objects[f.Family], object)
			}
			for _, a := range f.Names {
				objectAliases[f.Family] = append(objectAliases[f.Family], a.Name)
				if !a.Servable {
					continue
				}
				if !has(out, a.Name) {
					out = append(out, a.Name)
				}
				if a.Resident && !has(resident, a.Name) {
					resident = append(resident, a.Name)
				}
				observed := modelContext{maximum: a.ContextLength, effective: a.EffectiveContextLength, output: a.OutputLength}
				prior, seen := contexts[a.Name]
				if seen && !smallerBound(observed, prior) {
					observed.maximum, observed.effective = prior.maximum, prior.effective
				}
				// Two remote aliases of one name keep the smaller stated output
				// limit, as they keep the tighter context bound.
				if seen && prior.output > 0 && (observed.output <= 0 || prior.output < observed.output) {
					observed.output = prior.output
				}
				contexts[a.Name] = observed
				if !stated[a.Name] {
					stated[a.Name] = true
					if c := cloneCapabilities(a.Capabilities); c != nil {
						capabilities[a.Name] = c
					}
				} else if kept := capabilities[a.Name]; kept != nil {
					kept.Reasoning = sharedReasoning(kept.Reasoning, a.Capabilities)
				}
				if len(a.Profiles) == 0 {
					unreported[a.Name] = true
				}
				for _, p := range a.Profiles {
					if !has(profiles[a.Name], p) {
						profiles[a.Name] = append(profiles[a.Name], p)
					}
				}
			}
		}
		for name := range unreported {
			delete(profiles, name)
		}
		h.remote.mu.Lock()
		h.remote.contexts = contexts
		h.remote.profiles = profiles
		h.remote.capabilities = capabilities
		h.remote.objects = objects
		h.remote.objectAliases = objectAliases
		h.remote.resident, h.remote.roundTrip = resident, roundTrip
		h.remote.mu.Unlock()
		return out, nil
	}
	// A remote alias serves the profiles its own router reports for it, among
	// those this runtime declared for the remote; a name the remote reports
	// no profiles for serves every declared profile (ROUTE-D9). Every name
	// gets an entry, so no reported name hides an unreported one.
	h.modelProfiles = func(_ context.Context, h *Host, names []string) map[string][]string {
		h.remote.mu.Lock()
		defer h.remote.mu.Unlock()
		declared := h.HostProfiles()
		out := make(map[string][]string, len(names))
		for _, name := range names {
			reported, ok := h.remote.profiles[name]
			if !ok {
				out[name] = slices.Clone(declared)
				continue
			}
			kept := []string{}
			for _, p := range reported {
				if has(declared, p) {
					kept = append(kept, p)
				}
			}
			out[name] = kept
		}
		return out
	}
	h.modelCapabilities = func(_ context.Context, h *Host, names []string) map[string]*ModelCapabilities {
		h.remote.mu.Lock()
		defer h.remote.mu.Unlock()
		out := make(map[string]*ModelCapabilities, len(names))
		for _, name := range names {
			if c := h.remote.capabilities[name]; c != nil {
				out[name] = cloneCapabilities(c)
			}
		}
		return out
	}
	h.modelContexts = func(_ context.Context, h *Host, names []string) map[string]modelContext {
		h.remote.mu.Lock()
		defer h.remote.mu.Unlock()
		out := make(map[string]modelContext, len(names))
		for _, name := range names {
			if c, ok := h.remote.contexts[name]; ok {
				out[name] = c
			}
		}
		return out
	}
	return h
}

// bound is the per-request limit an observation supports: the effective
// length when valid, else the maximum, else 0 for unknown.
func (c modelContext) bound() int64 {
	if effective := validEffective(c.effective, c.maximum); effective > 0 {
		return effective
	}
	return c.maximum
}

// smallerBound reports whether c is a tighter known bound than prior.
func smallerBound(c, prior modelContext) bool {
	b, p := c.bound(), prior.bound()
	return b > 0 && (p == 0 || b < p)
}

// RemoteTransport is the transport of a remote runtime host.
func (h *Host) RemoteTransport() (listen.FrameClient, bool) {
	if h.remote == nil {
		return listen.FrameClient{}, false
	}
	return h.remote.transport, true
}

// remoteHosts reads the remote runtime's hosts, named in its domain.
func (h *Host) remoteHosts(ctx context.Context) ([]HostState, error) {
	snapshot, err := h.remote.client(ctx).Hosts(false)
	if err != nil {
		return nil, err
	}
	var out []HostState
	for _, s := range snapshot.Hosts {
		var cause AvailabilityCause
		if s.AvailabilityCause != nil {
			cause = AvailabilityCause(*s.AvailabilityCause)
		}
		out = append(out, HostState{Host: h.Name + "/" + s.Host, Base: s.Base, Up: s.Up, Why: s.Why, Installed: int(s.Installed), Resident: s.Resident,
			Servable: s.Servable, Hosted: s.Hosted, Wire: s.Wire, Credential: s.Credential, DeclaredBy: s.DeclaredBy, Profiles: s.Profiles, Domain: h.Name, AvailabilityCause: cause, Engines: s.Engines,
			Residents: residentsOf(fromWireResidents(s.Residents), s.Resident)})
	}
	return out, nil
}

// fromWireResidents reads a remote runtime's resident details; a timestamp
// that does not parse is left out.
func fromWireResidents(in []wire.ResidentModel) []ResidentModel {
	var out []ResidentModel
	for _, m := range in {
		model := ResidentModel{Model: m.Model, Cards: m.Cards, Bytes: m.Bytes, LoadedBy: m.LoadedBy, LoadReason: m.LoadReason}
		if at, err := time.Parse(time.RFC3339Nano, m.LastUsed); err == nil {
			model.LastUsed = at
		}
		if at, err := time.Parse(time.RFC3339Nano, m.UnloadAt); err == nil {
			model.UnloadAt = at
		}
		out = append(out, model)
	}
	return out
}

// remoteOffer asks the remote runtime's own router@1 Offer.
func (h *Host) remoteOffer(ctx context.Context, request wire.OfferRequest) (wire.OfferSnapshot, error) {
	return h.remote.client(ctx).Offer(request)
}

var errPairedOfferWait = errors.New("router: waiting for the paired Offer ended")

type pairedOfferCompletion struct {
	answer   wire.OfferSnapshot
	err      error
	finished time.Time
}

type pairedOfferWork struct {
	done    chan struct{}
	receipt atomic.Pointer[pairedOfferCompletion]
}

// Await keeps a timely completed reply over the wait's expiration, including
// an authenticated refusal or an ordinary transport error. Only expiration
// of the actual local wait can authorize a cached-age fallback.
func awaitPairedOffer(ctx context.Context, work *pairedOfferWork) (wire.OfferSnapshot, error) {
	select {
	case <-work.done:
	case <-ctx.Done():
	}
	result := work.receipt.Load()
	if result == nil {
		return wire.OfferSnapshot{}, errors.Join(errPairedOfferWait, ctx.Err())
	}
	if deadline, ok := ctx.Deadline(); ok && !result.finished.Before(deadline) {
		return wire.OfferSnapshot{}, errors.Join(errPairedOfferWait, context.DeadlineExceeded)
	}
	return result.answer, result.err
}

// readPairedOffer keeps reciprocal or timed-out calls from duplicating the
// same outgoing occurrence. A late reply cannot reach the paired projection.
func (r *Router) readPairedOffer(ctx context.Context, h *Host, request wire.OfferRequest) (wire.OfferSnapshot, error) {
	if err := ctx.Err(); err != nil {
		return wire.OfferSnapshot{}, errors.Join(errPairedOfferWait, err)
	}
	key := surveyKey(h)
	r.mu.Lock()
	if work := r.pairedOffers[key]; work != nil && work.receipt.Load() == nil {
		r.mu.Unlock()
		return wire.OfferSnapshot{}, errPeerSurveyInProgress
	}
	if r.pairedOffers == nil {
		r.pairedOffers = map[surveySourceKey]*pairedOfferWork{}
	}
	work := &pairedOfferWork{done: make(chan struct{})}
	r.pairedOffers[key] = work
	r.mu.Unlock()
	go func() {
		var answer wire.OfferSnapshot
		err := ctx.Err()
		if err == nil {
			answer, err = h.remoteOffer(ctx, request)
		}
		// Deliver the completed response before taking the Router lock to
		// release ownership. The lock cannot turn a refusal into a timeout.
		work.receipt.Store(&pairedOfferCompletion{answer: answer, err: err, finished: time.Now()})
		close(work.done)
		r.mu.Lock()
		if r.pairedOffers[key] == work {
			delete(r.pairedOffers, key)
		}
		r.mu.Unlock()
	}()
	return awaitPairedOffer(ctx, work)
}

// sharedReasoning is the reasoning both kept and another alias of the same
// name take: the efforts in both, budgets when both take them, and the
// default effort when both state the same one. Nil when either states none.
func sharedReasoning(kept *ReasoningSupport, other *ModelCapabilities) *ReasoningSupport {
	if kept == nil || other == nil || other.Reasoning == nil {
		return nil
	}
	out := &ReasoningSupport{Budget: kept.Budget && other.Reasoning.Budget}
	for _, effort := range kept.Efforts {
		if slices.Contains(other.Reasoning.Efforts, effort) {
			out.Efforts = append(out.Efforts, effort)
		}
	}
	if d, o := kept.DefaultEffort, other.Reasoning.DefaultEffort; d != nil && o != nil && *d == *o && slices.Contains(out.Efforts, *d) {
		v := *d
		out.DefaultEffort = &v
	}
	return out
}
