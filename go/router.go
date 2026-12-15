// Package router answers three questions about the model hosts already running
// on one machine, and nothing else.
//
//	what models exist here, under every name they are known by
//	which host holds which, and what that costs
//	given a request, which host should serve it
//
// It hosts no model, ships no chat client and renders no interface. The three
// measurements it is built on say why. Consolidating three models into one host
// saved 0.30 GB of 42.87 and turned one failed load from a 33% loss into a 100%
// one; not loading the same model twice saved 22.52 GB with every host left
// exactly where it was; and four hosts name the same weights four ways with no
// overlap, so the resolution cannot live in any of them.
package router

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	programidentity "github.com/openabstractions/abstraction-identity"
	"unicode/utf8"

	"github.com/openabstractions/abstraction-model/identity"
)

type snapshot struct {
	at      time.Time
	heldGen uint64
	// hostsGen is the host roster the survey read; an older one than the
	// router's means a survey of the newer roster follows.
	hostsGen uint64
	hosts    []HostState
	families []Family
	// Offers have their own freshness proof and never enter route selection.
	offeredFamilies []Family
	offersCurrent   func() bool
	pick            map[string]map[string]string
	// profiles holds, per host and model name, the profiles the host's own
	// metadata reports; a name absent here is judged by its host's profiles.
	profiles map[string]map[string][]string
	// holders is who holds this machine's accelerator memory, read from the
	// resource table (residency.go); holdersWhy says why it is empty.
	holders    []Holder
	holdersWhy string
	// aliasFamily is the family each host name resolved to at survey time,
	// by descriptor or by the alias itself. A request naming one of those
	// names reaches the same family it was catalogued under.
	aliasFamily map[string]string
	// unstaged contains native recipe models whose storage evidence is incomplete.
	unstaged map[string]map[string]bool
	// offerable is the host occurrence's admitted state read by passive observers.
	offerable map[surveySourceKey]bool
}

func (s snapshot) installed(host, model string) bool { return !s.unstaged[host][model] }

// familyOf is the family a request's model name belongs to: the one this survey
// catalogued that name under, or what the name itself says.
func (s snapshot) familyOf(name string) string {
	if fam := s.aliasFamily[strings.ToLower(name)]; fam != "" {
		return fam
	}
	return identity.Family(name)
}

type Router struct {
	// OnSourceRead reports a committed explicit source read or a demand read
	// that recovers a previously unanswered source. Its argument is false for
	// an incomplete reading. Set it before using the Router.
	OnSourceRead func(complete bool)

	// ReadingEvery bounds a local or answering paired host's cached reading.
	// Set it before using the Router; zero uses DefaultReadingEvery.
	ReadingEvery time.Duration

	// surveyClient is immutable after construction and applies only to this
	// router's local host reads. Nil retains the ordinary shared client.
	// listedRates holds the per-token prices hosted listings stated.
	listedRates listedRateBook

	surveyClient  *http.Client
	hostsMu       sync.Mutex
	hosts         []*Host
	modalityEpoch string
	heldMu        sync.Mutex
	// held is what the storage inventory says this machine holds, whatever any
	// host serves (held.go).
	held    []HeldObject
	heldGen atomic.Uint64
	// heldDemand is told each time a survey is asked for (SetHeldDemand).
	heldDemand atomic.Pointer[func()]
	// heldRead reads the stores again for a fresh model catalogue read
	// (SetHeldRead).
	heldRead atomic.Pointer[func(context.Context)]
	// lifetime is the owner's lifetime for surveys no caller asked for.
	lifetime atomic.Pointer[context.Context]
	// listGate is waited on by every model list read (SetListGate).
	listGate    atomic.Pointer[func(context.Context) error]
	residencyMu sync.Mutex
	// residency is where this router reads who holds the card (residency.go).
	residency           *residencyOccurrence
	mu                  sync.Mutex
	snap                snapshot
	familyTitleLookup   func(string) string
	modelOffers         *modelOffersSource
	failedSurveySources map[surveySourceKey]bool
	// Each exact owner lifetime shares one flight. The nil key represents
	// the ordinary, unscoped survey. Guarded by mu.
	flights         map[*surveyLifetime]*surveyFlight
	hostReads       map[hostReadOccurrence]*hostSurveyWork
	pairedOffers    map[surveySourceKey]*pairedOfferWork
	credentialEpoch map[string]uint64
	// surveyGen numbers each survey as it starts and snapGen is the number of
	// the survey whose snapshot is committed: an older survey that finishes
	// later never replaces a newer snapshot. hostsGen counts SetHosts calls;
	// a survey started before the latest one is never joined. Guarded by mu.
	surveyGen, snapGen, hostsGen uint64
	// cadence holds each host's last observation and attempt (survey.go).
	cadence cadence
	asked   []Ask
	apply   Applier
	// standing ranks competing hosted servers for one caller
	// (hosted_standing.go). Guarded by mu.
	standing HostedStandingReader
	// observers are ObserveOffer's shared readings and renewal (observe.go).
	observers offerObservers
	// hostsObservers are ObserveHosts' gate and epoch (observe_hosts.go).
	hostsObservers hostsObservers
	// lateLogged names the servers whose first late reading was logged.
	// Guarded by mu.
	lateLogged map[string]bool
	// self reports a local server base address this router's own runtime
	// answers at (SetSelf); nil when it answers at none.
	self atomic.Pointer[func(base string) bool]
}

// WhySelf is the why of a local host whose address is the runtime's own
// window: the router does not read it, and it reads up=false (inference
// ruling 39: the standard-port window on 127.0.0.1:11434).
const WhySelf = "self"

// SetSelf names the local server addresses this router's own runtime answers
// at now. A local host whose base self reports is not read: it reads
// up=false with why WhySelf, since no other server can listen there. Nil
// clears it.
func (r *Router) SetSelf(self func(base string) bool) {
	if self == nil {
		r.self.Store(nil)
		return
	}
	r.self.Store(&self)
}

func (r *Router) isSelf(base string) bool {
	self := r.self.Load()
	return self != nil && base != "" && (*self)(base)
}

// Hosts are the hosts this router reads, in preference order.
func (r *Router) Hosts() []*Host {
	r.hostsMu.Lock()
	defer r.hostsMu.Unlock()
	return append([]*Host(nil), r.hosts...)
}

// SetHosts replaces the hosts this router reads, for a service whose host
// configuration changed while it runs. The last survey's inventory stays
// readable until the next Survey, and Route considers only the new hosts.
func (r *Router) SetHosts(hosts ...*Host) {
	r.mu.Lock()
	r.hostsMu.Lock()
	prior := r.hosts
	r.hosts = append([]*Host(nil), hosts...)
	r.hostsGen++
	hostsGen := r.hostsGen
	r.hostsMu.Unlock()
	r.snap.offeredFamilies, r.snap.offersCurrent = nil, nil
	if len(r.failedSurveySources) != 0 {
		retained := make(map[surveySourceKey]bool)
		for _, h := range hosts {
			if h == nil {
				continue
			}
			key := surveyKey(h)
			if r.failedSurveySources[key] {
				retained[key] = true
			}
		}
		r.failedSurveySources = retained
	}
	// A pairing or declaration change resets every host's cadence.
	r.cadence.reset(hostsGen)
	r.invalidatePairedOffers(prior, hosts)
	for name := range r.credentialEpoch {
		if !slices.ContainsFunc(hosts, func(h *Host) bool { return h != nil && h.Name == name }) {
			delete(r.credentialEpoch, name)
		}
	}
	r.mu.Unlock()
	r.renew()
	r.hostsAdvanced()
}

func New(hosts ...*Host) *Router { return &Router{hosts: hosts} }

// SetLifetime gives the router its owner's lifetime. A survey a host change
// overtook is followed at once by one of the newer roster under it, sharing
// no caller's context values.
func (r *Router) SetLifetime(ctx context.Context) { r.lifetime.Store(&ctx) }

