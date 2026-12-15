package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"
)

// A Host is a model runtime this machine already has. The router reads it and
// never writes to it: it does not load, unload, evict or hold weights, because
// a host holding three models loses all three to one failed load where three
// hosts lose one.
//
// A hosted host is a provider endpoint off this machine. Hosted is true, Wire
// names the protocol it speaks (WireOpenAICompatible, WireAnthropicMessages or
// <owner>/<name>@<n>) and Credential names the abstraction.credentials entry
// the service applies to every request it sends there. Its models come from
// the provider's listing, read with that credential; none is ever resident.
type Host struct {
	Name string
	// Engines and EngineObjects are facts supplied by this exact provider
	// registration owner. They never establish general engine acceptance.
	Engines       []Engine
	EngineObjects []ModelObject
	// BindingID is the service-owned registration identity. It remains stable
	// across restart and changes when the declaration is replaced. Product
	// configurations without registration still bind their endpoint and wire.
	BindingID  string
	Base       string
	Chat       string
	Hosted     bool
	Wire       string
	Credential string
	// DeclaredBy names what registered the host: operator for a person's
	// configuration, a product's name for a host its own record declared
	// (declared.go), or default for a built-in address.
	DeclaredBy string
	// Profiles are what the host serves (profiles.go); empty is the default
	// for its wire. A model whose host reports its own profiles is judged by
	// those instead.
	Profiles []string
	// profileModels names, per profile, the models the host's declaration
	// serves for it (ScopeModels, ROUTE-D9); nil when the declaration names
	// its models without profiles. It outranks the host's own metadata.
	profileModels map[string][]string
	// inventory is the owner's current model list (ReportInventory).
	inventory func(ctx context.Context) ([]string, error)
	// SupportedExtensions is the validated extension inventory of this exact
	// provider registration, keyed by profile and extension key. An absent key
	// means unsupported. It is set when a selected declaration becomes a host.
	SupportedExtensions map[string]map[string]bool
	// ImageSizes are the WIDTHxHEIGHT sizes an OpenAI-wire image host
	// accepts, as its declaration states them. Nil is the OpenAI Images API's
	// own list (OpenAIImageSizes). AnyImageSize declares a server that takes
	// any size within the INF-SD2 bound, as sd-server does.
	ImageSizes   []string
	AnyImageSize bool
	// Preloads is true for a declared native provider that serves
	// abstraction.inference/preload@1: it evaluates a chat request's prefix
	// ahead of the request. The registration that makes the host sets it from
	// the declaration's contracts.
	Preloads bool
	// Domain names the remote runtime an oa-remote@1 host is (remote.go).
	Domain string
	// Unavailable, when set, is read at each survey and route: a non-empty
	// reason word says the host cannot serve now, such as a provider that
	// stopped after failed starts. Its models stay listed as not servable
	// with that reason, and no route goes to it, so another host serving
	// the family takes the request.
	Unavailable func() string
	// ReasonOnly marks a declared host the router never tries: it serves
	// nothing, and its Unavailable reason is the answer to a request for
	// one of its Profiles that no other host serves.
	ReasonOnly bool
	// CurrentUnavailable checks this host's current eligibility under the
	// calling survey, Pick or Offer's context.
	CurrentUnavailable func(context.Context) string
	// OutputLimits are the output token limits the host's engine package
	// states in its profile key output, by model name. The registration
	// that makes the host sets them before the host is shared; a limit the
	// host's own model listing states outranks them.
	OutputLimits map[string]int64
	// windowAtLoad is true for a server that fixes its request window when a
	// model loads (Lemonade's ctx_size, Ollama's num_ctx). Its model maximum
	// is no substitute for that window: an alias without a valid effective
	// length makes its family's offered context unknown (ROUTE-D8).
	windowAtLoad bool
	// speechFormats are the audio formats a local kind's speech path
	// produces, from its host kind; empty keeps the wire's own.
	speechFormats []string
	// loadedWindow is true for a server that reports the window a loaded
	// model serves with (LoadedWindow): every windowAtLoad server, and LM
	// Studio, whose cold models stay bounded by their maximum.
	loadedWindow bool
	// load loads a model the way the server's next request for it would,
	// so that its loaded window can be read (LoadedWindow). Nil when the
	// server loads only on a request.
	load        func(ctx context.Context, h *Host, name string) error
	remote      *remoteLink
	native      *nativeLink
	surveyReady func() bool
	installed   func(context.Context, *Host) ([]string, error)
	resident    func(context.Context, *Host) ([]string, error)
	// residentDetail, when set, is read in resident's place and also
	// details each resident model as its host reports it (ResidentModel).
	residentDetail func(context.Context, *Host) ([]string, []ResidentModel, error)
	listing        func(ctx context.Context, h *Host, headers map[string]string) ([]string, error)
	// modelProfiles reads the profiles of installed models from the host's own
	// metadata; nil when the host reports none.
	modelProfiles func(ctx context.Context, h *Host, names []string) map[string][]string
	// modelContexts reads theoretical and effective context observations in
	// one host-owned metadata query, without loading anything.
	modelContexts func(ctx context.Context, h *Host, names []string) map[string]modelContext
	// modelMetadata reads related per-model facts in one host-owned query.
	// Use this when separate projections would repeat or disagree on one probe.
	modelMetadata func(ctx context.Context, h *Host, names []string) map[string]hostModelMetadata
	// capabilities and reasoning are what the host's owner declares for
	// each model (DeclareModel); modelCapabilities reads facts its owner
	// reports at survey time (ReportCapabilities). Nil states none.
	capabilities      map[string]*ModelCapabilities
	reasoning         map[string]ReasoningControl
	modelCapabilities func(ctx context.Context, h *Host, names []string) map[string]*ModelCapabilities
}

