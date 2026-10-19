package router

import "testing"

// TestABoxReadsOnlyItsOwnRoutingDecisions: the residency answer's decisions
// are every caller's for a caller outside a box and the box's own for a box
// (identity ID-O1).
func TestABoxReadsOnlyItsOwnRoutingDecisions(t *testing.T) {
	asked := []Ask{{Caller: `C:\Tools\app.exe`}, {Caller: "box:node-app/0123456789abcdef"}, {Caller: "box:node-app/fedcba9876543210"}}
	if got := askedBy(asked, `C:\Tools\app.exe`); len(got) != 3 {
		t.Fatalf("a caller outside a box read %d decisions", len(got))
	}
	got := askedBy(asked, "box:node-app/0123456789abcdef")
	if len(got) != 1 || got[0].Caller != "box:node-app/0123456789abcdef" {
		t.Fatalf("a box read %+v", got)
	}
	if got := askedBy(asked, "box:other/0123456789abcdef"); len(got) != 0 {
		t.Fatalf("a box with no decisions read %+v", got)
	}
}
