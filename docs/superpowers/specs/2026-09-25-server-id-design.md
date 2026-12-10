# Server identity

Design spec, 2026-09-25. Deliberately uncommitted — a working document, not
part of the repository.

## What this is for

Every server may name itself. A client can see the name of the server it
reached, log it, and tell whether it reached the one it meant to. When a push
is forwarded from elsewhere, the client sees both names: the server it is
connected to, and the server the objects actually came from.

## What it is not

- **Not enforcement.** treevial never refuses a connection, a registration or a
  push because of an ID. It reports; the application decides. There is no
  expected-ID option and no new error code.
- **Not authentication.** A server can claim any name, exactly as a client can
  today. Both directions of this protocol take the other's name verbatim.
- **Not derived.** The application sets the ID. treevial attaches no meaning to
  its shape, the same way it attaches none to a ref or a client ID.
- **Not required.** A server without an ID behaves exactly as it does today,
  byte for byte.

## Two identities, two lifetimes

The design turns on these being different things:

| | lifetime | source |
|---|---|---|
| the server the client is connected to | fixed for the connection | that server's own configuration |
| the origin of a push's objects | decided per push | the application's `Forwarder` |

The origin is per push because `Forward` is consulted on every push — that is
what lets a cluster re-elect between two pushes and have the next one follow
the new arrangement on a connection that never moves. So the origin can
legitimately change from push to push, and the protocol has to allow that.

## Wire protocol

### New: `server <id>`

Server to client, sent once per connection, and only when the server has an ID
configured.

Sent **immediately after the registration is accepted** — after `ref` and
`client-id` validate, but before the provider is asked to prepare anything, so
a refusal may still follow the name.

That ordering is a property of the protocol rather than of the Go client: with
the names carried only on `Update`, a refused subscription yields no `Update`
and this client surfaces nothing. It is still the right order — it costs
nothing, and another implementation, or a later accessor here, can log which
server turned it away. The e2e test for it therefore reads the wire directly
rather than going through `client`.

`<id>` is a single field and inherits the client ID's constraints exactly: no
spaces, no control characters, at most `MaxServerIDLength` bytes.

### Changed: `update <hash> <object-count> [<origin-id>]`

`<origin-id>` is optional and last, the same shape and convention as
`register`'s optional client ID.

- **present** — these objects were fetched from another server, and that is its
  name.
- **absent** — the connected server did not name an origin. This deliberately
  covers both "served from its own store" and "forwarded, but the forwarder did
  not say where from". The application controls both sides of that distinction,
  so treevial does not manufacture one.

### What counts as malformed

Advisory means treevial never refuses over the *content* of an ID. It still
refuses a malformed *line*, the same way it does for every other message:

- a `server` line with no ID, an empty ID, or more than one field is a protocol
  error
- an `update` line with anything other than three or four fields is a protocol
  error, as it is today, and one whose trailing field is explicitly empty is
  refused rather than read as an origin of `""`

All of that lives in `internal/wire`, which parses. The client above it does
not add checks of its own — see the deferral note under **client**.

The distinction: a server the client did not expect is reported and tolerated,
because that is the feature. A line that cannot be parsed is not.

### Exchange

```
client → register refs/heads/printer-7/config 0000…0000
server → server node-3
server → update 35ae729e… 17
server → <pack>
server → 0000
client → ack 35ae729e…

         … the ref moves, and node-3 no longer owns it …

server → update 30e5ce80… 4 node-5
server → <pack>
server → 0000
client → ack 30e5ce80…
```

### Compatibility

The change is additive, but a client that predates it rejects an unknown line
rather than skipping it, and PROTOCOL.md specifies that behaviour.

Because the `server` line is sent only when an ID is configured, the breakage
is opt-in: a server with no ID is unchanged on the wire, and configuring one is
also choosing to require clients that understand it. PROTOCOL.md must say so.

Making the protocol skip unknown message types was considered and rejected — it
is a far larger change to a document that currently treats them as errors, for
no benefit here.

## Go API

### `server`

```go
type Option func(*Server) error

func New(provider Provider, opts ...Option) (*Server, error)
func WithID(id string) Option
func (s *Server) ID() string
```

`New` gains an error return. Each option validates itself and `New` returns the
first failure, so an invalid ID is refused at construction rather than
surfacing later. This is a breaking change to a published signature; the
callers are the demo server, the e2e harness, `forward_test`'s `serving`, the
consumer fence, and the README snippet.

`Watch` and `Forward` stay as setters. Converting them to options would break
more surface for no behavioural gain; it can happen later if the pattern earns
its keep.

The server ID is deliberately **not** added to `Subscription`. It is a property
of the server, and a caller of `Subscribers` already holds the server.

### `server.Pack`

