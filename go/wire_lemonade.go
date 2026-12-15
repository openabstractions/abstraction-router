// Models wire lemonade-api-v1: the vendor API one local host kind declares for its model list, loaded models and loads.

package router

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"sync"
)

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
