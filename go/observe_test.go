package router

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/openabstractions/abstraction-identity/remote"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	watch "github.com/openabstractions/abstraction-watch/go"
)

// countingRemote is a paired runtime's router@1 whose offers change and which
// counts the Offer calls it answers.
type countingRemote struct {
	mu     sync.Mutex
	offers []wire.Offer
	asks   int
	age    time.Duration
}

func (f *countingRemote) Models(bool) (wire.ModelsSnapshot, error) { return wire.ModelsSnapshot{}, nil }
func (f *countingRemote) Hosts(bool) (wire.HostsSnapshot, error)   { return wire.HostsSnapshot{}, nil }
func (f *countingRemote) Offer(wire.OfferRequest) (wire.OfferSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asks++
	return wire.OfferSnapshot{Outcome: wire.OfferOutcomeOffered, Offers: append([]wire.Offer(nil), f.offers...), Observation: wire.Observation{CacheAgeMs: f.age.Milliseconds()}}, nil
}
func (f *countingRemote) set(families ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offers = nil
	for _, family := range families {
		f.offers = append(f.offers, wire.Offer{Family: family, Names: []string{family}, Servers: []string{"ollama"},
			Context: 32768, ContextSource: wire.ContextSourceMaximum, Input: 28672})
	}
}
func (f *countingRemote) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.asks
}

func observeRouter(t *testing.T, families ...string) (*Router, *countingRemote) {
	t.Helper()
	remote := &countingRemote{}
	remote.set(families...)
	r := New(remoteHost("mac", "mac.test:443", "", func(context.Context) remoteRouter { return remote }))
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	return r, remote
}

var hostedOffer = Request{Op: OpObserveOffer, Placement: PlacementHosted, Reserve: 4096}

func TestObserveOfferAnswersAtOnceThenWaitsForASurveyThatChangesIt(t *testing.T) {
	r, remote := observeRouter(t, "llama")
	first, err := r.ObserveOffer(context.Background(), hostedOffer, "", MaxOfferWait)
	if err != nil {
		t.Fatal(err)
	}
	if first.Cursor == "" || len(first.Offers) != 1 || first.Offers[0].Servers[0] != "mac/ollama" {
		t.Fatalf("first reading = %+v", first)
	}
	start := time.Now()
	same, err := r.ObserveOffer(context.Background(), hostedOffer, first.Cursor, 150*time.Millisecond)
	if err != nil || same.Cursor != first.Cursor {
		t.Fatalf("unchanged wait = %+v, %v", same, err)
	}
	if waited := time.Since(start); waited < 100*time.Millisecond {
		t.Fatalf("an unchanged reading answered after %v, before its wait", waited)
	}
	// A survey that finds nothing new keeps the wait going.
	done := make(chan OfferReading, 1)
	go func() {
		reading, err := r.ObserveOffer(context.Background(), hostedOffer, first.Cursor, 10*time.Second)
		if err != nil {
			t.Error(err)
		}
		done <- reading
	}()
	time.Sleep(50 * time.Millisecond)
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	select {
	case reading := <-done:
		t.Fatalf("an unchanged survey answered the wait: %+v", reading)
	case <-time.After(100 * time.Millisecond):
	}
	remote.set("llama", "gemma")
	if _, _, err := r.OfferContext(context.Background(), hostedOffer); err != nil {
		t.Fatal(err)
	}
	select {
	case reading := <-done:
		if reading.Cursor == first.Cursor || len(reading.Offers) != 2 {
			t.Fatalf("changed reading = %+v", reading)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a committed paired offer update did not answer the wait")
	}
}

func TestObserveOfferWaitFoldsThePairedProjectionAndAsksNothing(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, remote := observeRouter(t, "llama")
		const bound = 200 * time.Millisecond
		const threeBounds = 3 * bound
		const projectedAge = 5 * time.Minute
		r.ReadingEvery = bound
		remote.age = projectedAge
		first, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0)
		if err != nil || len(first.Offers) != 1 || first.Cursor == "" || remote.count() != 1 {
			t.Fatal(first, err, remote.count())
		}
		request := hostedOffer
		request.Cursor = first.Cursor
		if answer := r.AnswerContext(t.Context(), request, boundSeen()); answer.Err() != nil || answer.AgeMS < projectedAge.Milliseconds() {
			t.Fatal("folded age did not include the paired observation", answer)
		}
		type result struct {
			reading OfferReading
			err     error
		}
		done := make(chan result, 5)
		for range 5 {
			go func() {
				reading, err := r.ObserveOffer(t.Context(), hostedOffer, first.Cursor, MaxOfferWait)
				done <- result{reading, err}
			}()
		}
		synctest.Wait()
		if err := r.SurveyContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		time.Sleep(threeBounds)
		if remote.count() != 1 || len(done) != 0 {
			t.Fatal("a parked wait refreshed or changed the paired offer", remote.count(), len(done))
		}
		remote.set("llama", "gemma")
		if _, _, err := r.OfferContext(t.Context(), hostedOffer); err != nil {
			t.Fatal(err)
		}
		var cursor string
		for range 5 {
			answer := <-done
			if answer.err != nil || answer.reading.Cursor == first.Cursor || len(answer.reading.Offers) != 2 || cursor != "" && answer.reading.Cursor != cursor {
				t.Fatal(answer)
			}
			cursor = answer.reading.Cursor
		}
		if remote.count() != 2 {
			t.Fatal("foreground update and its waiters asked more than once", remote.count())
		}
		prior := r.Hosts()
		replacement := remoteHost("mac", "new-mac.test:443", "", func(context.Context) remoteRouter { return remote })
		freshRuntime := New(prior...)
		for _, fixture := range []struct {
			routes *Router
			roster []*Host
		}{
			{freshRuntime, prior},
			{r, []*Host{replacement}},
			{r, nil},
			{r, prior}, // replacing then restoring a pairing cannot resurrect the projection
		} {
			fixture.routes.SetHosts(fixture.roster...)
			if _, err := fixture.routes.ObserveOffer(t.Context(), hostedOffer, cursor, 0); !errors.Is(err, errOfferProjectionUnavailable) || remote.count() != 2 {
				t.Fatal("cursor without current paired projection", err, remote.count())
			}
		}
	})
}

