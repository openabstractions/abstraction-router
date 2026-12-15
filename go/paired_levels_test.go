package router

import (
	"context"
	"slices"
	"testing"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// A model only a paired runtime serves keeps the reasoning efforts that
// runtime's router reports, so an app's model list shows its thinking
// levels. Two of the remote's aliases of one name keep the efforts both take.
func TestPairedAliasCarriesTheRemotesReasoningEfforts(t *testing.T) {
	high := wire.ReasoningEffort("high")
	reasoning := func(efforts ...string) *wire.ModelCapabilities {
		r := &wire.ReasoningSupport{DefaultEffort: &high}
		for _, e := range efforts {
			r.Efforts = append(r.Efforts, wire.ReasoningEffort(e))
		}
		return &wire.ModelCapabilities{Reasoning: r}
	}
	peer := &fakeRemote{models: wire.ModelsSnapshot{Models: []wire.Family{{Family: "p", Names: []wire.Alias{
		{Host: "ollama", Name: "p", Servable: true, Profiles: []string{ProfileChat}, Capabilities: reasoning("none", "low", "high")},
		{Host: "lemonade", Name: "p", Servable: true, Profiles: []string{ProfileChat}, Capabilities: reasoning("low", "high")},
	}}}}}
	r := New(remoteHost("mac", "mac.test:443", "", func(context.Context) remoteRouter { return peer }))
	r.Survey()
	families, _ := r.Models(false)
	for _, f := range families {
		for _, a := range f.Names {
			if a.Host != "mac" || a.Name != "p" {
				continue
			}
			got := a.Capabilities
			if got == nil || got.Reasoning == nil || !slices.Equal(got.Reasoning.Efforts, []wire.ReasoningEffort{"low", "high"}) ||
				got.Reasoning.DefaultEffort == nil || *got.Reasoning.DefaultEffort != high {
				t.Fatalf("paired alias capabilities: %+v", got)
			}
			return
		}
	}
	t.Fatalf("no paired alias in %+v", families)
}