// hostModelMetadata is one consistent host observation for a model.
type hostModelMetadata struct {
	profiles []string
	context  modelContext
}

// modelContext carries independent theoretical and effective context values.
// Zero means the corresponding host observation is unknown.
type modelContext struct {
	maximum   int64
	effective int64
	// output is the output token limit the host's listing states, zero when
	// it states none.
	output int64
}

func (h *Host) Servable() bool { return h.Chat != "" }

// OpenAIImageSizes are the sizes the OpenAI Images API accepts.
var OpenAIImageSizes = []string{"256x256", "512x512", "1024x1024", "1536x1024", "1024x1536", "1792x1024", "1024x1792"}

// AcceptsImageSize is whether the host's declaration admits size, a
// WIDTHxHEIGHT; "auto" is always admitted.
func (h *Host) AcceptsImageSize(size string) bool {
	if size == "auto" || h.AnyImageSize {
		return true
	}
	sizes := h.ImageSizes
	if sizes == nil {
		sizes = OpenAIImageSizes
	}
	return slices.Contains(sizes, size)
}

// UnavailableReason is the host's Unavailable reason word, or "".
func (h *Host) UnavailableReason() string {
	return h.UnavailableReasonContext(context.Background())
}

func (h *Host) UnavailableReasonContext(ctx context.Context) string {
	if h != nil && h.CurrentUnavailable != nil {
		if reason := h.CurrentUnavailable(ctx); reason != "" {
			return reason
		}
	}
	if h == nil || h.Unavailable == nil {
		return ""
	}
	return h.Unavailable()
}

// ChatURL is the chat address the service itself sends to, for either class.
func (h *Host) ChatURL() string {
	if h.Chat == "" {
		return ""
	}
	return h.Base + h.Chat
}

// EmbedURL is the embeddings address beside an OpenAI-compatible chat path
// (<api>/chat/completions becomes <api>/embeddings), or "" when the chat path
// has no such sibling.
func (h *Host) EmbedURL() string {
	api, ok := strings.CutSuffix(h.Chat, "/chat/completions")
	if h.Chat == "" || !ok {
		return ""
	}
	return h.Base + api + "/embeddings"
}

