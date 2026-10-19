package router

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"
)

// Architect ruling 35 (2026-11-24): a thinking vision model whose full
// facts exceed one display value stays listed with ext= left out, one WARN
// record names it, and the router reads the remaining fields.
func TestCapabilityFactsOverCapLeaveOutExtAndKeepTheModel(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(old)
	yes, no := true, false
	effort := ReasoningEffort("medium")
	var ext []string
	for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
		ext = append(ext, "sampling/a_rather_long_extension_name_"+n)
	}
	full := &ModelCapabilities{Input: []string{"text", "image"}, Output: []string{"text"}, Tools: &yes, StructuredOutput: &yes,
		ToolsRequired: &yes, ToolsParallel: &no,
		Reasoning:  &ReasoningSupport{Efforts: []ReasoningEffort{"none", "low", "medium", "high"}, Budget: true, DefaultEffort: &effort},
		Extensions: ext}
	if len(encodeCapabilities(full, 0)) <= capabilityValueLimit {
		t.Fatal("test facts fit; make them longer")
	}
	facts := CapabilityFacts([]string{"vision:4b"}, map[string]*ModelCapabilities{"vision:4b": full})
	c := ParseCapabilityFacts(facts)["vision:4b"]
	if c == nil {
		t.Fatalf("model left the listing: %v", facts)
	}
	if len(c.Extensions) != 0 || c.Reasoning == nil || !c.Reasoning.Budget || c.Reasoning.DefaultEffort == nil || len(c.Reasoning.Efforts) != 4 ||
		stated(c.Tools) != "true" || stated(c.StructuredOutput) != "true" || stated(c.ToolsRequired) != "true" ||
		stated(c.ToolsParallel) != "false" || stated(c.ToolsStrict) != "unstated" || len(c.Input) != 2 || len(c.Output) != 1 {
		t.Fatalf("read back as %+v from %v", c, facts)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 || !strings.Contains(logs.String(), "model=vision:4b") || !strings.Contains(logs.String(), "fields=ext") {
		t.Fatalf("want one WARN naming the model and ext, got %q", logs.String())
	}
}