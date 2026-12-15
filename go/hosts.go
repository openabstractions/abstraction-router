package router

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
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
	BindingID string
	Base      string
	Chat      string
	Hosted    bool
	// Paired marks another computer's runtime that the person paired with
	// this one. Runtime pairing sets it where it builds the host; a declared
	// remote runtime leaves it false.
	Paired     bool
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
	// StoredText reads whether a native provider's own endpoint description
	// states StoredTextCapability on chat@4; the runtime then sends it stored
	// message lists, tool lists and part digests. known is false while no
	// description has been read. A non-nil wait waits for one until wait
	// ends. It grants nothing. Nil reads as known and absent.
	StoredText func(wait context.Context) (reads, known bool)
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
	// ListPending reports whether this host's model list is still coming:
	// its engine is starting, being checked or updating. Nil reads as false.
	ListPending func() bool
	// OutputLimits are the output token limits the host's engine package
	// states in its profile key output, by model name. The registration
	// that makes the host sets them before the host is shared; a limit the
	// host's own model listing states outranks them.
	OutputLimits map[string]int64
	// windowAtLoad is true for a server that fixes its request window when a
	// model loads (a load option such as a context size). Its model maximum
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
// produce. A piper-http server emits WAV; ElevenLabs mappings here are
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
	if h.Wire == WireStabilityV2Beta || h.Wire == WireFalQueue || h.Wire == WireReplicatePredictions {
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

// validEffective is effective when it counts as a request limit: positive and
// at most a positive maximum. It is 0 otherwise, which reads as unknown.
// Every reader of an effective context length judges it here (ROUTE-D8).
func validEffective(effective, maximum int64) int64 {
	if effective <= 0 || maximum > 0 && effective > maximum {
		return 0
	}
	return effective
}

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

// host for, such as a kind an earlier release built.
var ErrUnknownLocalKind = errors.New("inference: unknown local host kind")

// NewLocal builds a host of an admitted local kind at base from the kind's
// data: its inference wire and its models wire.
func NewLocal(kind, base string) (*Host, error) {
	k, ok := HostKindNamed(kind)
	if !ok {
		return nil, fmt.Errorf("%w %q", ErrUnknownLocalKind, kind)
	}
	host, err := hostFromKind(k, base)
	if err != nil {
		return nil, err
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

// hostFromKind builds a host of kind at base: its inference wire chooses how
// requests go, and its models wire how its models are read.
func hostFromKind(kind HostKind, base string) (*Host, error) {
	base = strings.TrimRight(base, "/")
	var h *Host
	if kind.ModelsWire != "" {
		build, ok := modelsWires[kind.ModelsWire]
		if !ok {
			return nil, fmt.Errorf("%w %q: models wire %q", ErrUnknownLocalKind, kind.Kind, kind.ModelsWire)
		}
		h = build(base)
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
		h = fixedModelHost(base, piperModel, ProfileSpeech, kind.Paths[ProfileSpeech])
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

// IsPaired reports a host built from one of the person's pairings.
func (h *Host) IsPaired() bool { return h != nil && h.Paired }

// ReadsStoredText is StoredText, or known and absent when the host has none.
func (h *Host) ReadsStoredText(wait context.Context) (reads, known bool) {
	if h == nil || h.StoredText == nil {
		return false, true
	}
	return h.StoredText(wait)
}