// NewWithHTTPClient constructs a router whose local listing, residency and
// metadata reads use the caller's client. It preserves that client's transport,
// redirect policy and the survey's request context. Configure only this
// instance; New and the package's default client retain their behavior.
// A supplied-client flight also keeps the creating caller's earlier deadline.
func NewWithHTTPClient(client *http.Client, hosts ...*Host) *Router {
	r := New(hosts...)
	r.surveyClient = client
	return r
}

// SetFamilyTitleLookup supplies catalogue display titles. Configure it before
// the first survey. An empty or unsafe title leaves the family name available
// as the consumer's fallback. The lookup never participates in routing.
func (r *Router) SetFamilyTitleLookup(lookup func(string) string) {
	r.mu.Lock()
	r.familyTitleLookup = lookup
	r.mu.Unlock()
}

type modelOffersSource func(context.Context, []*Host, []HeldObject) ([]ModelEngine, func() bool, error)

// SetModelOffersSource supplies model offers from the Registry owner for this Router.
// A survey calls the source without Router locks. Its freshness predicate reads
// only published in-process state and may be checked during publication.
func (r *Router) SetModelOffersSource(read func(context.Context, []*Host, []HeldObject) ([]ModelEngine, func() bool, error)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.snap.offeredFamilies, r.snap.offersCurrent = nil, nil
	r.modelOffers = nil
	if read != nil {
		source := modelOffersSource(read)
		r.modelOffers = &source
	}
}

