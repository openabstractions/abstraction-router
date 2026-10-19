package router

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"

	"github.com/openabstractions/abstraction-router/go/hostedcatalogue"
)

type hostedListingConnectionKey struct{}

// The listing paths share model parsing. A saved credential, a transient
// candidate, and a vendor header without a key each belong to their own
// request. The fixture records connections as well as requests.
func TestHostedListingAndCandidateKeepTheirOwnHeaders(t *testing.T) {
	const candidateKey = "fixture-candidate-key"
	type observed struct {
		method        string
		authorization []string
		vendorVersion string
		connection    int
	}
	var mu sync.Mutex
	var nextConnection int
	requests := make(map[string][]observed)
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		connection, _ := r.Context().Value(hostedListingConnectionKey{}).(int)
		request := observed{r.Method, slices.Clone(r.Header.Values("Authorization")), r.Header.Get("anthropic-version"), connection}
		mu.Lock()
		uri := r.URL.RequestURI()
		requests[uri] = append(requests[uri], request)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"data":[{"id":"fixture-model"}]}`)
	}))
	server.Config.ConnContext = func(ctx context.Context, _ net.Conn) context.Context {
		mu.Lock()
		defer mu.Unlock()
		nextConnection++
		return context.WithValue(ctx, hostedListingConnectionKey{}, nextConnection)
	}
	server.Start()
	t.Cleanup(server.Close)

	binding := hostedcatalogue.Binding{Base: server.URL + "/candidate"}
	candidate := validateHostedCandidate(t.Context(), binding, []byte(candidateKey), candidateRequestClient(server.Client()))
	if candidate != CandidateValid {
		t.Fatalf("fixture candidate outcome: %s", candidate)
	}

	routes := New(
		NewHosted("fixture-keyed", server.URL+"/keyed", WireOpenAICompatible, "fixture"),
		NewHosted("fixture-unkeyed", server.URL+"/unkeyed", WireAnthropicMessages, ""),
	)
	applier := &fakeApplier{known: map[string]string{"fixture": hostedSecret}}
	routes.UseCredentials(applier.apply)
	if err := routes.SurveyContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	hosts, _, _, _, _ := routes.Residency(false)
	if len(hosts) != 2 {
		t.Fatalf("host count: %d", len(hosts))
	}
	for _, host := range hosts {
		if !host.Up || host.Installed != 1 {
			t.Errorf("host %q is up %t with %d models", host.Host, host.Up, host.Installed)
		}
	}

	applier.mu.Lock()
	uses := append([]string(nil), applier.uses...)
	applier.mu.Unlock()
	if want := []string{CredentialConsumer + " fixture " + Target(server.URL)}; !slices.Equal(uses, want) {
		t.Fatalf("saved credential applications: %v", uses)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(requests) != 3 {
		t.Fatalf("fixture received requests on %d paths", len(requests))
	}
	for _, want := range []struct {
		uri           string
		authorization []string
		vendorVersion string
	}{
		{uri: "/candidate/models", authorization: []string{"Bearer " + candidateKey}},
		{uri: "/keyed/models", authorization: []string{"Bearer " + hostedSecret}},
		{uri: "/unkeyed/v1/models?limit=1000", vendorVersion: AnthropicVersion},
	} {
		seen := requests[want.uri]
		if len(seen) != 1 {
			t.Errorf("fixture received %d requests on %s", len(seen), want.uri)
			continue
		}
		if got := seen[0]; got.method != http.MethodGet || got.connection == 0 || !slices.Equal(got.authorization, want.authorization) || got.vendorVersion != want.vendorVersion {
			t.Errorf("wrong method, connection or headers on %s", want.uri)
		}
	}
}
