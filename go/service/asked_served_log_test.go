package service

import (
	"bytes"
	"log/slog"
	"strings"
	"testing"

	router "github.com/openabstractions/abstraction-router/go"
	client "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// A family request served by a sibling file returns both names in the
// decision and writes both to the router's log.
func TestFamilyRequestServedBySiblingRecordsAskedAndServed(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	r := router.New(ollamaFixture(t, "ollama", []string{"qwen3:8b-q8_0", "qwen3:8b-q2_K"}, []string{"qwen3:8b-q2_K"}))
	pick, err := pickOverIPC(t, r).Pick(client.PickRequest{Model: "qwen3:8b", Fresh: true})
	if err != nil {
		t.Fatal(err)
	}
	if d := pick.Decision; d.Asked != "qwen3:8b" || d.Model != "qwen3:8b-q2_K" {
		t.Fatalf("decision does not carry asked and served: %+v", d)
	}
	line := buf.String()
	if !strings.Contains(line, "asked=qwen3:8b") || !strings.Contains(line, "served=qwen3:8b-q2_K") {
		t.Fatalf("router log does not record asked and served: %q", line)
	}
}
