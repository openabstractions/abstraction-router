package router

import (
	"crypto/sha256"
	"crypto/x509"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/openabstractions/abstraction-identity/remote"
)

func pairedViewCaller(t *testing.T) remote.RemotePeer {
	t.Helper()
	public := []byte("paired view key")
	caller, err := remote.SubjectOf(remote.Peer{Key: sha256.Sum256(public), Certificate: &x509.Certificate{RawSubjectPublicKeyInfo: public}}, func(remote.Peer) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	return caller
}

// A paired caller's Hosts read leaves out this runtime's routing history,
// which names hosted servers and this runtime's own paired runtimes.
func TestPairedHostsReadLeavesOutAskedAndDoubled(t *testing.T) {
	r := New(&Host{Name: "cloud", Hosted: true}, &Host{Name: "machine-c", Hosted: true, Paired: true, Wire: WireRemote, Domain: "machine-c"})
	r.record(Ask{At: time.Now(), Caller: `C:\apps\local.exe`, Model: "m", Verdict: Hosted, Host: "cloud"})
	r.record(Ask{At: time.Now(), Caller: `C:\apps\local.exe`, Model: "m", Verdict: Resident, Host: "machine-c"})
	out := r.AnswerRemoteContext(r.CommittedReadContext(t.Context()), Request{Op: OpResidency}, pairedViewCaller(t), "peer")
	for _, h := range out.Hosts {
		if h.Host == "cloud" || h.Host == "machine-c" {
			t.Errorf("hidden host row listed: %+v", h)
		}
	}
	if len(out.Asked) != 0 || len(out.Doubled) != 0 || len(out.Holders) != 0 || out.HoldersWhy != "" {
		t.Errorf("paired caller got this runtime's history: asked %+v doubled %v holders %+v %q", out.Asked, out.Doubled, out.Holders, out.HoldersWhy)
	}
}

// ownComputerOnly drops objects and engines on hidden computers, families
// left with nothing, and own rows' addresses, program paths and load facts.
func TestPairedViewDropsHiddenObjectsAndLocalDetails(t *testing.T) {
	r := New(&Host{Name: "cloud", Hosted: true}, &Host{Name: "machine-c", Hosted: true, Paired: true, Wire: WireRemote, Domain: "machine-c"}, &Host{Name: "ollama"})
	in := Response{
		Holders: []Holder{{Program: `C:\apps\x.exe`}}, HoldersWhy: "x", Doubled: []string{"m"},
		Asked: []Ask{{Host: "cloud"}}, Caller: Unidentified,
		Hosts: []HostState{
			{Host: "ollama", Base: "http://127.0.0.1:11434", DeclaredBy: `C:\apps\ollama.exe`, Why: "dial 127.0.0.1", Up: true,
				Residents: []ResidentModel{{Model: "m", LoadedBy: LoadedByOA, LoadReason: "r", Unloadable: true, Bytes: 7}}},
			{Host: "machine-c/ollama", Domain: "machine-c"},
		},
		Models: []Family{
			{Family: "own", Names: []Alias{{Host: "ollama", Name: "m"}, {Host: "cloud", Name: "m", Hosted: true}},
				Objects: []ModelObject{{Name: "a", Engines: []ModelEngine{{Host: "ollama"}, {Host: "machine-c/ollama"}}}, {Domain: "machine-c/store", Name: "b"}}},
			{Family: "elsewhere", Objects: []ModelObject{{Domain: "machine-c", Name: "c"}}, Offered: []ModelEngine{{Host: "cloud"}}},
			{Family: "stored"},
		},
		Decision: &Decision{Verdict: Hosted, Host: "cloud", Model: "m", Why: "cloud serves it", InstalledOn: []string{"ollama", "cloud"}},
		Offers:   []Offer{{Family: "own", Servers: []string{"machine-c/ollama", "ollama"}, Unknown: []string{"machine-c/ollama/m"}}, {Family: "x", Servers: []string{"cloud"}}},
	}
	out := ownComputerOnly(r, in)
	if out.Holders != nil || out.HoldersWhy != "" || out.Doubled != nil || out.Asked != nil || out.Caller != (Response{}).Caller {
		t.Errorf("history or caller kept: %+v", out)
	}
	if len(out.Hosts) != 1 {
		t.Fatalf("hosts = %+v", out.Hosts)
	}
	h := out.Hosts[0]
	if h.Base != "" || h.DeclaredBy != "" || h.Why != "" || !h.Up || len(h.Residents) != 1 {
		t.Errorf("own row = %+v", h)
	}
	if m := h.Residents[0]; m.LoadedBy != "" || m.LoadReason != "" || m.Unloadable || m.Bytes != 7 {
		t.Errorf("resident = %+v", m)
	}
	var families []string
	for _, f := range out.Models {
		families = append(families, f.Family)
	}
	if !slices.Equal(families, []string{"own", "stored"}) {
		t.Fatalf("families = %v", families)
	}
	own := out.Models[0]
	if len(own.Names) != 1 || own.Names[0].Host != "ollama" || len(own.Objects) != 1 || len(own.Objects[0].Engines) != 1 || own.Objects[0].Engines[0].Host != "ollama" {
		t.Errorf("own family = %+v", own)
	}
	if d := out.Decision; d.Verdict != Unservable || d.Host != "" || d.Model != "" || d.Why != "" || !slices.Equal(d.InstalledOn, []string{"ollama"}) {
		t.Errorf("decision = %+v", d)
	}
	if len(out.Offers) != 1 || !slices.Equal(out.Offers[0].Servers, []string{"ollama"}) || len(out.Offers[0].Unknown) != 0 {
		t.Errorf("offers = %+v", out.Offers)
	}
}

// Every field of the structs a paired caller's answer carries has a place
// in ownComputerOnly's list. A new field fails here until it is placed.
func TestPairedViewFieldsReviewed(t *testing.T) {
	reviewed := map[reflect.Type][]string{
		reflect.TypeFor[Response]():      {"ModalityPage", "Code", "Error", "Caller", "TookMS", "AgeMS", "Models", "Hosts", "Holders", "HoldersWhy", "Doubled", "Asked", "Decision", "Offers", "Cursor", "Observed"},
		reflect.TypeFor[HostState]():     {"Host", "Base", "Up", "Why", "Installed", "Resident", "Servable", "Hosted", "Wire", "Credential", "DeclaredBy", "Profiles", "Domain", "AvailabilityCause", "Engines", "Paired", "ListPending", "Residents"},
		reflect.TypeFor[ResidentModel](): {"Model", "Cards", "Bytes", "LastUsed", "UnloadAt", "LoadedBy", "LoadReason", "Unloadable"},
		reflect.TypeFor[Family]():        {"Family", "Names", "HeldIn", "FamilySource", "Components", "Title", "Objects", "Offered"},
		reflect.TypeFor[Alias]():         {"Host", "Name", "Resident", "Servable", "Hosted", "Profiles", "HeldIn", "ContextLength", "EffectiveContextLength", "Capabilities", "OutputLength"},
		reflect.TypeFor[ModelObject]():   {"Domain", "Store", "Name", "Object", "Digest", "Format", "Architecture", "Role", "Engines", "Cause", "Why"},
		reflect.TypeFor[ModelEngine]():   {"Host", "Model", "Engine", "Profiles", "Source", "Role"},
		reflect.TypeFor[Decision]():      {"Asked", "Family", "Verdict", "Host", "Model", "Endpoint", "InstalledOn", "Authorised", "Withheld", "Loads", "Why"},
		reflect.TypeFor[Offer]():         {"Family", "Names", "Servers", "Context", "ContextSource", "Input", "Unknown", "Title", "Output", "Reasoning"},
	}
	for typ, fields := range reviewed {
		var got []string
		for i := range typ.NumField() {
			got = append(got, typ.Field(i).Name)
		}
		for _, name := range got {
			if !slices.Contains(fields, name) {
				t.Errorf("%s.%s has no place in a paired caller's view (paired_view.go)", typ.Name(), name)
			}
		}
	}
}

// A paired caller's Offer counts this computer's own servers only: names,
// context and output come from them, a hosted request gets no offers, and
// no paired computer is asked on the caller's behalf. A local caller's
// answer still counts every server.
func TestPairedOfferCountsOwnServersOnly(t *testing.T) {
	r, remotes := offerRouter(t, offerCase{
		Servers: []string{"ollama", "cloud", "machine-c"},
		Families: []offerFamily{{Family: "llama-3.1-8b", Names: []offerAlias{
			{Name: "llama-3.1-8b", Host: "ollama", Servable: true, EffectiveContextLength: 8192},
			{Name: "meta-llama/llama-3.1-8b", Host: "cloud", Servable: true, Hosted: true, ContextLength: 131072},
		}}},
		Remotes: map[string]struct {
			Offers        []offerWant `json:"offers"`
			UnknownMethod bool        `json:"unknownMethod"`
		}{"machine-c": {Offers: []offerWant{{Family: "llama-3.1-8b", Names: []string{"llama3.1:8b"}, Servers: []string{"ollama"}, Context: 4096, ContextSource: ContextEffective}}}},
	})
	ctx := r.CommittedReadContext(t.Context())
	for _, placement := range []string{PlacementAny, PlacementLocal} {
		out := r.AnswerRemoteContext(ctx, Request{Op: OpOffer, Placement: placement}, pairedViewCaller(t), "peer")
		if out.Error != "" || len(out.Offers) != 1 {
			t.Fatalf("%s: paired offers = %+v %q", placement, out.Offers, out.Error)
		}
		o := out.Offers[0]
		if !slices.Equal(o.Names, []string{"llama-3.1-8b"}) || !slices.Equal(o.Servers, []string{"ollama"}) || o.Context != 8192 || o.ContextSource != ContextEffective {
			t.Errorf("%s: paired offer = %+v", placement, o)
		}
	}
	if out := r.AnswerRemoteContext(ctx, Request{Op: OpOffer, Placement: PlacementHosted}, pairedViewCaller(t), "peer"); out.Error != "" || len(out.Offers) != 0 {
		t.Errorf("hosted request from a paired caller = %+v %q", out.Offers, out.Error)
	}
	if asked := remotes["machine-c"].asked; len(asked) != 0 {
		t.Fatalf("paired computer asked for a paired caller: %+v", asked)
	}
	local, _, err := r.OfferContext(ctx, Request{Op: OpOffer, Placement: PlacementAny})
	if err != nil || len(local) != 1 || len(local[0].Names) != 3 || len(remotes["machine-c"].asked) != 1 {
		t.Errorf("local caller's offers = %+v %v, paired computer asked %d", local, err, len(remotes["machine-c"].asked))
	}
}

// A decision without a server keeps its verdict for a paired caller and
// carries no reason text, which can name hidden servers or local addresses.
func TestPairedDecisionWithoutServerHasNoWhy(t *testing.T) {
	r := New(&Host{Name: "cloud", Hosted: true}, &Host{Name: "ollama"})
	out := ownComputerOnly(r, Response{Decision: &Decision{Verdict: Unservable, Why: "cloud and http://127.0.0.1:11434 refused"}})
	if out.Decision.Verdict != Unservable || out.Decision.Why != "" {
		t.Errorf("decision = %+v", out.Decision)
	}
}
