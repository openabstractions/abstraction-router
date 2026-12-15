package router

import (
	"context"
	"sort"
	"strings"
)

// checkpointHost is a fixture image host that lists the names under
// /models/checkpoints and reads no residency.
func checkpointHost(base string) *Host {
	return &Host{Name: "comfyui", Base: strings.TrimRight(base, "/"), Chat: "/prompt", Profiles: []string{ProfileImage},
		installed: func(ctx context.Context, h *Host) ([]string, error) {
			var folders []string
			if err := fetchContext(ctx, h.Base+"/models", &folders); err != nil {
				return nil, err
			}
			var out []string
			if has(folders, "checkpoints") {
				if err := fetchContext(ctx, h.Base+"/models/checkpoints", &out); err != nil {
					return nil, err
				}
			}
			sort.Strings(out)
			return out, nil
		},
		resident: func(context.Context, *Host) ([]string, error) { return nil, nil }}
}