func (r *Router) familyTitle(family string) string {
	r.mu.Lock()
	lookup := r.familyTitleLookup
	r.mu.Unlock()
	if lookup == nil {
		return ""
	}
	title := strings.TrimSpace(lookup(family))
	if len(title) > 128 || !utf8.ValidString(title) || strings.IndexFunc(title, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 || titleDigest.MatchString(title) {
		return ""
	}
	return title
}

// A title is display text within router.thrift's 128-byte wire bound.
// Content hashes and commits retain the consumer's plain family fallback.
var titleDigest = regexp.MustCompile(`(?i)[0-9a-f]{16,}|(?:^|[\\/:])sha256[-:]`)

// hostRead is what one survey read from one host.
type hostRead struct {
	state     HostState
	installed []string
	resident  []string
	profiles  map[string][]string
	contexts  map[string]modelContext
	// capabilities holds each name's capabilities in source order
	// (surveyedCapabilities).
	capabilities map[string]*ModelCapabilities
	// domain holds the hosts a remote runtime reports.
	domain []HostState
}

// Survey reads every host once, in parallel, through the shared survey
// flight (freshSurvey). It is the only thing here that touches a host, and it
// only reads.
func (r *Router) Survey() {
	_ = r.SurveyContext(context.Background())
}

// SurveyContext reads every host once for one caller, joining a survey of
// every host already in flight for the same lifetime. Cancellation reaches
// each listing request and leaves the previous snapshot intact.
func (r *Router) SurveyContext(ctx context.Context) error {
	return r.freshSurvey(ctx)
}

type demandSurveyKey struct{}
type remoteSurveyKey struct{}

var errPeerSurveyInProgress = errors.New("router: paired survey already depends on this source")

type surveyReadKey struct{}

// The composition passes this opaque token under the exact Router instance.
// Its context supplies only the owner lifetime and the exact private scope
// used by the local transport.
type surveyLifetime = struct{ context.Context }

const (
	surveySourceUnobserved uint32 = iota
	surveySourceUnanswered
	surveySourceAnswered
)

func noteSurveySourceRead(ctx context.Context, answered bool) {
	if read, ok := ctx.Value(surveyReadKey{}).(*atomic.Uint32); ok {
		recordSurveySourceRead(read, answered)
	}
}

func recordSurveySourceRead(read *atomic.Uint32, answered bool) {
	if answered {
		read.Store(surveySourceAnswered)
	} else {
		read.Store(surveySourceUnanswered)
	}
}

// readHost reads one host: its listing, residency, profiles and contexts,
// or why it could not. Only the authoritative listing or native Describe
// carries the source observation. Supplemental calls keep the plain context.
func (r *Router) readHost(ctx context.Context, h *Host, sourceRead *atomic.Uint32) hostRead {
	if r.surveyClient != nil && !h.Hosted {
		ctx = context.WithValue(ctx, surveyHTTPClientKey{}, r.surveyClient)
	}
	primary := ctx
	if sourceRead != nil {
		primary = context.WithValue(ctx, surveyReadKey{}, sourceRead)
	}
	finishListing := func(answered bool) {
		if sourceRead != nil && sourceRead.Load() != surveySourceUnobserved {
			// A listing can require several reads. Its completed result,
			// not any intermediate success, determines source health.
			recordSurveySourceRead(sourceRead, answered)
		}
	}
	s := HostState{Host: h.Name, Base: h.Base, Servable: h.Servable(), Hosted: h.Hosted, Wire: h.Wire, Credential: h.Credential, DeclaredBy: h.DeclaredBy,
		Profiles: h.HostProfiles(), Domain: h.Domain, Engines: h.Engines, Paired: h.IsPaired(),
		ListPending: h.ListPending != nil && h.ListPending()}
	if h.Hosted {
		if why := h.UnavailableReasonContext(ctx); why != "" {
			s.Servable, s.Why, s.AvailabilityCause = false, why, AvailabilityConfiguration
			return hostRead{state: s}
		}
		// A paired runtime's listing and its host list share one 15 s budget.
		remoteDeadline := time.Now().Add(15 * time.Second)
		installed, listed, why, cause := r.readHosted(primary, h)
		finishListing(why == "")
		if why != "" {
			s.Why = why
			s.AvailabilityCause = cause
			return hostRead{state: s}
		}
		s.Up, s.Installed = true, len(installed)
		out := hostRead{state: s, installed: installed}
		// A provider's listing carries the context window and media it
		// reports for each model, completed from the hosted catalogue.
		out.contexts, out.profiles = hostedMetadata(h, installed, listed)
		r.listedRates.note(h.Name, listed.rates, time.Now())
		out.capabilities = surveyedCapabilities(h, installed, h.reportedCapabilities(ctx, installed), listed.capabilities)
		// A remote runtime's listing carries the context its own
		// router reports for each name (remote.go).
		if h.modelContexts != nil {
			out.contexts = h.modelContexts(ctx, h, installed)
		}
		// A remote runtime's listing carries the profiles its own
		// router reports for each name.
		if h.modelProfiles != nil {
			out.profiles = h.modelProfiles(ctx, h, installed)
		}
		if h.remote != nil {
			remoteCtx, cancel := context.WithDeadline(ctx, remoteDeadline)
			defer cancel()
			if domain, err := h.remoteHosts(remoteCtx); err == nil {
				out.domain = domain
			}
			// The remote's own router says which of its names are loaded.
			out.resident = h.remote.residentNames()
			out.state.Resident = out.resident
		}
		return out
	}
	if r.isSelf(h.Base) {
		s.Why, s.AvailabilityCause = WhySelf, AvailabilityConfiguration
		return hostRead{state: s}
	}
	listingCtx := primary
	if h.native != nil {
		listingCtx = ctx
	}
	if h.installed == nil {
		// A declaration-only host has no listing route. It reads as down
		// with its reason instead of failing the survey.
		finishListing(false)
		s.Why, s.AvailabilityCause = "engine:unlisted:"+h.Name, AvailabilityConfiguration
		return hostRead{state: s}
	}
	installed, err := h.installed(listingCtx, h)
	if h.native == nil {
		finishListing(err == nil)
	}
	if err != nil {
		s.Why = err.Error()
		s.AvailabilityCause = causeOf(err)
		if h.Wire != WireNative && h.Wire != WireRemote && errors.Is(err, programidentity.ErrNotProven) {
			s.Why = "engine:unverified:" + h.Name
			s.AvailabilityCause = AvailabilityConfiguration
		}
		return hostRead{state: s}
	}
	if why := h.UnavailableReasonContext(ctx); why != "" {
		// The host's models stay listed, not servable, with its reason; it
		// is not asked for residency.
		s.Servable, s.Why, s.AvailabilityCause, s.Installed = false, why, AvailabilityConfiguration, len(installed)
		return hostRead{state: s, installed: installed, profiles: h.declaredProfiles(installed),
			capabilities: surveyedCapabilities(h, installed, nil, nil)}
	}
	s.Up, s.Installed = true, len(installed)
	if h.surveyReady != nil && !h.surveyReady() {
		return hostRead{state: s, installed: installed, profiles: h.declaredProfiles(installed),
			capabilities: surveyedCapabilities(h, installed, nil, nil)}
	}
	// Residency is read separately: a host without a residency route,
	// or one that is briefly unreachable on that route alone, still has
	// its installed list. Resident stays unset and Why names what
	// failed; the installed list is not discarded for it.
	var resident []string
	var details []ResidentModel
	residentCtx := ctx
	if h.native != nil {
		residentCtx = primary
	}
	if h.residentDetail != nil {
		resident, details, err = h.residentDetail(residentCtx, h)
	} else if h.resident != nil {
		resident, err = h.resident(residentCtx, h)
	} else {
		err = errors.New("engine:no_residency:" + h.Name)
	}
	if err != nil {
		s.Why = err.Error()
		read := hostRead{state: s, installed: installed, profiles: h.declaredProfiles(installed),
			capabilities: surveyedCapabilities(h, installed, h.reportedCapabilities(ctx, installed), nil)}
		// A native provider reports the context each conversation gets
		// without proving residency (ReportContexts).
		if h.native != nil && h.modelContexts != nil {
			read.contexts = h.modelContexts(ctx, h, installed)
		}
		return read
	}
	s.Resident = resident
	s.Residents = residentsOf(details, resident)
	var profiles map[string][]string
	var contexts map[string]modelContext
	modelNames := append(slices.Clone(installed), resident...)
	if h.modelMetadata != nil {
		metadata := h.modelMetadata(ctx, h, modelNames)
		profiles = make(map[string][]string, len(metadata))
		contexts = make(map[string]modelContext, len(metadata))
		for name, observed := range metadata {
			profiles[name] = observed.profiles
			contexts[name] = observed.context
		}
	} else {
		if h.modelProfiles != nil {
			profiles = h.modelProfiles(ctx, h, modelNames)
		}
		if h.modelContexts != nil {
			contexts = h.modelContexts(ctx, h, modelNames)
		}
	}
	// A declaration that names its models per profile outranks what
	// the host's own metadata reports.
	if declared := h.declaredProfiles(modelNames); declared != nil {
		profiles = declared
	}
	return hostRead{state: s, installed: installed, resident: resident, profiles: profiles, contexts: contexts,
		capabilities: surveyedCapabilities(h, modelNames, h.reportedCapabilities(ctx, modelNames), nil)}
}

// residentsOf keeps the details whose model is one of resident, one per
// model, at most 256 (router.thrift HostState.residents), each within
// ResidentModel's bounds: a model name of 1..256 bytes and at most 64 cards
// of 1..64 bytes. A detail past them is display data and is left out.
func residentsOf(details []ResidentModel, resident []string) []ResidentModel {
	var out []ResidentModel
	for _, d := range details {
		if len(out) == 256 {
			break
		}
		if d.Model == "" || len(d.Model) > 256 || !slices.Contains(resident, d.Model) || slices.ContainsFunc(out, func(o ResidentModel) bool { return o.Model == d.Model }) {
			continue
		}
		var cards []string
		for _, card := range d.Cards {
			if len(cards) < 64 && card != "" && len(card) <= 64 {
				cards = append(cards, card)
			}
		}
		d.Cards = cards
		out = append(out, d)
	}
	return out
}

// reportedCapabilities are the facts h's owner reports for names, or none.
func (h *Host) reportedCapabilities(ctx context.Context, names []string) map[string]*ModelCapabilities {
	if h.modelCapabilities == nil {
		return nil
	}
	return h.modelCapabilities(ctx, h, names)
}

// survey reads the admitted hosts in parallel, carrying forward the other
// observations, and commits only for the current host generation.
func (r *Router) survey(ctx context.Context, flight *surveyFlight, onSourceRead func(bool)) error {
	if err := flight.contextErr(ctx); err != nil {
		return err
	}
	gen, hostsGen, hosts, now := flight.gen, flight.hostsGen, flight.hosts, flight.started
	reads := make([]hostRead, len(hosts))
	late := make([]bool, len(hosts))
	oldest := now
	var sourceReads []uint32
	if onSourceRead != nil {
		sourceReads = make([]uint32, len(hosts))
	}
	work := make([]*hostSurveyWork, len(hosts))
	readCtx, cancel := ctx, func() {}
	hostCtx := ctx
	if flight.demand {
		readCtx, cancel = context.WithDeadline(ctx, flight.readDeadline)
		// A reader's deadline ends its wait, and the host reads go on
		// within the survey's own bound, so a late reading can commit.
		var cancelHosts context.CancelFunc
		hostCtx, cancelHosts = context.WithDeadline(context.WithoutCancel(ctx), flight.started.Add(freshSurveyBound))
		stop := func() bool { return false }
		if flight.scope != nil {
			stop = context.AfterFunc(flight.scope, cancelHosts)
		}
		defer func() {
			go func() {
				for _, w := range work {
					if w != nil {
						<-w.done
					}
				}
				stop()
				cancelHosts()
			}()
		}()
	}
	defer cancel()
	started := make([]bool, len(hosts))
	readAt := make([]time.Time, len(hosts))
	for i, h := range hosts {
		if !flight.selected[i] {
			reads[i] = flight.previous[i].read
			continue
		}
		work[i], started[i] = r.startHostSurvey(hostCtx, h, flight, onSourceRead != nil)
		late[i] = work[i] == nil
		if flight.remote && late[i] && h.remote != nil && readCtx.Err() == nil {
			return errPeerSurveyInProgress
		}
	}
	for i, candidate := range work {
		if candidate == nil {
			continue
		}
		waitCtx, cancelWait := readCtx, func() {}
		if flight.demand && (hosts[i].IsPaired() || hosts[i].Hosted) {
			// A server on another computer holds the list back for at
			// most the bound of one call to one provider.
			waitCtx, cancelWait = context.WithDeadline(readCtx, flight.started.Add(residentReadBudget))
		}
		ready := false
		select {
		case <-candidate.done:
			ready = true
		case <-waitCtx.Done():
			select {
			case <-candidate.done:
				ready = true
			default:
			}
		}
		cancelWait()
		late[i] = !ready || !candidate.complete
		if !late[i] {
			reads[i], readAt[i] = candidate.read, candidate.started
			if sourceReads != nil {
				sourceReads[i] = candidate.source
			}
		}
	}
	if err := flight.contextErr(ctx); err != nil {
		return err
	}
	// A late server with an earlier reading keeps it. A late server with no
	// reading stands as an outage, and the servers that answered are
	// committed. A read in which no server answered leaves the committed
	// snapshot in place.
	unobserved := len(hosts) != 0
	var unanswered []string
	for i, h := range hosts {
		if late[i] && flight.previous[i].read.state.Host == "" {
			unanswered = append(unanswered, h.Name)
		} else {
			unobserved = false
		}
		if late[i] {
			flight.readIncomplete = true
			reads[i] = flight.previous[i].read
			if reads[i].state.Host == "" {
				reads[i].state = HostState{Host: h.Name, Base: h.Base, Wire: h.Wire, Hosted: h.Hosted, Paired: h.IsPaired(),
					ListPending: h.ListPending != nil && h.ListPending(),
					DeclaredBy:  h.DeclaredBy, Why: context.DeadlineExceeded.Error(), AvailabilityCause: AvailabilityTransportUnavailable}
			}
		}
		at := readAt[i]
		if late[i] || !flight.selected[i] {
			at = flight.previous[i].readAt
		}
		if !at.IsZero() && at.Before(oldest) {
			oldest = at
		}
	}

	// The storage inventory's descriptors are the model identity. A host's
	// model is matched to one by the store's own naming (held.go); a model no
	// descriptor names keeps the host's alias as its family, and the family
	// says so.
	held, heldGen := r.heldView()
	prov := index(held)
	// A recipe that names its files by hash is installed only while storage
	// holds hashed evidence of every one of them, whoever declared it. A
	// recipe naming inventory objects (store and object) keeps its own owner's
	// account of installation. A declared native host with hash-named recipes
	// and none installed has no engine here: it is listed unavailable and
	// offers nothing.
	complete := completeEngineModels(held, hosts, true)
	unstaged := map[string]map[string]bool{}
	recipeHost := map[string]bool{}
	for _, host := range hosts {
		if host.Wire != WireNative || host.Hosted {
			continue
		}
		unstaged[host.Name] = map[string]bool{}
		for _, object := range host.EngineObjects {
			if object.Digest == "" || object.Object != "" {
				continue
			}
			recipeHost[host.Name] = true
			for _, engine := range object.Engines {
				if !complete[host][engine.Model] {
					unstaged[host.Name][engine.Model] = true
				}
			}
		}
	}
	cadenceReads := reads
	if len(recipeHost) != 0 {
		// Cadence keeps the raw listing. The next survey applies the
		// inventory evidence it sees then, even when it kept this read.
		reads = slices.Clone(reads)
	}
	for i, h := range hosts {
		if !recipeHost[h.Name] {
			continue
		}
		keep := func(names []string) []string {
			return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return unstaged[h.Name][name] })
		}
		reads[i].installed, reads[i].resident = keep(reads[i].installed), keep(reads[i].resident)
		reads[i].state.Installed = len(reads[i].installed)
		if len(reads[i].installed) == 0 && len(reads[i].resident) == 0 {
			reads[i].state.Up, reads[i].state.Servable, reads[i].state.Resident, reads[i].state.Residents = false, false, nil, nil
			reads[i].state.Why = "engine:not_installed:" + h.Name
			reads[i].state.AvailabilityCause = AvailabilityConfiguration
		}
	}
	// A family lists one alias per server and name. Two servers serving the
	// same name are two entries, each carrying its own server's residency and
	// context; a request naming that name still reaches the family once.
	type served struct {
		host int
		name string
	}
	byFamily := map[string]map[served]*Alias{}
	pick := map[string]map[string]string{}
	profiles := map[string]map[string][]string{}
	aliasFamily := map[string]string{}
	for i, h := range hosts {
		if reads[i].profiles != nil {
			profiles[h.Name] = reads[i].profiles
		}
		note := func(name string, resident bool) {
			// The host's declared object association outranks a match by
			// name: it says which stored object the name is.
			fam, declared := prov.servedFamily(h, name)
			if !declared {
				fam, declared = prov.familyOf(name)
			}
			if !declared {
				fam = identity.Family(name)
			}
			if fam == "" {
				return
			}
			aliasFamily[strings.ToLower(name)] = fam
			names := byFamily[fam]
			if names == nil {
				names = map[served]*Alias{}
				byFamily[fam] = names
			}
			key := served{host: i, name: name}
			if a, seen := names[key]; seen {
				// The same server lists a resident name again as installed.
				a.Resident = a.Resident || resident
			} else {
				context := reads[i].contexts[name]
				output := context.output
				if output <= 0 {
					output = max(h.OutputLimits[name], 0)
				}
				aliasProfiles, reported := reads[i].profiles[name]
				if h.Hosted && !reported {
					// Publish the inherited profiles while retaining their absence
					// in the routing map. Pick checks the current host profiles.
					aliasProfiles = slices.Clone(reads[i].state.Profiles)
				}
				names[key] = &Alias{Host: h.Name, Name: name, Resident: resident, Servable: reads[i].state.Servable, Hosted: h.Hosted, Profiles: aliasProfiles, ContextLength: context.maximum, EffectiveContextLength: context.effective,
					Capabilities: cloneCapabilities(reads[i].capabilities[name]), OutputLength: output}
			}
			if pick[fam] == nil {
				pick[fam] = map[string]string{}
			}
			// A host carries several builds of one family — a plain file, an MTP
			// variant, an NPU recipe. A build it already holds wins, because
			// loading a second build of a model the host has in memory is the
			// waste this exists to stop; otherwise the host's own order decides.
			if _, taken := pick[fam][h.Name]; !taken || resident {
				pick[fam][h.Name] = name
			}
		}
		for _, name := range reads[i].resident {
			note(name, true)
		}
		for _, name := range reads[i].installed {
			note(name, false)
		}
	}

	families := make([]Family, 0, len(byFamily))
	for fam, names := range byFamily {
		keys := make([]served, 0, len(names))
		for key := range names {
			keys = append(keys, key)
		}
		// By name, then by the servers' preference order.
		sort.Slice(keys, func(i, j int) bool {
			if keys[i].name != keys[j].name {
				return keys[i].name < keys[j].name
			}
			return keys[i].host < keys[j].host
		})
		f := Family{Family: fam}
		for _, key := range keys {
			f.Names = append(f.Names, *names[key])
		}
		families = append(families, f)
	}
	sort.Slice(families, func(i, j int) bool { return families[i].Family < families[j].Family })
	// What the machine holds is the other half of the answer: a store's model
	// that no host serves is still on this machine, and an application asking
	// what exists here is owed it.
	families = prov.compose(families)
	families = composeEngineGuide(families, held, hosts)
	for i := range families {
		families[i].Title = r.familyTitle(families[i].Family)
	}

	holders, why := r.surveyHolders(readCtx, flight.priorHolders, flight.priorHoldersWhy)
	if err := flight.contextErr(ctx); err != nil {
		return err
	}
	var offeredFamilies []Family
	var offersCurrent func() bool
	if flight.modelOffers != nil {
		// Offers supplement the completed inventory. Use the existing Router
		// reply margin to leave time for ordinary inventory publication.
		deadline, _ := ctx.Deadline() // joinSurvey always sets the flight deadline.
		offersCtx, cancel := context.WithDeadline(ctx, deadline.Add(-observeReplyMargin))
		if offersCtx.Err() == nil {
			associations, current, err := (*flight.modelOffers)(offersCtx, hosts, held)
			if err == nil && offersCtx.Err() == nil && current != nil && len(associations) != 0 {
				offeredFamilies = composeOfferedFamilies(families, aliasFamily, associations, r.familyTitle)
				offersCurrent = current
			}
		}
		cancel()
	}
	states := make([]HostState, 0, len(reads))
	offerable := make(map[surveySourceKey]bool, len(hosts))
	for i, h := range hosts {
		offerable[surveyKey(h)] = reads[i].state.Servable
		states = append(states, reads[i].state)
		states = append(states, reads[i].domain...)
	}

	r.mu.Lock()
	select {
	case <-flight.scopeDone:
		r.mu.Unlock()
		return flight.scope.Err()
	default:
	}
	if err := ctx.Err(); err != nil {
		r.mu.Unlock()
		return err
	}
	// A survey a host change overtook shows a true state from after the
	// question of every reader that joined it, and answers them. Routing
	// never reads it: a survey of the newer roster follows at once.
	stale := gen > r.snapGen && hostsGen != r.hostsGen && !(flight.demand && unobserved)
	committed := gen > r.snapGen && hostsGen == r.hostsGen && !(flight.demand && unobserved)
	hostsChanged := false
	sourceEvent := false
	sourceComplete := false
	if stale {
		flight.overtaken = &snapshot{at: oldest, heldGen: heldGen, hostsGen: hostsGen, hosts: states, families: families, pick: pick, profiles: profiles,
			aliasFamily: aliasFamily, holders: holders, holdersWhy: why, unstaged: unstaged, offerable: offerable}
	}
	if committed {
		r.snap = snapshot{at: oldest, heldGen: heldGen, hostsGen: hostsGen, hosts: states, families: families, pick: pick, profiles: profiles,
			aliasFamily: aliasFamily, holders: holders, holdersWhy: why, unstaged: unstaged, offerable: offerable}
		if flight.modelOffers == r.modelOffers && offersCurrent != nil && offersCurrent() {
			r.snap.offeredFamilies, r.snap.offersCurrent = offeredFamilies, offersCurrent
		}
		r.snapGen = gen
		hostsChanged = r.hostsCommitted(r.snap)
		for _, name := range unanswered {
			if !r.lateLogged[name] {
				if r.lateLogged == nil {
					r.lateLogged = map[string]bool{}
				}
				r.lateLogged[name] = true
				slog.Info("router listed the servers that answered; a server has not answered yet", "host", name)
			}
		}
		for i, h := range hosts {
			if late[i] {
				if started[i] {
					r.cadence.noteLate(h, reads[i], gen, hostsGen, now)
				}
			} else if flight.selected[i] {
				r.cadence.record(h, cadenceReads[i], gen, hostsGen, readAt[i])
			}
		}
		if onSourceRead != nil {
			outsideRead := flight.demand || flight.explicit > 0
			observed, recovered := r.recordSurveySources(hosts, sourceReads, outsideRead)
			sourceComplete = observed && !flight.readIncomplete && len(r.failedSurveySources) == 0
			sourceEvent = flight.explicit > 0 && observed || flight.demand && recovered && sourceComplete
		}
	}
	if onSourceRead != nil {
		// Source events and the callers that joined are settled together.
		// A later explicit caller must start a fresh read of its own.
		r.forgetSurveyFlight(flight)
	}
	r.mu.Unlock()
	if committed {
		r.renew()
	}
	if flight.demand && (committed || unobserved) {
		for i, h := range hosts {
			if late[i] && work[i] != nil {
				go r.commitLateReading(context.WithoutCancel(ctx), h, work[i], flight)
			}
		}
	}
	if stale {
		// The newer roster's survey is shared by every reader, so it runs
		// under the router's own lifetime and carries no caller's values.
		// Without one, the next reader starts it.
		if lifetime := r.lifetime.Load(); lifetime != nil {
			go func() { _, _ = r.joinSurvey(*lifetime, true) }()
		}
	}
	if hostsChanged {
		r.hostsAdvanced()
	}
	if sourceEvent {
		onSourceRead(sourceComplete)
	}
	return nil
}