// TranscriptionURL is the prerecorded speech-to-text address for a host that
// declares the transcription profile.
func (h *Host) TranscriptionURL() string {
	if !has(h.HostProfiles(), ProfileTranscription) {
		return ""
	}
	if h.Wire == WireRemote || h.Wire == WireNative {
		return "abstraction.inference/transcription@1"
	}
	if h.Wire == WireDeepgramPrerecorded || h.Wire == WireWhisperInference {
		return h.Base + h.Chat
	}
	api, ok := strings.CutSuffix(h.Chat, "/chat/completions")
	if h.Chat == "" || !ok {
		return ""
	}
	return h.Base + api + "/audio/transcriptions"
}

// SpeechURL is the streaming text-to-speech address for a host that declares
// speech. ElevenLabs appends the escaped voice id and /stream.
func (h *Host) SpeechURL() string {
	if !has(h.HostProfiles(), ProfileSpeech) {
		return ""
	}
	if h.Wire == WireRemote || h.Wire == WireNative {
		return "abstraction.inference/speech@1"
	}
	if h.Wire == WireElevenLabsStream || h.Wire == WirePiperHTTP {
		return h.Base + h.Chat
	}
	api, ok := strings.CutSuffix(h.Chat, "/chat/completions")
	if h.Chat == "" || !ok {
		return ""
	}
	return h.Base + api + "/audio/speech"
}

// SupportsSpeechFormat reports formats the selected backend can actually
// produce. Piper's official server emits WAV; ElevenLabs mappings here are
// limited to codecs expressible by speech@1. A remote runtime and a native
// provider decide their own formats at their own admission.
func (h *Host) SupportsSpeechFormat(format string) bool {
	if h.SpeechURL() == "" {
		return false
	}
	if len(h.speechFormats) > 0 {
		return has(h.speechFormats, format)
	}
	switch {
	case h.Wire == WireRemote || h.Wire == WireNative:
		return true
	case h.Wire == WirePiperHTTP:
		return format == "wav"
	case h.Wire == WireElevenLabsStream:
		return format == "mp3" || format == "opus" || format == "pcm"
	default:
		return format == "mp3" || format == "opus" || format == "aac" || format == "flac" || format == "wav" || format == "pcm"
	}
}

// ImageURL is the operation root for a host that explicitly serves image.
// The adapter adds its mode- and model-specific path where the wire requires it.
func (h *Host) ImageURL() string {
	if !has(h.HostProfiles(), ProfileImage) {
		return ""
	}
	if h.Wire == WireRemote || h.Wire == WireNative || h.Wire == WireImageEngine {
		return "abstraction.inference/image@1"
	}
	if h.Name == "swarmui" || h.Wire == WireStabilityV2Beta || h.Wire == WireFalQueue || h.Wire == WireReplicatePredictions {
		return h.Base + h.Chat
	}
	api, ok := strings.CutSuffix(h.Chat, "/chat/completions")
	if h.Chat == "" || !ok {
		return ""
	}
	return h.Base + api + "/images"
}

var client = &http.Client{Timeout: 2 * time.Second}

type surveyHTTPClientKey struct{}

func localReadClient(ctx context.Context) *http.Client {
	if supplied, ok := ctx.Value(surveyHTTPClientKey{}).(*http.Client); ok && supplied != nil {
		return supplied
	}
	return client
}

func fetchContext(ctx context.Context, url string, into any) (readErr error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return failedListing(AvailabilityConfiguration, err)
	}
	resp, err := localReadClient(ctx).Do(req)
	defer func() { noteSurveySourceRead(ctx, readErr == nil) }()
	if err != nil {
		return failedListing(causeOf(err), err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return failedListing(statusCause(resp.StatusCode), fmt.Errorf("%s: %s", url, resp.Status))
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into); err != nil {
		return failedListing(AvailabilityMalformed, err)
	}
	return nil
}

