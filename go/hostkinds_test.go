package router

import (
	"strings"
	"testing"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// A kind the code never names, added as data, serves chat at its own path.
func TestADataKindServesChat(t *testing.T) {
	AddHostKinds(wire.HostKind{Kind: "test-data-kind", Title: "Test data kind", Wire: WireOpenAICompatible,
		Paths: map[string]string{ProfileChat: "/serve/v2/chat/completions"}})
	base := serve(t, map[string]string{"/serve/v2/models": `{"data":[{"id":"data-model"}]}`})
	h, err := NewLocal("test-data-kind", base)
	if err != nil {
		t.Fatal(err)
	}
	r := New(h)
	r.Survey()
	if d, _ := r.Route(Request{Model: "data-model"}); d.Verdict != WouldLoad || d.Host != "test-data-kind" {
		t.Fatalf("route %+v", d)
	}
	if !strings.HasSuffix(h.ChatURL(), "/serve/v2/chat/completions") {
		t.Fatalf("chat url %s", h.ChatURL())
	}
}

// A kind whose models wire is ollama-api reads its loaded models there.
func TestAnOllamaModelsWireReadsResidency(t *testing.T) {
	AddHostKinds(wire.HostKind{Kind: "test-ollama-wire", Title: "Test", Wire: WireOpenAICompatible, ModelsWire: ModelsWireOllama})
	base := serve(t, map[string]string{
		"/api/tags": `{"models":[{"name":"m:1"}]}`,
		"/api/ps":   `{"models":[{"name":"m:1"}]}`,
	})
	h, err := NewLocal("test-ollama-wire", base)
	if err != nil {
		t.Fatal(err)
	}
	r := New(h)
	r.Survey()
	if d, _ := r.Route(Request{Model: "m:1"}); d.Verdict != Resident {
		t.Fatalf("route %+v", d)
	}
}

func TestDeclareHostKindReadsUnpublishedModelsWireAsEmpty(t *testing.T) {
	t.Cleanup(func() {
		hostKinds.Lock()
		hostKinds.added = nil
		hostKinds.Unlock()
	})
	DeclareHostKind(HostKind{Kind: "example-product-app", Title: "Example", Wire: WireOpenAICompatible, ModelsWire: ModelsWireLMStudio})
	got, ok := HostKindNamed("example-product-app")
	if !ok || got.ModelsWire != "" {
		t.Fatalf("declared kind = %+v, %v; want models wire read as empty", got, ok)
	}
	DeclareHostKind(HostKind{Kind: "example-product-app", Title: "Example", Wire: WireOpenAICompatible, ModelsWire: ModelsWireOllama})
	if got, _ := HostKindNamed("example-product-app"); got.ModelsWire != ModelsWireOllama {
		t.Fatalf("declared kind = %+v; want the published models wire kept", got)
	}
}
