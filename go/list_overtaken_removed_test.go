package router

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A list a host change overtook names no host removed before it was asked.
func TestOvertakenListNamesNoHostRemovedBeforeTheAsk(t *testing.T) {
	var r *Router
	var kept *Host
	var edits atomic.Int64
	serve := func(model string, edit bool) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if req.URL.Path == "/api/tags" {
				if edit && edits.Add(1) <= 20 {
					r.SetHosts(kept)
				}
				fmt.Fprintf(w, `{"models":[{"name":%q}]}`, model)
				return
			}
			fmt.Fprint(w, `{"models":[]}`)
		}))
	}
	a, b := serve("kept-chat:1b", true), serve("removed-chat:1b", false)
	defer a.Close()
	defer b.Close()
	kept = Ollama(a.URL)
	removed := Ollama(b.URL)
	removed.Name = "removed-host"
	r = New(kept, removed)
	r.SetHosts(kept)
	families, _, err := r.ModelsContext(t.Context(), false)
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range families {
		for _, n := range f.Names {
			if n.Host == removed.Name || n.Name == "removed-chat:1b" {
				t.Fatalf("the list names %s on %s, removed before the ask", n.Name, n.Host)
			}
		}
	}
	if len(families) == 0 {
		t.Fatal("the list is empty")
	}
}