// lemonadeModel is one entry of Lemonade's GET /api/v1/models listing.
type lemonadeModel struct {
	ID               string          `json:"id"`
	Checkpoint       string          `json:"checkpoint"`
	CloudProvider    string          `json:"cloud_provider"`
	Downloaded       bool            `json:"downloaded"`
	MaxContextWindow int64           `json:"max_context_window"`
	ContextLength    json.RawMessage `json:"context_length"`
}

type lemonadeLoadedModel struct {
	ModelName     string                     `json:"model_name"`
	RecipeOptions map[string]json.RawMessage `json:"recipe_options"`
}

type lemonadeModelOptions struct {
	ResolvedContextSize json.RawMessage `json:"resolved_ctx_size"`
}

const lemonadeOptionsConcurrency = 4

func lemonadeList(ctx context.Context, h *Host) ([]lemonadeModel, error) {
	var d struct {
		Data []lemonadeModel `json:"data"`
	}
	if err := fetchContext(ctx, h.Base+"/api/v1/models", &d); err != nil {
		return nil, err
	}
	return d.Data, nil
}

// lemonadeModelContexts keeps theoretical capacity separate from the context
// Lemonade will use. Loaded models report their resident recipe's ctx_size;
// unloaded models report the resolved context for their next load.
func lemonadeModelContexts(ctx context.Context, h *Host, names []string) map[string]modelContext {
	models, err := lemonadeList(ctx, h)
	if err != nil {
		return nil
	}
	var health struct {
		All []lemonadeLoadedModel `json:"all_models_loaded"`
	}
	healthErr := fetchContext(ctx, h.Base+"/api/v1/health", &health)
	if ctx.Err() != nil {
		return nil
	}
	loaded := map[string]int64{}
	loadedNames := map[string]struct{}{}
	if healthErr == nil {
		for _, model := range health.All {
			loadedNames[model.ModelName] = struct{}{}
			loaded[model.ModelName] = positiveJSONInteger(model.RecipeOptions["ctx_size"])
		}
	}
	wanted := make(map[string]struct{}, len(names))
	for _, name := range names {
		wanted[name] = struct{}{}
	}
	out := map[string]modelContext{}
	optionsModels := make([]lemonadeModel, 0, len(models))
	optionModelIDs := map[string]struct{}{}
	for _, model := range models {
		if !model.Downloaded {
			continue
		}
		value := modelContext{maximum: model.MaxContextWindow}
		if model.CloudProvider != "" {
			effective := positiveJSONInteger(model.ContextLength)
			value.effective = validEffective(effective, model.MaxContextWindow)
			if _, ok := wanted[model.ID]; ok {
				out[model.ID] = value
			}
			if model.Checkpoint != "" {
				if _, ok := wanted[model.Checkpoint]; ok {
					out[model.Checkpoint] = value
				}
			}
			continue
		}
		_, loadedByID := loadedNames[model.ID]
		_, loadedByCheckpoint := loadedNames[model.Checkpoint]
		switch {
		case loadedByID:
			value.effective = validEffective(loaded[model.ID], model.MaxContextWindow)
		case model.Checkpoint != "" && loadedByCheckpoint:
			value.effective = validEffective(loaded[model.Checkpoint], model.MaxContextWindow)
		default:
			_, wantedID := wanted[model.ID]
			_, wantedCheckpoint := wanted[model.Checkpoint]
			if wantedID || wantedCheckpoint {
				if _, seen := optionModelIDs[model.ID]; !seen {
					optionModelIDs[model.ID] = struct{}{}
					optionsModels = append(optionsModels, model)
				}
			}
		}
		if _, ok := wanted[model.ID]; ok {
			out[model.ID] = value
		}
		if model.Checkpoint != "" {
			if _, ok := wanted[model.Checkpoint]; ok {
				out[model.Checkpoint] = value
			}
		}
	}
	if healthErr == nil {
		for name, contextSize := range loaded {
			if _, ok := wanted[name]; !ok {
				continue
			}
			if _, known := out[name]; !known {
				out[name] = modelContext{effective: contextSize}
			}
		}
	}
	if healthErr != nil {
		// Without a reliable loaded set, options describe the planned load but
		// cannot identify a currently resident model's effective context.
		return out
	}
	if len(optionsModels) == 0 {
		return out
	}
	type optionResult struct {
		model    lemonadeModel
		resolved int64
	}
	workers := min(lemonadeOptionsConcurrency, len(optionsModels))
	jobs := make(chan lemonadeModel, len(optionsModels))
	results := make(chan optionResult, len(optionsModels))
	for _, model := range optionsModels {
		jobs <- model
	}
	close(jobs)
	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for model := range jobs {
				if ctx.Err() != nil {
					continue
				}
				var options lemonadeModelOptions
				if fetchContext(ctx, h.Base+"/api/v1/models/"+url.PathEscape(model.ID)+"/options", &options) != nil {
					continue
				}
				resolved := validEffective(positiveJSONInteger(options.ResolvedContextSize), model.MaxContextWindow)
				results <- optionResult{model: model, resolved: resolved}
			}
		}()
	}
	wg.Wait()
	close(results)
	optionValues := map[string]modelContext{}
	for result := range results {
		optionValues[result.model.ID] = modelContext{maximum: result.model.MaxContextWindow, effective: result.resolved}
	}
	for _, model := range models {
		if model.CloudProvider != "" {
			continue
		}
		value, ok := optionValues[model.ID]
		if !ok {
			continue
		}
		if _, ok := wanted[model.ID]; ok {
			out[model.ID] = value
		}
		if model.Checkpoint != "" {
			if _, ok := wanted[model.Checkpoint]; ok {
				out[model.Checkpoint] = value
			}
		}
	}
	return out
}

