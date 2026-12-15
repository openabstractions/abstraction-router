package router

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

func observeSourceReads(r *Router) <-chan bool {
	events := make(chan bool, 16)
	r.OnSourceRead = func(complete bool) { events <- complete }
	return events
}

func sourceReadSignal(events <-chan bool) string {
	select {
	case complete := <-events:
		if complete {
			return "complete"
		}
		return "partial"
	default:
		return "none"
	}
}

func TestFreshSurveyObserverIgnoresCachedAndEmptySurveys(t *testing.T) {
	ctx := t.Context()
	var reads atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reads.Add(1)
		_, _ = w.Write([]byte(`{"data":[{"id":"fixture-model"}]}`))
	}))
	t.Cleanup(server.Close)
	r := New()
	events := make(chan bool, 16)
	var callbackLocked atomic.Bool
	r.OnSourceRead = func(complete bool) {
		if r.mu.TryLock() {
			r.mu.Unlock()
		} else {
			callbackLocked.Store(true)
		}
		events <- complete
	}
	clock := context.WithValue(ctx, demandSurveyKey{}, r)
	tick := func() {
		t.Helper()
		// The one-shot demand uses the same per-source cadence.
		if _, err := r.joinSurvey(clock, false); err != nil {
			t.Fatal(err)
		}
	}
	expect := func(wantReads int32, wantSignal string) {
		t.Helper()
		if n, observed := reads.Load(), sourceReadSignal(events); n != wantReads || observed != wantSignal {
			t.Fatalf("source reads %d, signal %s, want %d/%s", n, observed, wantReads, wantSignal)
		}
	}
	tick()
	expect(0, "none")
	r.SetHosts(NewHosted("fixture", server.URL, WireOpenAICompatible, ""))
	expect(0, "none")
	tick()
	expect(1, "none")
	tick()
	expect(1, "none")
	if err := r.SurveyContext(ctx); err != nil {
		t.Fatal(err)
	}
	expect(2, "complete")
	if callbackLocked.Load() {
		t.Fatal("the source callback ran under the Router lock")
	}
	if err := r.SurveyContext(context.WithValue(ctx, r, r)); err != nil {
		t.Fatal(err)
	}
	expect(3, "none")
	r.SetHosts()
	tick()
	expect(3, "none")
}

func TestFreshSurveyObserverRetainsExplicitSharedCaller(t *testing.T) {
	for _, workerFirst := range []bool{false, true} {
		name := "external flight"
		if workerFirst {
			name = "worker flight"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := NewHosted("fixture", "https://fixture.invalid", WireOpenAICompatible, "")
				r := New(h)
				type callerValueKey struct{}
				observedContext := make(chan bool, 2)
				entered, release := make(chan struct{}, 2), make(chan struct{})
				h.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
					observedContext <- ctx.Value(callerValueKey{}) != nil
					entered <- struct{}{}
					<-release
					noteSurveySourceRead(ctx, true)
					return []string{"fixture-model"}, nil
				}
				events := observeSourceReads(r)
				external := context.WithValue(t.Context(), callerValueKey{}, "external caller")
				worker := context.WithValue(context.WithValue(t.Context(), callerValueKey{}, "worker caller"), r, r)
				first, next := external, worker
				if workerFirst {
					first, next = worker, external
				}
				done := make(chan error, 2)
				go func() { done <- r.SurveyContext(first) }()
				<-entered
				go func() { done <- r.SurveyContext(next) }()
				synctest.Wait()
				close(release)
				for range 2 {
					if err := <-done; err != nil {
						t.Fatal(err)
					}
				}
				if <-observedContext {
					t.Fatal("shared flight inherited a caller value")
				}
				if sourceReadSignal(events) != "complete" || sourceReadSignal(events) != "none" || len(entered) != 0 {
					t.Fatalf("shared read did not supply one signal, extra source reads %d", len(entered))
				}
			})
		})
	}
}

