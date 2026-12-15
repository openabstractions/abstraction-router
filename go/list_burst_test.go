package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// Host edits that land during every survey a list starts: the list answers
// after the survey that started after it was asked, never one survey per edit.
func TestModelListAnswersThroughABurstOfHostEdits(t *testing.T) {
	const burst = 50
	var r *Router
	var host *Host
	var surveys atomic.Int64
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/api/tags" && surveys.Add(1) <= burst {
			r.SetHosts(host)
		}
		if req.URL.Path == "/api/tags" {
			fmt.Fprint(w, `{"models":[{"name":"burst-chat:1b"}]}`)
			return
		}
		fmt.Fprint(w, `{"models":[]}`)
	}))
	defer upstream.Close()
	host = Ollama(upstream.URL)
	r = New(host)
	if _, _, err := r.ModelsContext(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if n := surveys.Load(); n > 2 {
		t.Fatalf("one list ran %d surveys while host edits kept landing", n)
	}
}
