package service

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	router "github.com/openabstractions/abstraction-router/go"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	client "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// TestOfferOutputIsTheSmallerStatedLimitOverIPC: two servers list one family's
// alias, each stating its own output token limit in its model listing. Models
// carries each alias's output_length, and the framed Offer answers the smaller
// as the family's output (architect ruling 2026-11-28, adopters-declared-only,
// ruling 3). A family whose aliases state none answers 0.
func TestOfferOutputIsTheSmallerStatedLimitOverIPC(t *testing.T) {
	if err := identity.CanEver(router.Bound); err != nil {
		t.Skip(err)
	}
	listing := func(body string) *httptest.Server {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte(body)) }))
		t.Cleanup(s.Close)
		return s
	}
	first := listing(`{"data":[{"id":"qwen3-8b","max_output_tokens":8192},{"id":"plain-model"}]}`)
	second := listing(`{"data":[{"id":"qwen3-8b","top_provider":{"max_completion_tokens":4096}}]}`)
	r := router.New(router.NewHosted("cloud-a", first.URL+"/v1", router.WireOpenAICompatible, ""),
		router.NewHosted("cloud-b", second.URL+"/v1", router.WireOpenAICompatible, ""))

	endpoint := endpointFor(t)
	h, err := Listen(endpoint, r)
	if err != nil {
		t.Fatal(err)
	}
	if err := h.EnablePolicy(func(context.Context, *identity.Peer, string, string) error { return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- h.Serve(ctx) }()
	defer func() { cancel(); <-done }()

	c := client.NewRouterClient(listen.FrameClient{Endpoint: endpoint})
	got, err := c.Offer(client.OfferRequest{Placement: client.PlacementHosted, Fresh: true})
	if err != nil || got.Outcome != wire.OfferOutcomeOffered {
		t.Fatalf("offer %+v %v", got, err)
	}
	outputs := map[string]int64{}
	for _, o := range got.Offers {
		outputs[strings.Join(o.Names, ",")] = o.Output
	}
	if outputs["qwen3-8b"] != 4096 {
		t.Fatalf("qwen3-8b output %d, want the smaller stated 4096: %+v", outputs["qwen3-8b"], got.Offers)
	}
	if output, listed := outputs["plain-model"]; !listed || output != 0 {
		t.Fatalf("a family stating no limit: listed %v output %d", listed, output)
	}

	models, err := c.Models(false)
	if err != nil {
		t.Fatal(err)
	}
	aliases := map[string]int64{}
	for _, f := range models.Models {
		for _, a := range f.Names {
			aliases[a.Host+"/"+a.Name] = a.OutputLength
		}
	}
	if aliases["cloud-a/qwen3-8b"] != 8192 || aliases["cloud-b/qwen3-8b"] != 4096 || aliases["cloud-a/plain-model"] != 0 {
		t.Fatalf("alias output lengths %v", aliases)
	}
}

// TestEnginePackageOutputStandsInForTheListing: a host whose listing states
// no limit takes the one its engine package's profile states, and a listed
// limit outranks it.
func TestEnginePackageOutputStandsInForTheListing(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte(`{"data":[{"id":"listed","max_completion_tokens":2048},{"id":"packaged"}]}`))
	}))
	defer upstream.Close()
	h := router.NewHosted("cloud", upstream.URL+"/v1", router.WireOpenAICompatible, "")
	h.OutputLimits = map[string]int64{"listed": 65536, "packaged": 16384}
	r := router.New(h)
	r.Survey()
	families, _ := r.Models(false)
	got := map[string]int64{}
	for _, f := range families {
		for _, a := range f.Names {
			got[a.Name] = a.OutputLength
		}
	}
	if got["listed"] != 2048 || got["packaged"] != 16384 {
		t.Fatalf("output lengths %v", got)
	}
}
