package router

import (
	"context"
	"errors"
	"log/slog"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	"github.com/openabstractions/abstraction-router/go/hostedcatalogue"
)

// ModelCapabilities is what one alias on its host takes and gives (Alias
// capabilities, architect ruling 2026-11-12). It is per host and name: the
// same family on two hosts carries two values, never a merged one.
type ModelCapabilities = wire.ModelCapabilities

// ReasoningSupport is the reasoning controls one alias takes.
type ReasoningSupport = wire.ReasoningSupport

// Voice is one voice a speech alias speaks: the id speech@1 takes, its
// display name and its BCP 47 languages.
type Voice = wire.Voice

// ReasoningEffort is one chat@3 reasoning effort word.
type ReasoningEffort = wire.ReasoningEffort

// Reasoning control kinds: how a model takes chat@3 reasoning on its wire.
const (
	// ReasoningEffortField sends Values[effort] as OpenAI-compatible
	// reasoning_effort. An effort whose value is another word is
	// approximated; an effort with no value is not sent.
	ReasoningEffortField = "reasoning_effort"
	// ReasoningThinkingBudget sends an Anthropic thinking budget of
	// Budgets[effort] tokens; none disables thinking.
	ReasoningThinkingBudget = "thinking.budget_tokens"
	// ReasoningLlamaCpp is a llama.cpp model with a thinking switch and no
	// levels: chat_template_kwargs.enable_thinking false for none, true for
	// every other effort, and reasoning_budget_tokens for a named budget.
	ReasoningLlamaCpp = "llama.cpp"
)

// ReasoningControl is how one model takes chat@3 reasoning: catalogue or
// host data, never guessed. Default is the effort the model reasons at when
// a request names none.
type ReasoningControl struct {
	Kind    string
	Values  map[string]string
	Budgets map[string]int64
	Default string
}

// Extension names a llama.cpp engine behind modelhost reads natively.
const (
	ExtensionLlamaCppEnableThinking  = "llama.cpp/enable_thinking"
	ExtensionLlamaCppReasoningBudget = "llama.cpp/reasoning_budget"
)

var reasoningEfforts = []string{"none", "low", "medium", "high", "max", "on"}

// Support is the ReasoningSupport a control advertises: the levels the model
// has as its own, whether it takes a budget, and its default effort. A word
// the host reads as another one is left out.
func (c ReasoningControl) Support() *ReasoningSupport {
	s := &ReasoningSupport{Efforts: []ReasoningEffort{}}
	for _, effort := range reasoningEfforts {
		take := false
		switch c.Kind {
		case ReasoningEffortField:
			take = c.Values[effort] == effort
		case ReasoningThinkingBudget:
			take = effort == "none" || c.Budgets[effort] > 0
		case ReasoningLlamaCpp:
			take = effort == "none" || effort == "on"
		}
		if take {
			s.Efforts = append(s.Efforts, ReasoningEffort(effort))
		}
	}
	s.Budget = c.Kind == ReasoningLlamaCpp || c.Kind == ReasoningThinkingBudget
	if c.Default != "" {
		d := ReasoningEffort(c.Default)
		s.DefaultEffort = &d
	}
	return s
}

// DeclareModel states one model's capabilities and reasoning control on
// h, as the host's owner knows them (modelhost: its engine profile and the
// engine's own facts). Declared facts are this host's catalogue for that
// model and outrank anything the survey reads. Call it before the host is
// shared with a router.
func (h *Host) DeclareModel(name string, capabilities *ModelCapabilities, reasoning *ReasoningControl) {
	if h.capabilities == nil {
		h.capabilities = map[string]*ModelCapabilities{}
	}
	if h.reasoning == nil {
		h.reasoning = map[string]ReasoningControl{}
	}
	if capabilities != nil {
		c := cloneCapabilities(capabilities)
		h.capabilities[name] = c
	}
	if reasoning != nil {
		h.reasoning[name] = *reasoning
		if c := h.capabilities[name]; c != nil && c.Reasoning == nil {
			c.Reasoning = reasoning.Support()
		} else if c == nil {
			h.capabilities[name] = &ModelCapabilities{Reasoning: reasoning.Support()}
		}
	}
}

