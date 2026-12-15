package router

import (
	"slices"
	"strings"
)

// ownComputerOnly is a paired caller's view of this computer: its own model
// servers and the models they serve. A request from a paired runtime runs
// only on them. Hosted servers and this runtime's own paired runtimes are
// hidden, together with every row, name, object and engine on one of them.
//
// The answer is built from the parts listed here. A field added to Response,
// HostState or ResidentModel stays empty for a paired caller until it is
// added below. TestPairedViewFieldsReviewed lists every field of these
// structs and of Family, Alias, ModelObject, ModelEngine, Decision and
// Offer, and fails for a field nobody placed in that list.
//
// Response:
//   - Code, Error, ModalityPage, TookMS, AgeMS, Cursor, Observed: sent as
//     answered. Error is the router's own refusal text for the call.
//   - Caller: empty. A paired caller has no native caller record here.
//   - Models: each family with its hidden names, objects and offered engines
//     removed. A family that had any and has none left is dropped.
//   - Hosts: own server rows only, built by ownHostRow. Paired and
//     ListPending are this runtime's own readings and stay empty.
//   - Holders, HoldersWhy: empty. They name this computer's programs and
//     accounts.
//   - Asked, Doubled: empty. They are this computer's routing history and
//     name hosted servers and paired runtimes.
//   - Decision: kept when it names an own server or none. A decision for a
//     hidden server reads Unservable with no server, model or reason. Its
//     InstalledOn, Authorised and Withheld lists keep own servers only. A
//     decision without a server keeps its verdict and has an empty Why.
//   - Offers: counted from own servers by AnswerRemoteContext; each offer
//     with its hidden servers and unknown entries removed. An offer with no own server left is dropped.
//     Reasoning is counted from the own servers with the rest of the offer.
func ownComputerOnly(r *Router, out Response) Response {
	hidden := map[string]bool{}
	for _, h := range r.Hosts() {
		if h.Hosted || h.IsPaired() {
			hidden[h.Name] = true
		}
	}
	elsewhere := func(name string) bool {
		computer, _, _ := strings.Cut(name, "/")
		return hidden[name] || hidden[computer]
	}
	view := Response{
		ModalityPage: out.ModalityPage,
		Code:         out.Code,
		Error:        out.Error,
		TookMS:       out.TookMS,
		AgeMS:        out.AgeMS,
		Cursor:       out.Cursor,
		Observed:     out.Observed,
	}
	if out.Hosts != nil {
		view.Hosts = make([]HostState, 0, len(out.Hosts))
		for _, h := range out.Hosts {
			if !h.Hosted && !elsewhere(h.Host) && !elsewhere(h.Domain) {
				view.Hosts = append(view.Hosts, ownHostRow(h))
			}
		}
	}
	if out.Models != nil {
		view.Models = make([]Family, 0, len(out.Models))
		for _, f := range out.Models {
			if kept, ok := ownFamily(f, elsewhere); ok {
				view.Models = append(view.Models, kept)
			}
		}
	}
	if out.Decision != nil {
		d := ownDecision(*out.Decision, elsewhere)
		view.Decision = &d
	}
	if out.Offers != nil {
		view.Offers = make([]Offer, 0, len(out.Offers))
		for _, o := range out.Offers {
			o.Servers = slices.DeleteFunc(slices.Clone(o.Servers), elsewhere)
			if len(o.Servers) == 0 {
				continue
			}
			o.Unknown = slices.DeleteFunc(slices.Clone(o.Unknown), elsewhere)
			view.Offers = append(view.Offers, o)
		}
	}
	return view
}

// ownHostRow is the part of an own server row a paired caller gets. Base,
// DeclaredBy, Credential and Why are left out: Base is this computer's
// server address, DeclaredBy a local program path, Credential a hosted
// credential name and Why diagnostic text that may carry either. The
// caller reaches the server through this runtime under the row's name, and
// AvailabilityCause tells it why the server is down.
func ownHostRow(h HostState) HostState {
	row := HostState{
		Host:              h.Host,
		Up:                h.Up,
		Installed:         h.Installed,
		Resident:          h.Resident,
		Servable:          h.Servable,
		Wire:              h.Wire,
		Profiles:          h.Profiles,
		Domain:            h.Domain,
		AvailabilityCause: h.AvailabilityCause,
		Engines:           h.Engines,
	}
	for _, m := range h.Residents {
		// LoadedBy, LoadReason and Unloadable describe how this computer
		// loaded the model and what it may free; the caller frees nothing here.
		row.Residents = append(row.Residents, ResidentModel{Model: m.Model, Cards: m.Cards, Bytes: m.Bytes, LastUsed: m.LastUsed, UnloadAt: m.UnloadAt})
	}
	return row
}

// ownFamily removes a family's names, objects and offered engines that are
// on a hidden computer. It reports false for a family that had any of them
// and has none left.
func ownFamily(f Family, elsewhere func(string) bool) (Family, bool) {
	had := len(f.Names) + len(f.Objects) + len(f.Offered)
	kept := Family{Family: f.Family, HeldIn: f.HeldIn, FamilySource: f.FamilySource, Components: f.Components, Title: f.Title}
	for _, a := range f.Names {
		if !a.Hosted && !elsewhere(a.Host) {
			kept.Names = append(kept.Names, a)
		}
	}
	for _, o := range f.Objects {
		if o.Domain != "" && elsewhere(o.Domain) {
			continue
		}
		o.Engines = slices.DeleteFunc(slices.Clone(o.Engines), func(e ModelEngine) bool { return elsewhere(e.Host) })
		kept.Objects = append(kept.Objects, o)
	}
	for _, e := range f.Offered {
		if !elsewhere(e.Host) {
			kept.Offered = append(kept.Offered, e)
		}
	}
	if kept.Names == nil && f.Names != nil {
		kept.Names = []Alias{}
	}
	return kept, had == 0 || len(kept.Names)+len(kept.Objects)+len(kept.Offered) > 0
}

// ownDecision keeps a decision on an own server; one on a hidden server
// reads Unservable and names nothing.
func ownDecision(d Decision, elsewhere func(string) bool) Decision {
	if d.Host != "" && elsewhere(d.Host) {
		d.Verdict, d.Host, d.Model, d.Why, d.Loads = Unservable, "", "", "", 0
	}
	if d.Host == "" {
		d.Why = ""
	}
	d.InstalledOn = slices.DeleteFunc(slices.Clone(d.InstalledOn), elsewhere)
	d.Withheld = slices.DeleteFunc(slices.Clone(d.Withheld), elsewhere)
	if d.Authorised != nil {
		own := slices.DeleteFunc(slices.Clone(*d.Authorised), elsewhere)
		d.Authorised = &own
	}
	return d
}
