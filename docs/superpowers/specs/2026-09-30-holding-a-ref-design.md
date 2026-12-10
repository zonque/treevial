# Holding a ref the application owns

Design spec, 2026-09-30. Deliberately uncommitted — a working document, not part
of the repository.

## What this is for

A server behind a consensus layer builds a ref's state from two sources with
opposite shapes: expensive, rare database queries that produce the bulk of it,
and frequent, small messages off an internal bus that each touch very little.
The object layer already matches that — `Builder.Build()` walks everything once,
`Build(&field)` costs one blob and the trees above it — but the server around it
does not.

The front-loaded query is paid once per cluster: the leader runs it, and the
result travels to the other members as a raft snapshot. Bus updates are then
ordinary log entries, and every member applies them to its own copy and builds
its own objects. Determinism makes the hashes agree, so every member can serve
its own clients from its own store and no objects ever need to cross between
them while the cluster is running.

Three things make that impossible today, and this addresses all three.

**A ref cannot exist without a subscriber.** `Prepare` fires on first connect,
synchronously on that client's goroutine, with no context and no way to cancel;
`Release` fires when the last subscriber leaves; and `SetHead` refuses a ref
nobody follows. So the expensive query would be paid at connect time with other
joiners queued behind it, thrown away by a disconnect, and entries for refs no
client has asked for yet would have nowhere to go.

**The store is not safe to read while it is written.** `EncodePack` hands
go-git's encoder the raw `memory.Storage`, whose maps have no lock, so a build
racing a push is a data race. With frequent bus updates and one slow subscriber,
"rebuild only while the ref is quiet" is not a rule that can be kept.

**Objects cannot enter a store, and blobs cannot leave one.** There is no pack
import, no blob accessor, and `Store.Tree` returns a `*object.Tree` rather than
the shape `structtree`'s `Source` wants. So neither a snapshot's restore nor the
value-decode after it can be written at all.

## What it is not

- **Not a consensus layer, and not a transport.** How the members talk to each
  other stays theirs. treevial gains the primitives a snapshot and a restore
  need; it neither carries them nor knows what carried them.
- **Not a snapshot format.** A raft snapshot has to carry the root hash and the
  sequence beside the pack, and choosing how is the application's. treevial
  writes and reads the pack.
- **Not a database or bus integration.** Both stay outside.
- **Not required.** A server that publishes nothing behaves exactly as a
  provider-backed one, and a provider-backed ref is untouched by all of this.

## The snapshot, and why this model suits it

hashicorp's `FSM` is usually the awkward part: `Snapshot()` runs on the FSM
goroutine and must hand back a point-in-time view at once, and `Persist` then
writes that view while `Apply` keeps running. For a mutable Go value that means
copying or locking everything.

Here it is free, because the store is append-only and content addressed, so a
point-in-time view **is a root hash**:

| FSM method | What it does here |
|---|---|
| `Apply(entry)` | mutate the value, `Build(&field)`, `SetHead(ref, Head{root, entry.Index})` |
| `Snapshot()` | take the ref's current `Head`. No copying, no locking |
| `Persist(sink)` | `SelectSince(zero, root)` + `EncodePack` into the sink, while applies continue |
| `Restore(r)` | `LoadPack`, decode the value, rebuild, `Publish` |

Appends cannot disturb what an existing root reaches, so `Persist` is safe
against concurrent applies once the store is safe to read while written — which
is the whole of what it needs.

Restore is self-checking, and it is the same three steps whether or not the
node already holds the ref. Objects in, the Go value out of them, one full
rebuild:

```go
n, err := store.LoadPack(r)                                       // objects
err = structtree.ApplySince(&cfg, store, plumbing.ZeroHash, root) // the Go value
got, err := builder.Build()                                       // one full local rebuild
if got != root {
	// the restore did not reproduce the state the snapshot named
}
```

The last step differs only in how the ref learns where it now points. A node
restoring a ref it does not yet hold builds its store and builder first and
then publishes:

```go
err = srv.Publish(ref, store, server.Head{Hash: root, Sequence: index})
```

A node that already holds it loads into the store the ref already has and moves
the head, which is why `Publish` needs no replacing form:

