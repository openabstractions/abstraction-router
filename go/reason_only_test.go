package router

import (
	"context"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
)

// A reason-only host is never tried: a picture request that no other host
// serves gets its reason, and once another host serves pictures the request
// goes there with no word of the reason-only host.
func TestAReasonOnlyHostAnswersOnlyWhenNothingElseServes(t *testing.T) {
	saved := describeResidents
	t.Cleanup(func() { describeResidents = saved })
	describeResidents = func(context.Context, listen.FrameClient, string) (statedResidency, error) {
		return statedResidency{}, nil
	}
	const why = "The app is too old. Install its current version, then try again."
	old := &Host{Name: "old-app", Profiles: []string{ProfileImage}, ReasonOnly: true, Unavailable: func() string { return why }}
	r := New(old)
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Route(Request{Model: "picture", Profile: ProfileImage}); d.Host != "" || d.Verdict != NoHost || d.Why != why {
		t.Fatalf("alone %+v", d)
	}
	if d, _ := r.Route(Request{Model: "chat-model", Profile: ProfileChat}); d.Why == why {
		t.Fatalf("a chat request got the picture host's reason %+v", d)
	}
	other, err := NewNative("b-other", "unused-b", listen.ServerExpectation{}, []string{"picture"}, []string{ProfileImage})
	if err != nil {
		t.Fatal(err)
	}
	r.SetHosts(old, other)
	if err := r.SurveyContext(context.Background()); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.Route(Request{Model: "picture", Profile: ProfileImage}); d.Host != "b-other" {
		t.Fatalf("beside another engine %+v", d)
	}
}