// ReasoningFor is how model takes reasoning on h: the host's own
// declaration, else the hosted catalogue entry for the model. False when
// neither states one; such a model gets no reasoning parameter.
func (h *Host) ReasoningFor(model string) (ReasoningControl, bool) {
	if h == nil {
		return ReasoningControl{}, false
	}
	if c, ok := h.reasoning[model]; ok {
		return c, true
	}
	m, ok := h.catalogueModel(model)
	if !ok || m.Reasoning == nil {
		return ReasoningControl{}, false
	}
	return controlOf(*m.Reasoning), true
}

// CapabilitiesFor is model's catalogue capabilities on h: the host's own
// declaration, else the hosted catalogue entry. Nil when neither states any.
func (h *Host) CapabilitiesFor(model string) *ModelCapabilities {
	if h == nil {
		return nil
	}
	if c := h.capabilities[model]; c != nil {
		return cloneCapabilities(c)
	}
	m, ok := h.catalogueModel(model)
	if !ok {
		return nil
	}
	return catalogueCapabilities(m)
}

func (h *Host) catalogueModel(model string) (hostedcatalogue.Model, bool) {
	if !h.Hosted || h.Base == "" {
		return hostedcatalogue.Model{}, false
	}
	return hostedcatalogue.ModelFor(h.Base, h.Wire, model)
}

func controlOf(r hostedcatalogue.Reasoning) ReasoningControl {
	c := ReasoningControl{Values: r.Values, Budgets: r.Budgets, Default: r.Default}
	switch r.Parameter {
	case hostedcatalogue.ReasoningEffortParameter:
		c.Kind = ReasoningEffortField
	case hostedcatalogue.ThinkingBudgetParameter:
		c.Kind = ReasoningThinkingBudget
	}
	return c
}

func catalogueCapabilities(m hostedcatalogue.Model) *ModelCapabilities {
	c := &ModelCapabilities{Input: slices.Clone(m.Input), Output: slices.Clone(m.Output), Extensions: slices.Clone(m.Extensions)}
	if m.Tools != nil {
		v := *m.Tools
		c.Tools = &v
	}
	if m.StructuredOutput != nil {
		v := *m.StructuredOutput
		c.StructuredOutput = &v
	}
	c.ToolsStrict, c.ToolsRequired, c.ToolsParallel = cloneBool(m.ToolsStrict), cloneBool(m.ToolsRequired), cloneBool(m.ToolsParallel)
	if m.Reasoning != nil {
		c.Reasoning = controlOf(*m.Reasoning).Support()
	}
	return c
}

func cloneBool(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := *b
	return &v
}

func cloneCapabilities(c *ModelCapabilities) *ModelCapabilities {
	if c == nil {
		return nil
	}
	out := &ModelCapabilities{Input: slices.Clone(c.Input), Output: slices.Clone(c.Output), Extensions: slices.Clone(c.Extensions)}
	if c.Tools != nil {
		v := *c.Tools
		out.Tools = &v
	}
	if c.StructuredOutput != nil {
		v := *c.StructuredOutput
		out.StructuredOutput = &v
	}
	out.ToolsStrict, out.ToolsRequired, out.ToolsParallel = cloneBool(c.ToolsStrict), cloneBool(c.ToolsRequired), cloneBool(c.ToolsParallel)
	if r := c.Reasoning; r != nil {
		out.Reasoning = &ReasoningSupport{Efforts: slices.Clone(r.Efforts), Budget: r.Budget}
		if r.DefaultEffort != nil {
			d := *r.DefaultEffort
			out.Reasoning.DefaultEffort = &d
		}
	}
	out.Voices = cloneVoices(c.Voices)
	return out
}

