package router

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Every model list read waits on the list gate, and the gate's error is the
// read's error; the gate's end lets the read list the host's models.
func TestModelListReadsWaitOnTheListGate(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/tags":
			fmt.Fprint(w, `{"models":[{"name":"gate-chat:1b"}]}`)
		default:
			fmt.Fprint(w, `{"models":[]}`)
		}
	}))
	defer upstream.Close()
	r := New(Ollama(upstream.URL))
	notReady := errors.New("host edit still running")
	release := make(chan struct{})
	entered := make(chan struct{}, 1)
	r.SetListGate(func(ctx context.Context) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return fmt.Errorf("%w: %w", notReady, ctx.Err())
		}
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, _, err := r.ModelsContext(ctx, false); !errors.Is(err, notReady) {
		t.Fatalf("a read past its deadline: %v, want the gate's error", err)
	}
	done := make(chan []Family, 1)
	go func() {
		families, _, err := r.ModelsContext(t.Context(), false)
		if err != nil {
			t.Error(err)
		}
		done <- families
	}()
	<-entered
	select {
	case families := <-done:
		t.Fatalf("the read did not wait for the gate: %+v", families)
	default:
	}
	close(release)
	if families := <-done; len(families) != 1 {
		t.Fatalf("after the gate the read lists %+v", families)
	}
}
