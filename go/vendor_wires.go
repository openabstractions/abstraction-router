// Names of the vendor wires local host kinds declare. A host kind names its wire as data; these are the wires the router speaks.

package router

// Wire kinds of local speech servers: a WAV upload answered with text at the
// host's /inference path, and text answered with WAV at its /synthesize path.
const WireWhisperInference, WirePiperHTTP = "whispercpp-inference", "piper-http"

// WhisperCPP is one explicitly configured whisper.cpp server, built from
// its host kind.
func WhisperCPP(base string) *Host { return mustLocal("whispercpp", base) }

// Piper is one explicitly configured official Piper HTTP server, built from
// its host kind.
func Piper(base string) *Host { return mustLocal("piper", base) }

// Models wires: the APIs a local host's model list, loaded models and loads
// are read through, beside its inference wire. ModelsWireOllama is the one
// value of router.thrift models_wires. ModelsWireLemonade and
// ModelsWireLMStudio stay readable only for the kinds the core's own
// host-kinds.json names, until those kinds' packages serve models@1; an app's
// declaration cannot name them.
const (
	ModelsWireOllama   = "ollama-api"
	ModelsWireLemonade = "lemonade-api-v1"
	ModelsWireLMStudio = "lmstudio-rest-v0"
)

// modelsWires builds a host of each models wire at a base URL.
var modelsWires = map[string]func(base string) *Host{
	ModelsWireOllama:   Ollama,
	ModelsWireLemonade: Lemonade,
	ModelsWireLMStudio: LMStudio,
}

// piperModel is the one model a piper-http server holds.
const piperModel = "piper"

// replicateListedModel is the model a Replicate predictions host lists.
const replicateListedModel = "black-forest-labs/flux-schnell"

// ReasoningLlamaCpp is the reasoning control kind of a chat template with a
// thinking switch and no levels: chat_template_kwargs.enable_thinking false
// for none, true for every other effort, and reasoning_budget_tokens for a
// named budget.
const ReasoningLlamaCpp = "llama.cpp"

// Extension names a llama.cpp engine behind modelhost reads natively.
const (
	ExtensionLlamaCppEnableThinking  = "llama.cpp/enable_thinking"
	ExtensionLlamaCppReasoningBudget = "llama.cpp/reasoning_budget"
)