// validEffective is effective when it counts as a request limit: positive and
// at most a positive maximum. It is 0 otherwise, which reads as unknown.
// Every reader of an effective context length judges it here (ROUTE-D8).
func validEffective(effective, maximum int64) int64 {
	if effective <= 0 || maximum > 0 && effective > maximum {
		return 0
	}
	return effective
}

func Lemonade(base string) *Host {
	return &Host{Name: "lemonade", Base: base, Chat: "/api/v1/chat/completions", windowAtLoad: true, AnyImageSize: true,
		installed: func(ctx context.Context, h *Host) ([]string, error) {
			d, err := lemonadeList(ctx, h)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, m := range d {
				if m.Downloaded {
					out = append(out, m.ID)
					if m.Checkpoint != "" {
						out = append(out, m.Checkpoint)
					}
				}
			}
			return out, nil
		},
		modelContexts: func(ctx context.Context, h *Host, names []string) map[string]modelContext {
			return lemonadeModelContexts(ctx, h, names)
		},
		resident: func(ctx context.Context, h *Host) ([]string, error) {
			var d struct {
				ModelLoaded string `json:"model_loaded"`
				All         []struct {
					ModelName string `json:"model_name"`
					Loaded    bool   `json:"loaded"`
				} `json:"all_models_loaded"`
			}
			if err := fetchContext(ctx, h.Base+"/api/v1/health", &d); err != nil {
				return nil, fmt.Errorf("health:%s", err)
			}
			var out []string
			for _, m := range d.All {
				if m.Loaded {
					out = append(out, m.ModelName)
				}
			}
			if d.ModelLoaded != "" && !has(out, d.ModelLoaded) {
				out = append(out, d.ModelLoaded)
			}
			return out, nil
		}}
}

// positiveJSONInteger accepts only a positive integral JSON number. Invalid,
// absent, zero and negative host reports all mean that the limit is unknown.
func positiveJSONInteger(raw json.RawMessage) int64 {
	if len(raw) == 0 {
		return 0
	}
	var n int64
	if json.Unmarshal(raw, &n) != nil || n <= 0 {
		return 0
	}
	return n
}

