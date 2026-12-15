package service

import (
	"context"
	"errors"
	"sync"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	router "github.com/openabstractions/abstraction-router/go"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// fakeResidents records each Unload it is asked and answers unloaded.
type fakeResidents struct {
	mu    sync.Mutex
	asked []string
}

func (f *fakeResidents) Load(context.Context, *identity.Peer, string, string) wire.ResidentChange {
	return wire.ResidentChange{Outcome: wire.ResidentOutcomeUnsupported}
}

func (f *fakeResidents) Unload(_ context.Context, caller *identity.Peer, host, model string) wire.ResidentChange {
	if caller == nil {
		return wire.ResidentChange{Outcome: wire.ResidentOutcomeInvalid}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, host+" "+model)
	return wire.ResidentChange{Outcome: wire.ResidentOutcomeUnloaded, Freed: 4096}
}

func (f *fakeResidents) Unloadable(host string) bool { return host == "oa" }
func (f *fakeResidents) Loadable(string) bool        { return false }

func (f *fakeResidents) calls() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.asked...)
}

// residents@1 is served on router@1's endpoint. A host it cannot change
// answers unsupported before any rights decision, so no question is raised
// for it. Each other call is decided as abstraction.router/resident.unload
// on abstraction.router/residents@1 before it reaches the runtime: a
// refused caller gets forbidden and nothing is unloaded, a granted one gets
// the runtime's answer for its own bound identity.
func TestResidentsUnloadIsDecidedBeforeItReachesTheRuntime(t *testing.T) {
	if err := identity.CanEver(router.Bound); err != nil {
		t.Skip(err)
	}
	residents := &fakeResidents{}
	var mu sync.Mutex
	var decided []string
	permit := false
	endpoint := endpointFor(t)
	h, err := Listen(endpoint, router.New())
	if err != nil {
		t.Fatal(err)
	}
	if err := h.EnablePolicy(func(_ context.Context, _ *identity.Peer, action, resource string) error {
		mu.Lock()
		defer mu.Unlock()
		decided = append(decided, action+" "+resource)
		if permit {
			return nil
		}
		return errors.New("not granted")
	}); err != nil {
		t.Fatal(err)
	}
	if err := h.EnableResidents(residents); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	c := wire.NewResidentsClient(listen.FrameClient{Endpoint: endpoint})

	if got, err := c.Unload("lmstudio", "qwen"); err != nil || got.Outcome != wire.ResidentOutcomeUnsupported {
		t.Fatalf("unload on a host residents cannot change: %+v, %v", got, err)
	}
	if got, err := c.Load("oa", "qwen"); err != nil || got.Outcome != wire.ResidentOutcomeUnsupported {
		t.Fatalf("load where nothing loads: %+v, %v", got, err)
	}
	refused, err := c.Unload("oa", "qwen")
	if err != nil || refused.Outcome != wire.ResidentOutcomeForbidden || len(residents.calls()) != 0 {
		t.Fatalf("refused unload: %+v, %v; runtime asked %v", refused, err, residents.calls())
	}
	mu.Lock()
	permit = true
	mu.Unlock()
	got, err := c.Unload("oa", "qwen")
	if err != nil || got.Outcome != wire.ResidentOutcomeUnloaded || got.Host != "oa" || got.Model != "qwen" || got.Freed != 4096 {
		t.Fatalf("granted unload: %+v, %v", got, err)
	}
	if calls := residents.calls(); len(calls) != 1 || calls[0] != "oa qwen" {
		t.Fatalf("runtime asked %v", calls)
	}
	mu.Lock()
	defer mu.Unlock()
	want := ActionResidentUnload + " " + ResourceResidents
	if len(decided) != 2 || decided[0] != want || decided[1] != want {
		t.Fatalf("decided %v, want two of %s", decided, want)
	}
}
