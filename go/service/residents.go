package service

import (
	"context"
	"errors"
	"slices"

	identity "github.com/openabstractions/abstraction-identity"
	router "github.com/openabstractions/abstraction-router/go"
	wire "github.com/openabstractions/abstraction-router/go/abstraction/router"
	"github.com/openabstractions/abstraction-router/go/internal/admission"
)

// Actions residents@1 decides, both on ResourceResidents, the service
// itself.
const (
	ActionResidentLoad   = admission.ActionResidentLoad
	ActionResidentUnload = admission.ActionResidentUnload
	ResourceResidents    = admission.ResourceResidents
)

// Residents loads and frees the models hosts hold for residents@1, after
// the call's rights decision. ctx is the caller's: past it the change goes
// on and the answer is loading or unloading. caller is
// the bound peer the change is asked for.
type Residents interface {
	Load(ctx context.Context, caller *identity.Peer, host, model string) wire.ResidentChange
	Unload(ctx context.Context, caller *identity.Peer, host, model string) wire.ResidentChange
	// Loadable and Unloadable report whether Load and Unload can change
	// the models host holds. A host they cannot change answers
	// unsupported before any rights decision.
	Loadable(host string) bool
	Unloadable(host string) bool
}

// EnableResidents serves residents@1 beside router@1 through residents.
// Configure it before Serve. Without it every residents@1 call answers
// unsupported.
func (h *Host) EnableResidents(residents Residents) error {
	h.lifecycle.Lock()
	defer h.lifecycle.Unlock()
	if h.serving || h.ctx.Err() != nil || residents == nil {
		return errors.New("router service: configure residents before Serve")
	}
	h.residents = residents
	return nil
}

// markUnloadable sets unloadable on each resident of a host Unload can
// free.
func (r *receiver) markUnloadable(hosts []router.HostState) {
	if r.residents == nil {
		return
	}
	for i := range hosts {
		if !r.residents.Unloadable(hosts[i].Host) {
			continue
		}
		// The router's own reading stays as it is.
		hosts[i].Residents = slices.Clone(hosts[i].Residents)
		for j := range hosts[i].Residents {
			hosts[i].Residents[j].Unloadable = true
		}
	}
}

// residentsReceiver answers one residents@1 call of a bound caller.
type residentsReceiver struct {
	*receiver
	residents Residents
	ctx       context.Context
}

func (r residentsReceiver) Load(host, model string) (wire.ResidentChange, error) {
	return r.change(ActionResidentLoad, host, model)
}

func (r residentsReceiver) Unload(host, model string) (wire.ResidentChange, error) {
	return r.change(ActionResidentUnload, host, model)
}

// change answers unsupported for a host residents cannot change, then
// decides action for the rechecked caller before residents is asked. A
// refusal is an outcome, never a partial change.
func (r residentsReceiver) change(action, host, model string) (wire.ResidentChange, error) {
	answer := func(outcome wire.ResidentOutcome) (wire.ResidentChange, error) {
		return wire.ResidentChange{Outcome: outcome, Host: host, Model: model}, nil
	}
	load := action == ActionResidentLoad
	if r.residents == nil || load && !r.residents.Loadable(host) || !load && !r.residents.Unloadable(host) {
		return answer(wire.ResidentOutcomeUnsupported)
	}
	if r.call == nil || r.call.Recheck() != nil {
		return answer(wire.ResidentOutcomeForbidden)
	}
	caller, err := r.call.Peer()
	if err != nil {
		return answer(wire.ResidentOutcomeForbidden)
	}
	if err := r.authorize(action, ResourceResidents); err != nil {
		var refusal *wire.ServiceError
		if errors.As(err, &refusal) && refusal.Code == CodeUnavailable {
			return answer(wire.ResidentOutcomeUnavailable)
		}
		return answer(wire.ResidentOutcomeForbidden)
	}
	var out wire.ResidentChange
	if load {
		out = r.residents.Load(r.ctx, caller, host, model)
	} else {
		out = r.residents.Unload(r.ctx, caller, host, model)
	}
	out.Host, out.Model = host, model
	return out, nil
}