// lmStudioModel is one entry of LM Studio's GET /api/v0/models listing
// (lmstudio.ai/docs/developer/rest/endpoints). A loaded model also reports
// the context length it was loaded with.
type lmStudioModel struct {
	ID                  string `json:"id"`
	Type                string `json:"type"`
	State               string `json:"state"`
	MaxContextLength    int64  `json:"max_context_length"`
	LoadedContextLength int64  `json:"loaded_context_length"`
}

func LMStudio(base string) *Host {
	list := func(ctx context.Context, h *Host) ([]lmStudioModel, error) {
		var d struct {
			Data []lmStudioModel `json:"data"`
		}
		err := fetchContext(ctx, h.Base+"/api/v0/models", &d)
		return d.Data, err
	}
	return &Host{Name: "lmstudio", Base: base, Chat: "/v1/chat/completions", loadedWindow: true,
		installed: func(ctx context.Context, h *Host) ([]string, error) {
			d, err := list(ctx, h)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, m := range d {
				if lmStudioProfiles(m.Type) != nil {
					out = append(out, m.ID)
				}
			}
			return out, nil
		},
		modelProfiles: func(ctx context.Context, h *Host, names []string) map[string][]string {
			d, err := list(ctx, h)
			if err != nil {
				return nil
			}
			out := map[string][]string{}
			for _, m := range d {
				if p := lmStudioProfiles(m.Type); p != nil && has(names, m.ID) {
					out[m.ID] = p
				}
			}
			return out
		},
		modelContexts: func(ctx context.Context, h *Host, names []string) map[string]modelContext {
			d, err := list(ctx, h)
			if err != nil {
				return nil
			}
			out := map[string]modelContext{}
			for _, m := range d {
				if !has(names, m.ID) {
					continue
				}
				value := modelContext{maximum: max(m.MaxContextLength, 0)}
				if m.State == "loaded" {
					value.effective = validEffective(m.LoadedContextLength, value.maximum)
				}
				if value.maximum > 0 || value.effective > 0 {
					out[m.ID] = value
				}
			}
			return out
		},
		resident: func(ctx context.Context, h *Host) ([]string, error) {
			d, err := list(ctx, h)
			if err != nil {
				return nil, err
			}
			var out []string
			for _, m := range d {
				if m.State == "loaded" {
					out = append(out, m.ID)
				}
			}
			return out, nil
		}}
}

// ollamaPinned is how far ahead an Ollama expiry reads as a model kept
// loaded with no time limit: keep_alive -1 reports an expiry centuries away.
const ollamaPinned = 100 * 365 * 24 * time.Hour

// ollamaResidents reads Ollama's /api/ps: each loaded model's name, its
// size in memory and its expires_at, when Ollama unloads it if nothing uses
// it. Ollama reports no card and no last use; a pinned model has no unload
// time.
func ollamaResidents(ctx context.Context, h *Host) ([]string, []ResidentModel, error) {
	var d struct {
		Models []struct {
			Name      string    `json:"name"`
			Size      int64     `json:"size"`
			ExpiresAt time.Time `json:"expires_at"`
		} `json:"models"`
	}
	if err := fetchContext(ctx, h.Base+"/api/ps", &d); err != nil {
		return nil, nil, err
	}
	var names []string
	var models []ResidentModel
	for _, m := range d.Models {
		names = append(names, m.Name)
		model := ResidentModel{Model: m.Name, Bytes: max(m.Size, 0)}
		if !m.ExpiresAt.IsZero() && time.Until(m.ExpiresAt) < ollamaPinned {
			model.UnloadAt = m.ExpiresAt
		}
		models = append(models, model)
	}
	return names, models, nil
}

