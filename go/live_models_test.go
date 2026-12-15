package router

import (
	"context"
	"slices"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
)

// A native host whose models are read live starts from its declared list,
// then lists the server's entries for the uses it serves and drops the rest;
// an image engine host lists what its owner reports.
func TestLiveModelsReadFromTheServer(t *testing.T) {
	ctx := t.Context()
	served := []ServedModel{{ProfileImage, "sd15"}}
	read := func(context.Context, listen.FrameClient) ([]ServedModel, error) { return slices.Clone(served), nil }
	h, err := NewNative("comfyui", "pipe", listen.ServerExpectation{}, nil, []string{ProfileImage}, WithLiveModels(read))
	if err != nil {
		t.Fatal(err)
	}
	if h.ServesModel(ProfileImage, "sd15") {
		t.Fatal("served a model before any reading, with none declared")
	}
	served = append(served, ServedModel{ProfileImage, "flux"}, ServedModel{ProfileChat, "llm"})
	names, err := h.installed(ctx, h)
	if err != nil || !slices.Equal(names, []string{"sd15", "flux"}) {
		t.Fatalf("installed = %v, %v", names, err)
	}
	if !h.ServesModel(ProfileImage, "flux") || h.ServesModel(ProfileChat, "llm") {
		t.Fatal("the reading did not scope the host's models")
	}
	if _, err := NewNative("x", "pipe", listen.ServerExpectation{}, nil, []string{ProfileImage}); err == nil {
		t.Fatal("a native host with no models and no live list was built")
	}
	engine, err := NewImageEngine("comfyui-image", nil)
	if err != nil {
		t.Fatal(err)
	}
	engine.ReportInventory(func(context.Context) ([]string, error) { return []string{"sd15"}, nil })
	if names, err := engine.installed(ctx, engine); err != nil || !slices.Equal(names, []string{"sd15"}) {
		t.Fatalf("image engine installed = %v, %v", names, err)
	}
}

// A host with a kept reading serves it before its server runs and lists it
// without asking the server while the server is not ready; a new reading
// from the running server is kept.
func TestLastReadingServesWhileTheServerIsStopped(t *testing.T) {
	ctx := t.Context()
	running, asked := false, 0
	served := []ServedModel{{ProfileImage, "flux"}}
	read := func(context.Context, listen.FrameClient) ([]ServedModel, error) { asked++; return slices.Clone(served), nil }
	var kept []ServedModel
	h, err := NewNative("comfyui", "pipe", listen.ServerExpectation{}, nil, []string{ProfileImage}, WithLiveModels(read),
		WithSurveyReady(func() bool { return running }), WithLastReading([]ServedModel{{ProfileImage, "sd15"}}, func(m []ServedModel) { kept = m }))
	if err != nil {
		t.Fatal(err)
	}
	if !h.ServesModel(ProfileImage, "sd15") {
		t.Fatal("the kept reading is not served")
	}
	if names, err := h.installed(ctx, h); err != nil || !slices.Equal(names, []string{"sd15"}) || asked != 0 {
		t.Fatalf("stopped installed = %v, %v, asked %d", names, err, asked)
	}
	running = true
	if names, err := h.installed(ctx, h); err != nil || !slices.Equal(names, []string{"flux"}) || !slices.Equal(kept, served) {
		t.Fatalf("running installed = %v, %v, kept %v", names, err, kept)
	}
}