func cloneVoices(voices []Voice) []Voice {
	if voices == nil {
		return nil
	}
	out := make([]Voice, len(voices))
	for i, v := range voices {
		out[i] = Voice{ID: v.ID, Name: v.Name, Languages: slices.Clone(v.Languages)}
	}
	return out
}

// mergeCapabilities takes each fact from the first source that states it, in
// the ruling's order: catalogue, engine facts, then the hosted listing. Nil
// when no source states anything.
func mergeCapabilities(sources ...*ModelCapabilities) *ModelCapabilities {
	var out *ModelCapabilities
	for _, s := range sources {
		if s == nil {
			continue
		}
		if out == nil {
			out = &ModelCapabilities{}
		}
		if len(out.Input) == 0 {
			out.Input = slices.Clone(s.Input)
		}
		if len(out.Output) == 0 {
			out.Output = slices.Clone(s.Output)
		}
		if out.Tools == nil && s.Tools != nil {
			v := *s.Tools
			out.Tools = &v
		}
		if out.StructuredOutput == nil && s.StructuredOutput != nil {
			v := *s.StructuredOutput
			out.StructuredOutput = &v
		}
		if out.ToolsStrict == nil {
			out.ToolsStrict = cloneBool(s.ToolsStrict)
		}
		if out.ToolsRequired == nil {
			out.ToolsRequired = cloneBool(s.ToolsRequired)
		}
		if out.ToolsParallel == nil {
			out.ToolsParallel = cloneBool(s.ToolsParallel)
		}
		if out.Reasoning == nil && s.Reasoning != nil {
			out.Reasoning = cloneCapabilities(&ModelCapabilities{Reasoning: s.Reasoning}).Reasoning
		}
		if len(out.Extensions) == 0 {
			out.Extensions = slices.Clone(s.Extensions)
		}
		if len(out.Voices) == 0 {
			out.Voices = cloneVoices(s.Voices)
		}
	}
	if out != nil && len(out.Input) == 0 && len(out.Output) == 0 && out.Tools == nil && out.StructuredOutput == nil && out.Reasoning == nil && len(out.Extensions) == 0 && len(out.Voices) == 0 &&
		out.ToolsStrict == nil && out.ToolsRequired == nil && out.ToolsParallel == nil {
		return nil
	}
	return out
}

// listedCapabilities are the facts an OpenAI-compatible model listing
// publishes for one model: its input and output modalities, and tools,
// structured output, tool choice and parallel tool calls from its supported
// parameters (OpenRouter's listing, whose tool_choice takes required and a
// named function).
func (m listedModel) capabilities() *ModelCapabilities {
	c := &ModelCapabilities{}
	known := func(list []string) []string {
		out := []string{}
		for _, modality := range list {
			if slices.Contains(capabilityModalities, modality) && !slices.Contains(out, modality) {
				out = append(out, modality)
			}
		}
		return out
	}
	input, output := m.InputModalities, m.OutputModalities
	if m.Architecture != nil {
		if len(input) == 0 {
			input = m.Architecture.InputModalities
		}
		if len(output) == 0 {
			output = m.Architecture.OutputModalities
		}
	}
	c.Input, c.Output = known(input), known(output)
	if len(m.SupportedParameters) > 0 {
		tools := slices.Contains(m.SupportedParameters, "tools")
		structured := slices.Contains(m.SupportedParameters, "structured_outputs")
		c.Tools, c.StructuredOutput = &tools, &structured
		required := slices.Contains(m.SupportedParameters, "tool_choice")
		parallel := slices.Contains(m.SupportedParameters, "parallel_tool_calls")
		c.ToolsRequired, c.ToolsParallel = &required, &parallel
	}
	return mergeCapabilities(c)
}

var capabilityModalities = []string{"text", "image", "audio", "video"}