```go
type Pack struct {
	Objects  int
	Body     io.Reader
	OriginID string   // new
}
```

The forwarder is the only thing that knows where it fetched from — treevial
knows nothing about how an application's nodes talk to each other — so this is
where the origin enters the system.

`Push` gains nothing: a forwarder is application code that already knows its
own server's ID.

Named `OriginID` rather than `OwnerID` because it describes where the bytes
came from rather than who owns the ref, and those can differ.

### `client`

```go
type Update struct {
	// …existing fields…
	ServerID string
	OriginID string
}
```

The client does not interpret either name. It records whatever `server` line
arrives and stamps it onto every `Update`, alongside the origin that update's
own line carried. That is the whole of the client's involvement.

There is deliberately **no `Client.ServerID()` accessor**. Putting the names on
`Update` and nothing else means no state shared between the consume goroutine
and the caller, so no mutex and no question about when the value becomes known.

`Update.ServerID` is empty when the server did not name itself.
`Update.OriginID` is empty when that update carried no origin.

**Deferred, deliberately.** The client does not validate a name that arrives,
does not refuse a second `server` line, and does not refuse one that arrives
after the first update — a later one simply replaces what was recorded, and
subsequent updates carry the new value. The wire layer still refuses a
malformed *line*; what is not checked is the *content* of a well-formed one. A
name cannot contain a space, because the framing splits on spaces, but it could
carry a control character into a log. If that matters later, the check belongs
on the client where the accessor would have been.

### `treevial`

```go
const MaxServerIDLength = 128

func ValidateServerID(id string) error
```

Shares one unexported implementation with `ValidateClientID` so the two rules
cannot drift, but named separately so its errors say "server ID" and its doc
can explain a server naming itself. `MaxServerIDLength` is deliberately equal
to `MaxClientIDLength` — the same constraint, being one field of one pkt-line —
and the doc says that rather than leaving it to look coincidental.

The **server** validates in two places: the name it is configured with, at
`New`, and the `OriginID` a forwarder hands it, before that goes on an update
line. Both are values it is about to put on the wire.

The **client** does not validate what arrives — see the deferral note under
**client**. `internal/wire` refuses a malformed line; above that a well-formed
name is carried, not examined.

### `internal/wire`

`ServerMessage` gains the discriminator its own doc comment predicted, and
`ReadServerMessage` grows a third case. `update` accepts three or four fields.

## Tests

**`internal/wire/wire_test.go`**

- round-trip the `server` line
- refuse a malformed `server` line
- parse `update` with four fields
- parse `update` with three fields — named as the compatibility case, not left
  as an incidental pass

**`internal/e2e/`**

- a server with an ID: every `Update` carries it on `ServerID`
- a server without one: `Update.ServerID` is empty, and the first message the
  client reads is an `update` — no `server` line at all, which makes the
  unchanged-on-the-wire promise executable
- a forwarded push carries the forwarder's `OriginID`
- **forwarded, then local, on one connection** — origin present, then absent;
  the sibling of `TestWhereAPushIsServedFromIsDecidedEveryTime`
- the name arrives **before a refusal**: registering for a ref whose
  preparation fails, reading the connection with `internal/wire` directly, and
  asserting the `server` line precedes the `error` line

**Unit**

- `server/server_test.go` (new file; that package has no tests today): `New`
  refuses an invalid ID
- `treevial_test.go`: `ValidateServerID` joins the existing table

## Documentation

**PROTOCOL.md** — the `server` line, the new `update` grammar, a regenerated
byte-for-byte exchange, and the compatibility note. It should also mirror what
it already says about the client ID, in reverse: the client derives nothing
from the server's ID and never routes on it. Advisory in both directions, said
outright.

**README.md** — the `server.New` snippet updated for the error return; a short
"the server names itself" section mirroring "A client may name itself";
`OriginID` in the `Forward` example; the `server` row of the import table
extended.

**Package docs** — `treevial`, `client` and `server` package comments mention
what a client may name itself; they should mention the server too.

**`examples/consumer`** — both halves of the fence gain the new symbols. The
server half already writes `server.New`'s signature out explicitly, so it fails
to compile until updated, which is the fence doing its job.

**`demo/`** — `demo/cmd/server` gains an `-id` flag and `demo/cmd/client` logs
both IDs per push. The feature is invisible until something shows it.

## Risks

- The `server.New` signature change touches every caller. Contained, but it is
  the one thing in here that cannot be done incrementally.
- The ordering decision (ID before refusal) is the kind of thing that regresses
  silently, which is why it gets a test of its own rather than being left to
  the happy path.
- "Absent origin" being deliberately ambiguous is a judgement call. If it later
  needs to mean strictly "served here", that is a protocol change, not a
  library one.
