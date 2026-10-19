package router

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
)

func TestNativeTransportSnapshotsCurrentServerProcess(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	endpoint := filepath.Join(root, "provider.sock")
	program := listen.ServerExpectation{Principal: identity.User{Kind: "posix", UID: 1}, Program: filepath.Join(root, "provider")}
	first := identity.Process{PID: 1024, StartTime: time.Unix(100, 0)}
	second := identity.Process{PID: 1025, StartTime: time.Unix(101, 0)}
	current, present := first, true
	host, err := NewNative("provider", endpoint, program, []string{"model"}, []string{ProfileChat},
		WithServerProcess(func() (identity.Process, bool) { return current, present }))
	if err != nil {
		t.Fatal(err)
	}
	check := func(transport listen.FrameClient, want identity.Process) {
		t.Helper()
		if transport.Server == nil || transport.Server.Process == nil || *transport.Server.Process != want ||
			transport.Server.Principal.Kind != program.Principal.Kind || transport.Server.Principal.UID != program.Principal.UID ||
			transport.Server.Program != program.Program || !transport.Sessions {
			t.Fatalf("transport expectation %+v, want process %+v", transport.Server, want)
		}
	}
	retained, supported := host.NativeTransport()
	if !supported {
		t.Fatal("native transport lost support")
	}
	check(retained, first)
	current = second
	oldResidents, oldCapabilities := describeResidents, describeCapabilities
	t.Cleanup(func() { describeResidents, describeCapabilities = oldResidents, oldCapabilities })
	residentReads, capabilityReads := 0, 0
	describeResidents = func(_ context.Context, transport listen.FrameClient, _ string) (statedResidency, error) {
		check(transport, second)
		residentReads++
		return statedResidency{}, nil
	}
	describeCapabilities = func(_ context.Context, transport listen.FrameClient) map[string]*ModelCapabilities {
		check(transport, second)
		capabilityReads++
		return nil
	}
	if _, err := host.resident(ctx, host); err != nil {
		t.Fatal(err)
	}
	host.modelCapabilities(ctx, host, []string{"model"})
	if residentReads != 1 || capabilityReads != 1 {
		t.Fatalf("resident reads %d, capability reads %d", residentReads, capabilityReads)
	}
	check(retained, first)
	present = false
	absent, supported := host.NativeTransport()
	if !supported {
		t.Fatal("an absent process removed native job support")
	}
	check(absent, identity.Process{})
	if _, err := absent.ExchangeFrameContext(ctx, []byte("fixture")); !errors.Is(err, listen.ErrServerUntrusted) {
		t.Fatalf("no-child exchange = %v, want refusal by the process expectation", err)
	}
	check(retained, first)
	plain, err := NewNative("plain", endpoint, program, []string{"model"}, []string{ProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	legacy, supported := plain.NativeTransport()
	if !supported || legacy.Server == nil || legacy.Server.Process != nil {
		t.Fatalf("ordinary native transport changed: %+v", legacy.Server)
	}
	noProcess, err := NewNative("no-process", endpoint, program, []string{"model"}, []string{ProfileVideo}, WithServerProcess(nil))
	if err != nil {
		t.Fatal(err)
	}
	disabled, supported := noProcess.NativeTransport()
	if !supported {
		t.Fatal("an absent callback removed native job support")
	}
	check(disabled, identity.Process{})
}

func TestNativeRequiresExplicitRoutingAndTrustInputs(t *testing.T) {
	expect := listen.ServerExpectation{Principal: identity.User{Kind: "posix", UID: 1}, Program: "/provider"}
	if _, err := NewNative("", "endpoint", expect, []string{"model"}, []string{ProfileChat}); err == nil {
		t.Fatal("empty name accepted")
	}
	if _, err := NewNative("provider", "endpoint", expect, nil, []string{ProfileChat}); err == nil {
		t.Fatal("missing model allowlist accepted")
	}
	h, err := NewNative("provider", "endpoint", expect, []string{"qwen/qwen3.6-35b-a3b"}, []string{ProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	transport, ok := h.NativeTransport()
	if !ok || transport.Server == nil || transport.Endpoint != "endpoint" || !transport.Sessions {
		t.Fatalf("transport %+v, ok %v", transport, ok)
	}
	if h.Hosted || h.Wire != WireNative {
		t.Fatalf("native host %+v", h)
	}
	video, err := NewNative("video", "endpoint", expect, []string{"fixture/video@1"}, []string{ProfileVideo})
	if err != nil || !slices.Equal(video.HostProfiles(), []string{ProfileVideo}) {
		t.Fatalf("explicit native video declaration: host %+v, error %v", video, err)
	}
	installed, err := h.installed(context.Background(), h)
	if err != nil || len(installed) != 1 || installed[0] != "qwen/qwen3.6-35b-a3b" {
		t.Fatalf("installed %v, %v", installed, err)
	}
	resident, err := h.resident(context.Background(), h)
	if len(resident) != 0 || err == nil || !strings.Contains(err.Error(), "unreported") {
		t.Fatalf("unverified residency %v, %v", resident, err)
	}
	routes := New(h)
	routes.Survey()
	decision, _ := routes.Route(Request{Model: "qwen/qwen3.6-35b-a3b", Profile: ProfileChat})
	if decision.Verdict != WouldLoad {
		t.Fatalf("declaration route %s, want potential load", decision.Verdict)
	}
}

func TestNativeImageEndpointRequiresDeclaredProfile(t *testing.T) {
	expect := listen.ServerExpectation{Principal: identity.User{Kind: "posix", UID: 1}, Program: "/provider"}
	image, err := NewNative("image", "endpoint", expect, []string{"stability/sdxl"}, []string{ProfileImage})
	if err != nil {
		t.Fatal(err)
	}
	if image.ImageURL() != "abstraction.inference/image@1" {
		t.Fatalf("image URL %q", image.ImageURL())
	}
	chat, err := NewNative("chat", "endpoint", expect, []string{"qwen/qwen3"}, []string{ProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	if chat.ImageURL() != "" {
		t.Fatalf("chat image URL %q", chat.ImageURL())
	}
}