// freshSurveyBound limits one shared survey. Each
// caller waits only as long as its own context allows; the survey itself
// finishes within this bound and its result serves every caller that joined
// it.
const freshSurveyBound = 30 * time.Second

// SurveyBound is how long one shared survey may take.
const SurveyBound = freshSurveyBound

type surveyFlight struct {
	done        chan struct{}
	err         error
	waiters     int // callers still waiting; guarded by Router.mu
	cancel      context.CancelFunc
	modelOffers *modelOffersSource
	// The roster and its generations are fixed at flight admission.
	full                  bool
	gen                   uint64
	hostsGen              uint64
	hosts                 []*Host
	scope                 *surveyLifetime
	scopeDone             <-chan struct{}
	selected              []bool
	previous              []cachedRead
	started, readDeadline time.Time
	demand                bool
	remote                bool
	readIncomplete        bool            // set by the survey before closing done
	overtaken             *snapshot       // the reading of a roster SetHosts replaced, set before done
	priorRead             <-chan struct{} // a displaced generation still owns this source
	priorHolders          []Holder
	priorHoldersWhy       string
	explicit              int // current external callers, guarded by Router.mu
}

func (f *surveyFlight) contextErr(ctx context.Context) error {
	if f.scope != nil {
		if err := f.scope.Err(); err != nil {
			return err
		}
	}
	return ctx.Err()
}