func TestFreshSurveyObserverDemandWakesOnlyWhenSameSourceAnswersAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var answered atomic.Bool
		var listings atomic.Int32
		client := &http.Client{Transport: surveyRoundTripper(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path == "/api/tags" {
				listings.Add(1)
			}
			status, body := http.StatusServiceUnavailable, ""
			if answered.Load() {
				status, body = http.StatusOK, `{"models":[]}`
			}
			return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
		})}
		host := func(binding string) *Host {
			h := Ollama("http://fixture.invalid")
			h.BindingID = binding
			return h
		}
		r := NewWithHTTPClient(client, host("retained-binding"))
		events := observeSourceReads(r)
		owned := context.WithValue(t.Context(), r, r)
		key := surveyKey(r.Hosts()[0])
		if err := r.SurveyContext(owned); err != nil {
			t.Fatal(err)
		}
		if !r.failedSurveySources[key] || sourceReadSignal(events) != "none" {
			t.Fatal("router-owned failure was forgotten or signaled recovery")
		}
		answered.Store(true)
		if err := r.SurveyContext(owned); err != nil {
			t.Fatal(err)
		}
		if !r.failedSurveySources[key] || sourceReadSignal(events) != "none" {
			t.Fatal("router-owned answer consumed the outside recovery event")
		}
		const readEvery = time.Second
		r.ReadingEvery = readEvery
		advance := func(ticks int) int {
			t.Helper()
			count := 0
			for range ticks {
				time.Sleep(readEvery)
				if _, _, err := r.ModelsContext(t.Context(), false); err != nil {
					t.Fatal(err)
				}
				switch signal := sourceReadSignal(events); signal {
				case "complete":
					count++
				case "none":
				default:
					t.Fatalf("clock survey signaled %s", signal)
				}
			}
			return count
		}
		if count := advance(2); count != 1 {
			t.Fatalf("first outside answer after router-owned failure: %d events", count)
		}
		answered.Store(false)
		before := listings.Load()
		if count, reads := advance(3), listings.Load()-before; reads < 3 || count != 0 {
			t.Fatalf("persistent failure: %d new listings, %d events", reads, count)
		}
		if err := r.SurveyContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		if signal := sourceReadSignal(events); signal != "partial" {
			t.Fatalf("explicit survey of the failing source signaled %s", signal)
		}
		r.SetHosts(host("retained-binding"))
		answered.Store(true)
		if count := advance(3); count != 1 {
			t.Fatalf("the same source's redial should wake once: %d events", count)
		}
		answered.Store(false)
		if count := advance(2); count != 0 {
			t.Fatalf("a new failure woke recovery before a redial: %d events", count)
		}
		r.SetHosts(host("replacement-binding"))
		answered.Store(true)
		if count := advance(2); count != 0 {
			t.Fatalf("a replacement inherited the old source's failure: %d events", count)
		}
	})
}

func TestFreshSurveyObserverReportsPartialExplicitRead(t *testing.T) {
	available := NewHosted("available", "https://available.fixture.invalid", WireOpenAICompatible, "")
	available.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
		noteSurveySourceRead(ctx, true)
		return []string{"fixture-model"}, nil
	}
	unavailable := NewHosted("unavailable", "https://unavailable.fixture.invalid", WireOpenAICompatible, "")
	unavailable.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
		noteSurveySourceRead(ctx, false)
		return nil, io.ErrClosedPipe
	}
	r := New(available, unavailable)
	events := observeSourceReads(r)
	if err := r.SurveyContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if signal := sourceReadSignal(events); signal != "partial" {
		t.Fatalf("explicit survey with an incomplete source signaled %s", signal)
	}
	if signal := sourceReadSignal(events); signal != "none" {
		t.Fatalf("explicit survey signaled more than once: %s", signal)
	}
}

func TestFreshSurveyObserverRequiresCompletePrimaryListing(t *testing.T) {
	var checkpointReadable bool
	var folders, checkpoints int
	client := &http.Client{Transport: surveyRoundTripper(func(req *http.Request) (*http.Response, error) {
		status, body := http.StatusOK, ""
		switch req.URL.Path {
		case "/models":
			folders++
			body = `["checkpoints"]`
		case "/models/checkpoints":
			checkpoints++
			if !checkpointReadable {
				status = http.StatusServiceUnavailable
			}
			body = `["fixture.safetensors"]`
		case "/system_stats":
			body = `{"devices":[]}`
		default:
			status = http.StatusNotFound
		}
		return &http.Response{StatusCode: status, Status: http.StatusText(status), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})}
	h := checkpointHost("http://fixture.invalid")
	r := NewWithHTTPClient(client, h)
	events := observeSourceReads(r)
	clock := context.WithValue(t.Context(), demandSurveyKey{}, r)
	for i := 1; i <= 2; i++ {
		r.SetHosts(h)
		if _, err := r.joinSurvey(clock, false); err != nil {
			t.Fatal(err)
		}
		if signal := sourceReadSignal(events); folders != i || checkpoints != i || !r.failedSurveySources[surveyKey(h)] || signal != "none" {
			t.Fatalf("incomplete listing: folders %d, checkpoints %d, failure retained %t, signal %s", folders, checkpoints, r.failedSurveySources[surveyKey(h)], signal)
		}
	}
	checkpointReadable = true
	r.SetHosts(h)
	if _, err := r.joinSurvey(clock, false); err != nil {
		t.Fatal(err)
	}
	if signal := sourceReadSignal(events); folders != 3 || checkpoints != 3 || r.failedSurveySources[surveyKey(h)] || signal != "complete" {
		t.Fatalf("complete listing: folders %d, checkpoints %d, failure retained %t, signal %s", folders, checkpoints, r.failedSurveySources[surveyKey(h)], signal)
	}
}

func TestFreshSurveyObserverRejectsSourceFromReplacedRoster(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		old := NewHosted("fixture", "https://fixture.invalid", WireOpenAICompatible, "")
		old.BindingID = "old-binding"
		entered, release := make(chan struct{}), make(chan struct{})
		old.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
			close(entered)
			<-release
			noteSurveySourceRead(ctx, true)
			return []string{"old-model"}, nil
		}
		r := New(old)
		events := observeSourceReads(r)
		done := make(chan error, 1)
		go func() { done <- r.SurveyContext(ctx) }()
		<-entered
		current := NewHosted(old.Name, old.Base, old.Wire, "")
		current.BindingID = "current-binding"
		current.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
			noteSurveySourceRead(ctx, true)
			return []string{"current-model"}, nil
		}
		r.SetHosts(current)
		close(release)
		if err := <-done; err != nil {
			t.Fatal(err)
		}
		if sourceReadSignal(events) != "none" {
			t.Fatal("a superseded roster woke recovery")
		}
		if err := r.SurveyContext(ctx); err != nil {
			t.Fatal(err)
		}
		if sourceReadSignal(events) != "complete" {
			t.Fatal("the current roster's explicit read did not wake recovery")
		}
	})
}

