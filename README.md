# abstraction-router

*For applications that ask which model server should answer, and operators
who authorise servers. Inference performs the call itself.*

The router picks which model server on this machine or an authorised host
answers a model name. It reports which models this computer can serve, where
they are already loaded, which allowed server best fits one request, and that
choice's cost or loading consequence. The inference service performs the
model call and keeps provider addresses and credentials away from the
application.

**What's new here:** One answer to which server should answer a model name,
read from what the model servers OA knows already have loaded, so a model one
application loaded can serve the next.

## What it answers

    what models exist here, under every name they are known by
    which server currently holds which, and what that costs
    given a request, which server should serve it
    for a profile, which families an application can be offered

Applications resolve `abstraction.router/router@1` through the facade.
`Models`, `Hosts`, `Pick`, `Offer` and `ObserveOffer` return bounded typed results.
[`Offer`](https://openabstractions.github.io/reference.html#concept-router.offer) returns an `outcome`: `offered` carries the model offers; `invalid`,
`unavailable`, `forbidden` and `not_permitted` carry no offers. Check that
outcome before using the inventory (CONTRACT.md ROUTE-E3).
`Offer` lists, for a profile, a placement and the answer reserve the
caller keeps, each [family](https://openabstractions.github.io/reference.html#concept-model.family-identity) it can ask for with one name and the
conservative context window: the smallest bound
across the family's servers, and `unknown` when a server that fixes its
window at load reported none. `ObserveOffer` answers the same offers with a
cursor once they differ from the cursor a caller gives, or after at most 30
seconds, and decides what `Offer` decides; one reading per survey serves every
waiting caller (CONTRACT.md ROUTE-D11). Inventory and
route selection have separate rights: `Models`, `Hosts` and `Offer` decide
`abstraction.router/inventory.read` on resource `abstraction.router/inventory`,
and `Pick` decides `abstraction.router/route` on `abstraction.router/routes`
([CONTRACT.md](CONTRACT.md) ROUTE-A2; its prose-to-wire table names the release
of the final words).
`rights grant --for inference` grants both, alongside the per-server
`complete` rule. A `would_load` outcome names a candidate server; the
router does not load, unload or evict a model.

The installed runtime serves this contract as `router-v1`, the framed
Thrift protocol in the next section, and `facade.ResolveRouter` reaches it
there.

## The router-v1 protocol

The Go and C++ clients expose `Models`, `Hosts`, `Pick`, `Offer` and `ObserveOffer` through
generated [Thrift bindings](router.thrift) and the shared IPC runtime;
this is the protocol the installed runtime serves for
`abstraction.router/router@1`. Conformance is proven
for the Go and JavaScript clients only; the C++, Python and Rust clients
are unproven ([CONTRACT.md](CONTRACT.md) "Not built").

For development against a manually started runtime instead of an
installed one, start the standalone framed host from a locally built
executable:

```sh
openabstractions serve router-v1
```

`ABSTRACTION_ROUTER_ENDPOINT` or `--endpoint` overrides the host's listen
address. This foreground command registers no OS service and stays in the
user's session. The standalone host answers callers under its own account
only and refuses every other caller as `forbidden`; the installed runtime
decides each caller through the rights service.

Applications reach `router-v1` the same way as any other capability,
through the facade:

```go
package main

import (
	"context"
	"fmt"
	"log"
	"time"

	facade "github.com/openabstractions/abstraction-facade/go"
	router "github.com/openabstractions/abstraction-router/go/abstraction/router"
)

func main() {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	route, err := facade.Discover().ResolveRouter(ctx, facade.Requirements{})
	if err != nil {
		log.Fatal(err)
	}
	models, err := route.WithContext(ctx).Models(false)
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(len(models.Models), "families")

	result, err := route.WithContext(ctx).Pick(router.PickRequest{Model: "tiny:0.5b"})
	if err != nil {
		log.Fatal(err)
	}
	fmt.Println(result.Decision.Verdict, result.Decision.Host)
}
```

For C++17, install the development CMake packages and use
`find_package(abstraction_router CONFIG REQUIRED)` with
`abstraction::router_client`. See [the C++ example](cpp/README.md).

An outcome such as `not_allowed` is a routing decision; transport failures
arrive as errors. A decision names the server that serves it and carries no
address of its own: `abstraction-inference` performs the call for every
outcome. The server observes caller attribution through identity; requests
contain no caller claims.

The interface carries model aliases, server residency, failed-server
diagnostics, cache timing and the routing audit. Who holds the machine's
accelerator memory is `abstraction.resource/table@1`, which this router reads
and this interface does not carry.

## Hosted servers

A model server is what agent apps call a provider. A hosted server is a
provider endpoint off this machine, such as OpenRouter or a LiteLLM
instance on the LAN. Its entry names a base URL,
a wire kind (`openai-compatible`, `anthropic-messages`, or
`<owner>/<name>@<n>` from the open `wire_kinds` catalogue) and a
credential name. The service reads its model listing with the credential
applied through `abstraction.credentials/applier@1`, as consumer
`abstraction.router/router@1`, once per listing request.

- `Hosts` reports `hosted: true`, the wire and the credential name. No
  snapshot carries a header value.
- A listing the applier refuses reads `up: false` with
  `why: credential:<outcome>:<name>`, for example
  `credential:unknown:openrouter`.
- `Models` marks hosted aliases `hosted: true`, folded into families
  beside local names.
- `Pick` answers `hosted` after every `resident` and `would_load` server
  on this machine, unless the allowance names only hosted servers. The
  decision names the server, not an address: `abstraction-inference`
  performs the call, and no endpoint or key reaches the caller.

```go
import router "github.com/openabstractions/abstraction-router/go"

var apply router.Applier // the runtime's in-process applier

r := router.New(router.NewHosted("openrouter", "https://openrouter.ai/api/v1", router.WireOpenAICompatible, "openrouter"))
r.UseCredentials(apply) // the runtime's in-process applier
```

A remote runtime is a hosted server whose own `router@1` `Models` and
`Hosts` are read over the mutual-TLS remote transport; its own servers
are listed under `<remote-name>/<server>`, each carrying
`domain: <remote-name>`. Its aliases carry the context lengths its own
`Models` reports, and `Offer` asks the remote's own `Offer` and folds each
answer into the local family by the smaller context; a remote older than
`Offer` is folded from its listed aliases, and a remote whose `Offer` fails
otherwise counts nothing. The remote applies its own credential to the
requests it performs on this runtime's behalf; this router never carries
or applies it.

## Authorising a server

A routing decision may name a server the caller did not expect.
`PickRequest.allowed` is the set the caller will accept.

**The key absent allows every servable server. `servers: []` allows none
and always refuses.** Responses preserve that distinction, and a client must
not fold an empty list into a missing one. A `not_allowed` outcome names no
server; the routing audit carries the refusal beside the decisions that were
served.

Order is the caller's preference and the router keeps it, except that a
server already holding the model beats one that would load it however
the request is ordered. An outcome always names the server it chose, so
a caller served by its second choice can tell.

From `go/`, with `ROUTER_LIVE=1` and `ROUTER_LIVE_MODEL` set to a model one
of your servers holds,

    go test -run TestOneRequestRoutedThroughThreeOutcomes . -v

takes one request through all three: refused, fallback, resident.

## Who may ask

The interface is a named pipe on Windows and an `AF_UNIX` socket
elsewhere, and every caller is bound to a process the kernel vouches for
([`abstraction-identity`](https://github.com/openabstractions/abstraction-identity/blob/main/CONTRACT.md)). A caller that cannot be bound is refused before its frame is parsed.

## Names

Name resolution belongs to [`abstraction-model`](https://github.com/openabstractions/abstraction-model). Servers name one
model in different ways with no overlap — an engine host's `id` and its
`checkpoint`, a file path relative to a models folder, a `name:tag`, a graph
app's bare filenames — and every one of them is reported under the family it
belongs to. A `family` is what two names for the same weights must agree
on before one of them can answer for the other. Two servers serving the
same name are two aliases of that family, one per server, each with its
own residency and context lengths.

The family is the storage inventory's. A store that can name what a file
is publishes an `abstraction.model/descriptor@1` manifest, and the router
reports the `family` that descriptor declares for every server model the
descriptor's store names. `family_source` is then `descriptor`.

A model no descriptor names keeps the server's alias as its family,
parsed by `abstraction-model`'s identity rules, and `family_source` is
`alias`. That is the answer on a machine with no inventory source, for a
hosted server's listing, and for a name two stores describe as two
different models; the router picks no winner for a contested name.

A server model is matched to a descriptor, and to its `held_in` stores,
by one matching function: an adapter that knows its server abbreviates
names completes them to the store's own spelling first (a manifest store:
`library/` prefixed when the alias carries no slash), and the completed
name then matches the store's own name for the content exactly
([CONTRACT.md](CONTRACT.md) ROUTE-N2). A key two differently-named held
objects would both reach names no family and no store.

The ways servers name a model:

| Server naming | Server's alias | Store's own name | Match |
| --- | --- | --- | --- |
| a path under a models folder | `publisher/repo/file.gguf` (`id`) | `publisher/repo/file.gguf` (its tree, path relative to the models folder) | exact, no completion needed |
| a folder and file name | `checkpoints/file.safetensors` | `checkpoints/file.safetensors` (its tree, same relative path) | exact, one folder deep |
| `name:tag`, registry-implicit | `tiny:1b` | `library/tiny:1b` (the manifest path under its registry) | the adapter completes `tiny:1b` to `library/tiny:1b` before matching exactly |
| a Hugging Face checkpoint | `acme/Tiny-7B-GGUF:Tiny-7B-Q4_K_M.gguf` (`checkpoint`) | the same string (Hugging Face's own `owner/repo:file`) | exact, a Hugging Face `owner/repo` name |
| an engine host's own id | `Tiny-7B-GGUF` (`id`) | no store name shares this key | none — `id` carries no path a store spells, and stays an alias of its own |

## Where the weights are

A [`Family`](https://openabstractions.github.io/reference.html#concept-router.family-catalogue) and each of its [`Alias`](https://openabstractions.github.io/reference.html#concept-router.alias) names carry `held_in`: the storage
inventory stores holding an object that name matches, in store order. A
server's model matches a store's object by the one matching function
above, or by the digest a store published for its own unnamed object; no
file is read and nothing is hashed. `held_in` is empty when no store
reports the model, which is the ordinary answer for a hosted server's
listing.

A model a store holds that no server serves is a family of its own with
one alias: `servable` false, `resident` false, `server` empty, and
`held_in` naming its stores. An application reading `Models` therefore
sees every model on this machine, and `Pick` still routes only to
servers, because a name with no server is installed on nothing.

The runtime supplies this through `Router.SetHeld`, from
`abstraction.storage/inventory@1` composed over the accepted inventory
sources. A router told nothing keeps the catalogue its servers alone
produce.

## What may break

- **A graph app is listed and never routed to.** It runs a graph. Asking for one
  of its weights returns `unservable`.
- **A cached answer is milliseconds; a fresh one is not.** `fresh: true`
  reads every server, and a graph app's per-folder enumeration dominates
  it. Every answer carries `cache_age_ms`.
- **The router does not measure the card itself.** It reads who holds
  the machine's accelerator memory from a residency source the runtime
  supplies, and reports why in `ServerState.why` rather than inventing
  an empty card when none is wired ([CONTRACT.md](CONTRACT.md)
  ROUTE-D6).

The full set of promises, including outcomes, family matching and hosted
servers, is in [CONTRACT.md](CONTRACT.md).

## Refusals

Service refusals carry an optional stable `code` beside the diagnostic
`error` text. Either nonempty field means refusal, and an unknown code is a
refusal. Go clients return `*RemoteError`, retaining the code and message;
`Response.Err()` applies the same rule to a decoded reply. The
[code constants](go/errors.go) define the vocabulary; diagnostic wording
carries no API promise.

[Caller](https://openabstractions.github.io/reference.html#concept-router.caller-description) `user_description` and `path_description` contain server-observed
diagnostic text, including proof decorations. They are not stable
principal identifiers, filesystem paths, or authorization evidence. The
audit entries likewise contain diagnostic caller descriptions.

## Status

The runtime's router service and `openabstractions serve router-v1` answer
router requests. The old line protocol (`serve router`, `routerd` and the
`router` command) is removed; [HISTORY.md](HISTORY.md) carries its account.

<!-- BEGIN GENERATED PERMISSION DEFINITIONS -->

## Permission definitions

Generated from the existing compiled catalogue. [RIGHTS.json](RIGHTS.json) contains the complete action/profile records, disclosure, lifecycle, first-use behavior, selector support and finite bundles.

This reference records compiled receiving support; RIGHTS.json names the compilation context. A connected runtime advertises current availability and selector support. These definitions supply no grant.

| Action | Resource profile | Owning operations | First-use targets | Compiled receiver |
|---|---|---|---|---|
| `abstraction.router/inventory.read` | `abstraction.rights/legacy-exact-string@1` | `abstraction.router/router@1#Models`, `abstraction.router/router@1#Hosts`, `abstraction.router/router@1#ObserveHosts`, `abstraction.router/router@1#Offer`, `abstraction.router/router@1#ObserveOffer`, `abstraction.model/catalog@1#Fit`, `abstraction.model/catalog@1#FitRecipes` | Legacy `exact` | served in compiled context |
| `abstraction.router/resident.load` | `abstraction.rights/legacy-exact-string@1` | `abstraction.router/residents@1#Load` | Legacy `exact` | served in compiled context |
| `abstraction.router/resident.unload` | `abstraction.rights/legacy-exact-string@1` | `abstraction.router/residents@1#Unload` | Legacy `exact` | served in compiled context |
| `abstraction.router/route` | `abstraction.rights/legacy-exact-string@1` | `abstraction.router/router@1#Pick` | `none` | served in compiled context |

<!-- END GENERATED PERMISSION DEFINITIONS -->
