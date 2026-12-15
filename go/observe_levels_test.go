package router

import (
	"context"
	"slices"
	"testing"
	"time"

	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// A survey that changes only an alias's reasoning levels answers a waiting
// ObserveOffer with a new cursor and the new levels.
func TestObserveOfferAnswersWhenOnlyLevelsChange(t *testing.T) {
	r, remote := observeRouter(t, "qwen")
	levels := func(efforts ...wire.ReasoningEffort) {
		remote.mu.Lock()
		remote.offers[0].Reasoning = &wire.ReasoningSupport{Efforts: efforts}
		remote.mu.Unlock()
	}
	levels(wire.ReasoningEffortLow, wire.ReasoningEffortHigh)
	if _, _, err := r.OfferContext(context.Background(), hostedOffer); err != nil {
		t.Fatal(err)
	}
	first, err := r.ObserveOffer(context.Background(), hostedOffer, "", MaxOfferWait)
	if err != nil || len(first.Offers) != 1 || first.Offers[0].Reasoning == nil ||
		!slices.Equal(first.Offers[0].Reasoning.Efforts, []wire.ReasoningEffort{wire.ReasoningEffortLow, wire.ReasoningEffortHigh}) {
		t.Fatalf("first reading = %+v, %v", first, err)
	}
	wait := MaxOfferWait
	if deadline, ok := t.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	waiting := make(chan struct{})
	done := make(chan OfferReading, 1)
	go func() {
		close(waiting)
		reading, err := r.ObserveOffer(context.Background(), hostedOffer, first.Cursor, wait)
		if err != nil {
			t.Error(err)
		}
		done <- reading
	}()
	<-waiting
	levels(wire.ReasoningEffortLow, wire.ReasoningEffortMedium, wire.ReasoningEffortHigh)
	if _, _, err := r.OfferContext(context.Background(), hostedOffer); err != nil {
		t.Fatal(err)
	}
	reading := <-done
	if reading.Cursor == first.Cursor || len(reading.Offers) != 1 || reading.Offers[0].Reasoning == nil ||
		!slices.Equal(reading.Offers[0].Reasoning.Efforts, []wire.ReasoningEffort{wire.ReasoningEffortLow, wire.ReasoningEffortMedium, wire.ReasoningEffortHigh}) {
		t.Fatalf("a change of levels alone did not answer the wait: %+v", reading)
	}
}
