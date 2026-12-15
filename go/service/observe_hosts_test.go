package service

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	router "github.com/openabstractions/abstraction-router/go"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	client "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// hostsFixture is a served router over one hosted server whose model list
// the test changes. listings counts the server's reads: only the test's own
// surveys make one.
type hostsFixture struct {
	r        *router.Router
	c        *client.RouterClient
	listings atomic.Int64
	mu       sync.Mutex
	models   []string
	actions  []string
	refusal  error
}

func newHostsFixture(t *testing.T) *hostsFixture {
	t.Helper()
	f := &hostsFixture{models: []string{"first-model"}}
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		f.listings.Add(1)
		f.mu.Lock()
		defer f.mu.Unlock()
		ids := make([]string, len(f.models))
		for i, m := range f.models {
			ids[i] = fmt.Sprintf(`{"id":%q}`, m)
		}
		fmt.Fprintf(w, `{"data":[%s]}`, strings.Join(ids, ","))
	}))
	t.Cleanup(upstream.Close)
	f.r = router.New(router.NewHosted("openrouter", upstream.URL+"/api/v1", router.WireOpenAICompatible, ""))
	f.r.Survey()
	f.c = serveRouter(t, f.r, func(h *Host) error {
		return h.EnablePolicy(func(_ context.Context, _ *identity.Peer, action, resource string) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			f.actions = append(f.actions, action+" "+resource)
			return f.refusal
		})
	})
	return f
}

func (f *hostsFixture) setModels(models ...string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.models = models
}

func (f *hostsFixture) refuse(err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.refusal = err
}

// follow long-polls ObserveHosts from after until stop closes, sending every
// answer it gets.
func (f *hostsFixture) follow(t *testing.T, after string, waitMs int64, stop <-chan struct{}) <-chan client.HostsObservation {
	answers := make(chan client.HostsObservation, 16)
	go func() {
		defer close(answers)
		for {
			select {
			case <-stop:
				return
			default:
			}
			got, err := f.c.ObserveHosts(after, waitMs)
			if err != nil {
				t.Error(err)
				return
			}
			answers <- got
			if got.Outcome != client.HostsObservationOutcomeChanged && got.Outcome != client.HostsObservationOutcomeUnchanged {
				return
			}
			after = got.Next
		}
	}()
	return answers
}

// nextChanged waits for the follower's next changed answer, skipping
// unchanged ones.
func nextChanged(t *testing.T, answers <-chan client.HostsObservation, within time.Duration) client.HostsObservation {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case got, ok := <-answers:
			if !ok {
				t.Fatal("the follower stopped")
			}
			if got.Outcome == client.HostsObservationOutcomeChanged {
				return got
			}
			if got.Outcome != client.HostsObservationOutcomeUnchanged {
				t.Fatalf("follower answer %+v", got)
			}
		case <-deadline:
			t.Fatal("no changed answer")
		}
	}
}

// noChanged fails on any changed answer during d.
func noChanged(t *testing.T, answers <-chan client.HostsObservation, d time.Duration) {
	t.Helper()
	deadline := time.After(d)
	for {
		select {
		case got, ok := <-answers:
			if !ok {
				t.Fatal("the follower stopped")
			}
			if got.Outcome != client.HostsObservationOutcomeUnchanged {
				t.Fatalf("answer %+v without a change", got)
			}
		case <-deadline:
			return
		}
	}
}

// TestObserveHostsOverIPC: over the framed service, an empty after answers
// changed at once under the right Hosts decides, an unchanged wait answers
// its own cursor after the wait without surveying, and a follower gets
// exactly one changed answer per change: a survey commit that changed the
// hosts, a declaration change and a routing decision. A survey that finds
// nothing new answers nothing.
func TestObserveHostsOverIPC(t *testing.T) {
	f := newHostsFixture(t)
	listed := f.listings.Load()
	first, err := f.c.WithContext(context.Background()).ObserveHosts("", 0)
	if err != nil || first.Outcome != client.HostsObservationOutcomeChanged || first.Next == "" {
		t.Fatalf("first observation %+v %v", first, err)
	}
	f.mu.Lock()
	if len(f.actions) == 0 || f.actions[0] != ActionInventory+" "+ResourceInventory {
		t.Fatalf("policy asked %q, want what Hosts asks", f.actions)
	}
	f.mu.Unlock()

	start := time.Now()
	same, err := f.c.ObserveHosts(first.Next, 300)
	if err != nil || same.Outcome != client.HostsObservationOutcomeUnchanged || same.Next != first.Next {
		t.Fatalf("unchanged wait %+v %v", same, err)
	}
	if waited := time.Since(start); waited < 250*time.Millisecond {
		t.Fatalf("an unchanged wait answered after %v", waited)
	}
	if got := f.listings.Load(); got != listed {
		t.Fatalf("observing read the server %d times; it never surveys", got-listed)
	}

	stop := make(chan struct{})
	answers := f.follow(t, first.Next, 1000, stop)
	// The follower ends its last wait before the service stops.
	defer func() {
		close(stop)
		for range answers {
		}
	}()
	time.Sleep(100 * time.Millisecond)

	// A survey that finds the same hosts wakes nobody's answer.
	f.r.Survey()
	noChanged(t, answers, 400*time.Millisecond)

	// A survey commit that changes the hosts: one answer.
	f.setModels("first-model", "second-model")
	f.r.Survey()
	changed := nextChanged(t, answers, 5*time.Second)
	if changed.Next == first.Next {
		t.Fatalf("changed answer kept the cursor %+v", changed)
	}
	noChanged(t, answers, 400*time.Millisecond)

	// A declaration change, as the runtime makes it: new hosts, then a survey.
	extra := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":[{"id":"third-model"}]}`))
	}))
	defer extra.Close()
	f.r.SetHosts(append(f.r.Hosts(), router.NewHosted("together", extra.URL+"/v1", router.WireOpenAICompatible, ""))...)
	f.r.Survey()
	nextChanged(t, answers, 5*time.Second)
	noChanged(t, answers, 400*time.Millisecond)

	// A routing decision enters the audit Hosts answers.
	if _, err := f.c.Pick(client.PickRequest{Model: "second-model"}); err != nil {
		t.Fatal(err)
	}
	nextChanged(t, answers, 5*time.Second)
	noChanged(t, answers, 400*time.Millisecond)
}

