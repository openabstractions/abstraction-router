package service

import (
	"errors"
	"log/slog"
	"slices"

	identityapi "github.com/openabstractions/abstraction-identity/go/abstraction/identity/api"
	"github.com/openabstractions/abstraction-identity/go/replyfit"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

const maxReplyBytes = int(identityapi.IPCDefaultMaxFrame)

// errReplyBytes is the probe's refusal of a complete reply over the frame
// bound; replyfit reports it as the why "reply_bytes".
var errReplyBytes = errors.New("reply_bytes")

// fitReply returns a read reply the generated reader accepts. A list entry
// the reader refuses is dropped and a list that overflows the frame is cut,
// each with one log line naming the field path (replyfit). A fault outside
// every list is unavailable with reason field:<path>:<why>.
func fitReply[T any](method string, value T) (T, error) {
	fitted, err := replyfit.Fit(value, func(v T) error { return checkReply(v) }, func(line string) {
		slog.Warn("router reply fitted", "method", method, "field", line)
	})
	if err != nil {
		slog.Warn("router reply unavailable", "method", method, "error", err.Error())
		return fitted, &wire.ServiceError{Code: CodeUnavailable, Message: err.Error()}
	}
	return fitted, nil
}

// fitModelsReply lets offers supplement an ordinary Models reply only if its
// complete wire value fits. Removing an overlay retains the ordinary order.
func fitModelsReply(value wire.ModelsSnapshot) (wire.ModelsSnapshot, error) {
	if !slices.ContainsFunc(value.Models, func(f wire.Family) bool { return len(f.Offered) != 0 }) {
		return fitReply("Models", value)
	}
	if checkReply(value) == nil {
		return value, nil
	}
	base := make([]wire.Family, 0, len(value.Models))
	for _, family := range value.Models {
		// Survey's ordinary families carry at least one alias, and may also
		// carry provenance. composeOfferedFamilies adds no inventory facts.
		if len(family.Offered) != 0 && len(family.Names) == 0 && len(family.HeldIn) == 0 &&
			len(family.Objects) == 0 && len(family.Components) == 0 && family.FamilySource == "" {
			continue
		}
		family.Offered = nil
		base = append(base, family)
	}
	value.Models = base
	fitted, err := fitReply("Models", value)
	if err == nil {
		slog.Warn("router offers omitted from Models reply", "reason", "optional_reply_unavailable")
	}
	return fitted, err
}

// checkReply uses the generated writer, result validation and complete reply
// envelope. The probe returns only the already computed value: it performs no
// second provider call or policy decision. Native and paired views share it.
func checkReply(value any) error {
	probe := replyProbe{value: value}
	dispatcher := wire.RouterDispatcher{Handler: probe}
	client := wire.NewRouterClient(replyProbeTransport{dispatcher: &dispatcher})
	var err error
	switch value.(type) {
	case wire.ModelsSnapshot:
		_, err = client.Models(false)
	case wire.HostsSnapshot:
		_, err = client.Hosts(false)
	case wire.OfferSnapshot:
		_, err = client.Offer(wire.OfferRequest{Placement: wire.PlacementAny})
	case wire.OfferObservation:
		_, err = client.ObserveOffer(wire.OfferRequest{Placement: wire.PlacementAny}, "", 0)
	}
	return err
}

type replyProbeTransport struct{ dispatcher *wire.RouterDispatcher }

func (t replyProbeTransport) ExchangeFrame(frame []byte) ([]byte, error) {
	reply, err := t.dispatcher.ExchangeFrame(frame)
	if err != nil {
		return nil, err
	}
	if len(reply) > maxReplyBytes {
		return nil, errReplyBytes
	}
	return reply, nil
}

type replyProbe struct {
	wire.Router
	value any
}

func (p replyProbe) Models(bool) (wire.ModelsSnapshot, error) {
	return p.value.(wire.ModelsSnapshot), nil
}
func (p replyProbe) Hosts(bool) (wire.HostsSnapshot, error) {
	return p.value.(wire.HostsSnapshot), nil
}
func (p replyProbe) Offer(wire.OfferRequest) (wire.OfferSnapshot, error) {
	return p.value.(wire.OfferSnapshot), nil
}
func (p replyProbe) ObserveOffer(wire.OfferRequest, string, int64) (wire.OfferObservation, error) {
	return p.value.(wire.OfferObservation), nil
}
