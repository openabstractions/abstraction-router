package router

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
)

// A speech alias's voices travel in the provider's description facts and
// read back as stated: id, name and languages, in order, beside the model's
// other facts. Every value stays within one display value and the map within
// the endpoint's 32 entries.
func TestCapabilityFactsCarryVoices(t *testing.T) {
	var voices []Voice
	for i := range 28 {
		voices = append(voices, Voice{ID: fmt.Sprintf("af_voice%02d", i), Name: fmt.Sprintf("Voice %d, warm|soft", i), Languages: []string{"en-US"}})
	}
	voices = append(voices, Voice{ID: "bm_george", Languages: []string{"en-GB", "en"}})
	yes := true
	caps := map[string]*ModelCapabilities{
		"chat:1b":   {Input: []string{"text"}, Output: []string{"text"}, Tools: &yes},
		"kokoro-v1": {Voices: voices},
	}
	facts := CapabilityFacts([]string{"chat:1b", "kokoro-v1"}, caps)
	if len(facts) > capabilityEntryLimit {
		t.Fatalf("%d entries", len(facts))
	}
	for key, value := range facts {
		if len(value) > capabilityValueLimit || len(key) > 64 {
			t.Fatalf("%s=%q exceeds a display fact", key, value)
		}
	}
	got := ParseCapabilityFacts(facts)
	if !reflect.DeepEqual(got["kokoro-v1"].Voices, voices) {
		t.Fatalf("voices read back as %+v", got["kokoro-v1"].Voices)
	}
	if c := got["chat:1b"]; c == nil || c.Tools == nil || !*c.Tools || len(c.Voices) != 0 {
		t.Fatalf("chat alias %+v", c)
	}
}

// Voices that do not fit the endpoint's entries leave the model's other
// facts stated, and a malformed voice item is dropped (fail open).
func TestCapabilityFactsDropVoicesThatDoNotFit(t *testing.T) {
	var names []string
	caps := map[string]*ModelCapabilities{}
	for i := range 15 {
		name := fmt.Sprintf("model-%d", i)
		names = append(names, name)
		caps[name] = &ModelCapabilities{Output: []string{"audio"}, Voices: []Voice{{ID: "v" + strings.Repeat("x", 200)}, {ID: "w" + strings.Repeat("y", 200)}, {ID: "z" + strings.Repeat("z", 200)}}}
	}
	facts := CapabilityFacts(names, caps)
	if len(facts) > capabilityEntryLimit {
		t.Fatalf("%d entries", len(facts))
	}
	got := ParseCapabilityFacts(facts)
	if len(got) != 15 {
		t.Fatalf("%d models stated", len(got))
	}
	for _, name := range names {
		if c := got[name]; c == nil || len(c.Output) != 1 || len(c.Voices) != 0 {
			t.Fatalf("%s %+v", name, c)
		}
	}

	read := ParseCapabilityFacts(map[string]string{"model.1": "kokoro-v1", "model.1.capabilities": "voices=1",
		"model.1.voices.1": "af_heart|Heart|en-US,broken,|x|,af_bella|Bella|en_US+en-US"})
	want := []Voice{{ID: "af_heart", Name: "Heart", Languages: []string{"en-US"}}, {ID: "af_bella", Name: "Bella", Languages: []string{"en-US"}}}
	if c := read["kokoro-v1"]; c == nil || !reflect.DeepEqual(c.Voices, want) {
		t.Fatalf("read %+v", c)
	}
}