// forgetSurveyFlight only clears the exact in-flight occurrence, under mu.
func (r *Router) forgetSurveyFlight(f *surveyFlight) {
	if r.flights[f.scope] == f {
		delete(r.flights, f.scope)
	}
}

// freshSurvey refreshes the snapshot from every host for a caller that asked
// for fresh data (joinSurvey).
func (r *Router) freshSurvey(ctx context.Context) error {
	_, err := r.joinSurvey(ctx, true)
	return err
}

// joinSurvey shares a survey with callers under the same owner lifetime. A
// caller joins when it started under the current hosts and reads at least
// what the caller needs; otherwise it starts its own survey,
// whose later start number orders its snapshot after the older flight's.
// Joining is fresh in this sense: the listings come from a survey that
// finished after the request arrived, possibly started before it. A caller
// whose ctx ends first returns ctx's error and the flight it joined, and the
// previous snapshot stays readable. When the last waiting caller leaves, the
// survey is cancelled and the cancellation reaches each listing request.
func (r *Router) joinSurvey(ctx context.Context, full bool) (*surveyFlight, error) {
	return r.joinSurveyRead(ctx, full, "")
}

func (r *Router) joinSurveyRead(ctx context.Context, full bool, model string) (*surveyFlight, error) {
	if demand := r.heldDemand.Load(); demand != nil {
		(*demand)()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	demand := ctx.Value(demandSurveyKey{}) == r
	// Composition marks its own refresh with this Router and may attach
	// the originating survey lifetime. No other caller values follow it.
	owner := ctx.Value(r)
	scope, _ := owner.(*surveyLifetime)
	remote := ctx.Value(remoteSurveyKey{}) == r
	explicit := !demand && owner != r && (scope == nil || remote)
	now := time.Now()
	deadline := now.Add(freshSurveyBound)
	if r.surveyClient != nil || demand {
		if callerDeadline, ok := ctx.Deadline(); ok {
			if demand {
				callerDeadline = callerDeadline.Add(-observeReplyMargin)
			}
			if callerDeadline.Before(deadline) {
				deadline = callerDeadline
			}
		}
	}
	var scopeDone <-chan struct{}
	if scope != nil {
		if err := scope.Err(); err != nil {
			return nil, err
		}
		if scopeDeadline, ok := scope.Deadline(); ok && scopeDeadline.Before(deadline) {
			deadline = scopeDeadline
		}
		scopeDone = scope.Done()
	}
	readDeadline := deadline.Add(-min(deadline.Sub(now)/2, observeReplyMargin))
	if demand && !now.Before(deadline) {
		return nil, nil
	}
	r.mu.Lock()
	hosts := r.Hosts()
	readingEvery := r.ReadingEvery
	if readingEvery <= 0 {
		readingEvery = DefaultReadingEvery
	}
	missing := model != "" && !r.snap.listsRequestedModel(model)
	listing := ctx.Value(listingReadKey{}) == r
	selected, previous := make([]bool, len(hosts)), make([]cachedRead, len(hosts))
	for i, host := range hosts {
		last, keep := r.cadence.kept(host, now, readingEvery)
		previous[i] = last
		selected[i] = full || !keep || missing && (!host.Hosted || host.remote != nil && !r.cadence.backingOff(host, now)) ||
			listing && host.liveRunning()
		if remote && selected[i] && host.remote != nil {
			if r.otherOwnerReads(host, scope) {
				r.mu.Unlock()
				return nil, errPeerSurveyInProgress
			}
		}
	}
	// A demand read with every host read recently answers from the snapshot,
	// unless a survey is running: its readings are not committed yet, and
	// the read joins it.
	if demand && r.snap.heldGen == r.heldGen.Load() && r.snap.hostsGen == r.hostsGen && !slices.Contains(selected, true) && r.flights[scope] == nil {
		r.mu.Unlock()
		return nil, nil
	}
	f := r.flights[scope]
	covered := f != nil && f.hostsGen == r.hostsGen && (!full || f.full || f.demand)
	if covered {
		for i, read := range selected {
			if read && !f.selected[i] {
				covered = false
				break
			}
		}
	}
	if !covered {
		parent := context.Background()
		if scope != nil {
			parent = context.WithValue(parent, r, scope)
		}
		surveyCtx, cancel := context.WithDeadline(parent, deadline)
		r.surveyGen++
		f = &surveyFlight{done: make(chan struct{}), cancel: cancel, full: full, gen: r.surveyGen,
			hostsGen: r.hostsGen, hosts: hosts, modelOffers: r.modelOffers, scope: scope, scopeDone: scopeDone,
			selected: selected, previous: previous, started: now, readDeadline: readDeadline, demand: demand, remote: remote,
			priorHolders: r.snap.holders, priorHoldersWhy: r.snap.holdersWhy}
		if r.flights == nil {
			r.flights = make(map[*surveyLifetime]*surveyFlight)
		}
		r.flights[scope] = f
		onSourceRead := r.OnSourceRead
		go func() {
			if scope != nil {
				stopScope := context.AfterFunc(scope, cancel)
				defer stopScope()
			}
			err := r.survey(surveyCtx, f, onSourceRead)
			cancel()
			r.mu.Lock()
			r.forgetSurveyFlight(f)
			f.err = err
			r.mu.Unlock()
			close(f.done)
		}()
	}
	f.waiters++
	if explicit {
		f.explicit++
	}
	r.mu.Unlock()
	waitCtx := ctx
	if demand {
		var cancel context.CancelFunc
		waitCtx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	}
	var err error
	select {
	case <-f.done:
		if full && f.readIncomplete {
			return f, context.DeadlineExceeded
		}
		return f, f.err
	case <-waitCtx.Done():
		err = waitCtx.Err()
	case <-f.scopeDone:
		err = f.scope.Err()
	}
	r.mu.Lock()
	f.waiters--
	if explicit {
		f.explicit--
	}
	if f.waiters == 0 {
		f.cancel()
		r.forgetSurveyFlight(f)
	}
	r.mu.Unlock()
	return f, err
}

// listingReadKey marks a read that lists models or offers: Models, Offer,
// Hosts and ObserveOffer. Such a read asks every running live-models server
// on this machine again (CONTRACT.md ROUTE-D12); Pick does not.
type listingReadKey struct{}

// listingRead marks ctx as a listing read of r.
func (r *Router) listingRead(ctx context.Context) context.Context {
	return context.WithValue(ctx, listingReadKey{}, r)
}

// latest is the only one-shot read path that may admit a stale or missed-model
// survey. A non-fresh caller can use the committed snapshot after a late read.
func (r *Router) latest(ctx context.Context, fresh bool, model string) (snapshot, error) {
	if err := ctx.Err(); err != nil {
		return snapshot{}, err
	}
	if ctx.Value(committedReadKey{}) == r {
		return r.committedSnapshot(), nil
	}
	if !fresh {
		ctx = context.WithValue(ctx, demandSurveyKey{}, r)
	}
	r.mu.Lock()
	asked := r.surveyGen
	r.mu.Unlock()
	for {
		flight, err := r.joinSurveyRead(ctx, fresh, model)
		if ctx.Err() != nil {
			return snapshot{}, ctx.Err()
		}
		r.mu.Lock()
		s, generation, committed := r.snap, r.hostsGen, r.snapGen
		r.mu.Unlock()
		// A reader answers from the newest committed survey that started
		// after it asked, also one a host change overtook. Without one it
		// waits for the survey of the current roster.
		if flight != nil && flight.hostsGen != generation && committed <= asked {
			if flight.gen > asked && flight.overtaken != nil && model == "" {
				return *flight.overtaken, nil
			}
			continue
		}
		if model != "" && flight != nil {
			select {
			case <-flight.done:
				if flight.priorRead != nil && !s.listsRequestedModel(model) {
					select {
					case <-ctx.Done():
						return snapshot{}, ctx.Err()
					case <-flight.priorRead:
						continue
					}
				}
			default: // The caller left before the shared survey settled.
			}
		}
		if fresh {
			return s, err
		}
		if committed == 0 && len(r.Hosts()) != 0 {
			names := make([]string, 0, len(r.Hosts()))
			for _, h := range r.Hosts() {
				names = append(names, h.Name)
			}
			return snapshot{}, fmt.Errorf("%w; still answering: %s", ErrListNotReady, strings.Join(names, ", "))
		}
		return s, nil
	}
}

// commitLateReading commits a server's reading that arrived after its
// readers left, within the survey's bound. A newer reading of that server
// stays: the reading is recorded under its survey's start number and a
// newer one refuses it.
func (r *Router) commitLateReading(base context.Context, h *Host, work *hostSurveyWork, flight *surveyFlight) {
	if !work.claimLate() {
		return
	}
	<-work.done
	if !work.complete {
		return
	}
	r.mu.Lock()
	current := flight.hostsGen == r.hostsGen
	r.mu.Unlock()
	if !current || !r.cadence.record(h, work.read, flight.gen, flight.hostsGen, work.started) {
		return
	}
	if flight.scope == nil {
		base = context.WithValue(base, r, r)
	}
	_, _ = r.joinSurvey(base, false)
}

func (r *Router) committedSnapshot() snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snap
}

