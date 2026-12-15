package router

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// A hosted listing that states per-token prices gives the router those rates
// for the model; a model without prices has none, and a listing that cannot
// be read keeps the rates read before.
func TestHostedListingStatesRates(t *testing.T) {
	var broken atomic.Bool
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if broken.Load() {
			http.Error(w, "down", http.StatusBadGateway)
			return
		}
		w.Write([]byte(`{"object":"list","data":[
{"id":"priced","pricing":{"prompt":"0.000003","completion":"0.000015","input_cache_read":"0.0000003"}},
{"id":"euro","pricing":{"prompt":0.000001,"completion":0.000002,"currency":"eur"}},
{"id":"bare"}]}`))
	}))
	defer upstream.Close()
	r := New(NewHosted("cloud", upstream.URL+"/v1", WireOpenAICompatible, "cloudcred"))
	r.UseCredentials(func(context.Context, string, string, string) (map[string]string, error) { return nil, nil })
	r.Survey()
	got, ok := r.ListedRates("cloud", "priced")
	if !ok || got.Input != 0.000003 || got.Output != 0.000015 || got.CachedInput != 0.0000003 || got.Currency != "USD" || got.ReadAt.IsZero() {
		t.Fatalf("priced: %+v %v", got, ok)
	}
	if got, ok := r.ListedRates("cloud", "euro"); !ok || got.Currency != "EUR" || got.Output != 0.000002 {
		t.Fatalf("euro: %+v %v", got, ok)
	}
	if _, ok := r.ListedRates("cloud", "bare"); ok {
		t.Fatal("a model without prices has rates")
	}
	broken.Store(true)
	r.Survey()
	if again, ok := r.ListedRates("cloud", "priced"); !ok || again.Input != 0.000003 {
		t.Fatalf("an unreadable listing dropped the rates: %+v %v", again, ok)
	}
}
