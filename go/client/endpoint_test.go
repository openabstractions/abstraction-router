package client

import (
	"context"
	"errors"
	"net"
	"testing"

	"github.com/openabstractions/abstraction-identity/listen"
)

// A client bound to no endpoint refuses every call before any I/O.
func TestEmptyEndpointRefusesBeforeIO(t *testing.T) {
	c := NewWithTransport(listen.FrameClient{})
	called := false
	c.transport.Dialer = func(context.Context, string) (net.Conn, error) {
		called = true
		return nil, errors.New("unexpected dial")
	}
	if _, err := c.Models(false); err == nil || called {
		t.Fatalf("lost the empty endpoint refusal or dialed: %v %v", err, called)
	}
}