func (r *Router) Models(fresh bool) ([]Family, time.Time) {
	families, at, _ := r.ModelsContext(context.Background(), fresh)
	return families, at
}

func (r *Router) ModelsContext(ctx context.Context, fresh bool) ([]Family, time.Time, error) {
	if gate := r.listGate.Load(); gate != nil && ctx.Value(committedReadKey{}) != r {
		if err := (*gate)(ctx); err != nil {
			return nil, time.Time{}, err
		}
	}
	if read := r.heldRead.Load(); fresh && read != nil {
		// A fresh catalogue lists what the stores hold now: the inventory
		// owner reads them again before the survey composes it.
		(*read)(ctx)
	}
	s, err := r.latest(r.listingRead(ctx), fresh, "")
	return s.modelFamilies(), s.at, err
}

func (s snapshot) modelFamilies() []Family {
	if s.offersCurrent != nil && s.offersCurrent() {
		return s.offeredFamilies
	}
	return s.families
}

// Residency is every host this router reads, who holds the machine's
// accelerator memory, and the time of its oldest contributing host reading.
func (r *Router) Residency(fresh bool) ([]HostState, []Holder, string, []string, time.Time) {
	hosts, holders, why, copies, at, _ := r.ResidencyContext(context.Background(), fresh)
	return hosts, holders, why, copies, at
}

func (r *Router) ResidencyContext(ctx context.Context, fresh bool) ([]HostState, []Holder, string, []string, time.Time, error) {
	s, err := r.latest(r.listingRead(ctx), fresh, "")
	return s.hosts, s.holders, s.holdersWhy, doubled(s), s.at, err
}

// CommittedResidency gives listeners the last immutable publication. It
// never schedules upstream work, including when a listener is a survey input.
func (r *Router) CommittedResidency() ([]HostState, []Holder, string, []string, time.Time) {
	s := r.committedSnapshot()
	return s.hosts, s.holders, s.holdersWhy, doubled(s), s.at
}

// CommittedModels gives listeners the latest publication without upstream work.
func (r *Router) CommittedModels() ([]Family, time.Time) {
	s := r.committedSnapshot()
	return s.modelFamilies(), s.at
}

// doubled names a family held by more than one host while it is happening. The
// identity judgement will be wrong eventually; when it is, the machine holds two
// copies and nothing else on it says so.
func doubled(s snapshot) []string {
	count := map[string]int{}
	for _, f := range s.families {
		for _, a := range f.Names {
			if a.Resident {
				count[f.Family+"\x00"+a.Host]++
			}
		}
	}
	hosts := map[string][]string{}
	for k := range count {
		fam, host, _ := cut(k)
		hosts[fam] = append(hosts[fam], host)
	}
	var out []string
	for fam, hs := range hosts {
		if len(hs) > 1 {
			sort.Strings(hs)
			out = append(out, fmt.Sprintf("%s is loaded %d times: %v", fam, len(hs), hs))
		}
	}
	sort.Strings(out)
	return out
}

