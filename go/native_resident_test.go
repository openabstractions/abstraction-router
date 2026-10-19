package router

import (
	"context"
	"io"
	"net"
	"sync/atomic"
	"testing"

	facade "github.com/openabstractions/abstraction-facade/go-core/go/abstraction/facade"
	"github.com/openabstractions/abstraction-identity/listen"
)

func TestFreshSurveyObserverIgnoresNativeCapabilityAnswerWhenPrimaryFails(t *testing.T) {
	previousResidents, previousCapabilities := describeResidents, describeCapabilities
	t.Cleanup(func() { describeResidents, describeCapabilities = previousResidents, previousCapabilities })
	var primaryAnswered bool
	var primaryCalls, capabilityCalls int
	describeResidents = func(ctx context.Context, _ listen.FrameClient, _ string) (statedResidency, error) {
		primaryCalls++
		noteSurveySourceRead(ctx, primaryAnswered)
		if !primaryAnswered {
			return statedResidency{}, io.ErrClosedPipe
		}
		return statedResidency{}, nil
	}
	describeCapabilities = func(ctx context.Context, _ listen.FrameClient) map[string]*ModelCapabilities {
		capabilityCalls++
		noteSurveySourceRead(ctx, true)
		return nil
	}
	h, err := NewNative("fixture-native", "unused", listen.ServerExpectation{}, []string{"fixture-model"}, []string{ProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	r := New(h)
	events := observeSourceReads(r)
	clock := context.WithValue(t.Context(), demandSurveyKey{}, r)
	for i := 1; i <= 2; i++ {
		r.SetHosts(h)
		if _, err := r.joinSurvey(clock, false); err != nil {
			t.Fatal(err)
		}
		if signal := sourceReadSignal(events); primaryCalls != i || capabilityCalls != i || !r.failedSurveySources[surveyKey(h)] || signal != "none" {
			t.Fatalf("failed primary: calls %d, capability calls %d, failure retained %t, signal %s", primaryCalls, capabilityCalls, r.failedSurveySources[surveyKey(h)], signal)
		}
	}
	primaryAnswered = true
	r.SetHosts(h)
	if _, err := r.joinSurvey(clock, false); err != nil {
		t.Fatal(err)
	}
	if signal := sourceReadSignal(events); primaryCalls != 3 || capabilityCalls != 3 || r.failedSurveySources[surveyKey(h)] || signal != "complete" {
		t.Fatalf("answered primary: calls %d, capability calls %d, failure retained %t, signal %s", primaryCalls, capabilityCalls, r.failedSurveySources[surveyKey(h)], signal)
	}
}

type nativeSurveyDescription struct{ description facade.Description }

func (d nativeSurveyDescription) Describe() (facade.Description, error) {
	return d.description, nil
}

func TestNativeSurveySourceRequiresDescribedOutcome(t *testing.T) {
	for _, outcome := range []facade.DescriptionOutcome{
		facade.DescriptionOutcomeDescribed, facade.DescriptionOutcomeUnavailable,
		facade.DescriptionOutcomeForbidden, facade.DescriptionOutcomeInvalid,
	} {
		t.Run(outcome.String(), func(t *testing.T) {
			description := facade.Description{Outcome: outcome, Services: []facade.ServiceState{}}
			want := surveySourceUnanswered
			if outcome == facade.DescriptionOutcomeDescribed {
				description.Program, description.Version = "fixture-provider", "fixture-version"
				want = surveySourceAnswered
			}
			client, server := net.Pipe()
			t.Cleanup(func() { client.Close(); server.Close() })
			done := make(chan error, 1)
			go func() {
				defer server.Close()
				frame, err := listen.ReadFrameFrom(server, nativeFrameBytes)
				if err == nil {
					dispatch := &facade.EndpointDispatcher{Handler: nativeSurveyDescription{description}}
					frame, err = dispatch.ExchangeFrame(frame)
					if err == nil {
						err = listen.WriteFrameTo(server, frame, nativeFrameBytes)
					}
				}
				done <- err
			}()
			transport := listen.FrameClient{Endpoint: "fixture", Dialer: func(context.Context, string) (net.Conn, error) { return client, nil }}
			var observed atomic.Uint32
			ctx := context.WithValue(t.Context(), surveyReadKey{}, &observed)
			_, err := describedResidents(ctx, transport, ChatV3Contract)
			if frameErr := <-done; frameErr != nil {
				t.Fatalf("fixture Describe exchange: %v", frameErr)
			}
			// These valid typed replies contain no residency. The empty
			// described reply still proves the source answered the read.
			if err == nil || err.Error() != "native residency unreported" || observed.Load() != want {
				t.Fatalf("typed %s reply: observation %d, want %d, residency %v", outcome, observed.Load(), want, err)
			}
		})
	}
}

// A provider naming a loaded model it never declared states nothing for it
// (ROUTE-D14).
func TestNativeResidencyKeepsOnlyDeclaredModels(t *testing.T) {
	saved := describeResidents
	t.Cleanup(func() { describeResidents = saved })
	describeResidents = func(context.Context, listen.FrameClient, string) (statedResidency, error) {
		return statedResidency{names: []string{"other"}, contexts: map[string]int64{"other": 4096},
			models: []ResidentModel{{Model: "other", Bytes: 1}}}, nil
	}
	native, err := NewNative("modelhost", "unused", listen.ServerExpectation{}, []string{"qwen"}, []string{ProfileChat})
	if err != nil {
		t.Fatal(err)
	}
	r := New(native)
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	families, _ := r.Models(false)
	for _, f := range families {
		for _, a := range f.Names {
			if a.Name == "other" {
				t.Fatalf("undeclared resident became an alias: %+v", a)
			}
			if a.Resident {
				t.Fatalf("alias %q reads resident", a.Name)
			}
		}
	}
	states, _, _, _, _ := r.Residency(false)
	for _, s := range states {
		if len(s.Resident) != 0 || len(s.Residents) != 0 {
			t.Fatalf("host %s resident %v %+v", s.Host, s.Resident, s.Residents)
		}
	}
}