// Capability facts travel in a native provider's chat@3 endpoint description
// as display facts: "model.<n>" names a model and "model.<n>.capabilities"
// its facts, n from 1, at most capabilityFactLimit models. The value is
// ";"-separated fields: in=<modality>+..., out=..., tools=0|1, json=0|1,
// tool=<letters>, reasoning=<effort>,..., budget=1, default=<effort>,
// ext=<name>,..., voices=<k>. tool= states the tool features, one letter
// each: R tools_required, P tools_parallel, S tools_strict, upper case for
// true and lower case for false; a letter absent is that feature unstated.
// A field absent is a fact unstated. voices=<k> says the model's voices
// follow in "model.<n>.voices.<1..k>", each value a
// ","-separated list of <id>|<name>|<language>+..., id and name
// query-escaped.
const (
	capabilityFactPrefix = "model."
	capabilityFactSuffix = ".capabilities"
	voiceFactSuffix      = ".voices."
	capabilityFactLimit  = 15
	capabilityValueLimit = 256
	// capabilityEntryLimit is the endpoint's capability map size.
	capabilityEntryLimit = 32
	voiceLimit           = 256
)

// CapabilityFacts encodes caps for names, in order, as description facts.
// A model whose value would not fit one display value keeps its listing
// and leaves out whole fields, in the order of capabilityShedOrder, until it
// fits (architect ruling 35, 2026-11-24); in=, out= and tools= always stay.
// A field left out reads as unstated. One WARN record names the model and
// the fields left out. Voices
// take the entries the models leave, in model order; a model whose voices
// do not fit states its other facts.
//
// The engines' binding facts (EngineBindingCapabilities) enter the map first
// and count against its 32 entries.
func CapabilityFacts(names []string, caps map[string]*ModelCapabilities, engines ...Engine) map[string]string {
	out := EngineBindingCapabilities(engines)
	type stated struct {
		key    string
		rest   string
		voices []string
	}
	var models []stated
	for _, name := range names {
		c := caps[name]
		if c == nil || name == "" || len(name) > capabilityValueLimit {
			continue
		}
		voices := voiceFacts(c.Voices)
		c, shed := fitCapabilities(c, len(voices))
		rest := encodeCapabilities(c, 0)
		value := encodeCapabilities(c, len(voices))
		if len(value) > capabilityValueLimit {
			c, shed = fitCapabilities(caps[name], 0)
			voices, value = nil, encodeCapabilities(c, 0)
			rest = value
		}
		if len(shed) > 0 {
			slog.Warn("model capability facts over the display value cap; fields left out", "model", name, "fields", strings.Join(shed, ","))
		}
		if value == "" || len(value) > capabilityValueLimit {
			continue
		}
		if len(models) == capabilityFactLimit || len(out)+2 > capabilityEntryLimit {
			break
		}
		key := capabilityFactPrefix + strconv.Itoa(len(models)+1)
		out[key] = name
		out[key+capabilityFactSuffix] = value
		models = append(models, stated{key: key, rest: rest, voices: voices})
	}
	for _, m := range models {
		if len(m.voices) == 0 {
			continue
		}
		if len(out)+len(m.voices) > capabilityEntryLimit {
			// The voices do not fit: the model states its other facts.
			if m.rest == "" {
				delete(out, m.key)
				delete(out, m.key+capabilityFactSuffix)
			} else {
				out[m.key+capabilityFactSuffix] = m.rest
			}
			continue
		}
		for i, v := range m.voices {
			out[m.key+voiceFactSuffix+strconv.Itoa(i+1)] = v
		}
	}
	return out
}

// capabilityShedOrder is the order fields leave a value over the cap.
var capabilityShedOrder = []string{"ext", "reasoning", "tool", "json"}