func listingHost(name string, models func() []string) *Host {
	return &Host{Name: name, Base: "http://" + name + ".invalid", Chat: "/chat",
		installed: func(context.Context, *Host) ([]string, error) { return models(), nil },
		resident:  func(context.Context, *Host) ([]string, error) { return nil, nil },
	}
}

func aliasNames(r *Router) []string {
	families, _ := r.CommittedModels()
	var names []string
	for _, family := range families {
		for _, alias := range family.Names {
			names = append(names, alias.Host+"/"+alias.Name)
		}
	}
	slices.Sort(names)
	return names
}

// A host change while the clock's survey still reads the old hosts starts a
// survey of its own; the older clock survey, finishing last, never replaces
// the newer snapshot (ROUTE-D12).
func TestAnOlderSurveyFinishingLastKeepsTheNewerSnapshot(t *testing.T) {
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var calls atomic.Int32
	old := &Host{Name: "old", Base: "http://old.invalid", Chat: "/chat",
		installed: func(context.Context, *Host) ([]string, error) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-release
			}
			return []string{"old-model"}, nil
		},
		resident: func(context.Context, *Host) ([]string, error) { return nil, nil },
	}
	r := New(old)
	clock := make(chan error, 1)
	go func() {
		_, err := r.joinSurvey(context.Background(), false)
		clock <- err
	}()
	<-started
	r.SetHosts(listingHost("new", func() []string { return []string{"new-model"} }))
	refreshed := make(chan error, 1)
	go func() { refreshed <- r.SurveyContext(context.Background()) }()
	select {
	case err := <-refreshed:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the refresh joined the survey of the old hosts")
	}
	if got := aliasNames(r); !slices.Equal(got, []string{"new/new-model"}) {
		t.Fatalf("after the refresh: %v", got)
	}
	close(release)
	if err := <-clock; err != nil {
		t.Fatal(err)
	}
	if got := aliasNames(r); !slices.Equal(got, []string{"new/new-model"}) {
		t.Fatalf("the older clock survey replaced the newer snapshot: %v", got)
	}
}

type surveyResidencyFunc func(bool) ([]Holder, error)

func (f surveyResidencyFunc) Holders(fresh bool) ([]Holder, error) {
	return f(fresh)
}

func TestSurveyCadenceIgnoresCanceledHostedRead(t *testing.T) {
	for _, answer := range []string{"answered", "failed"} {
		t.Run(answer, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h := NewHosted("cloud", "https://fixture.invalid", WireOpenAICompatible, "")
				r := New(h)
				lifetime, cancel := context.WithCancel(t.Context())
				defer cancel()
				owner := &surveyLifetime{Context: lifetime}
				var reads, compositions atomic.Int32
				h.listing = func(ctx context.Context, _ *Host, _ map[string]string) ([]string, error) {
					reads.Add(1)
					if ctx.Value(r) == owner {
						noteSurveySourceRead(ctx, answer == "answered")
						if answer == "failed" {
							return nil, errors.New("fixture listing failed")
						}
						return []string{"canceled-model"}, nil
					}
					noteSurveySourceRead(ctx, true)
					return []string{"current-model"}, nil
				}
				unblock := make(chan struct{})
				release := sync.OnceFunc(func() { close(unblock) })
				defer release()
				r.SetResidency(surveyResidencyFunc(func(bool) ([]Holder, error) {
					if compositions.Add(1) == 1 {
						<-unblock
					}
					return nil, nil
				}))
				events := observeSourceReads(r)
				done := make(chan error, 1)
				go func() { done <- r.SurveyContext(context.WithValue(lifetime, r, owner)) }()
				synctest.Wait()
				if reads.Load() != 1 || compositions.Load() != 1 {
					t.Fatal("the checked listing did not reach held composition")
				}
				cancel()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("checked survey error = %v", err)
				}

				// Poll uses this exact clock read. The canceled composition
				// is still blocked, so neither its 15m listing nor its failed
				// backoff can make the clock skip the current source read.
				clock := context.WithValue(t.Context(), demandSurveyKey{}, r)
				if _, err := r.joinSurvey(clock, false); err != nil {
					t.Fatal(err)
				}
				if reads.Load() != 2 {
					t.Fatal("clock kept a listing that had never committed")
				}
				release()
				synctest.Wait()
				if _, err := r.joinSurvey(clock, false); err != nil {
					t.Fatal(err)
				}
				if got := aliasNames(r); reads.Load() != 2 || !slices.Equal(got, []string{"cloud/current-model"}) {
					t.Fatalf("want committed hosted listing kept by the clock, got %v after %d reads", got, reads.Load())
				}
				if signal := sourceReadSignal(events); signal != "none" {
					t.Fatalf("canceled listing produced a source signal: %s", signal)
				}
			})
		})
	}
}

