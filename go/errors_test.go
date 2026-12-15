package router

import (

	"encoding/json"
	"github.com/openabstractions/abstraction-identity/listen"
	"testing"
)

func TestRefusalWireCompatibility(t *testing.T) {
	raw, err := json.Marshal(Response{Code: CodeUnknownOperation, Error: "unchanged"})
	if err != nil {
		t.Fatal(err)
	}
	var old struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.Error != "unchanged" {
		t.Fatal("old client lost error")
	}
	if (Response{}).Err() != nil {
		t.Fatal("success became refusal")
	}
}

func TestServiceRefusalHasCode(t *testing.T) {
	r := &Router{}
	out := r.Answer(Request{Op: "unknown"}, listen.Seen{})
	if out.Code != CodeUnknownOperation || out.Error == "" {
		t.Fatalf("unknown op: %+v", out)
	}
	out = r.Answer(Request{Op: OpRoute}, listen.Seen{})
	if out.Code != CodeCallerRefused || out.Error == "" {
		t.Fatalf("unbound caller: %+v", out)
	}
}
