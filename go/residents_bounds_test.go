package router

import (
	"strings"
	"testing"
)

// residentsOf keeps resident details within router.thrift ResidentModel's
// bounds, so the generated writer never refuses a host snapshot.
func TestResidentsOfKeepsResidentModelBounds(t *testing.T) {
	long := strings.Repeat("m", 257)
	cards := []string{"", strings.Repeat("c", 65)}
	for i := 0; i < 70; i++ {
		cards = append(cards, "card:"+strings.Repeat("1", 1+i%3))
	}
	got := residentsOf([]ResidentModel{{Model: long}, {Model: "a", Cards: cards}}, []string{long, "a"})
	if len(got) != 1 || got[0].Model != "a" {
		t.Fatalf("residents %+v, want only a", got)
	}
	if len(got[0].Cards) != 64 {
		t.Fatalf("cards %d, want 64", len(got[0].Cards))
	}
	for _, c := range got[0].Cards {
		if c == "" || len(c) > 64 {
			t.Fatalf("card %q out of bounds", c)
		}
	}
}