// TestObserveHostsRefusals: a cursor of another router instance reads gap
// with the cursor given back, a malformed cursor reads invalid, a wait past
// 30 s is never sent, and a refused
// or undecided Hosts right reads forbidden or unavailable, each with an empty
// next.
func TestObserveHostsRefusals(t *testing.T) {
	f := newHostsFixture(t)
	other := newHostsFixture(t)
	foreign, err := other.c.ObserveHosts("", 0)
	if err != nil || foreign.Outcome != client.HostsObservationOutcomeChanged {
		t.Fatalf("other instance %+v %v", foreign, err)
	}
	gap, err := f.c.ObserveHosts(foreign.Next, 1000)
	if err != nil || gap.Outcome != client.HostsObservationOutcomeGap || gap.Next != foreign.Next {
		t.Fatalf("foreign cursor %+v %v", gap, err)
	}
	invalid, err := f.c.ObserveHosts("epoch:scope:stamp", 0)
	if err != nil || invalid.Outcome != client.HostsObservationOutcomeInvalid || invalid.Next != "" {
		t.Fatalf("malformed cursor %+v %v", invalid, err)
	}
	first, err := f.c.ObserveHosts("", 0)
	if err != nil {
		t.Fatal(err)
	}
	// The generated writer refuses a wait past 30 s before sending it; the
	// service's own invalid answer is in the router package's tests.
	if long, err := f.c.ObserveHosts(first.Next, 30001); err == nil {
		t.Fatalf("wait past 30 s was sent: %+v", long)
	}
	f.refuse(errors.New("not granted"))
	denied, err := f.c.ObserveHosts(first.Next, 0)
	if err != nil || denied.Outcome != client.HostsObservationOutcomeForbidden || denied.Next != "" {
		t.Fatalf("refused observation %+v %v", denied, err)
	}
	f.refuse(ErrPolicyUnavailable)
	undecided, err := f.c.ObserveHosts("", 0)
	if err != nil || undecided.Outcome != client.HostsObservationOutcomeUnavailable || undecided.Next != "" {
		t.Fatalf("undecided observation %+v %v", undecided, err)
	}
}

// TestObserveHostsRecheckEndsAWait: a right withdrawn while a caller waits
// ends the wait at the next wake as forbidden, with no cursor (ROUTE-D17,
// WATCH-W4).
func TestObserveHostsRecheckEndsAWait(t *testing.T) {
	f := newHostsFixture(t)
	first, err := f.c.ObserveHosts("", 0)
	if err != nil {
		t.Fatal(err)
	}
	answer := make(chan client.HostsObservation, 1)
	go func() {
		got, err := f.c.ObserveHosts(first.Next, 10000)
		if err != nil {
			t.Error(err)
		}
		answer <- got
	}()
	time.Sleep(200 * time.Millisecond)
	f.refuse(errors.New("withdrawn"))
	f.setModels("first-model", "second-model")
	f.r.Survey()
	select {
	case got := <-answer:
		if got.Outcome != client.HostsObservationOutcomeForbidden || got.Next != "" {
			t.Fatalf("withdrawn wait %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the wait outlived its right")
	}
}

// A paired runtime's caller is gated as its Hosts is: route alone reads
// forbidden, and inventory.read observes under a cursor bound to that caller.
func TestRemoteObserveHostsGatedAsHosts(t *testing.T) {
	r := router.New()
	routeOnly := Remote(context.Background(), r, remoteCaller(t, "route only"), func(_ context.Context, _ RemoteCaller, action, resource string) error {
		if action == ActionRoute && resource == ResourceRoutes {
			return nil
		}
		return errors.New("not granted")
	})
	got, err := routeOnly.ObserveHosts("", 0)
	if err != nil || got.Outcome != wire.HostsObservationOutcomeForbidden || got.Next != "" {
		t.Fatalf("remote ObserveHosts with route alone: %+v %v", got, err)
	}
	permit := func(context.Context, RemoteCaller, string, string) error { return nil }
	first := Remote(context.Background(), r, remoteCaller(t, "first key"), permit)
	second := Remote(context.Background(), r, remoteCaller(t, "second key"), permit)
	mine, err := first.ObserveHosts("", 0)
	if err != nil || mine.Outcome != wire.HostsObservationOutcomeChanged || mine.Next == "" {
		t.Fatalf("remote first observation %+v %v", mine, err)
	}
	if again, err := first.ObserveHosts(mine.Next, 0); err != nil || again.Outcome != wire.HostsObservationOutcomeUnchanged || again.Next != mine.Next {
		t.Fatalf("remote own cursor %+v %v", again, err)
	}
	if theirs, err := second.ObserveHosts(mine.Next, 0); err != nil || theirs.Outcome != wire.HostsObservationOutcomeGap || theirs.Next != mine.Next {
		t.Fatalf("another caller's cursor %+v %v", theirs, err)
	}
}
