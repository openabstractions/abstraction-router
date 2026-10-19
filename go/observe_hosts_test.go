package router

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

// hostsCaller reads Hosts' snapshot and audit as an unboxed caller does and
// counts its reads and rechecks.
func hostsCaller(r *Router, scope string, reads, rechecks *atomic.Int64) HostsCaller {
	return HostsCaller{
		Scope: scope,
		Stamp: func() (string, error) {
			reads.Add(1)
			hosts, _, _, dbl, _ := r.Residency(false)
			return HostsStamp([]any{hosts, dbl, r.Asked()})
		},
		Recheck: func() error { rechecks.Add(1); return nil },
	}
}

// TestObserveHostsWakesOnItsInputsAndNeverSurveys: a declaration change wakes
// the wait to read again and answers nothing while Hosts is the same; a
// routing decision answers changed. An unchanged wait reads twice, at its
// start and its end, and nothing surveys.
func TestObserveHostsWakesOnItsInputsAndNeverSurveys(t *testing.T) {
	r, remote := observeRouter(t, "llama")
	asked := remote.count()
	var reads, rechecks atomic.Int64
	caller := hostsCaller(r, "caller", &reads, &rechecks)
	outcome, first, err := r.ObserveHosts(context.Background(), caller, "", MaxOfferWait)
	if err != nil || outcome != HostsChanged || first == "" {
		t.Fatalf("first = %q %q %v", outcome, first, err)
	}
	reads.Store(0)
	rechecks.Store(0)
	outcome, next, err := r.ObserveHosts(context.Background(), caller, first, 150*time.Millisecond)
	if err != nil || outcome != HostsUnchanged || next != first {
		t.Fatalf("unchanged = %q %q %v", outcome, next, err)
	}
	if reads.Load() != 2 || rechecks.Load() != 2 {
		t.Fatalf("an unchanged wait read %d times and rechecked %d, want 2 and 2", reads.Load(), rechecks.Load())
	}

	type answer struct {
		outcome, next string
		err           error
	}
	done := make(chan answer, 1)
	reads.Store(0)
	go func() {
		outcome, next, err := r.ObserveHosts(context.Background(), caller, first, 10*time.Second)
		done <- answer{outcome, next, err}
	}()
	waitFor(t, func() bool { return reads.Load() == 1 })
	r.SetHosts(r.Hosts()...)
	waitFor(t, func() bool { return reads.Load() == 2 })
	select {
	case got := <-done:
		t.Fatalf("a declaration change that left Hosts the same answered %+v", got)
	case <-time.After(100 * time.Millisecond):
	}
	r.record(Ask{At: time.Now(), Caller: "program", Model: "llama", Verdict: Hosted})
	select {
	case got := <-done:
		if got.err != nil || got.outcome != HostsChanged || got.next == first {
			t.Fatalf("routing decision = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a routing decision did not answer the wait")
	}
	if remote.count() != asked {
		t.Fatalf("observing asked the paired runtime %d times; it never surveys", remote.count()-asked)
	}
}

// TestObserveHostsCursorBindsInstanceAndCaller: another caller's cursor and
// another router's read gap and come back as given; a malformed cursor or a
// wait outside 0..30 s reads invalid; a recheck error is the answer.
func TestObserveHostsCursorBindsInstanceAndCaller(t *testing.T) {
	r, _ := observeRouter(t, "llama")
	other, _ := observeRouter(t, "llama")
	var reads, rechecks atomic.Int64
	_, mine, err := r.ObserveHosts(context.Background(), hostsCaller(r, "first", &reads, &rechecks), "", 0)
	if err != nil {
		t.Fatal(err)
	}
	for name, observe := range map[string]func() (string, string, error){
		"another caller": func() (string, string, error) {
			return r.ObserveHosts(context.Background(), hostsCaller(r, "second", &reads, &rechecks), mine, time.Second)
		},
		"another instance": func() (string, string, error) {
			return other.ObserveHosts(context.Background(), hostsCaller(other, "first", &reads, &rechecks), mine, time.Second)
		},
	} {
		if outcome, next, err := observe(); err != nil || outcome != HostsGap || next != mine {
			t.Errorf("%s: %q %q %v", name, outcome, next, err)
		}
	}
	caller := hostsCaller(r, "first", &reads, &rechecks)
	for _, c := range []struct {
		after string
		wait  time.Duration
	}{{"a:b:c", 0}, {mine + "0", 0}, {mine, MaxOfferWait + time.Millisecond}, {mine, -1}, {string([]byte{0xff}), 0}} {
		if outcome, next, err := r.ObserveHosts(context.Background(), caller, c.after, c.wait); err != nil || outcome != HostsInvalid || next != "" {
			t.Errorf("after %q wait %v: %q %q %v", c.after, c.wait, outcome, next, err)
		}
	}
	refused := errors.New("refused")
	caller.Recheck = func() error { return refused }
	if _, next, err := r.ObserveHosts(context.Background(), caller, mine, 0); !errors.Is(err, refused) || next != "" {
		t.Fatalf("recheck refusal: %q %v", next, err)
	}
}

func waitFor(t *testing.T, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal("condition not reached")
		}
		time.Sleep(5 * time.Millisecond)
	}
}