func TestObserveOfferAnswersWithinTheCallersDeadline(t *testing.T) {
	r, _ := observeRouter(t, "llama")
	first, err := r.ObserveOffer(context.Background(), hostedOffer, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), observeReplyMargin+200*time.Millisecond)
	defer cancel()
	start := time.Now()
	reading, err := r.ObserveOffer(ctx, hostedOffer, first.Cursor, MaxOfferWait)
	if err != nil || reading.Cursor != first.Cursor {
		t.Fatalf("deadline-bounded wait = %+v, %v", reading, err)
	}
	if waited := time.Since(start); waited > observeReplyMargin {
		t.Fatalf("waited %v into the reply margin", waited)
	}
}

func TestObserveOfferRefusesAnInvalidRequestOrWait(t *testing.T) {
	r, _ := observeRouter(t, "llama")
	for _, c := range []struct {
		req  Request
		wait time.Duration
	}{
		{Request{Placement: "elsewhere"}, 0},
		{Request{Placement: PlacementLocal, Reserve: -1}, 0},
		{Request{Placement: PlacementLocal}, -time.Millisecond},
		{Request{Placement: PlacementLocal}, MaxOfferWait + time.Millisecond},
	} {
		if _, err := r.ObserveOffer(context.Background(), c.req, "", c.wait); !errors.Is(err, ErrInvalidOffer) {
			t.Fatalf("%+v wait %v: err = %v, want ErrInvalidOffer", c.req, c.wait, err)
		}
	}
	answer := r.AnswerContext(context.Background(), Request{Op: OpObserveOffer, Placement: "elsewhere"}, boundSeen())
	if answer.Code != CodeInvalidRequest {
		t.Fatalf("answer = %+v, want invalid_request", answer)
	}
}

// Renewed closes at each SetHosts and committed survey, and a follower that
// takes the next channel before acting misses none.
func TestRenewedClosesOnEachRenewal(t *testing.T) {
	r, _ := observeRouter(t, "llama")
	closed := func(ch <-chan struct{}) bool {
		select {
		case <-ch:
			return true
		case <-time.After(5 * time.Second):
			return false
		}
	}
	first := r.Renewed()
	r.SetHosts(r.Hosts()...)
	if !closed(first) {
		t.Fatal("SetHosts left Renewed open")
	}
	next := r.Renewed()
	if next == first {
		t.Fatal("Renewed kept a closed channel")
	}
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !closed(next) {
		t.Fatal("a committed survey left Renewed open")
	}
}

func TestPassiveOfferDoesNotRecheckHostAvailability(t *testing.T) {
	var checks atomic.Int32
	host := listingHost("local", func() []string { return []string{"fixture-model"} })
	host.CurrentUnavailable = func(context.Context) string {
		checks.Add(1)
		return ""
	}
	r := New(host)
	request := Request{Placement: PlacementLocal}
	first, err := r.ObserveOffer(t.Context(), request, "", 0)
	if err != nil || len(first.Offers) != 1 || checks.Load() == 0 {
		t.Fatal(first, err, checks.Load())
	}
	before := checks.Load()
	current, err := r.ObserveOffer(t.Context(), request, first.Cursor, 0)
	if err != nil || current.Cursor != first.Cursor || checks.Load() != before {
		t.Fatal(current, err, checks.Load(), before)
	}
}

