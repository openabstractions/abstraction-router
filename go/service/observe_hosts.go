package service

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	identity "github.com/openabstractions/abstraction-identity"
	router "github.com/openabstractions/abstraction-router/go"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

// ObserveHosts answers router@1 ObserveHosts (ROUTE-D17) through the same
// answer and gate as Hosts. Forbidden, unavailable and invalid carry an empty
// next; gap carries the supplied after.
func (answer answerFunc) ObserveHosts(after string, waitMs int64) (wire.HostsObservation, error) {
	out, err := answer(router.Request{Op: router.OpObserveHosts, Cursor: after, Wait: time.Duration(waitMs) * time.Millisecond})
	if err != nil {
		var refusal *hostsRefusal
		if errors.As(err, &refusal) {
			return wire.HostsObservation{Outcome: refusal.outcome}, nil
		}
		return wire.HostsObservation{}, err
	}
	outcome, ok := wire.ParseHostsObservationOutcome(out.Observed)
	if !ok {
		return wire.HostsObservation{Outcome: wire.HostsObservationOutcomeUnavailable}, nil
	}
	switch outcome {
	case wire.HostsObservationOutcomeChanged, wire.HostsObservationOutcomeUnchanged, wire.HostsObservationOutcomeGap:
		return wire.HostsObservation{Outcome: outcome, Next: out.Cursor}, nil
	}
	return wire.HostsObservation{Outcome: outcome}, nil
}

// hostsRefusal is an ObserveHosts decision made after caller binding.
type hostsRefusal struct{ outcome wire.HostsObservationOutcome }

func (e *hostsRefusal) Error() string { return "router hosts observation: " + e.outcome.String() }

// hostsDecisionError maps a refused or undecided Hosts right onto the
// observation's outcome; any other error, such as a caller whose binding no
// longer holds, stays the call's error.
func hostsDecisionError(err error) error {
	var refusal *wire.ServiceError
	if errors.As(err, &refusal) {
		switch refusal.Code {
		case CodeForbidden:
			return &hostsRefusal{wire.HostsObservationOutcomeForbidden}
		case CodeUnavailable:
			return &hostsRefusal{wire.HostsObservationOutcomeUnavailable}
		}
	}
	return err
}

// hostsStamp digests a Hosts answer without its observation, whose caller,
// time taken and age change with every read.
func hostsStamp(value wire.HostsSnapshot) (string, error) {
	value.Observation = wire.Observation{}
	return router.HostsStamp(value)
}

// observed carries one ObserveHosts answer, or its refusal, back through the
// answer function.
func observed(ctx context.Context, outcome, next string, err error) (router.Response, error) {
	if err != nil {
		if ctx.Err() != nil {
			return router.Response{}, &hostsRefusal{wire.HostsObservationOutcomeUnavailable}
		}
		return router.Response{}, hostsDecisionError(err)
	}
	return router.Response{Observed: outcome, Cursor: next}, nil
}

// observeHosts waits for what this native caller's Hosts would answer to
// change. Each pass reads the snapshot as Hosts does, narrowed by the host
// listing, and rechecks the caller's binding and inventory.read; the wait
// runs on the serve context, beyond the ordinary call.
func (r *receiver) observeHosts(request router.Request) (router.Response, error) {
	parent := r.serve
	if parent == nil {
		parent = r.ctx
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithTimeout(parent, max(request.Wait, 0)+observeCallBudget)
	defer cancel()
	// A caller that hangs up ends its wait and frees its slot.
	defer context.AfterFunc(r.call.WaitContext(), cancel)()
	peer, err := r.call.Peer()
	if err != nil {
		return router.Response{}, &wire.ServiceError{Code: router.CodeCallerRefused, Message: "caller identity could not be rechecked"}
	}
	program := r.call.Caller.Path
	if subject, ok := identity.BoxSubjectOf(peer); ok {
		program = subject
	}
	scope, _ := json.Marshal([]string{"native", r.call.Caller.User, program})
	// Every recheck decides within the wait's own budget.
	within := *r
	within.ctx = ctx
	caller := router.HostsCaller{
		Scope: string(scope),
		Stamp: func() (string, error) {
			out := r.provider.AnswerPeerContext(r.provider.CommittedReadContext(ctx), router.Request{Op: router.OpResidency}, r.call.Caller, peer)
			if err := providerResponseError(out); err != nil {
				return "", err
			}
			out, err := within.listHosts(ctx, out)
			if err != nil {
				return "", err
			}
			return hostsStamp(hostsSnapshot(out))
		},
		Recheck: func() error {
			if err := r.call.Recheck(); err != nil {
				return &wire.ServiceError{Code: router.CodeCallerRefused, Message: "caller binding no longer valid"}
			}
			return within.authorize(ActionInventory, ResourceInventory)
		},
	}
	outcome, next, err := r.provider.ObserveHosts(ctx, caller, request.Cursor, request.Wait)
	return observed(ctx, outcome, next, err)
}

// observeRemoteHosts is observeHosts for a paired runtime's caller: each pass
// reads Hosts as that caller and decides its right again.
func observeRemoteHosts(ctx context.Context, r *router.Router, caller RemoteCaller, policy RemotePolicy, read func() router.Response, request router.Request) (router.Response, error) {
	scope, _ := json.Marshal([]string{"remote", caller.Peer.Program(), caller.Domain})
	observer := router.HostsCaller{
		Scope: string(scope),
		Stamp: func() (string, error) {
			out := read()
			if err := providerResponseError(out); err != nil {
				return "", err
			}
			return hostsStamp(hostsSnapshot(out))
		},
		Recheck: func() error {
			err := error(ErrPolicyUnavailable)
			if policy != nil && ctx.Err() == nil {
				err = policy(ctx, caller, ActionInventory, ResourceInventory)
			}
			if err == nil {
				return nil
			}
			if errors.Is(err, ErrPolicyUnavailable) {
				return &wire.ServiceError{Code: CodeUnavailable, Message: "rights:unavailable"}
			}
			return &wire.ServiceError{Code: CodeForbidden, Message: "remote router decision: " + err.Error()}
		},
	}
	outcome, next, err := r.ObserveHosts(ctx, observer, request.Cursor, request.Wait)
	return observed(ctx, outcome, next, err)
}