// Each kind has a reading bound and only hosted and paired failures back off.
func TestReadingCadenceFollowsTheKindOfHost(t *testing.T) {
	now := time.Now()
	local := listingHost("local", nil)
	hosted := &Host{Name: "cloud", Hosted: true}
	paired := remoteHost("mac", "mac.invalid:443", "", nil)
	var c cadence
	for _, h := range []*Host{local, hosted, paired} {
		if _, kept := c.kept(h, now, DefaultReadingEvery); kept {
			t.Fatalf("%s was kept before any read", h.Name)
		}
	}
	up := hostRead{state: HostState{Up: true}}
	down := hostRead{state: HostState{Up: false, Why: "dial failed"}}
	c.record(local, up, 1, 0, now)
	c.record(hosted, up, 1, 0, now)
	c.record(paired, up, 1, 0, now)
	if _, kept := c.kept(local, now.Add(DefaultReadingEvery-time.Nanosecond), DefaultReadingEvery); !kept {
		t.Fatal("a local engine was due before its bound")
	}
	if _, kept := c.kept(local, now.Add(DefaultReadingEvery), DefaultReadingEvery); kept {
		t.Fatal("a local engine was kept at its bound")
	}
	if _, kept := c.kept(hosted, now.Add(time.Minute), DefaultReadingEvery); !kept {
		t.Fatal("a hosted listing was read again within its interval")
	}
	if _, kept := c.kept(hosted, now.Add(HostedListingEvery), DefaultReadingEvery); kept {
		t.Fatal("a hosted listing was not read after its interval")
	}
	if _, kept := c.kept(paired, now.Add(time.Minute), DefaultReadingEvery); kept {
		t.Fatal("an answering paired runtime was not read at the next tick")
	}
	for _, h := range []*Host{paired, hosted} {
		at, last := now, now
		for failures, wait := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
			c.record(h, down, uint64(failures+2), 0, at)
			last = at
			if _, kept := c.kept(h, at.Add(wait-time.Second), DefaultReadingEvery); !kept {
				t.Fatalf("%s: after %d failures it was read before %v", h.Name, failures+1, wait)
			}
			if _, kept := c.kept(h, at.Add(wait), DefaultReadingEvery); kept {
				t.Fatalf("%s: after %d failures it was not read at %v", h.Name, failures+1, wait)
			}
			at = at.Add(wait)
		}
		c.record(h, up, 1, 0, at)
		if _, kept := c.kept(h, last.Add(time.Minute), DefaultReadingEvery); !kept {
			t.Fatalf("%s: an older read replaced a newer one", h.Name)
		}
	}
	c.record(paired, up, 9, 0, now)
	if _, kept := c.kept(paired, now.Add(time.Minute), DefaultReadingEvery); kept {
		t.Fatal("an answering paired runtime did not reset its backoff")
	}
	c.record(paired, down, 10, 0, now)
	c.reset(1)
	if _, kept := c.kept(paired, now.Add(time.Second), DefaultReadingEvery); kept {
		t.Fatal("a host change did not reset the backoff")
	}
	c.record(paired, down, 11, 0, now)
	if _, kept := c.kept(paired, now.Add(time.Second), DefaultReadingEvery); kept {
		t.Fatal("a survey started under the earlier host list recorded a read")
	}
}

// One failed hosted listing is read again after the first backoff step, not
// kept for HostedListingEvery: the person's models return within minutes of
// a provider error.
func TestAFailedHostedListingIsRetriedOnItsBackoff(t *testing.T) {
	now := time.Now()
	hosted := &Host{Name: "deepseek", Hosted: true}
	var c cadence
	c.record(hosted, hostRead{state: HostState{Up: false, Why: "credential:unknown:deepseek"}}, 1, 0, now)
	if _, kept := c.kept(hosted, now.Add(time.Minute), DefaultReadingEvery); !kept {
		t.Fatal("a failed listing was read again before its backoff")
	}
	if _, kept := c.kept(hosted, now.Add(2*time.Minute), DefaultReadingEvery); kept {
		t.Fatal("a failed hosted listing was kept past its first backoff step")
	}
}