func Ollama(base string) *Host {
	names := func(ctx context.Context, url string) ([]string, error) {
		var d struct {
			Models []struct {
				Name string `json:"name"`
			} `json:"models"`
		}
		if err := fetchContext(ctx, url, &d); err != nil {
			return nil, err
		}
		var out []string
		for _, m := range d.Models {
			out = append(out, m.Name)
		}
		return out, nil
	}
	return &Host{Name: "ollama", Base: base, Chat: "/v1/chat/completions", windowAtLoad: true,
		installed:      func(ctx context.Context, h *Host) ([]string, error) { return names(ctx, h.Base+"/api/tags") },
		resident:       func(ctx context.Context, h *Host) ([]string, error) { return names(ctx, h.Base+"/api/ps") },
		residentDetail: ollamaResidents,
		modelMetadata:  ollamaModelMetadata,
		// A generate request without a prompt loads the model with the
		// options a chat completions request gets, and answers once loaded.
		load: func(ctx context.Context, h *Host, name string) error {
			var done struct {
				Done bool `json:"done"`
			}
			return postContext(ctx, h.Base+"/api/generate", map[string]string{"model": name}, &done)
		}}
}

// Wire kinds of local speech servers: a WAV upload answered with text at the
// host's /inference path, and text answered with WAV at its /synthesize path.
const WireWhisperInference, WirePiperHTTP = "whispercpp-inference", "piper-http"

// WhisperCPP is one explicitly configured whisper.cpp server, built from
// its host kind.
func WhisperCPP(base string) *Host { return mustLocal("whispercpp", base) }

// Piper is one explicitly configured official Piper HTTP server, built from
// its host kind.
func Piper(base string) *Host { return mustLocal("piper", base) }

// ErrUnknownLocalKind is NewLocal's error for a kind the router builds no
// host for, such as a kind an earlier release built.
var ErrUnknownLocalKind = errors.New("inference: unknown local host kind")

// NewLocal builds a host of an admitted local kind at base from the kind's
// data: its inference wire and its models wire.
func NewLocal(kind, base string) (*Host, error) {
	var host *Host
	if kind == "swarmui" {
		host = SwarmUI(base)
	} else {
		k, ok := HostKindNamed(kind)
		if !ok {
			return nil, fmt.Errorf("%w %q", ErrUnknownLocalKind, kind)
		}
		var err error
		if host, err = hostFromKind(k, base); err != nil {
			return nil, err
		}
	}
	host.Profiles = nil
	return host, nil
}

// mustLocal is the host of a core kind, with the kind's own profiles. A
// kind the catalogue does not hold gives a host that serves nothing.
func mustLocal(kind, base string) *Host {
	k, ok := HostKindNamed(kind)
	if !ok {
		return &Host{Name: kind, Base: strings.TrimRight(base, "/")}
	}
	h, err := hostFromKind(k, base)
	if err != nil {
		return &Host{Name: kind, Base: strings.TrimRight(base, "/")}
	}
	return h
}

// SwarmUI is one local generation host using its documented T2I API.
func SwarmUI(base string) *Host {
	return &Host{Name: "swarmui", Base: strings.TrimRight(base, "/"), Chat: "/API/GenerateText2Image", Profiles: []string{ProfileImage},
		installed: func(context.Context, *Host) ([]string, error) { return []string{"swarmui"}, nil },
		resident:  func(context.Context, *Host) ([]string, error) { return []string{"swarmui"}, nil }}
}

func has(xs []string, x string) bool {
	for _, s := range xs {
		if s == x {
			return true
		}
	}
	return false
}

// openAILocal is a local server that speaks OpenAI chat completions under
// api and lists its models at api+"/models".
func openAILocal(name, base, api string) *Host {
	return &Host{Name: name, Base: strings.TrimRight(base, "/"), Chat: api + "/chat/completions",
		installed: func(ctx context.Context, h *Host) ([]string, error) {
			var d struct {
				Data []struct {
					ID string `json:"id"`
				} `json:"data"`
			}
			if err := fetchContext(ctx, h.Base+api+"/models", &d); err != nil {
				return nil, err
			}
			var out []string
			for _, m := range d.Data {
				if m.ID != "" {
					out = append(out, m.ID)
				}
			}
			return out, nil
		},
		resident: func(context.Context, *Host) ([]string, error) { return nil, nil }}
}

