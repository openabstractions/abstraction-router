package router

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// Profiles a host serves, the seed of abstraction.inference host_profiles. A
// later profile is <owner>/<name>@<n>.
const (
	ProfileChat          = "chat"
	ProfileEmbed         = "embed"
	ProfileTranscription = "transcription"
	ProfileSpeech        = "speech"
	ProfileImage         = "image"
	ProfileLive          = "live"
	// ProfileVideo is a native provider's abstraction.inference/video@1,
	// which the runtime's job executor reaches for video jobs (inference
	// CONTRACT.md INF-G5). No host serves it by default.
	ProfileVideo = "video"
)

// SeedProfiles is every seeded profile, in catalogue order.
var SeedProfiles = slices.Clone(wire.Profiles)

// DefaultProfiles is what a host serves when it declares none: the five ordinary
// profiles on the OpenAI-compatible wire, which the local runtimes speak, chat
// on any other wire, and nothing for a host with no chat endpoint.
func DefaultProfiles(h *Host) []string {
	switch {
	case h.Wire == WireOpenAIRealtime:
		return []string{ProfileLive}
	case h.Chat == "":
		return nil
	case !h.Hosted || h.Wire == WireOpenAICompatible:
		return []string{ProfileChat, ProfileEmbed, ProfileTranscription, ProfileSpeech, ProfileImage}
	case h.Wire == WireDeepgramPrerecorded:
		return []string{ProfileTranscription}
	case h.Wire == WireElevenLabsStream:
		return []string{ProfileSpeech}
	case h.Wire == WireStabilityV2Beta || h.Wire == WireFalQueue || h.Wire == WireReplicatePredictions:
		return []string{ProfileImage}
	}
	return []string{ProfileChat}
}

// HostProfiles is what h serves: its declared profiles, or the default.
func (h *Host) HostProfiles() []string {
	if len(h.Profiles) > 0 {
		return slices.Clone(h.Profiles)
	}
	return DefaultProfiles(h)
}

func postContext(ctx context.Context, url string, body, into any) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := localReadClient(ctx).Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", url, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(into)
}

// serves reports whether host serves name for profile: the model's own
// profiles when the host reported them, otherwise the host's.
func (s snapshot) serves(h *Host, name, profile string) bool {
	if p, ok := s.profiles[h.Name][name]; ok {
		return slices.Contains(p, profile)
	}
	return slices.Contains(h.HostProfiles(), profile)
}
