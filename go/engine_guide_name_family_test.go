package router

import (
	"testing"

	"github.com/openabstractions/abstraction-model/identity"
)

// A held object whose store published no descriptor joins the family its
// name gives, as the held index places it. A component that names no base
// stays out of every family, as the index leaves it.
func TestEngineGuideDescriptorlessWeightsJoinNameFamilyComponentsDoNot(t *testing.T) {
	weights, component := "Qwen3-8B-Q4_K_M.gguf", "Qwen3-8B-Q8_0.gguf"
	family := identity.Family(weights)
	if family == "" || identity.Family(component) != family {
		t.Fatalf("names give families %q and %q", family, identity.Family(component))
	}
	held := []HeldObject{
		{Store: "models", Object: "w", Digest: "sha256:w", Names: []string{weights}},
		{Store: "models", Object: "c", Digest: "sha256:c", Names: []string{component}, Descriptor: map[string]string{"role": "mmproj"}},
	}
	got := composeEngineGuide([]Family{{Family: family}}, held, nil)[0].Objects
	if len(got) != 1 || got[0].Object != "w" || got[0].Name != weights {
		t.Fatalf("family %q objects: %+v", family, got)
	}
}