func TestPairedCursorCannotBecomeLocalAfterProjectionEviction(t *testing.T) {
	r, remote := observeRouter(t, "llama")
	first, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0)
	if err != nil || first.Cursor == "" {
		t.Fatal(first, err)
	}
	prior := r.Hosts()
	other := remoteHost("mac", "new-mac.test:443", "", func(context.Context) remoteRouter { return remote })
	r.SetHosts(other)
	for i := range watch.DefaultWaiters {
		request := hostedOffer
		request.Reserve += int64(i + 1)
		if _, _, err := r.OfferContext(t.Context(), request); err != nil {
			t.Fatal(err)
		}
	}
	key := offerRequestKey{hostedOffer.Profile, hostedOffer.Placement, hostedOffer.Reserve}
	if evicted, _ := r.beginRemoteOffer(key, false); evicted.sequence != 0 || !evicted.invalidated && len(evicted.paired) > 0 {
		t.Fatal("the fixture did not evict the obsolete projection")
	}
	checks := func() {
		t.Helper()
		before := remote.count()
		if _, err := r.ObserveOffer(t.Context(), hostedOffer, first.Cursor, 0); !errors.Is(err, errOfferProjectionUnavailable) || remote.count() != before {
			t.Fatal("obsolete cursor reached a local fold or a paired request", err, remote.count()-before)
		}
	}
	r.SetHosts()
	checks()
	local, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0)
	if err != nil || local.Cursor == "" || local.Cursor == first.Cursor {
		t.Fatal("ordinary local read did not establish its own cursor", local, err)
	}
	if reading, err := r.ObserveOffer(t.Context(), hostedOffer, local.Cursor, 0); err != nil || reading.Cursor != local.Cursor {
		t.Fatal(reading, err)
	}
	r.SetHosts(prior...)
	checks()
	if _, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0); err != nil {
		t.Fatal(err)
	}
	checks()
}

func TestOfferObservationRequestCacheStaysBoundedOnEmptyRouter(t *testing.T) {
	r := New()
	for reserve := range 3 * watch.DefaultWaiters {
		req := Request{Placement: PlacementLocal, Reserve: int64(reserve)}
		first, err := r.ObserveOffer(t.Context(), req, "", 0)
		if err != nil || first.Cursor == "" {
			t.Fatal(first, err)
		}
		reading, err := r.ObserveOffer(t.Context(), req, first.Cursor, 0)
		if err != nil || reading.Cursor != first.Cursor {
			t.Fatal(reading, err)
		}
		if len(r.observers.readings) > watch.DefaultWaiters {
			t.Fatal("idle request cache exceeded its admission bound", len(r.observers.readings))
		}
	}
}

// pairedRouterFixture routes the actual outbound generated operations back
// through the other Router's admitted remote answer on an in-memory link.
type pairedRouterFixture struct {
	target         *Router
	caller         remote.RemotePeer
	ctx            context.Context
	models, offers *atomic.Int32
}

func (p pairedRouterFixture) Models(fresh bool) (wire.ModelsSnapshot, error) {
	p.models.Add(1)
	out := p.target.AnswerRemoteContext(p.ctx, Request{Op: OpModels, Fresh: fresh}, p.caller, "peer")
	return wire.ModelsSnapshot{}, out.Err()
}

func (p pairedRouterFixture) Hosts(fresh bool) (wire.HostsSnapshot, error) {
	out := p.target.AnswerRemoteContext(p.ctx, Request{Op: OpResidency, Fresh: fresh}, p.caller, "peer")
	return wire.HostsSnapshot{}, out.Err()
}

func (p pairedRouterFixture) Offer(req wire.OfferRequest) (wire.OfferSnapshot, error) {
	p.offers.Add(1)
	out := p.target.AnswerRemoteContext(p.ctx, Request{Op: OpOffer, Profile: req.Profile, Placement: req.Placement.String(), Reserve: req.Reserve, Fresh: req.Fresh}, p.caller, "peer")
	return wire.OfferSnapshot{Outcome: wire.OfferOutcomeOffered}, out.Err()
}