func cut(k string) (string, string, bool) {
	for i := 0; i < len(k); i++ {
		if k[i] == 0 {
			return k[:i], k[i+1:], true
		}
	}
	return k, "", false
}

// Route decides. It never loads: a verdict of would-load names the host that
// should be asked and leaves the asking to the caller, so the router cannot
// become the thing that holds weights.
func (r *Router) Route(req Request) (*Decision, time.Time) {
	return r.RouteFor(context.Background(), req)
}

// RouteContext preserves caller cancellation separately from a host verdict.
func (r *Router) RouteContext(ctx context.Context, req Request) (*Decision, time.Time, error) {
	d, s, err := r.routeReading(ctx, req)
	return d, s.at, err
}

// RouteWithHostStates returns diagnostic host states from the exact immutable
// publication the decision used. Cache age alone cannot identify that publication.
func (r *Router) RouteWithHostStates(ctx context.Context, req Request) (*Decision, []HostState, error) {
	d, s, err := r.routeReading(ctx, req)
	return d, s.hosts, err
}

func (r *Router) routeReading(ctx context.Context, req Request) (*Decision, snapshot, error) {
	s, err := r.latest(ctx, req.Fresh, req.Model)
	if err != nil {
		return nil, snapshot{}, err
	}
	d, _ := r.routeSnapshot(ctx, req, s)
	return d, s, ctx.Err()
}

func (r *Router) routeSnapshot(ctx context.Context, req Request, s snapshot) (*Decision, time.Time) {
	fam := s.familyOf(req.Model)
	d := &Decision{Asked: req.Model, Family: fam, Authorised: req.Hosts}
	if fam == "" {
		d.Verdict, d.Why = EmptyFamily, "nothing in "+quote(req.Model)+" names a model"
		return d, s.at
	}
	exact := exactAlias(req.Model, s.lists(req.Model))
	var installedOn []string
	for _, f := range s.families {
		if f.Family != fam {
			continue
		}
		for _, a := range f.Names {
			// A name no host serves has no host to install it on.
			if a.Host != "" && exact.serves(a.Name) && s.installed(a.Host, a.Name) && !has(installedOn, a.Host) {
				installedOn = append(installedOn, a.Host)
			}
		}
	}
	d.InstalledOn = installedOn
	profile := req.Profile
	if profile == "" {
		profile = ProfileChat
	}
	if serves, _ := r.servesProfile(s, profile); !serves {
		if why := r.reasonOnly(ctx, profile); why != "" {
			d.Verdict, d.Why = NoHost, why
			return d, s.at
		}
	}
	if !r.anyServes(s, profile) {
		d.Verdict, d.Why = NoHost, "no host serves the "+profile+" profile"
		return d, s.at
	}

	for _, c := range r.rankHosted(ctx, d, r.candidates(ctx, s, fam, profile, exact)) {
		if !d.permits(c.host.Name) {
			d.Withheld = append(d.Withheld, c.host.Name)
			continue
		}
		d.Host, d.Model = c.host.Name, c.name
		if paired(c.host) {
			d.Verdict, d.Loads = Hosted, 0
			switch held, trip := c.host.remote.heldNear(); {
			case c.held && has(held, c.name):
				d.Why = fmt.Sprintf("paired runtime %s already holds it and answered in %d ms; that is faster than loading it on this machine", c.host.Name, trip.Milliseconds())
			case c.held:
				d.Why = "no permitted host on this machine has it; paired runtime " + c.host.Name + " already holds it"
			default:
				d.Why = "no permitted host on this machine has it; paired runtime " + c.host.Name + " has it"
			}
		} else if c.host.Hosted {
			d.Verdict, d.Loads = Hosted, 0
			d.Why = "no permitted host on this machine has it; " + c.host.Name + " is a hosted host, and the service performs the call"
		} else if c.held {
			d.Verdict, d.Loads = Resident, 0
			d.Why = c.host.Name + " already holds it; routing anywhere else loads a second copy"
		} else {
			d.Verdict, d.Loads = WouldLoad, 1
			d.Why = "no host holds it; " + c.host.Name + " has it installed. The router does not load it"
		}
		if exact == nil && !strings.EqualFold(c.name, req.Model) {
			d.Why += "; the request named the family, and " + quote(c.name) + " serves it"
			slog.Info("router served a sibling of the asked model", "asked", req.Model, "served", c.name, "host", c.host.Name, "verdict", d.Verdict)
		}
		return d, s.at
	}
	refuse := func(verdict, why string) (*Decision, time.Time) {
		d.Verdict, d.Why = verdict, why
		if exact != nil {
			d.Why += exact.unsubstituted(r.candidates(ctx, s, fam, profile, nil))
		}
		return d, s.at
	}
	if len(d.Withheld) > 0 {
		return refuse(Unauthorised, fmt.Sprintf("%v can serve it and the request authorised %v; the router does not go outside what it was given",
			d.Withheld, *d.Authorised))
	}
	for _, h := range r.Hosts() {
		if h.Servable() && has(installedOn, h.Name) {
			if reason := h.UnavailableReasonContext(ctx); reason != "" {
				return refuse(NoHost, fmt.Sprintf("%v has it, and %s cannot serve now (%s)", installedOn, h.Name, reason))
			}
			return refuse(NoHost, fmt.Sprintf("%v has it, and no host serves it for the %s profile", installedOn, profile))
		}
	}
	if len(installedOn) > 0 {
		return refuse(Unservable, fmt.Sprintf("only %v has it, and what that runs is a graph, not a model an OpenAI-compatible endpoint can serve", installedOn))
	}
	return refuse(NotOnDisk, "no host on this machine has it installed")
}

// exactName is how a request names one file of its family: by a
// quant, which every alias stating that quant serves; or by a model file, or
// a server's full listed alias, which only that name serves. A nil exactName
// is a request naming the family, which any alias of the family serves.
type exactName struct {
	asked, quant string
}

// exactAlias reads a request; listed says a server lists the asked name.
func exactAlias(asked string, listed bool) *exactName {
	if quant := identity.Parse(asked).Quant; quant != "" {
		return &exactName{asked: asked, quant: quant}
	}
	if namesFile(asked) || (listed && !bareFamily(asked)) {
		return &exactName{asked: asked}
	}
	return nil
}

// lists reports whether a server lists name as one of its aliases.
func (s snapshot) lists(name string) bool {
	for _, f := range s.families {
		for _, a := range f.Names {
			if strings.EqualFold(a.Name, name) {
				return true
			}
		}
	}
	return false
}

// listsRequestedModel checks the committed host readings, excluding models
// held only by storage. It applies the same family and exact-name comparison
// as Route and treats an unlisted non-family variant as a demand. A family
// request spelled as a listed alias, "pulled-chat-2b" for "pulled-chat:2b",
// is listed.
func (s snapshot) listsRequestedModel(model string) bool {
	family := s.familyOf(model)
	exact := exactAlias(model, s.lists(model))
	spelled := spelling(model)
	for _, entry := range s.families {
		if entry.Family != family {
			continue
		}
		for _, alias := range entry.Names {
			if alias.Host != "" && (strings.EqualFold(alias.Name, model) ||
				exact == nil && spelling(alias.Name) == spelled ||
				(exact != nil || bareFamily(model)) && exact.serves(alias.Name)) {
				return true
			}
		}
	}
	return false
}

// bareFamily reports whether a name says its family and nothing more: after
// its publisher, it reads as the family once separators are made one. A
// file-derived name such as "Tiny-7B-MTP-GGUF" carries a build and packaging
// beyond "tiny-7b"; "acme/tiny-7b" and "tiny:7b" carry none.
func bareFamily(name string) bool {
	return spelling(name) == identity.Family(name)
}