// A credential stored while a survey is already reading its listing wins: the
// stored key is read at once by a survey of its own, and the earlier survey's
// refusal, finishing last, neither records a failure nor replaces the
// snapshot. A fresh call after the store joins the new survey, not the old one.
func TestAStoredCredentialWinsOverASurveyAlreadyReadingItsListing(t *testing.T) {
	listing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":[{"id":"offer-model"}]}`))
	}))
	defer listing.Close()
	var stored atomic.Bool
	var applies atomic.Int32
	entered, release := make(chan struct{}, 1), make(chan struct{})
	r := New(NewHosted("deepseek", listing.URL+"/api/v1", WireOpenAICompatible, "deepseek"))
	r.UseCredentials(func(_ context.Context, _, name, _ string) (map[string]string, error) {
		if applies.Add(1) == 1 {
			// The clock's survey asked before the key was stored.
			entered <- struct{}{}
			<-release
			return nil, &CredentialRefusal{Outcome: "unknown", Name: name}
		}
		if !stored.Load() {
			return nil, &CredentialRefusal{Outcome: "unknown", Name: name}
		}
		return map[string]string{"Authorization": "Bearer stored"}, nil
	})
	clock := make(chan error, 1)
	go func() { _, err := r.joinSurvey(context.Background(), false); clock <- err }()
	<-entered
	stored.Store(true)
	reread := make(chan error, 1)
	go func() { reread <- r.RereadHosts(context.Background(), "deepseek") }()
	select {
	case err := <-reread:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("the stored credential's survey joined the survey already reading the listing")
	}
	if got := aliasNames(r); !slices.Equal(got, []string{"deepseek/offer-model"}) {
		t.Fatalf("after the store: %v", got)
	}
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	close(release)
	if err := <-clock; err != nil {
		t.Fatal(err)
	}
	if got := aliasNames(r); !slices.Equal(got, []string{"deepseek/offer-model"}) {
		t.Fatalf("the earlier survey's refusal replaced the snapshot: %v", got)
	}
	if r.cadence.backingOff(r.Hosts()[0], time.Now()) {
		t.Fatal("the earlier survey's refusal recorded a failure after the store")
	}
}

// A clock survey keeps a hosted listing it read within the interval: the
// provider is asked once, not at every tick.
func TestTheClockKeepsAHostedListingWithinItsInterval(t *testing.T) {
	var reads atomic.Int32
	local := listingHost("ollama", func() []string { reads.Add(1); return []string{"local-model"} })
	r := New(local)
	r.SetHosts(local, &Host{Name: "cloud", Hosted: true, Base: "https://cloud.invalid"})
	r.cadence.record(&Host{Name: "cloud", Hosted: true}, hostRead{state: HostState{Host: "cloud", Up: true, Hosted: true}, installed: []string{"cloud-model"}}, 0, 1, time.Now())
	if _, err := r.joinSurvey(context.Background(), false); err != nil {
		t.Fatal(err)
	}
	if got := aliasNames(r); !slices.Equal(got, []string{"cloud/cloud-model", "ollama/local-model"}) {
		t.Fatalf("clock survey: %v", got)
	}
	if reads.Load() != 1 {
		t.Fatalf("the local engine was read %d times, want 1", reads.Load())
	}
}

// blockingHost lists one model; its first listing waits for release, ignoring
// its context, as a slow server does.
func blockingHost(name string, started chan<- struct{}, release <-chan struct{}) (*Host, *atomic.Int32) {
	var calls atomic.Int32
	return &Host{Name: name, Base: "http://" + name + ".invalid", Chat: "/chat",
		installed: func(context.Context, *Host) ([]string, error) {
			if calls.Add(1) == 1 {
				started <- struct{}{}
				<-release
			}
			return []string{name + "-model"}, nil
		},
		resident: func(context.Context, *Host) ([]string, error) { return nil, nil },
	}, &calls
}

// A fresh call asks a hosted listing skipped by a narrower flight. Their
// overlapping local read uses the one exact owner occurrence.
func TestFreshSurveyAddsUncoveredHostAndSharesPendingRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started, release := make(chan struct{}, 1), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		local, calls := blockingHost("slow", started, release)
		hosted := NewHosted("cloud", "https://fixture.invalid", WireOpenAICompatible, "")
		var hostedReads atomic.Int32
		hosted.listing = func(context.Context, *Host, map[string]string) ([]string, error) {
			hostedReads.Add(1)
			return []string{"hosted-model"}, nil
		}
		r := New(local, hosted)
		r.cadence.record(hosted, hostRead{state: HostState{Host: hosted.Name, Up: true}}, 0, 0, time.Now())
		narrow := make(chan error, 1)
		go func() { _, err := r.joinSurvey(t.Context(), false); narrow <- err }()
		<-started
		fresh := make(chan error, 1)
		go func() { fresh <- r.SurveyContext(t.Context()) }()
		synctest.Wait()
		if calls.Load() != 1 || hostedReads.Load() != 1 {
			t.Fatal("fresh read did not add just the hosted work", calls.Load(), hostedReads.Load())
		}
		unblock()
		for _, done := range []chan error{narrow, fresh} {
			if err := <-done; err != nil {
				t.Fatal(err)
			}
		}
	})
}

// A clock tick during a fresh call's survey joins it: one listing serves both.
func TestATickJoinsAFreshSurveyInFlight(t *testing.T) {
	started, release := make(chan struct{}, 1), make(chan struct{})
	host, calls := blockingHost("slow", started, release)
	r := New(host)
	fresh := make(chan error, 1)
	go func() { fresh <- r.SurveyContext(context.Background()) }()
	<-started
	tick := make(chan error, 1)
	go func() { _, err := r.joinSurvey(context.Background(), false); tick <- err }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	for _, done := range []chan error{fresh, tick} {
		if err := <-done; err != nil {
			t.Fatal(err)
		}
	}
	if calls.Load() != 1 {
		t.Fatalf("the host was listed %d times, want one shared survey", calls.Load())
	}
}