```go
err = srv.SetHead(ref, server.Head{Hash: root, Sequence: index})
```

The builder is reused either way: `ApplySince` writes through the same value it
was given, so the addresses its index recorded stay that value's, and a full
`Build` refreshes the tree beneath them.

That full `Build` is the expensive walk — hashing, no database — and it is what
leaves the builder able to do the cheap incremental builds that follow.
Determinism turns "did I restore correctly?" into an equality test, which is
worth more than skipping the walk.

## The server: a ref the application holds

Two methods, and the provider stops being mandatory:

```go
func New(opts ...Option) (*Server, error)
func WithProvider(p Provider) Option

func (s *Server) Publish(ref string, store *objects.Store, head Head) error
func (s *Server) Unpublish(ref string) error
```

A ref is **published** or **provider-backed**, never both:

- **Published**: it exists because this node holds it. No `Prepare`, no
  `Release`, and it outlives every subscription. `SetHead` moves it whether or
  not anybody is connected. A client that subscribes joins what is already
  there and is pushed the current head immediately.
- **Provider-backed**: today's ref, unchanged. Prepared on the first
  subscriber, released after the last.

A server with no provider serves only what has been published, and refuses a
subscription to anything else with `invalid`. `New` therefore takes options
alone: `New()` for a publishing server, `New(server.WithProvider(p))` for the
lazy one.

**`Publish` does not replace.** A ref that the server already holds is refused,
so there is no window in which a subscriber's acknowledged tree stops existing
under it. The head goes in through the same compare-and-set as `SetHead`, so a
published ref cannot start out behind one that is already there.

That makes a restore additive: `LoadPack` into the store the ref already has and
`SetHead` to the new root. The old objects stay — a restore is rare, and keeping
them means every connected subscriber is still served incrementally. Reclaiming
them is `Unpublish` then `Publish` with a fresh store, which costs those
subscribers a reconnect, and that is the trade stated plainly rather than hidden
in a swap.

**`Unpublish` ends the subscriptions to that ref.** The node is saying it no
longer holds the objects those subscribers are being served from, so their
connections are closed; anything else would leave them following a ref that
cannot be pushed.

Four sentinels, each answering one question:

```go
ErrUnknownRef   // the server does not hold this ref at all
ErrRefHeld      // Publish: it already holds it
ErrNotPublished // Unpublish: it holds it, but through a provider
ErrNotAdvancing // the head does not advance
```

`ErrNoSubscribers` is renamed `ErrUnknownRef`: with published refs, "nobody is
subscribed" stops being the reason `SetHead` cannot find a ref, and the name
would mislead exactly the caller who has to branch on it.

## The store: safe to read while written

`objects.Store` gains a mutex over the go-git storage and hands go-git a locked
view rather than the storage itself, because `packfile.NewEncoder` and
`object.DecodeTree` both read it on their own account. Reads take it shared,
appends exclusively, and it is never held across a call into go-git — the view
locks per object access.

This is what lets the three things that must overlap overlap: a push encoding,
a `Persist` walking, and an apply appending. The tree-entry memo keeps the lock
it already has.

The provider rule loosens accordingly, and says what it means rather than
banning a whole class of use: objects may be added to a store while it is being
read, because adding cannot change what an existing root reaches. Removing
anything is still not possible, which is why reclaiming memory is a new store
rather than a pruned one.

## The store: objects in, blobs out

```go
func (s *Store) LoadPack(r io.Reader) (int, error)

func (s *Store) Tree(h plumbing.Hash) ([]object.TreeEntry, bool)
func (s *Store) Blob(h plumbing.Hash) ([]byte, bool)
func (s *Store) TreeObject(h plumbing.Hash) (*object.Tree, error)
```

`LoadPack` inflates every object in a packfile and adds it, returning how many.

It verifies as it goes, though not against corruption — the pack's own trailing
checksum catches that, and the scanner computes each object's hash from the
bytes it inflated, so a corrupt object would simply be a different object. What
the check catches is the assumption `AddTree` makes: it sorts entries into
git's canonical order before hashing, so a tree arriving in any other order
would be stored under a hash the sender never used. Comparing the two is three
lines and turns that into a refusal naming both hashes rather than a store that
quietly disagrees with whoever sent the pack.

