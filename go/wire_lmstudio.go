// Models wire lmstudio-rest-v0: the vendor API one local host kind declares for its model list, loaded models and loads.

package router

import (
	"context"
)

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

// lmStudioProfiles maps LM Studio's /api/v0/models type to profiles
// (lmstudio.ai/docs/developer/rest/endpoints: llm, vlm, embeddings).
func lmStudioProfiles(kind string) []string {
	switch kind {
	case "llm", "vlm":
		return []string{ProfileChat}
	case "embeddings":
		return []string{ProfileEmbed}
	}
	return nil
}