func TestReciprocalPairedReadsDoNotWaitOnTheirOwnReply(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		left, right := New(), New()
		var fromLeftModels, fromRightModels, fromLeftOffers, fromRightOffers atomic.Int32
		link := func(name string, target *Router, models, offers *atomic.Int32) *Host {
			t.Helper()
			public := []byte(name)
			caller, err := remote.SubjectOf(remote.Peer{Key: sha256.Sum256(public), Certificate: &x509.Certificate{RawSubjectPublicKeyInfo: public}}, func(remote.Peer) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			return remoteHost(name, name+".test:443", "", func(ctx context.Context) remoteRouter {
				return pairedRouterFixture{target, caller, ctx, models, offers}
			})
		}
		left.SetHosts(link("right", right, &fromLeftModels, &fromLeftOffers))
		right.SetHosts(link("left", left, &fromRightModels, &fromRightOffers))
		start := time.Now()
		states, _, _, _, _, err := left.ResidencyContext(t.Context(), false)
		if err != nil || len(states) != 1 || !states[0].Up || fromLeftModels.Load() != 1 || fromRightModels.Load() != 1 || time.Since(start) != 0 {
			t.Fatal("reciprocal listing did not finish on the first circulation", states, err, fromLeftModels.Load(), fromRightModels.Load(), time.Since(start))
		}
		if _, _, err := left.OfferContext(t.Context(), hostedOffer); err != nil || fromLeftOffers.Load() != 1 || fromRightOffers.Load() != 0 || time.Since(start) != 0 {
			t.Fatal("a paired Offer asked again on the caller's behalf or did not finish on the first circulation", err, fromLeftOffers.Load(), fromRightOffers.Load(), time.Since(start))
		}
	})
}

type blockingOfferPeer struct {
	countingRemote
	started atomic.Int32
	blockAt int32
	release <-chan struct{}
}

func (p *blockingOfferPeer) Offer(req wire.OfferRequest) (wire.OfferSnapshot, error) {
	if p.started.Add(1) == max(p.blockAt, 1) {
		<-p.release
	}
	return p.countingRemote.Offer(req)
}

func TestPairedOfferRetainsReplyMarginAndRejectsLateProjection(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		peer := &blockingOfferPeer{release: release}
		peer.set("fixture-offer")
		r := New(remoteHost("remote", "remote.test:443", "", func(context.Context) remoteRouter { return peer }))
		r.Survey()
		const budget = observeReplyMargin + observeReplyMargin
		ctx, cancel := context.WithTimeout(t.Context(), budget)
		defer cancel()
		deadline, _ := ctx.Deadline()
		if offers, _, err := r.OfferContext(ctx, hostedOffer); err != nil || len(offers) != 0 || peer.started.Load() != 1 || time.Until(deadline) < observeReplyMargin {
			t.Fatal("paired Offer exhausted the reply reserve", offers, err, peer.started.Load(), time.Until(deadline))
		}
		fresh := hostedOffer
		fresh.Fresh = true
		if _, _, err := r.OfferContext(t.Context(), fresh); !errors.Is(err, errPeerSurveyInProgress) || peer.started.Load() != 1 {
			t.Fatal("a fresh caller duplicated or accepted unfinished paired work", err, peer.started.Load())
		}
		unblock()
		synctest.Wait()
		key := offerRequestKey{hostedOffer.Profile, hostedOffer.Placement, hostedOffer.Reserve}
		if view, _ := r.beginRemoteOffer(key, false); len(view.reads) != 0 {
			t.Fatal("late paired Offer crossed its reply budget")
		}
		if offers, _, err := r.OfferContext(t.Context(), hostedOffer); err != nil || len(offers) != 1 || peer.started.Load() != 2 {
			t.Fatal("a later demand could not read the released occurrence", offers, err, peer.started.Load())
		}
	})
}