`Tree` and `Blob` are the read side, shaped as `structtree.Source` wants so that
`ApplySince(&cfg, store, ZeroHash, root)` decodes a whole value straight out of
a store. `Tree` uses the entry memo the walks already share. The existing
`Tree(h) (*object.Tree, error)` becomes `TreeObject`, since the name belongs to
the shape callers actually need.

The pack scanning moves to `internal/packread`, which `receive.Interpret`
delegates to and `objects.LoadPack` uses. `receive.Handler` and `Interpret` keep
their signatures — Go's interfaces are structural, so nothing about the public
shape changes — and the server side still does not import the client side.

## Removed

`Forwarder`, `ForwarderFunc`, `Push`, `Pack`, `Server.Forward`. With every
member holding the state, there is nothing to fetch from elsewhere, and asked
per subscriber as it was, one ref move on a node with many clients cost one
inter-node fetch each.

The `origin=` trailer goes with it, along with `wire.ServerMessage.OriginID`,
`WriteUpdate`'s origin parameter and `client.Update.OriginID`: nothing would set
it, and a protocol field with no way to set it is dead surface. The trailer
mechanism stays, so `seq=` keeps working and another key later is a line in the
parser.

## Code

- **`internal/packread`** (new): the pack scanner, moved out of `receive`, with
  the `Handler` method set it already drives.
- **`objects`**: the storage mutex and the locked view; `LoadPack` and its
  store-backed handler; `Tree`, `Blob`, `TreeObject`.
- **`receive`**: `Interpret` delegates to `packread`.
- **`server`**: `New(opts ...Option)` and `WithProvider`; `Publish`,
  `Unpublish`; the four sentinels; `refState` gains whether it is published, so
  `living`, `connect`, `disconnect` and `Subscribers` treat a published ref as
  one that exists without members; the forwarder removed from `push`.
- **`wire`**, **`client`**: origin removed.
- **`demo`**, **`examples/consumer`**: `WithProvider`, and the consumer pins the
  new surface.

## Tests

- **`objects`**, under `-race`: a goroutine appending while another encodes a
  pack and a third walks with `SelectSince` — the overlap the whole design
  rests on, which fails today.
- **`objects`**: a pack written by `EncodePack` and read back by `LoadPack`
  into a fresh store yields the same hashes; a pack whose bytes have been
  tampered with is refused with both hashes named; `Tree` and `Blob` read back
  what was added and report `false` for what was not; a `Store` satisfies
  `structtree.Source` (compile-time assertion plus a decode).
- **`objects`**: the restore recipe end to end — build, export, import into a
  fresh store, `ApplySince`, rebuild, and assert the root matches.
- **`server`**: `New()` with no provider; a subscription to an unknown ref
  refused; a published ref served without `Prepare` ever being called and
  without `Release` on disconnect; `SetHead` on a published ref with nobody
  connected; `Publish` refused for a ref already held and for a
  provider-backed one; `Unpublish` closing its subscribers; `Unpublish` of a
  provider-backed ref refused; each sentinel returned where it belongs.
- **`internal/e2e`**: a client following a published ref across several moves;
  and the cluster claim itself — two servers publishing the same deterministically
  built state, a client synced from one, resumed onto the other with its held
  hash, and served incrementally there.

## Docs

- **README**: the forwarding section goes; a section on holding a ref the
  application owns takes its place, with the FSM table, the restore recipe and
  the reclaiming trade. The `Provider` section says which of the two lifetimes
  it is about.
- **PROTOCOL.md**: `origin` removed from the trailers and from the exchange,
  and its arithmetic redone.
- Package docs for `server` and `objects`.

## Risks

- **A large breaking change**, on top of the one before it: `New`'s signature,
  `Provider`'s, `Store.Tree`'s name, and the removal of the whole forwarding
  surface. Done in one go rather than half-applied.
- **The store lock costs a lock per object access** inside encoding and
  walking, where there was none. Both are already dominated by parsing and
  deflating, and correctness here is not optional.
- **Restores grow the store** by everything the snapshot carries, since nothing
  is ever removed. Rare by construction, and reclaiming it is documented.
