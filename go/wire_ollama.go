// Models wire ollama-api: the vendor API one local host kind declares for its model list, loaded models and loads.

package router

import (
	"context"
	"encoding/json"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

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

// ollamaProfiles maps Ollama's /api/show capabilities to profiles
// (github.com/ollama/ollama types/model/capability.go): completion serves
// chat, embedding serves embed and image serves image. tools, insert, vision,
// thinking and audio describe what a chat model accepts.
func ollamaProfiles(capabilities []string) []string {
	var out []string
	for _, c := range capabilities {
		var p string
		switch c {
		case "completion":
			p = ProfileChat
		case "embedding":
			p = ProfileEmbed
		case "image":
			p = ProfileImage
		}
		if p != "" && !slices.Contains(out, p) {
			out = append(out, p)
		}
	}
	return out
}

// ollamaContextLength reads a model's context window in tokens from
// /api/show's model_info (github.com/ollama/ollama server/routes.go): the key
// named "<general.architecture>.context_length" when architecture is known,
// otherwise the first key found ending ".context_length" so an unrecognised
// architecture still reports its length. 0 when model_info names none.
func ollamaContextLength(modelInfo map[string]any) int64 {
	if arch, ok := modelInfo["general.architecture"].(string); ok && arch != "" {
		if n, ok := modelInfo[arch+".context_length"].(float64); ok && n > 0 {
			return int64(n)
		}
	}
	var keys []string
	for k := range modelInfo {
		if strings.HasSuffix(k, ".context_length") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		if n, ok := modelInfo[k].(float64); ok && n > 0 {
			return int64(n)
		}
	}
	return 0
}

// ollamaLoadedWindows reads the window each running model was loaded with
// from /api/ps context_length. A model Ollama does not list, or an Ollama
// that reports no length, is absent.
func ollamaLoadedWindows(ctx context.Context, h *Host) map[string]int64 {
	var d struct {
		Models []struct {
			Name          string          `json:"name"`
			Model         string          `json:"model"`
			ContextLength json.RawMessage `json:"context_length"`
		} `json:"models"`
	}
	if fetchContext(ctx, h.Base+"/api/ps", &d) != nil {
		return nil
	}
	out := map[string]int64{}
	for _, m := range d.Models {
		if n := positiveJSONInteger(m.ContextLength); n > 0 {
			for _, name := range []string{m.Name, m.Model} {
				if name != "" {
					out[name] = n
				}
			}
		}
	}
	return out
}

// ollamaParameterWindow reads num_ctx from /api/show parameters, the window a
// Modelfile sets for every load of the model; 0 when it sets none.
func ollamaParameterWindow(parameters string) int64 {
	for _, line := range strings.Split(parameters, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && fields[0] == "num_ctx" {
			if n, err := strconv.ParseInt(fields[1], 10, 64); err == nil && n > 0 {
				return n
			}
		}
	}
	return 0
}

// ollamaModelMetadata reads each model's capabilities and context length once
// per survey from /api/show, and the window it runs with: the loaded window
// from /api/ps when the model is running, else its Modelfile num_ctx. A model
// with neither has an unknown window, since Ollama fixes it at load (ROUTE-D8).
// The result is intentionally survey-scoped so changes to same-named models
// are visible on the next fresh inventory read.
func ollamaModelMetadata(ctx context.Context, h *Host, names []string) map[string]hostModelMetadata {
	loaded := ollamaLoadedWindows(ctx, h)
	out := make(map[string]hostModelMetadata, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		if err := ctx.Err(); err != nil {
			return out
		}
		var d struct {
			Capabilities []string       `json:"capabilities"`
			ModelInfo    map[string]any `json:"model_info"`
			Parameters   string         `json:"parameters"`
		}
		if err := postContext(ctx, h.Base+"/api/show", map[string]string{"model": name}, &d); err != nil || d.Capabilities == nil {
			continue
		}
		metadata := hostModelMetadata{profiles: ollamaProfiles(d.Capabilities)}
		if n := ollamaContextLength(d.ModelInfo); n > 0 {
			metadata.context.maximum = n
		}
		metadata.context.effective = validEffective(loaded[name], metadata.context.maximum)
		if metadata.context.effective == 0 {
			metadata.context.effective = validEffective(ollamaParameterWindow(d.Parameters), metadata.context.maximum)
		}
		out[name] = metadata
	}
	return out
}
