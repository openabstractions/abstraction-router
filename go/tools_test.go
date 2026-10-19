package router

import "testing"

func stated(b *bool) string {
	if b == nil {
		return "unstated"
	}
	if *b {
		return "true"
	}
	return "false"
}

// The tool features of architect ruling 2026-11-22 review, ruling 4 travel
// in a native provider's description facts and read back as stated, true,
// false or unstated. A thinking vision model's full facts, the longest
// modelhost states, still fit one display value.
func TestCapabilityFactsCarryToolFeatures(t *testing.T) {
	yes, no := true, false
	effort := ReasoningEffort("medium")
	full := &ModelCapabilities{Input: []string{"text", "image", "audio"}, Output: []string{"text"}, Tools: &yes,
		ToolsRequired: &yes, ToolsParallel: &yes, ToolsStrict: &no,
		Reasoning:  &ReasoningSupport{Efforts: []ReasoningEffort{"none", "low", "medium", "high"}, Budget: true, DefaultEffort: &effort},
		Extensions: []string{"sampling/frequency_penalty", "sampling/presence_penalty", "sampling/seed", "sampling/top_p", ExtensionLlamaCppEnableThinking, ExtensionLlamaCppReasoningBudget}}
	partial := &ModelCapabilities{Input: []string{"text"}, ToolsStrict: &yes}
	facts := CapabilityFacts([]string{"vision:4b", "hosted"}, map[string]*ModelCapabilities{"vision:4b": full, "hosted": partial})
	for key, value := range facts {
		if len(value) > capabilityValueLimit {
			t.Fatalf("%s=%q exceeds a display fact", key, value)
		}
	}
	got := ParseCapabilityFacts(facts)
	c := got["vision:4b"]
	if c == nil || stated(c.ToolsRequired) != "true" || stated(c.ToolsParallel) != "true" || stated(c.ToolsStrict) != "false" || len(c.Extensions) != 6 {
		t.Fatalf("vision:4b read back as %+v from %v", c, facts)
	}
	p := got["hosted"]
	if p == nil || stated(p.ToolsStrict) != "true" || stated(p.ToolsRequired) != "unstated" || stated(p.ToolsParallel) != "unstated" {
		t.Fatalf("hosted read back as %+v", p)
	}
}

// DeepSeek's catalogue states what its documentation says of /v1: strict
// is a beta address's feature and a required or named tool choice is
// refused in thinking mode, its default; parallel_tool_calls is not
// documented. OpenRouter's listing states tool choice and parallel tool
// calls from each model's supported parameters.
func TestHostedToolFeaturesComeFromTheDocumentedSources(t *testing.T) {
	deepseek := NewHosted("deepseek", "https://api.deepseek.com/v1", WireOpenAICompatible, "deepseek")
	for _, name := range []string{"deepseek-flash", "deepseek-v4-pro"} {
		c := deepseek.CapabilitiesFor(name)
		if c == nil || stated(c.ToolsStrict) != "false" || stated(c.ToolsRequired) != "false" || stated(c.ToolsParallel) != "unstated" {
			t.Fatalf("%s: %+v", name, c)
		}
	}
	listed := listedModel{SupportedParameters: []string{"tools", "tool_choice", "parallel_tool_calls"}}.capabilities()
	if stated(listed.ToolsRequired) != "true" || stated(listed.ToolsParallel) != "true" || stated(listed.ToolsStrict) != "unstated" {
		t.Fatalf("listing with tool_choice: %+v", listed)
	}
	listed = listedModel{SupportedParameters: []string{"tools"}}.capabilities()
	if stated(listed.ToolsRequired) != "false" || stated(listed.ToolsParallel) != "false" {
		t.Fatalf("listing without tool_choice: %+v", listed)
	}
}
