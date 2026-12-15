package router

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// DeepSeek's GET /models reports each model's context window and output
// media (api-docs.deepseek.com, read 2026-11-08). OpenCode planned on the
// 32768-token default before the listing was read, and a DeepSeek server
// offered embeddings, speech and images it does not have (R10, 2026-11-08).
func TestHostedListingReportsContextAndMedia(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"object":"list","data":[
{"id":"deepseek-v4-pro","object":"model","owned_by":"deepseek","context_window":1048576,"max_output_tokens":393216,"input_modalities":["text"],"output_modalities":["text"]},
{"id":"router-model","object":"model","context_length":200000},
{"id":"bare-model"},
{"id":"audio-only","output_modalities":["audio"]}]}`))
	}))
	defer upstream.Close()
	host := NewHosted("cloud", upstream.URL+"/v1", WireOpenAICompatible, "cloudcred")
	host.Profiles = []string{ProfileChat, ProfileEmbed}
	r := New(host)
	r.UseCredentials(func(context.Context, string, string, string) (map[string]string, error) { return nil, nil })
	r.Survey()
	families, _ := r.Models(false)
	aliases := map[string][]string{}
	for _, family := range families {
		for _, alias := range family.Names {
			if alias.Host == "cloud" && alias.Servable && alias.Hosted {
				aliases[alias.Name] = alias.Profiles
			}
		}
	}
	for name, want := range map[string][]string{
		"bare-model":      {ProfileChat, ProfileEmbed},
		"deepseek-v4-pro": {ProfileChat},
		"audio-only":      {},
	} {
		got, listed := aliases[name]
		if !listed || !slices.Equal(got, want) {
			t.Errorf("listed profiles for %s: %v (listed %t), want %v", name, got, listed, want)
		}
	}
	contexts := map[string]Offer{}
	for _, profile := range []string{ProfileChat, ProfileEmbed} {
		offers, _, err := r.Offer(Request{Op: OpOffer, Profile: profile, Placement: PlacementHosted})
		if err != nil {
			t.Fatal(err)
		}
		for _, o := range offers {
			for _, name := range o.Names {
				contexts[profile+" "+name] = o
			}
		}
	}
	if o := contexts["chat deepseek-v4-pro"]; o.Context != 1048576 || o.ContextSource != ContextMaximum {
		t.Fatalf("reported context_window: %+v", o)
	}
	if o := contexts["chat router-model"]; o.Context != 200000 || o.ContextSource != ContextMaximum {
		t.Fatalf("reported context_length: %+v", o)
	}
	if o := contexts["chat bare-model"]; o.ContextSource != ContextDefault {
		t.Fatalf("a model without metadata keeps the default: %+v", o)
	}
	if _, ok := contexts["embed deepseek-v4-pro"]; ok {
		t.Fatal("a text-only model was offered for embeddings")
	}
	if _, ok := contexts["embed bare-model"]; !ok {
		t.Fatal("a model reporting no media keeps its host's profiles")
	}
}

// A provider whose listing names no context falls back to the catalogue's
// documented window for its preset.
func TestHostedContextFallsBackToTheCatalogue(t *testing.T) {
	h := NewHosted("deepseek", "https://api.deepseek.com/v1", WireOpenAICompatible, "oa-panel-deepseek")
	contexts, profiles := hostedMetadata(h, []string{"deepseek-flash"}, &listedMetadata{contexts: map[string]modelContext{}, profiles: map[string][]string{"deepseek-flash": {ProfileChat, ProfileImage}}})
	if contexts["deepseek-flash"].maximum != 1048576 {
		t.Fatalf("catalogue context %+v", contexts)
	}
	if !slices.Equal(profiles["deepseek-flash"], []string{ProfileChat, ProfileImage}) {
		t.Fatalf("reported profiles within the host's %v", profiles)
	}
	other := NewHosted("other", "https://example.invalid/v1", WireOpenAICompatible, "other")
	if contexts, _ := hostedMetadata(other, []string{"m"}, &listedMetadata{contexts: map[string]modelContext{}, profiles: map[string][]string{}}); len(contexts) != 0 {
		t.Fatalf("an unknown provider has no catalogue context: %+v", contexts)
	}
}

// A provider whose listing names no output limit takes the catalogue's
// documented limit for that model; a limit the listing names is kept.
func TestHostedOutputLimitFallsBackToTheCatalogue(t *testing.T) {
	h := NewHosted("deepseek", "https://api.deepseek.com/v1", WireOpenAICompatible, "oa-panel-deepseek")
	contexts, _ := hostedMetadata(h, []string{"deepseek-flash", "deepseek-v4-pro", "unlisted"}, &listedMetadata{
		contexts: map[string]modelContext{"deepseek-v4-pro": {output: 1000}}, profiles: map[string][]string{}})
	if contexts["deepseek-flash"].output != 393216 || contexts["deepseek-v4-pro"].output != 1000 || contexts["unlisted"].output != 0 {
		t.Fatalf("output limits %+v", contexts)
	}
}

// Anthropic's GET /v1/models states each model's max_input_tokens and
// max_tokens. A hosted Anthropic model reports both: its context window and
// the output limit a request that leaves max_output unset asks for.
func TestAnthropicListingReportsContextAndOutputLimit(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/models" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte(`{"data":[{"type":"model","id":"fixture-claude","max_input_tokens":1000000,"max_tokens":128000},{"type":"model","id":"fixture-bare"}],"has_more":false}`))
	}))
	defer upstream.Close()
	r := New(NewHosted("anthropic", upstream.URL, WireAnthropicMessages, "cloudcred"))
	r.UseCredentials(func(context.Context, string, string, string) (map[string]string, error) { return nil, nil })
	r.Survey()
	families, _ := r.CommittedModels()
	outputs := map[string]int64{}
	for _, family := range families {
		for _, alias := range family.Names {
			if alias.Host == "anthropic" {
				outputs[alias.Name] = alias.OutputLength
			}
		}
	}
	if outputs["fixture-claude"] != 128000 || outputs["fixture-bare"] != 0 {
		t.Fatalf("listed output limits %v, want 128000 for fixture-claude and none for fixture-bare", outputs)
	}
	offers, _, err := r.Offer(Request{Op: OpOffer, Profile: ProfileChat, Placement: PlacementHosted})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range offers {
		if slices.Contains(o.Names, "fixture-claude") && (o.Context != 1000000 || o.ContextSource != ContextMaximum) {
			t.Fatalf("reported max_input_tokens: %+v", o)
		}
	}
}

// Mistral's listing states max_context_length and Gemini's states
// inputTokenLimit and outputTokenLimit; each is read as the model's limits.
func TestOtherHostedListingsReportTheirLimits(t *testing.T) {
	for raw, want := range map[string][2]int64{
		`{"id":"mistral-large","max_context_length":131072}`:                         {131072, 0},
		`{"id":"gemini-2.5-pro","inputTokenLimit":1048576,"outputTokenLimit":65536}`: {1048576, 65536},
	} {
		var m listedModel
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		if got := [2]int64{m.context(), m.output()}; got != want {
			t.Errorf("%s reads as context and output %v, want %v", raw, got, want)
		}
	}
}
