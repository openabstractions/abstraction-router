// Package admission holds the router's shared action/resource labels.
package admission

const (
	Namespace         = "abstraction.router"
	ActionInventory   = "abstraction.router/inventory.read"
	ResourceInventory = "abstraction.router/inventory"
	ActionRoute       = "abstraction.router/route"
	ResourceRoutes    = "abstraction.router/routes"
	// ActionResidentLoad and ActionResidentUnload decide residents@1 Load
	// and Unload on ResourceResidents, the service itself.
	ActionResidentLoad   = "abstraction.router/resident.load"
	ActionResidentUnload = "abstraction.router/resident.unload"
	ResourceResidents    = "abstraction.router/residents@1"
	CodeForbidden        = "forbidden"
)