// Offer asks no paired runtime the clock is backing off from, unless the
// caller asks for a fresh survey (ROUTE-D12).
func TestOfferAsksNoPairedRuntimeInBackoff(t *testing.T) {
	r, remote := observeRouter(t, "llama")
	mac := r.Hosts()[0]
	r.cadence.record(mac, hostRead{state: HostState{Up: false, Why: "dial failed"}}, r.surveyGen+1, r.hostsGen, time.Now())
	before := remote.count()
	offers, _, err := r.OfferContext(context.Background(), Request{Op: OpOffer, Placement: PlacementHosted})
	if err != nil || len(offers) != 0 || remote.count() != before {
		t.Fatalf("a backed-off paired runtime was asked: offers=%+v asks=%d->%d err=%v", offers, before, remote.count(), err)
	}
	r.cadence.advance(r.hostsGen, mac.Name)
	if offers, _, err := r.OfferContext(context.Background(), Request{Op: OpOffer, Placement: PlacementHosted}); err != nil || len(offers) != 1 {
		t.Fatalf("an answering paired runtime was not asked: %+v %v", offers, err)
	}
}

// An ObserveOffer wait that ends with no new survey answers an age at least
// as long as the wait: the age is measured when the answer is sent
// (ROUTE-D11).
func TestObserveOfferAgeIsMeasuredWhenTheAnswerIsSent(t *testing.T) {
	r, _ := observeRouter(t, "llama")
	first, err := r.ObserveOffer(context.Background(), hostedOffer, "", 0)
	if err != nil {
		t.Fatal(err)
	}
	wait := 300 * time.Millisecond
	request := hostedOffer
	request.Cursor, request.Wait = first.Cursor, wait
	answer := r.AnswerContext(context.Background(), request, boundSeen())
	if answer.Err() != nil || answer.Cursor != first.Cursor {
		t.Fatalf("unchanged wait = %+v", answer)
	}
	if answer.AgeMS < wait.Milliseconds() {
		t.Fatalf("age %d ms after a %v wait with no survey", answer.AgeMS, wait)
	}
}

// A failed foreground Offer contributes nothing to that call. A cursor wait
// still holds the last authenticated projection. A typed access refusal can
// withdraw it, and only a new successful Offer restores it.
func TestPairedProjectionKeepsPriorAnswerAcrossUnavailability(t *testing.T) {
	failing := &failingOnce{countingRemote: countingRemote{}}
	failing.set("llama")
	r := New(remoteHost("mac", "mac.test:443", "", func(context.Context) remoteRouter { return failing }))
	first, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0)
	if err != nil || len(first.Offers) != 1 {
		t.Fatal(first, err)
	}
	failing.fail.Store(true)
	if offers, _, err := r.OfferContext(t.Context(), hostedOffer); err != nil || len(offers) != 0 {
		t.Fatal(offers, err)
	}
	if cached, err := r.ObserveOffer(t.Context(), hostedOffer, first.Cursor, 0); err != nil || cached.Cursor != first.Cursor {
		t.Fatal(cached, err)
	}
	failing.fail.Store(false)
	failing.deny.Store(true)
	if offers, _, err := r.OfferContext(t.Context(), hostedOffer); err != nil || len(offers) != 0 {
		t.Fatal(offers, err)
	}
	if _, err := r.ObserveOffer(t.Context(), hostedOffer, first.Cursor, 0); !errors.Is(err, errOfferProjectionUnavailable) {
		t.Fatal("a current remote refusal left a usable projection", err)
	}
	failing.deny.Store(false)
	if restored, err := r.ObserveOffer(t.Context(), hostedOffer, "", 0); err != nil || len(restored.Offers) != 1 {
		t.Fatal(restored, err)
	}
}

type failingOnce struct {
	countingRemote
	fail atomic.Bool
	deny atomic.Bool
}

func (f *failingOnce) Offer(request wire.OfferRequest) (wire.OfferSnapshot, error) {
	if f.fail.Load() {
		return wire.OfferSnapshot{}, context.DeadlineExceeded
	}
	if f.deny.Load() {
		return wire.OfferSnapshot{Outcome: wire.OfferOutcomeNotPermitted}, nil
	}
	return f.countingRemote.Offer(request)
}