func TestLatePairedOfferRetainsOnlyExactAuthenticatedReading(t *testing.T) {
	for _, sameScope := range []bool{true, false} {
		name := "same request"
		if !sameScope {
			name = "different reserve"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				peer := &blockingOfferPeer{release: release, blockAt: 2}
				peer.set("prior-offer")
				peer.age = DefaultReadingEvery
				host := remoteHost("remote", "remote.test:443", "", func(context.Context) remoteRouter { return peer })
				r := New(host)
				prior, priorAt, err := r.OfferContext(t.Context(), hostedOffer)
				if err != nil || len(prior) != 1 || prior[0].Family != "prior-offer" || priorAt.IsZero() {
					t.Fatal(prior, priorAt, err)
				}
				peer.set("late-offer")
				request := hostedOffer
				if !sameScope {
					request.Reserve++
				}
				const budget = observeReplyMargin + observeReplyMargin
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				deadline, _ := ctx.Deadline()
				offers, at, err := r.OfferContext(ctx, request)
				if err != nil || peer.started.Load() != 2 || time.Until(deadline) < observeReplyMargin {
					t.Fatal(offers, at, err, peer.started.Load(), time.Until(deadline))
				}
				if sameScope && (len(offers) != 1 || offers[0].Family != "prior-offer" || !at.Equal(priorAt)) {
					t.Fatal("late response lost the authentic projection or its age", offers, at, priorAt)
				}
				if !sameScope && len(offers) != 0 {
					t.Fatal("late response borrowed another request's projection", offers)
				}
				unblock()
				synctest.Wait()
				key := offerRequestKey{hostedOffer.Profile, hostedOffer.Placement, hostedOffer.Reserve}
				view, _ := r.beginRemoteOffer(key, false)
				kept := view.reads[surveyKey(host)]
				if !kept.accepted || !kept.at.Equal(priorAt) || len(kept.offers) != 1 || kept.offers[0].Family != "prior-offer" {
					t.Fatal("late completion changed the committed paired projection", kept)
				}
			})
		})
	}
}

func TestPairedOfferPreservesTimelyHeldRefusalAndErrorAtCutoff(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		callerRefused := &wire.ServiceError{Code: wire.ServiceErrorCodeCallerRefused}
		immediate := context.DeadlineExceeded // returned by the peer before our deadline
		for _, fixture := range []struct {
			name   string
			answer wire.OfferSnapshot
			err    error
		}{
			{name: "not permitted", answer: wire.OfferSnapshot{Outcome: wire.OfferOutcomeNotPermitted}},
			{name: "forbidden", answer: wire.OfferSnapshot{Outcome: wire.OfferOutcomeForbidden}},
			{name: "caller refused", err: callerRefused},
			{name: "ordinary peer error", err: immediate},
		} {
			ctx, cancel := context.WithTimeout(t.Context(), observeReplyMargin)
			wait := &pairedOfferWork{done: make(chan struct{})}
			// The authenticated result is complete. Hold the handoff signal
			// until after the cutoff, as the worker could be descheduled.
			wait.receipt.Store(&pairedOfferCompletion{answer: fixture.answer, err: fixture.err, finished: time.Now()})
			<-ctx.Done()
			answer, err := awaitPairedOffer(ctx, wait)
			cancel()
			if answer.Outcome != fixture.answer.Outcome || err != fixture.err || errors.Is(err, errPairedOfferWait) {
				t.Fatalf("%s: timely completion became a local timeout: %+v, %v", fixture.name, answer, err)
			}
		}
		ctx, cancel := context.WithTimeout(t.Context(), observeReplyMargin)
		defer cancel()
		<-ctx.Done()
		work := &pairedOfferWork{done: make(chan struct{})}
		work.receipt.Store(&pairedOfferCompletion{answer: wire.OfferSnapshot{Outcome: wire.OfferOutcomeOffered}, finished: time.Now()})
		if _, err := awaitPairedOffer(ctx, work); !errors.Is(err, errPairedOfferWait) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatal("an out-of-window completion was accepted", err)
		}
	})
}

func TestOfferWaitTimeoutRereadsWithdrawnProjection(t *testing.T) {
	peer := &failingOnce{countingRemote: countingRemote{}}
	peer.set("prior-offer")
	r := New(remoteHost("remote", "remote.test:443", "", func(context.Context) remoteRouter { return peer }))
	first, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0)
	if err != nil || len(first.Offers) != 1 {
		t.Fatal(first, err)
	}
	scope := r.offerCursorScope(hostedOffer)
	held, renewed, err := r.reading(t.Context(), hostedOffer, scope, true)
	if err != nil || held.Cursor != first.Cursor {
		t.Fatal(held, err)
	}
	peer.deny.Store(true)
	if offered, _, err := r.OfferContext(t.Context(), hostedOffer); err != nil || len(offered) != 0 {
		t.Fatal(offered, err)
	}
	select {
	case <-renewed:
	default:
		t.Fatal("withdrawal did not publish its renewal")
	}
	if r.offerCursorScope(hostedOffer) != scope {
		t.Fatal("the fixture changed the pairing instead of the offer authority")
	}
	// This is the expiry branch's read with the old scope and prior held
	// answer. It must see the withdrawal even if the timer won the select.
	if answer, err := r.readObservedOffer(t.Context(), hostedOffer, scope, true); !errors.Is(err, errOfferProjectionUnavailable) || len(answer.Offers) != 0 {
		t.Fatal("expiry could disclose the withdrawn projection", answer, err)
	}
}