// fitCapabilities is c with whole fields left out, in capabilityShedOrder,
// until its value with voices fits one display value, and the fields left
// out. reasoning= leaves with its default= and budget=.
func fitCapabilities(c *ModelCapabilities, voices int) (*ModelCapabilities, []string) {
	var shed []string
	for _, field := range capabilityShedOrder {
		if len(encodeCapabilities(c, voices)) <= capabilityValueLimit {
			break
		}
		next := cloneCapabilities(c)
		switch field {
		case "ext":
			if len(next.Extensions) == 0 {
				continue
			}
			next.Extensions = nil
		case "reasoning":
			if next.Reasoning == nil {
				continue
			}
			next.Reasoning = nil
		case "tool":
			if toolLetters(next) == "" {
				continue
			}
			next.ToolsRequired, next.ToolsParallel, next.ToolsStrict = nil, nil, nil
		case "json":
			if next.StructuredOutput == nil {
				continue
			}
			next.StructuredOutput = nil
		}
		c = next
		shed = append(shed, field)
	}
	return c, shed
}

// voiceFacts packs voices into display values of at most
// capabilityValueLimit bytes each. A voice that cannot be stated is left
// out; a name that cannot is dropped.
func voiceFacts(voices []Voice) []string {
	var out []string
	current := ""
	for i, v := range voices {
		if i == voiceLimit {
			break
		}
		item := encodeVoice(v)
		if item == "" {
			continue
		}
		switch {
		case current == "":
			current = item
		case len(current)+1+len(item) <= capabilityValueLimit:
			current += "," + item
		default:
			out = append(out, current)
			current = item
		}
	}
	if current != "" {
		out = append(out, current)
	}
	return out
}

func encodeVoice(v Voice) string {
	if !voiceID(v.ID) {
		return ""
	}
	name := ""
	if displayName(v.Name) {
		name = url.QueryEscape(v.Name)
	}
	languages := voiceLanguages(v.Languages)
	item := url.QueryEscape(v.ID) + "|" + name + "|" + strings.Join(languages, "+")
	if len(item) > capabilityValueLimit {
		item = url.QueryEscape(v.ID) + "||" + strings.Join(languages, "+")
	}
	if len(item) > capabilityValueLimit {
		return ""
	}
	return item
}

func decodeVoices(values []string) []Voice {
	var out []Voice
	for _, value := range values {
		for _, item := range strings.Split(value, ",") {
			fields := strings.Split(item, "|")
			if len(fields) != 3 || len(out) == voiceLimit {
				continue
			}
			id, err := url.QueryUnescape(fields[0])
			if err != nil || !voiceID(id) || slices.ContainsFunc(out, func(v Voice) bool { return v.ID == id }) {
				continue
			}
			v := Voice{ID: id, Languages: voiceLanguages(strings.Split(fields[2], "+"))}
			if name, err := url.QueryUnescape(fields[1]); err == nil && displayName(name) {
				v.Name = name
			}
			out = append(out, v)
		}
	}
	return out
}

// voiceID is speech@1's voice: 1..256 bytes without control characters.
func voiceID(id string) bool {
	return id != "" && len(id) <= 256 && !strings.ContainsFunc(id, unicode.IsControl)
}

func displayName(name string) bool {
	return name != "" && len(name) <= 128 && !strings.ContainsFunc(name, unicode.IsControl)
}

// voiceLanguages keeps the first 16 distinct tags of BCP 47 shape: letters,
// digits and hyphens.
func voiceLanguages(tags []string) []string {
	var out []string
	for _, tag := range tags {
		if len(out) < 16 && languageTag(tag) && !slices.Contains(out, tag) {
			out = append(out, tag)
		}
	}
	return out
}