func TestModelOffersStaySeparateAndDropWhenTheirOccurrenceChanges(t *testing.T) {
	base := listingHost("provider", func() []string { return []string{"ordinary-model"} })
	base.BindingID = "old-binding"
	replacement := listingHost("provider", func() []string { return []string{"replacement-model"} })
	replacement.BindingID = "new-binding"
	r := New(base)
	var current atomic.Bool
	current.Store(true)
	setSource := func(change bool, fail error) {
		r.SetModelOffersSource(func(_ context.Context, hosts []*Host, _ []HeldObject) ([]ModelEngine, func() bool, error) {
			if change && hosts[0] == base {
				// The Registry read already finished, but its original roster
				// is displaced before Router has published the result.
				r.SetHosts(replacement)
			}
			return []ModelEngine{{Host: "provider", Model: "offered-model", Engine: "engine", Source: "offer"}}, current.Load, fail
		})
	}
	assert := func(alias string, offered bool) {
		t.Helper()
		families, _ := r.CommittedModels()
		if names := aliasNames(r); !slices.Equal(names, []string{"provider/" + alias}) {
			t.Fatalf("ordinary survey families changed: %v", names)
		}
		count := 0
		for _, family := range families {
			if len(family.Offered) == 0 {
				continue
			}
			if family.Family != "offered" || len(family.Names) != 0 || len(family.Objects) != 0 || len(family.HeldIn) != 0 {
				t.Fatalf("offer was treated as inventory: %+v", family)
			}
			count += len(family.Offered)
		}
		if offered != (count == 1) || count > 1 {
			t.Fatalf("expected offer %v, got %d", offered, count)
		}
	}
	survey := func() {
		t.Helper()
		if err := r.SurveyContext(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	setSource(false, nil)
	survey()
	assert("ordinary-model", true)
	current.Store(false)
	assert("ordinary-model", false)
	current.Store(true)
	setSource(false, errors.New("last page unavailable"))
	survey()
	assert("ordinary-model", false)
	setSource(true, nil)
	survey()
	assert("ordinary-model", false)
	survey()
	assert("replacement-model", true)
	r.SetHosts(base)
	assert("replacement-model", false)
}

func TestModelOffersLeaveTimeForOrdinarySurvey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		model := "initial-model"
		r := NewWithHTTPClient(&http.Client{}, listingHost("provider", func() []string { return []string{model} }))
		wait := false
		started := make(chan struct{}, 1)
		r.SetModelOffersSource(func(ctx context.Context, _ []*Host, _ []HeldObject) ([]ModelEngine, func() bool, error) {
			if wait {
				started <- struct{}{}
				<-ctx.Done()
				return nil, nil, ctx.Err()
			}
			return []ModelEngine{{Host: "provider", Model: "offered-model", Engine: "engine", Source: "offer"}}, func() bool { return true }, nil
		})
		if err := r.SurveyContext(t.Context()); err != nil {
			t.Fatal(err)
		}
		families, _ := r.CommittedModels()
		if len(families) != 2 {
			t.Fatalf("initial overlay: %+v", families)
		}
		model, wait = "fresh-model", true
		ctx, cancel := context.WithTimeout(t.Context(), 2*observeReplyMargin)
		defer cancel()
		if err := r.SurveyContext(ctx); err != nil || ctx.Err() != nil {
			t.Fatalf("optional read consumed the caller's deadline: %v, %v", err, ctx.Err())
		}
		<-started
		families, _ = r.CommittedModels()
		if len(families) != 1 || len(families[0].Offered) != 0 || !slices.Equal(aliasNames(r), []string{"provider/fresh-model"}) {
			t.Fatalf("changed ordinary inventory did not survive the optional cutoff: %+v", families)
		}
		model = "abandoned-model"
		cancelled, stop := context.WithCancel(t.Context())
		done := make(chan error, 1)
		go func() { done <- r.SurveyContext(cancelled) }()
		<-started
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("caller cancellation was lost: %v", err)
		}
		synctest.Wait()
		if names := aliasNames(r); !slices.Equal(names, []string{"provider/fresh-model"}) {
			t.Fatalf("cancelled survey published inventory: %v", names)
		}
	})
}

func TestDemandKeepsLateHostAndPublishesAnsweredHost(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readLate := false
		var attempts atomic.Int32
		release, finished := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		late := listingHost("late", func() []string { return []string{"retained-model"} })
		prior := late.installed
		late.installed = func(ctx context.Context, h *Host) ([]string, error) {
			if readLate {
				if attempts.Add(1) == 1 {
					defer close(finished)
				}
				<-release
				return []string{"late-model"}, nil
			}
			return prior(ctx, h)
		}
		fastModel := "before-model"
		fast := listingHost("fast", func() []string { return []string{fastModel} })
		r := New(late, fast)
		r.Survey()
		_, before := r.CommittedModels()
		time.Sleep(DefaultReadingEvery)
		readLate, fastModel = true, "after-model"
		const readBudget = observeReplyMargin + observeReplyMargin
		ctx, cancel := context.WithTimeout(t.Context(), readBudget)
		deadline, _ := ctx.Deadline()
		defer cancel()
		if _, at, err := r.ModelsContext(ctx, false); err != nil || !at.Equal(before) {
			t.Fatalf("partial read age = %v, want %v, err %v", at, before, err)
		}
		if time.Until(deadline) < observeReplyMargin {
			t.Fatal("collection consumed the caller's reply margin")
		}
		for range 3 {
			next, cancelNext := context.WithTimeout(t.Context(), readBudget)
			_, at, err := r.ModelsContext(next, false)
			cancelNext()
			if err != nil || at != before || attempts.Load() != 1 {
				t.Fatal("repeat read duplicated the host operation or lost the prior age", at, err, attempts.Load())
			}
		}
		unblock()
		<-finished
		synctest.Wait()
		if got := aliasNames(r); !slices.Equal(got, []string{"fast/after-model", "late/late-model"}) {
			t.Fatalf("the late reading did not commit by itself: %v", got)
		}
	})
}

