package router

import (
	"context"
	"errors"
	"fmt"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	"github.com/openabstractions/abstraction-identity/listen"
	"github.com/openabstractions/abstraction-identity/remote"
)

// Unidentified is the attribution of a caller no binding names.
var Unidentified = listen.Seen{Why: "a caller no binding names"}

// Answer is the context-free post-admission seam. Transport entry points must
// bind their caller and obtain their receiving policy decision before calling.
func (r *Router) Answer(req Request, caller listen.Seen) Response {
	return r.AnswerContext(context.Background(), req, caller)
}

// AnswerContext is the post-admission seam within ctx: a fresh request whose survey outlasts ctx
// is refused as unavailable, and the snapshot it would have replaced stays
// readable (router P0-3).
func (r *Router) AnswerContext(ctx context.Context, req Request, caller listen.Seen) Response {
	return r.answerContext(ctx, req, caller, caller.Bound, caller.Path, caller.User)
}

// AnswerPeerContext is AnswerContext for a transport that holds its caller's
// peer. A process inside an OA box is scoped and attributed as its box
// (identity ID-O1), whatever its image; every other caller as its Seen path.
func (r *Router) AnswerPeerContext(ctx context.Context, req Request, caller listen.Seen, peer *identity.Peer) Response {
	return r.answerContext(ctx, req, caller, caller.Bound, callerProgram(caller, peer), caller.User)
}

// callerProgram is the box subject of a boxed peer and caller.Path otherwise.
func callerProgram(caller listen.Seen, peer *identity.Peer) string {
	if subject, ok := identity.BoxSubjectOf(peer); ok {
		return subject
	}
	return caller.Path
}

// AnswerRemoteContext attributes a receiving-policy-authorized request to its
// canonical remote subject. It carries no native caller proof. Offer and
// ObserveOffer count this computer's own servers only, the servers
// PlacementLocal admits: a hosted request gets no offers, and no paired
// computer is asked on the caller's behalf.
func (r *Router) AnswerRemoteContext(ctx context.Context, req Request, peer remote.RemotePeer, domain string) Response {
	ctx = context.WithValue(ctx, remoteSurveyKey{}, r)
	ctx = context.WithValue(ctx, r, &surveyLifetime{Context: ctx})
	if req.Op == OpOffer || req.Op == OpObserveOffer {
		switch req.Placement {
		case PlacementHosted:
			return Response{Offers: []Offer{}}
		case PlacementAny:
			req.Placement = PlacementLocal
		}
	}
	return ownComputerOnly(r, r.answerContext(ctx, req, listen.Seen{}, peer.Program() != "", peer.Program(), domain))
}

type committedReadKey struct{}

// CommittedReadContext marks a previously admitted read of committed state.
// The admission owner still applies its own authority and projection checks.
func (r *Router) CommittedReadContext(ctx context.Context) context.Context {
	return context.WithValue(ctx, committedReadKey{}, r)
}

func (r *Router) answerContext(ctx context.Context, req Request, caller listen.Seen, attributable bool, program, domain string) Response {
	start := time.Now()
	out := Response{Caller: caller}
	took := func(at time.Time) Response {
		out.TookMS = time.Since(start).Milliseconds()
		if !at.IsZero() {
			out.AgeMS = max(time.Since(at).Milliseconds(), 0)
		}
		return out
	}
	fail := func(err error) Response {
		out.Code = CodeUnavailable
		out.Error = "router: reading did not finish within the call: " + err.Error()
		return took(time.Time{})
	}
	switch req.Op {
	case OpModalities:
		page := r.Modalities(req.Cursor, req.Limit, domain+"\x00"+program)
		out.ModalityPage = &page
		return out
	case OpModels:
		fams, at, err := r.ModelsContext(ctx, req.Fresh)
		if err != nil {
			return fail(err)
		}
		out.Models = fams
		return took(at)
	case OpResidency:
		var at time.Time
		if ctx.Value(committedReadKey{}) == r {
			out.Hosts, out.Holders, out.HoldersWhy, out.Doubled, at = r.CommittedResidency()
		} else {
			var err error
			out.Hosts, out.Holders, out.HoldersWhy, out.Doubled, at, err = r.ResidencyContext(ctx, req.Fresh)
			if err != nil {
				return fail(err)
			}
		}
		out.Asked = askedBy(r.Asked(), program)
		return took(at)
	case OpRoute:
		if !attributable {
			out.Code = CodeCallerRefused
			out.Error = "refused: a routing decision is attributed to the program that asked for it, and " + caller.Why
			return took(time.Now())
		}
		d, at, err := r.RouteContext(ctx, req)
		if err != nil {
			return fail(err)
		}
		out.Decision = d
		r.record(Ask{At: time.Now(), Caller: program, User: domain,
			Model: req.Model, Family: d.Family, Verdict: d.Verdict, Host: d.Host})
		return took(at)
	case OpOffer:
		if !validPlacement(req.Placement) {
			out.Code = CodeInvalidRequest
			out.Error = fmt.Sprintf("placement %q is none of %q, %q and %q", req.Placement, PlacementLocal, PlacementHosted, PlacementAny)
			return took(time.Now())
		}
		if req.Reserve < 0 {
			out.Code = CodeInvalidRequest
			out.Error = fmt.Sprintf("reserve %d is negative", req.Reserve)
			return took(time.Now())
		}
		offers, at, err := r.OfferContext(ctx, req)
		if err != nil {
			return fail(err)
		}
		out.Offers = offers
		return took(at)
	case OpObserveOffer:
		reading, err := r.ObserveOffer(ctx, req, req.Cursor, req.Wait)
		if err != nil {
			out.Code = CodeUnavailable
			if errors.Is(err, ErrInvalidOffer) {
				out.Code = CodeInvalidRequest
			}
			out.Error = err.Error()
			return took(time.Now())
		}
		out.Offers, out.Cursor = reading.Offers, reading.Cursor
		return took(reading.At)
	}
	out.Code = CodeUnknownOperation
	out.Error = unknownOperation(req.Op)
	return took(time.Now())
}

func unknownOperation(op string) string {
	return fmt.Sprintf("unknown op %q; this service answers %q, %q, %q and %q and nothing else", op, OpModels, OpResidency, OpRoute, OpOffer)
}

// askedBy is the routing decisions a caller may read: every one for a caller
// outside a box, and only its own for a process inside an OA box, which
// learns nothing of other boxes or other programs (identity ID-O1).
func askedBy(asked []Ask, program string) []Ask {
	if !identity.ValidOneBoxSubject(program) {
		return asked
	}
	var own []Ask
	for _, a := range asked {
		if a.Caller == program {
			own = append(own, a)
		}
	}
	return own
}
