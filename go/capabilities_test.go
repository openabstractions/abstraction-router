package router

import (
	"slices"
	"testing"
)

// A level the host turns into another level is not listed. DeepSeek reads
// medium as high, so its models show none, low and high.
func TestSupportListsOnlyLevelsTheHostKeeps(t *testing.T) {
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
		if !slices.Equal(got, []string{"none", "low", "high"}) {
			t.Fatalf("%s: efforts = %v, want [none low high]", name, got)
		}
		if caps.Reasoning.DefaultEffort == nil || *caps.Reasoning.DefaultEffort != "high" {
			t.Fatalf("%s: default = %v", name, caps.Reasoning.DefaultEffort)
		}
	}
}