func TestDemandKeepsHoldersWhenSourceIgnoresCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		name := "before-model"
		r := New(listingHost("fast", func() []string { return []string{name} }))
		var calls atomic.Int32
		release, finished := make(chan struct{}), make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		r.SetResidency(surveyResidencyFunc(func(bool) ([]Holder, error) {
			switch calls.Add(1) {
			case 1:
				return []Holder{{Program: "before"}}, nil
			case 2:
				defer close(finished)
			}
			<-release
			return []Holder{{Program: "late"}}, nil
		}))
		r.Survey()
		time.Sleep(DefaultReadingEvery)
		name = "after-model"
		const readBudget = observeReplyMargin + observeReplyMargin
		ctx, cancel := context.WithTimeout(t.Context(), readBudget)
		defer cancel()
		deadline, _ := ctx.Deadline()
		_, held, why, _, _, err := r.ResidencyContext(ctx, false)
		if err != nil || why != "" || len(held) != 1 || held[0].Program != "before" || calls.Load() != 2 {
			t.Fatal(held, why, err, calls.Load())
		}
		if time.Until(deadline) < observeReplyMargin || !slices.Equal(aliasNames(r), []string{"fast/after-model"}) {
			t.Fatal("holder collection delayed the reply or discarded a timely listing")
		}
		for range 3 {
			time.Sleep(DefaultReadingEvery)
			next, cancelNext := context.WithTimeout(t.Context(), readBudget)
			_, held, why, _, _, err := r.ResidencyContext(next, false)
			cancelNext()
			if err != nil || why != "" || len(held) != 1 || held[0].Program != "before" || calls.Load() != 2 {
				t.Fatal("repeat read duplicated holder work or published an unknown sample", held, why, err, calls.Load())
			}
		}
		unblock()
		<-finished
		synctest.Wait()
		if _, held, _, _, _ := r.CommittedResidency(); len(held) != 1 || held[0].Program != "before" {
			t.Fatal("late holder reply altered the publication", held)
		}
	})
}

func TestRouteDiagnosticsUseSamePublicationEvenWhenAgeRepeats(t *testing.T) {
	host := listingHost("fixture", func() []string { return []string{"family-model:q4"} })
	r := New(host)
	r.Survey()
	before := r.committedSnapshot()
	stale := before
	stale.hosts = []HostState{{Host: host.Name, Why: "replacement reading"}}
	var once sync.Once
	host.CurrentUnavailable = func(context.Context) string {
		once.Do(func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			r.snap, r.snapGen = stale, r.snapGen+1
		})
		return ""
	}
	ctx := r.CommittedReadContext(t.Context())
	decision, states, err := r.RouteWithHostStates(ctx, Request{Model: "family-model:q4"})
	current, _, _, _, age := r.CommittedResidency()
	if err != nil || decision == nil || !slices.EqualFunc(states, before.hosts, func(a, b HostState) bool { return a.Host == b.Host && a.Why == b.Why }) ||
		age != before.at || len(current) != 1 || current[0].Why != "replacement reading" {
		t.Fatal(decision, states, current, age, err)
	}
}

func TestInFlightHostSampleCannotCrossRosterReplacement(t *testing.T) {
	for _, remove := range []bool{false, true} {
		name := "replace same-key creation"
		if remove {
			name = "remove and restore stable key"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				started, release := make(chan struct{}, 1), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				old, calls := blockingHost("engine", started, release)
				old.BindingID = "stable-engine"
				r := New(old)
				oldDone := make(chan error, 1)
				go func() { oldDone <- r.SurveyContext(t.Context()) }()
				<-started
				var newCalls atomic.Int32
				replacement := listingHost("engine", func() []string { newCalls.Add(1); return []string{"replacement-model"} })
				replacement.Base, replacement.BindingID = old.Base, old.BindingID
				if remove {
					r.SetHosts()
				}
				r.SetHosts(replacement)
				if _, _, err := r.ModelsContext(t.Context(), false); !errors.Is(err, ErrListNotReady) || len(aliasNames(r)) != 0 || calls.Load() != 1 || newCalls.Load() != 0 {
					t.Fatal("an in-progress old occurrence was reused or duplicated", err, aliasNames(r), calls.Load(), newCalls.Load())
				}
				unblock()
				if err := <-oldDone; err != nil || len(aliasNames(r)) != 0 {
					t.Fatal("the late old roster published in the replacement", err, aliasNames(r))
				}
				if _, _, err := r.ModelsContext(t.Context(), false); err != nil || newCalls.Load() != 1 || !slices.Equal(aliasNames(r), []string{"engine/replacement-model"}) {
					t.Fatal("new roster did not independently read its replacement", err, newCalls.Load(), aliasNames(r))
				}
			})
		})
	}
}
