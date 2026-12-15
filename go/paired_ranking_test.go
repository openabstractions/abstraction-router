package router

import (
	"context"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// pairedClockRemote is a paired runtime whose Models listing takes trip on
// the clock the router times it with.
type pairedClockRemote struct {
	fakeRemote
	clock *time.Time
	trip  time.Duration
}

func (p *pairedClockRemote) Models(fresh bool) (wire.ModelsSnapshot, error) {
	*p.clock = p.clock.Add(p.trip)
	return p.fakeRemote.Models(fresh)
}

// A paired runtime already holding the model outranks a local
// server that would load it when its measured round trip is at most 20 ms.
func TestPairedHolderNearbyOutranksALocalLoad(t *testing.T) {
	for _, c := range []struct {
		trip    time.Duration
		host    string
		verdict string
	}{
		{15 * time.Millisecond, "pc", Hosted},
		{25 * time.Millisecond, "lmstudio", WouldLoad},
	} {
		now := time.Unix(1000, 0)
		peer := &pairedClockRemote{clock: &now, trip: c.trip, fakeRemote: fakeRemote{models: wire.ModelsSnapshot{Models: []wire.Family{{
			Family: "qwen3",
			Names:  []wire.Alias{{Host: "llama", Name: "qwen3:8b", Resident: true, Servable: true, Profiles: []string{ProfileChat}}},
		}}}}}
		paired := remoteHost("pc", "pc.test:443", "", func(context.Context) remoteRouter { return peer })
		paired.remote.now = func() time.Time { return now }
		r := New(LMStudio(hostWithModels(t, "qwen3:8b")), paired)
		r.Survey()
		d, _ := r.Route(Request{Model: "qwen3:8b"})
		if d.Host != c.host || d.Verdict != c.verdict {
			t.Fatalf("%v round trip: routed to %s (%s), want %s (%s): %s", c.trip, d.Host, d.Verdict, c.host, c.verdict, d.Why)
		}
	}
}

// The order: local resident, local would-load, paired
// resident, paired would-load, then third-party hosted. A paired runtime
// outranks a hosted server for a model both list, and a far paired holder
// ranks after a local load.
func TestPairedRuntimesRankBetweenThisMachineAndHostedServers(t *testing.T) {
	f := newFakeHosted(t, "anthropic/claude-sonnet-5", "qwen3:8b")
	applier := &fakeApplier{known: map[string]string{"openrouter": hostedSecret}}
	now := time.Unix(1000, 0)
	peer := &pairedClockRemote{clock: &now, trip: 40 * time.Millisecond, fakeRemote: fakeRemote{models: wire.ModelsSnapshot{Models: []wire.Family{
		{Family: "claude-sonnet-5", Names: []wire.Alias{{Host: "llama", Name: "anthropic/claude-sonnet-5", Servable: true, Profiles: []string{ProfileChat}}}},
		{Family: "qwen3", Names: []wire.Alias{{Host: "llama", Name: "qwen3:8b", Resident: true, Servable: true, Profiles: []string{ProfileChat}}}},
	}}}}
	pc := remoteHost("pc", "pc.test:443", "", func(context.Context) remoteRouter { return peer })
	pc.remote.now = func() time.Time { return now }
	r := New(LMStudio(hostWithModels(t, "qwen3:8b")), pc, NewHosted("openrouter", f.server.URL+"/api/v1", WireOpenAICompatible, "openrouter"))
	r.UseCredentials(applier.apply)
	r.Survey()
	for _, c := range []struct{ model, host string }{
		{"anthropic/claude-sonnet-5", "pc"},
		{"qwen3:8b", "lmstudio"},
	} {
		if d, _ := r.Route(Request{Model: c.model}); d.Host != c.host {
			t.Fatalf("%s routed to %s (%s), want %s: %s", c.model, d.Host, d.Verdict, c.host, d.Why)
		}
	}
	local := []string{"openrouter", "pc"}
	if d, _ := r.Route(Request{Model: "qwen3:8b", Hosts: &local}); d.Host != "pc" {
		t.Fatalf("a paired holder lost to a hosted server: %+v", d)
	}
}
