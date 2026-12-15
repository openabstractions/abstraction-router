package router

import (
	"slices"
	"testing"
)

// A level the host turns into another level is not listed. DeepSeek reads
// medium as high, so its models show none, low, high and max, default high.
func TestDeepSeekListsOffLowHighMax(t *testing.T) {
	host := NewHosted("deepseek", "https://api.deepseek.com/v1", WireOpenAICompatible, "deepseek")
	for _, name := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		caps := host.CapabilitiesFor(name)
		if caps == nil || caps.Reasoning == nil {
			t.Fatalf("%s: no reasoning support", name)
		}
		var got []string
		for _, effort := range caps.Reasoning.Efforts {
			got = append(got, string(effort))
		}
		if !slices.Equal(got, []string{"none", "low", "high", "max"}) {
			t.Fatalf("%s: efforts = %v, want [none low high max]", name, got)
		}
		if caps.Reasoning.DefaultEffort == nil || *caps.Reasoning.DefaultEffort != "high" {
			t.Fatalf("%s: default = %v", name, caps.Reasoning.DefaultEffort)
		}
	}
}

// A local model with a thinking switch and no levels lists none and on,
// default on, and takes a budget the caller names.
func TestLocalSwitchModelListsOffAndOn(t *testing.T) {
	host := NewHosted("modelhost", "http://127.0.0.1:1/v1", WireOpenAICompatible, "")
	host.DeclareModel("qwen", &ModelCapabilities{}, &ReasoningControl{Kind: ReasoningLlamaCpp, Default: "on"})
	caps := host.CapabilitiesFor("qwen")
	if caps == nil || caps.Reasoning == nil {
		t.Fatal("no reasoning support")
	}
	var got []string
	for _, effort := range caps.Reasoning.Efforts {
		got = append(got, string(effort))
	}
	if !slices.Equal(got, []string{"none", "on"}) || caps.Reasoning.DefaultEffort == nil || *caps.Reasoning.DefaultEffort != "on" || !caps.Reasoning.Budget {
		t.Fatalf("efforts %v default %v budget %v, want [none on], on, true", got, caps.Reasoning.DefaultEffort, caps.Reasoning.Budget)
	}
}