// spelling is a name after its publisher, lower case, with separators made one.
func spelling(name string) string {
	n := strings.ToLower(strings.TrimSpace(name))
	if i := strings.LastIndexByte(n, '/'); i >= 0 {
		n = n[i+1:]
	}
	return strings.Map(func(r rune) rune {
		switch r {
		case ':', '_', ' ', '+':
			return '-'
		}
		return r
	}, n)
}

// serves reports whether an alias is the file the request named.
func (e *exactName) serves(name string) bool {
	switch {
	case e == nil:
		return true
	case e.quant != "":
		return identity.Parse(name).Quant == e.quant
	default:
		return strings.EqualFold(name, e.asked)
	}
}

// unsubstituted names the family's servable sibling an exact request refused,
// so the caller reads why a model it can see did not answer.
func (e *exactName) unsubstituted(siblings []candidate) string {
	if len(siblings) == 0 {
		return ""
	}
	c := siblings[0]
	state := "has"
	if c.held {
		state = "holds"
	}
	return fmt.Sprintf("; %s %s %s of the same family, and an exact name is never answered by another file", c.host.Name, state, quote(c.name))
}

// modelFileExtensions are the file suffixes abstraction-model's identity reads
// as packaging. A request ending in one names that file.
var modelFileExtensions = []string{".gguf", ".safetensors", ".sft", ".bin", ".pt", ".pt2", ".pth", ".ckpt", ".onnx", ".npz", ".pkl"}

func namesFile(asked string) bool {
	lower := strings.ToLower(strings.TrimSpace(asked))
	for _, ext := range modelFileExtensions {
		if strings.HasSuffix(lower, ext) {
			return true
		}
	}
	return false
}

func (d *Decision) permits(host string) bool {
	return d.Authorised == nil || has(*d.Authorised, host)
}

type candidate struct {
	host *Host
	name string
	held bool
}

// candidates is every host that could serve the family, best first: each host
// that already holds it, then each paired runtime that holds it within
// pairedNearBound, then each host on this machine that has it on disk, then
// each paired runtime that holds it, then each paired runtime that lists it,
// then each third-party hosted host that lists it. A host that holds it beats one that would load it however
// the request orders them, because a second copy of a model already in memory
// is the waste this exists to stop; a hosted host comes last, because it spends.
// Only names the host serves for profile count.
//
// An exact request (exactName) keeps only the aliases that are the file it
// named: a resident sibling of another quant or file never answers it.
func (r *Router) candidates(ctx context.Context, s snapshot, fam, profile string, exact *exactName) []candidate {
	var out []candidate
	// A host that cannot serve now takes no route (Host.Unavailable).
	hosts := slices.DeleteFunc(r.Hosts(), func(h *Host) bool { return h.UnavailableReasonContext(ctx) != "" })
	serving := func(h *Host, names []string) []string {
		var kept []string
		for _, name := range names {
			if exact.serves(name) && s.serves(h, name, profile) {
				kept = append(kept, name)
			}
		}
		return kept
	}
	for _, h := range hosts {
		if !h.Servable() || h.Hosted {
			continue
		}
		if names := serving(h, residentOf(s, fam, h.Name)); len(names) > 0 {
			out = append(out, candidate{host: h, name: names[0], held: true})
		}
	}
	// A paired runtime that already holds it, answering within
	// pairedNearBound, is faster than a load here.
	near := map[string]bool{}
	for _, h := range hosts {
		if !h.Servable() || h.remote == nil {
			continue
		}
		if held, _ := h.remote.heldNear(); len(held) > 0 {
			if names := serving(h, residentOf(s, fam, h.Name)); len(names) > 0 && has(held, names[0]) {
				out = append(out, candidate{host: h, name: names[0], held: true})
				near[h.Name] = true
			}
		}
	}
	for _, h := range hosts {
		if !h.Servable() || h.Hosted || len(serving(h, residentOf(s, fam, h.Name))) > 0 {
			continue
		}
		if name, ok := s.pickServing(fam, h, profile, exact); ok {
			out = append(out, candidate{host: h, name: name})
		}
	}
	// The person's paired runtimes come next, each one holding it before
	// each one that would load it; third-party hosted servers come last.
	for _, h := range hosts {
		if h.Servable() && paired(h) && !near[h.Name] {
			if names := serving(h, residentOf(s, fam, h.Name)); len(names) > 0 {
				out = append(out, candidate{host: h, name: names[0], held: true})
			}
		}
	}
	for _, h := range hosts {
		if !h.Servable() || !paired(h) || len(serving(h, residentOf(s, fam, h.Name))) > 0 {
			continue
		}
		if name, ok := s.pickServing(fam, h, profile, exact); ok {
			out = append(out, candidate{host: h, name: name})
		}
	}
	for _, h := range hosts {
		if !h.Servable() || !h.Hosted || paired(h) {
			continue
		}
		if name, ok := s.pickServing(fam, h, profile, exact); ok {
			out = append(out, candidate{host: h, name: name})
		}
	}
	return out
}

// pickServing is the host's own choice of name for the family when it serves
// profile, or else the first of its names for the family that does.
func (s snapshot) pickServing(fam string, h *Host, profile string, exact *exactName) (string, bool) {
	if name, ok := s.pick[fam][h.Name]; ok && exact.serves(name) && s.serves(h, name, profile) && s.installed(h.Name, name) {
		return name, true
	}
	for _, f := range s.families {
		if f.Family != fam {
			continue
		}
		for _, a := range f.Names {
			if a.Host == h.Name && exact.serves(a.Name) && s.serves(h, a.Name, profile) && s.installed(h.Name, a.Name) {
				return a.Name, true
			}
		}
	}
	return "", false
}

// anyServes reports whether a servable host serves profile: for a host with
// models, one of them, each judged by its own profiles or, when it reports
// none, its host's (snapshot.serves); for a host with none, its own
// profiles. A router with no servable host answers true, and its decisions
// keep reading not-here.
func (r *Router) anyServes(s snapshot, profile string) bool {
	serves, servable := r.servesProfile(s, profile)
	return serves || !servable
}

// servesProfile reports whether a servable host serves profile, and whether
// any host is servable at all.
func (r *Router) servesProfile(s snapshot, profile string) (serves, servable bool) {
	for _, h := range r.Hosts() {
		if !h.Servable() {
			continue
		}
		servable = true
		aliases := 0
		for _, f := range s.families {
			for _, a := range f.Names {
				if a.Host != h.Name {
					continue
				}
				aliases++
				if s.serves(h, a.Name, profile) {
					return true, true
				}
			}
		}
		if aliases == 0 && has(h.HostProfiles(), profile) {
			return true, true
		}
	}
	return false, servable
}

// reasonOnly is the Unavailable reason of the first reason-only host
// declared for profile, or "".
func (r *Router) reasonOnly(ctx context.Context, profile string) string {
	for _, h := range r.Hosts() {
		if h.ReasonOnly && has(h.Profiles, profile) {
			if why := h.UnavailableReasonContext(ctx); why != "" {
				return why
			}
		}
	}
	return ""
}

func residentOf(s snapshot, fam, host string) []string {
	var out []string
	for _, f := range s.families {
		if f.Family != fam {
			continue
		}
		for _, a := range f.Names {
			if a.Resident && a.Host == host {
				out = append(out, a.Name)
			}
		}
	}
	return out
}

func quote(s string) string { return fmt.Sprintf("%q", s) }

func (r *Router) record(a Ask) {
	r.mu.Lock()
	r.asked = append([]Ask{a}, r.asked...)
	if len(r.asked) > 50 {
		r.asked = r.asked[:50]
	}
	r.mu.Unlock()
	// Hosts answers the audit: a new decision changes it.
	r.hostsAdvanced()
}

// Asked is the audit no host can produce: which program asked for which model,
// and what it was sent to. A host sees a request; only something above all of
// them sees who caused a load.
func (r *Router) Asked() []Ask {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]Ask(nil), r.asked...)
}

// paired reports whether h is one of the person's paired runtimes: a remote
// runtime whose servers carry its domain.
func paired(h *Host) bool { return h.remote != nil }