// OpenAICompatible is a local server speaking OpenAI chat completions under
// api. models is what it serves, for a server whose list is known before it
// answers — a process another program starts for one file and stops again, so
// asking it what it holds would start it. An empty models reads the list from
// api+"/models" like any other local server.
func OpenAICompatible(name, base, api string, models []string) *Host {
	h := openAILocal(name, base, api)
	if len(models) > 0 {
		listed := append([]string(nil), models...)
		h.installed = func(context.Context, *Host) ([]string, error) { return append([]string(nil), listed...), nil }
	}
	return h
}

// DockerModelRunner is Docker Model Runner on its host TCP port; its
// OpenAI-compatible API is under /engines/v1.
func DockerModelRunner(base string) *Host { return mustLocal("docker-model-runner", base) }

// FoundryLocal is Microsoft Foundry Local at the address its service reports;
// its OpenAI-compatible API is under /v1.
func FoundryLocal(base string) *Host { return mustLocal("foundry-local", base) }

// Installed returns no implicit hosts. A documented default address provides
// no evidence that its product is installed or configured on this machine.
// Deprecated: use Declared with explicit product records, or pass explicitly
// configured hosts to New.
func Installed() []*Host { return nil }

// Models wires: the vendor APIs a local host's model list, loaded models and
// loads are read through, beside its inference wire (router.thrift
// models_wires).
const (
	ModelsWireOllama   = "ollama-api"
	ModelsWireLemonade = "lemonade-api-v1"
	ModelsWireLMStudio = "lmstudio-rest-v0"
)

// hostFromKind builds a host of kind at base: its inference wire chooses how
// requests go, and its models wire how its models are read.
func hostFromKind(kind HostKind, base string) (*Host, error) {
	base = strings.TrimRight(base, "/")
	var h *Host
	switch kind.ModelsWire {
	case ModelsWireOllama:
		h = Ollama(base)
	case ModelsWireLemonade:
		h = Lemonade(base)
	case ModelsWireLMStudio:
		h = LMStudio(base)
	case "":
	default:
		return nil, fmt.Errorf("%w %q: models wire %q", ErrUnknownLocalKind, kind.Kind, kind.ModelsWire)
	}
	switch kind.Wire {
	case WireOpenAICompatible:
		chat := kind.Paths[ProfileChat]
		if chat == "" {
			chat = "/v1/chat/completions"
		}
		if h == nil {
			api, _ := strings.CutSuffix(chat, "/chat/completions")
			h = openAILocal(kind.Kind, base, api)
		}
		h.Chat = chat
	case WireWhisperInference:
		h = fixedModelHost(base, "whisper", ProfileTranscription, kind.Paths[ProfileTranscription])
	case WirePiperHTTP:
		h = fixedModelHost(base, "piper", ProfileSpeech, kind.Paths[ProfileSpeech])
	case "swarmui":
		// SwarmUI's T2I API, until its kind leaves core with ComfyUI's.
		h = SwarmUI(base)
	default:
		return nil, fmt.Errorf("%w %q: wire %q", ErrUnknownLocalKind, kind.Kind, kind.Wire)
	}
	h.Name, h.Base, h.Wire = kind.Kind, base, kind.Wire
	if h.Wire == WireOpenAICompatible {
		h.Wire = ""
	}
	h.speechFormats = slices.Clone(kind.SpeechFormats)
	return h, nil
}

// fixedModelHost is a server whose process owns one model, served for one
// profile at path.
func fixedModelHost(base, model, profile, path string) *Host {
	return &Host{Base: base, Chat: path, Profiles: []string{profile},
		installed: func(context.Context, *Host) ([]string, error) { return []string{model}, nil },
		resident:  func(context.Context, *Host) ([]string, error) { return []string{model}, nil }}
}