func languageTag(tag string) bool {
	if tag == "" || len(tag) > 35 {
		return false
	}
	for _, r := range tag {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

// ParseCapabilityFacts reads CapabilityFacts back, by model name. A malformed
// field is dropped, never guessed (fail open for display data).
func ParseCapabilityFacts(facts map[string]string) map[string]*ModelCapabilities {
	out := map[string]*ModelCapabilities{}
	for n := 1; n <= capabilityFactLimit; n++ {
		key := capabilityFactPrefix + strconv.Itoa(n)
		name, value := facts[key], facts[key+capabilityFactSuffix]
		if name == "" || value == "" {
			continue
		}
		c := decodeCapabilities(value)
		if k := voiceCount(value); k > 0 {
			var values []string
			for i := 1; i <= k; i++ {
				values = append(values, facts[key+voiceFactSuffix+strconv.Itoa(i)])
			}
			if voices := decodeVoices(values); len(voices) > 0 {
				if c == nil {
					c = &ModelCapabilities{}
				}
				c.Voices = voices
			}
		}
		if c != nil {
			out[name] = c
		}
	}
	return out
}

// encodeCapabilities is c's capabilities value; voices is how many voice
// values follow it.
func encodeCapabilities(c *ModelCapabilities, voices int) string {
	var fields []string
	bit := func(v bool) string {
		if v {
			return "1"
		}
		return "0"
	}
	if len(c.Input) > 0 {
		fields = append(fields, "in="+strings.Join(c.Input, "+"))
	}
	if len(c.Output) > 0 {
		fields = append(fields, "out="+strings.Join(c.Output, "+"))
	}
	if c.Tools != nil {
		fields = append(fields, "tools="+bit(*c.Tools))
	}
	if c.StructuredOutput != nil {
		fields = append(fields, "json="+bit(*c.StructuredOutput))
	}
	if letters := toolLetters(c); letters != "" {
		fields = append(fields, "tool="+letters)
	}
	if r := c.Reasoning; r != nil {
		words := make([]string, 0, len(r.Efforts))
		for _, e := range r.Efforts {
			words = append(words, string(e))
		}
		fields = append(fields, "reasoning="+strings.Join(words, ","))
		if r.Budget {
			fields = append(fields, "budget=1")
		}
		if r.DefaultEffort != nil {
			fields = append(fields, "default="+string(*r.DefaultEffort))
		}
	}
	if len(c.Extensions) > 0 {
		fields = append(fields, "ext="+strings.Join(c.Extensions, ","))
	}
	if voices > 0 {
		fields = append(fields, "voices="+strconv.Itoa(voices))
	}
	return strings.Join(fields, ";")
}

// toolFeatures are the tool= letters in order, each with its field.
var toolFeatures = []struct {
	letter byte
	field  func(*ModelCapabilities) **bool
}{
	{'R', func(c *ModelCapabilities) **bool { return &c.ToolsRequired }},
	{'P', func(c *ModelCapabilities) **bool { return &c.ToolsParallel }},
	{'S', func(c *ModelCapabilities) **bool { return &c.ToolsStrict }},
}

// toolLetters is the tool= value of c: one letter per stated feature,
// upper case for true.
func toolLetters(c *ModelCapabilities) string {
	var out []byte
	for _, f := range toolFeatures {
		if v := *f.field(c); v != nil {
			if *v {
				out = append(out, f.letter)
			} else {
				out = append(out, f.letter+'a'-'A')
			}
		}
	}
	return string(out)
}

// readToolLetters sets the features a tool= value states on c; an unknown
// letter is ignored.
func readToolLetters(c *ModelCapabilities, value string) {
	for i := 0; i < len(value); i++ {
		for _, f := range toolFeatures {
			if value[i] == f.letter || value[i] == f.letter+'a'-'A' {
				v := value[i] == f.letter
				*f.field(c) = &v
			}
		}
	}
}

// voiceCount is the voices=<k> field of a capabilities value; zero when
// absent or out of range.
func voiceCount(value string) int {
	for _, field := range strings.Split(value, ";") {
		if key, v, _ := strings.Cut(field, "="); key == "voices" {
			if k, err := strconv.Atoi(v); err == nil && k > 0 && k <= capabilityEntryLimit {
				return k
			}
		}
	}
	return 0
}

func decodeCapabilities(value string) *ModelCapabilities {
	c := &ModelCapabilities{}
	var reasoning *ReasoningSupport
	modalities := func(s string) []string {
		var out []string
		for _, m := range strings.Split(s, "+") {
			if slices.Contains(capabilityModalities, m) && !slices.Contains(out, m) {
				out = append(out, m)
			}
		}
		return out
	}
	for _, field := range strings.Split(value, ";") {
		key, v, ok := strings.Cut(field, "=")
		if !ok {
			continue
		}
		switch key {
		case "in":
			c.Input = modalities(v)
		case "out":
			c.Output = modalities(v)
		case "tools", "json":
			if v != "0" && v != "1" {
				continue
			}
			b := v == "1"
			if key == "tools" {
				c.Tools = &b
			} else {
				c.StructuredOutput = &b
			}
		case "tool":
			readToolLetters(c, v)
		case "reasoning":
			reasoning = &ReasoningSupport{Efforts: []ReasoningEffort{}}
			for _, e := range strings.Split(v, ",") {
				if slices.Contains(reasoningEfforts, e) && !slices.Contains(reasoning.Efforts, ReasoningEffort(e)) {
					reasoning.Efforts = append(reasoning.Efforts, ReasoningEffort(e))
				}
			}
		case "ext":
			for _, name := range strings.Split(v, ",") {
				if name != "" && len(name) <= 128 && strings.Contains(name, "/") && !slices.Contains(c.Extensions, name) {
					c.Extensions = append(c.Extensions, name)
				}
			}
		}
	}
	if reasoning != nil {
		for _, field := range strings.Split(value, ";") {
			switch key, v, _ := strings.Cut(field, "="); key {
			case "budget":
				reasoning.Budget = v == "1"
			case "default":
				if slices.Contains(reasoningEfforts, v) {
					d := ReasoningEffort(v)
					reasoning.DefaultEffort = &d
				}
			}
		}
		c.Reasoning = reasoning
	}
	return mergeCapabilities(c)
}

// AliasCapabilities is the capabilities the latest survey states for name
// on host, without surveying; nil when it states none.
func (r *Router) AliasCapabilities(host, name string) *ModelCapabilities {
	families, _ := r.CommittedModels()
	for _, family := range families {
		for _, alias := range family.Names {
			if alias.Host == host && alias.Name == name {
				return cloneCapabilities(alias.Capabilities)
			}
		}
	}
	return nil
}

// Inventory reads the models h can serve now: its owner's reported
// inventory, a native server's live list, or the models h was built with.
func (h *Host) Inventory(ctx context.Context) ([]string, error) {
	if h.installed == nil {
		return nil, errors.New("router: the host lists no models")
	}
	return h.installed(ctx, h)
}

// ReportInventory supplies the models h's owner serves now, read on each
// survey in place of the models h was built with. A nil read restores them.
func (h *Host) ReportInventory(read func(ctx context.Context) ([]string, error)) {
	h.inventory = read
}

// ReportCapabilities sets how the survey reads the capability facts of h's
// names that its owner states outside the declaration, such as a native
// provider's chat@3 description. Call it before the host is shared with a
// router.
func (h *Host) ReportCapabilities(read func(ctx context.Context, names []string) map[string]*ModelCapabilities) {
	if read == nil {
		h.modelCapabilities = nil
		return
	}
	h.modelCapabilities = func(ctx context.Context, _ *Host, names []string) map[string]*ModelCapabilities {
		out := map[string]*ModelCapabilities{}
		for name, c := range read(ctx, names) {
			if c != nil && has(names, name) {
				out[name] = c
			}
		}
		return out
	}
}

// surveyedCapabilities are the capabilities of each of names on h, in the
// ruling's source order: h's declaration or the hosted catalogue, then the
// facts its owner reports, then the hosted listing.
func surveyedCapabilities(h *Host, names []string, reported map[string]*ModelCapabilities, listed map[string]*ModelCapabilities) map[string]*ModelCapabilities {
	out := map[string]*ModelCapabilities{}
	for _, name := range names {
		if c := mergeCapabilities(h.CapabilitiesFor(name), reported[name], listed[name]); c != nil {
			out[name] = c
		}
	}
	return out
}
