package router

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func offerNames(offers []Offer) []string {
	var names []string
	for _, o := range offers {
		names = append(names, o.Names...)
	}
	slices.Sort(names)
	return names
}

// A first list answers with this computer's server while a paired server is
// silent, names the paired one as an outage, and the paired reading commits
// by itself when it arrives and wakes a waiting ObserveOffer.
func TestFirstListCommitsAnsweredServersAndNamesTheLateOne(t *testing.T) {
	for _, budget := range []time.Duration{5 * time.Second, 60 * time.Second} {
		t.Run(budget.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				release := make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer unblock()
				local := listingHost("local", func() []string { return []string{"local-model"} })
				paired := listingHost("paired", func() []string { return []string{"paired-model"} })
				paired.Paired = true
				paired.installed = func(ctx context.Context, h *Host) ([]string, error) {
					<-release
					return []string{"paired-model"}, nil
				}
				r := New(local, paired)
				req := Request{Placement: PlacementAny}
				ctx, cancel := context.WithTimeout(t.Context(), budget)
				defer cancel()
				start := time.Now()
				offers, _, err := r.OfferContext(ctx, req)
				if err != nil {
					t.Fatal(err)
				}
				if took := time.Since(start); took > residentReadBudget {
					t.Fatalf("the first list took %v", took)
				}
				if got := offerNames(offers); !slices.Equal(got, []string{"local-model"}) {
					t.Fatalf("first list = %v", got)
				}
				hosts, _, _, _, _, err := r.ResidencyContext(committedRead(r, t.Context()), false)
				if err != nil {
					t.Fatal(err)
				}
				i := slices.IndexFunc(hosts, func(h HostState) bool { return h.Host == "paired" })
				if i < 0 || hosts[i].Up || hosts[i].AvailabilityCause != AvailabilityTransportUnavailable {
					t.Fatalf("paired host state = %+v", hosts)
				}
				first, err := r.ObserveOffer(t.Context(), req, "", 0)
				if err != nil {
					t.Fatal(err)
				}
				woke := make(chan OfferReading, 1)
				go func() {
					reading, err := r.ObserveOffer(t.Context(), req, first.Cursor, MaxOfferWait)
					if err != nil {
						t.Error(err)
					}
					woke <- reading
				}()
				synctest.Wait()
				unblock()
				reading := <-woke
				if got := offerNames(reading.Offers); !slices.Equal(got, []string{"local-model", "paired-model"}) {
					t.Fatalf("woken list = %v", got)
				}
			})
		})
	}
}

// With no server answering by the reader's deadline, the list is unavailable.
func TestFirstListWithNoAnswerIsUnavailable(t *testing.T) {
	deadline, ok := t.Deadline()
	budget := time.Until(deadline)
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		silent := listingHost("silent", nil)
		silent.installed = func(ctx context.Context, h *Host) ([]string, error) {
			<-release
			return nil, nil
		}
		r := New(silent)
		ctx, cancel := context.WithCancel(t.Context())
		if ok {
			ctx, cancel = context.WithTimeout(t.Context(), budget)
		}
		defer cancel()
		_, _, err := r.OfferContext(ctx, Request{Placement: PlacementAny})
		if !errors.Is(err, ErrListNotReady) {
			t.Fatalf("err = %v, want ErrListNotReady", err)
		}
		if ctx.Err() != nil {
			t.Fatal("the answer took the whole deadline")
		}
	})
}

func committedRead(r *Router, ctx context.Context) context.Context {
	return r.CommittedReadContext(ctx)
}

// A late reading recorded under an older survey's start number leaves a
// newer reading of that server in place.
func TestLateReadingKeepsTheNewerReading(t *testing.T) {
	var c cadence
	h := listingHost("paired", nil)
	if !c.record(h, hostRead{installed: []string{"newer"}}, 5, 0, time.Now()) {
		t.Fatal("first reading refused")
	}
	if c.record(h, hostRead{installed: []string{"older"}}, 3, 0, time.Now()) {
		t.Fatal("an older survey's late reading replaced a newer one")
	}
}
