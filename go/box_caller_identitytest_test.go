//go:build oa_identitytest

package router

import (
	"context"
	"path/filepath"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/identitytest"
	"github.com/openabstractions/abstraction-identity/listen"
)

// boxCallers are three peers of one image: outside every box, and in two
// workspaces of one boxed app.
func boxCallers(t *testing.T) (image string, plain, boxA, boxB *identity.Peer) {
	t.Helper()
	image = filepath.Join(t.TempDir(), "node.exe")
	user := func(box string) identity.User {
		u := identity.User{Kind: "windows", SID: "S-1-5-21-1-2-3-1001"}
		if box != "" {
			u.Container = identity.Container{Kind: "appcontainer", ID: "S-1-15-2-1-2-3-4-5-6-7", Box: box}
		}
		return u
	}
	peers := identitytest.New(t,
		identitytest.Facts{User: user(""), Path: image},
		identitytest.Facts{User: user("opencode/0123456789abcdef"), Path: image},
		identitytest.Facts{User: user("opencode/fedcba9876543210"), Path: image})
	return image, peers[0], peers[1], peers[2]
}

func TestBoxedCallerIsAttributedToItsBox(t *testing.T) {
	image, plain, boxA, boxB := boxCallers(t)
	seen := listen.Seen{Bound: true, User: "account", Path: image}
	r := New()
	for _, want := range []struct {
		peer   *identity.Peer
		caller string
	}{{plain, image}, {boxA, "box:opencode/0123456789abcdef"}, {boxB, "box:opencode/fedcba9876543210"}, {nil, image}} {
		r.AnswerPeerContext(context.Background(), Request{Op: OpRoute, Model: "m"}, seen, want.peer)
		if got := r.Asked()[0].Caller; got != want.caller {
			t.Fatalf("attributed to %q, want %q", got, want.caller)
		}
	}
	// The peerless seam keeps its Seen path.
	r.AnswerContext(context.Background(), Request{Op: OpRoute, Model: "m"}, seen)
	if got := r.Asked()[0].Caller; got != image {
		t.Fatalf("AnswerContext attributed to %q", got)
	}
}

func TestBoxedCallerModalityCursorStaysInItsBox(t *testing.T) {
	image, plain, boxA, boxB := boxCallers(t)
	seen := listen.Seen{Bound: true, User: "account", Path: image}
	r := New()
	first := func(peer *identity.Peer) string {
		t.Helper()
		out := r.AnswerPeerContext(context.Background(), Request{Op: OpModalities, Limit: 1}, seen, peer)
		if out.ModalityPage == nil || out.ModalityPage.Outcome != "page" || out.ModalityPage.Next == "" {
			t.Fatalf("first page %+v", out.ModalityPage)
		}
		return out.ModalityPage.Next
	}
	next := func(peer *identity.Peer, cursor string) string {
		out := r.AnswerPeerContext(context.Background(), Request{Op: OpModalities, Cursor: cursor, Limit: 1}, seen, peer)
		return out.ModalityPage.Outcome
	}
	callers := []*identity.Peer{plain, boxA, boxB}
	for i, owner := range callers {
		cursor := first(owner)
		for j, other := range callers {
			want := "gap"
			if i == j {
				want = "page"
			}
			if got := next(other, cursor); got != want {
				t.Fatalf("cursor of caller %d continued by caller %d: %s, want %s", i, j, got, want)
			}
		}
	}
	// An unboxed caller's cursor scope is its Seen path, as before.
	cursor := first(plain)
	if got := r.Modalities(cursor, 1, "account\x00"+image).Outcome; got != "page" {
		t.Fatalf("unboxed scope changed: %s", got)
	}
}
