package router

import (
	"fmt"
	"strings"
	"testing"
)

// Architect ruling 2026-11-28 B, amendment: engine bindings travel as
// engine.<id>.binding and engine.<id>.binding_reason, enter a description's
// map first, and count against its 32 entries beside residency and model
// capabilities.
func TestEngineBindingFactsShareTheThirtyTwoEntries(t *testing.T) {
	engines := []Engine{
		{ID: "llamacpp", Binding: "http-path", BindingReason: "the publisher's llama-server binds its own socket path"},
		{ID: "sdcpp", Binding: "loopback", BindingReason: "the publisher's sd-server listens on TCP alone"},
		{ID: "plain", Binding: "oa-ipc"},
	}
	facts := EngineBindingCapabilities(engines)
	if len(facts) != 5 || facts["engine.sdcpp.binding"] != "loopback" || facts["engine.plain.binding_reason"] != "" {
		t.Fatalf("facts %v", facts)
	}
	got := ParseEngineBindingCapabilities(facts)
	if len(got) != 3 || got[0].ID != "llamacpp" || got[1] != (Engine{ID: "plain", Binding: "oa-ipc"}) || got[2] != engines[1] {
		t.Fatalf("parsed %+v", got)
	}

	long := Engine{ID: strings.Repeat("e", 60), Binding: "loopback", BindingReason: "r"}
	if left := EngineBindingCapabilities([]Engine{long, {ID: "x", Binding: "loopback", BindingReason: strings.Repeat("r", 257)}}); len(left) != 0 {
		t.Fatalf("over-bound facts stated: %v", left)
	}

	var names []string
	contexts := map[string]int64{}
	var models []ResidentModel
	for i := range residentLimit {
		name := fmt.Sprintf("model-%d", i)
		names = append(names, name)
		contexts[name] = 4096
		models = append(models, ResidentModel{Model: name, Bytes: 1 << 30})
	}
	resident := ResidentModelCapabilities(names, contexts, models, engines...)
	if len(resident) > capabilityEntryLimit {
		t.Fatalf("%d entries", len(resident))
	}
	if stated := ParseEngineBindingCapabilities(resident); len(stated) != 3 {
		t.Fatalf("residency displaced the engine facts: %+v", stated)
	}
	if parsed, ok := ParseResidentCapabilities(resident); !ok || len(parsed) == 0 {
		t.Fatalf("residency beside the engine facts: %v %v", parsed, ok)
	}

	caps := map[string]*ModelCapabilities{}
	for _, name := range names {
		caps[name] = &ModelCapabilities{Input: []string{"text"}, Output: []string{"text"}}
	}
	described := CapabilityFacts(names, caps, engines...)
	if len(described) > capabilityEntryLimit || len(ParseEngineBindingCapabilities(described)) != 3 || len(ParseCapabilityFacts(described)) == 0 {
		t.Fatalf("model capabilities beside the engine facts: %d entries, %v", len(described), described)
	}
}
