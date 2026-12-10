# Saying which state is newer

Design spec, 2026-09-30. Deliberately uncommitted — a working document, not part
of the repository.

## What this is for

treevial pushes trees, not commits. There is no parent pointer anywhere in the
object graph: `SetHead` takes a bare tree hash, `objects.SelectSince` walks
trees only, and the wire carries a head as forty hex digits and nothing else.
So given two heads for one ref, nothing — in the protocol or in the model — can
say which of them is newer. Content addressing gives identity, not order.

That is fine for a single server. It stops being fine behind a consensus layer,
where an application runs several treevial clients on purpose — one per
switch, one per node — so that no single link or node can cut it off. Each
client follows the same ref on a different server, and those servers need not
have applied the same log entries. The application merging their updates has to
know which arriving head supersedes which, and today it cannot.

This adds one optional ordinal to the head, carried on the `update` line, so
that it can.

## What it is not

- **Not client-side filtering.** One client is one connection to one server.
  The client reports the ordinal on every `Update` and does nothing else with
  it. An application that runs several clients does its own de-duplication;
  that is where the knowledge of how many servers there are lives.
- **Not carried on `ack`.** The hash already identifies the state the client
  reached; a second name for it would be a second thing to keep in step.
- **Not a redirect, and not a freshness signal.** Nothing here lets a client
  learn that its server is behind, or where a better one is. A stale server
  still looks exactly like a server with nothing to say.
- **Not on by default.** A server whose provider returns no ordinal sends no
  trailer, and its updates stay byte for byte what they are today.
- **Not a demo.** The demo is updated only as far as it must be to compile
  against the new signatures, with no sequencing in it.

## Where the number comes from

The ordinal belongs to whatever owns the ref — a raft log index, or a
per-ref revision the state machine keeps. treevial requires one property of it
and checks exactly that one: **per ref, it must increase whenever the head
moves.** Two consequences have to be documented, because getting them wrong
produces quiet disagreement rather than a loud failure:

- **It must come out of the replicated state machine**, not a counter a node
  keeps locally. A node that counts its own pushes agrees with its peers until
  one of them restores from a snapshot, and then never again.
- **Equal ordinals imply equal heads; unequal ordinals do not imply unequal
  heads.** With a raft index used directly, a node at index 100 and one at 98
  hold the identical head for any ref that entries 99 and 100 did not touch.
  An application comparing two clients should therefore test the *hash* for
  agreement and the *ordinal* only for ordering. A per-ref counter kept in the
  state machine avoids the asymmetry at the cost of maintaining it; treevial
  takes no position and requires only monotonicity.

## Wire format

```
update <hash> <object-count> [<key>=<value> ...]
```

Trailers are order-independent, at most one of each, and both defined keys are
optional:

| key | value |
|---|---|
| `seq` | the head's ordinal, in decimal |
| `origin` | the name of the server the objects were fetched from |

```
update 30e5ce8082820717b3fb5fec3e962c1d62103e14 4 seq=98 origin=node-5
```

The rules, all of which mirror rules the line already has:

- An **empty value** is a malformed line, not another way of saying absent —
  exactly as `origin` reads today.
- **`seq=0` is malformed.** Absent is how "unsequenced" is said. Zero is the
  in-memory spelling of the same thing and is never written.
- A value that does not parse as a `uint64`, or a **duplicate key**, or an
  **unknown key**, is a malformed line. Refusing unknown keys is the strict
  reading, consistent with how the parser already treats an unknown message,
  and it makes explicit the bargain `WithID` already documents: a server that
  uses a new field is choosing to require clients that understand it.

**The positional fourth field goes away.** `update <hash> <count> <origin-id>`
is not accepted alongside the trailer form. There are no tags in this
repository and nothing is owed compatibility; keeping both would mean two
parsers for one line, forever.

## The head becomes a pair

A ref's head stops being a bare hash on every interface that carries it:

```go
// Head is where a ref points, and — behind a consensus layer — which state
// that is. A zero Sequence means the ref is unsequenced.
type Head struct {
	Hash     plumbing.Hash
	Sequence uint64
}

Provider.Prepare(ref string) (*objects.Store, Head, error)
(*Server).SetHead(ref string, head Head) error
(*Server).Head(ref string) Head
Subscription.Head Head
```

`Subscription.Synced` stays a `plumbing.Hash`: it is what a client acked, and
the client acks a hash. An operator asking whether a subscriber is current
still compares `Synced` against `Head.Hash`.

The type and the accessor share the name `Head`, which is legal and reads
plainly at call sites (`srv.Head(ref).Sequence`).

`server.Pack` is untouched. A forwarded push's ordinal arrives with the head
through `SetHead`, not with the objects through `Forward` — the forwarder
answers for a head the server already holds, so there is nothing for it to
name. `Pack.OriginID` keeps doing what it does.

## The server enforces monotonicity

`refState.setHead` becomes a compare-and-set: a head whose `Sequence` does not
exceed the ref's current one does not move the ref, and `SetHead` reports that
rather than returning nil.

This is what earns the ordinal its place in the server rather than in the
client, and it closes a bug that exists today. `prepare` writes the ref's head
unconditionally once the provider answers (`server/server.go:908`), but the
first subscriber is already in `st.members` before `Prepare` is called
(`server/server.go:862`), so `SetHead` finds the ref *living* and succeeds
during that window — and is then overwritten by whatever `Prepare` returned.
The ref is left behind what consensus says, `SetHead` having reported success,
and nothing corrects it until the next move. Under compare-and-set the
provider's `Head{H1, 98}` simply loses to the FSM's `Head{H2, 99}` and the ref
ends where it should. Duplicated or reordered applies become harmless for the
same reason, which matters as soon as an FSM calls `SetHead` from more than one
goroutine.

It also makes an until-now implicit requirement load-bearing, so `Provider`
must state it: **a head given to `SetHead` must be reachable in the store that
`Prepare` returned for that ref.** It was already true in practice — build,
then announce — but a ref could previously only hold a head the provider had
returned. Now it can hold one the provider never mentioned, so a caller that
announces a head before building it gets a subscriber refused with
`objects since …` rather than a merely stale ref.

The rule must be conditional, or it breaks every existing caller: with no
ordinals in play every `Sequence` is zero, and `0 > 0` is false, so an
unconditional check would refuse every `SetHead` ever made.

**A ref is sequenced or it is not, decided by what `Prepare` returned for it.**

- Unsequenced ref: `SetHead` keeps today's unconditional behaviour.
- Sequenced ref: the head moves only if its `Sequence` is greater.
- A `SetHead` disagreeing with its ref's kind — a sequenced head on an
  unsequenced ref, or the reverse — is refused. Ordering across a mixture is
  undefined, and allowing it quietly is how a ref ends up going backwards.

So the `Prepare`-window bug is closed for sequenced refs and stays open for
unsequenced ones, necessarily: with nothing to compare, there is no way to know
which of two heads is the newer. That is worth documenting as it is — an
ordinal is what buys the protection, not a side effect of it.

The kind is set by whichever of `Prepare` and `SetHead` installs a head first,
since a `SetHead` can arrive before the provider has answered and must not
block waiting for it. If the other one then disagrees, the `SetHead` is refused
as above; a `Prepare` that disagrees fails the preparation, which refuses the
subscriber with an internal error rather than leaving the ref in a state whose
ordering is undefined.

`SetHead`'s failures become two exported sentinels, both `errors.Is`-able,
because a state machine hits both in normal operation and neither should need
string matching:

```go
var ErrNoSubscribers = errors.New("treevial/server: nobody is subscribed to that ref")
var ErrNotAdvancing  = errors.New("treevial/server: head does not advance")
```

`ErrNoSubscribers` is today's only error, named. A node applies entries for
every ref it replicates while only some have local subscribers, so this is
ordinary traffic and an FSM is expected to ignore it.

## Client surface

One field:

```go
// Sequence is the ordinal of the head this update carries, or zero if the
// server sent none.
//
// It is non-decreasing within one connection, and may repeat: a wake that
// finds the head unmoved produces a zero-object update at the sequence
// already reported. Across connections it is comparable only insofar as
// whatever owns the ref makes it so.
//
// The client takes it verbatim. Nothing is decided by it, it is not checked,
// and a server that broke its monotonicity would simply be reported as it
// behaved.
Sequence uint64
```

No option, no filter, no new state on `Client`. An application running several
clients compares the field across them itself.

Worth recording for whoever writes that application, though it is not this
change: each client owns its own `receive.Graph`, and a graph holds only what
its own connection was pushed. So `structtree.ApplySince(cfg, u.Graph,
u.Previous, u.Hash)` is valid only while consecutive applied updates come from
the same client. When the winning client changes, the baseline must be
`plumbing.ZeroHash` — a full decode from that client's graph, which always
holds everything reachable from the head it just pushed. `receive.Graph` has no
locking, so one graph must not be shared between clients.

## Code

- **`internal/wire`** — `ServerMessage` gains `Sequence uint64`.
  `WriteUpdate(hash, objects int, origin string)` becomes
  `WriteUpdate(hash plumbing.Hash, objects int, seq uint64, origin string)`,
  emitting `seq=` then `origin=` and each only when set. The `update` case of
  the parser stops counting fields and parses `fields[3:]` as trailers.
- **`server`** — the `Head` type; `Provider`, `SetHead`, `Server.Head` and
  `Subscription` take it; `refState.head` becomes a `Head`; `refState.setHead`
  becomes the compare-and-set and reports whether it moved; the two sentinels;
  `sendPack` and `push` pass the head's sequence to `WriteUpdate`.
- **`client`** — `Update.Sequence`, filled from the parsed message in
  `consume`.
- **`demo`** — `provider.Prepare` returns `server.Head{Hash: root}` and
  `Retune`/`SetHead` pass an unsequenced head. Nothing else.

## Tests

- **`internal/wire`**: a round trip for each combination (neither trailer, each
  alone, both); order independence (`origin=` before `seq=`); and refusals for
  a duplicate key, an unknown key, an empty value, `seq=0`, a non-numeric
  sequence, and one past `uint64`.
- **`server`**: a sequenced ref refuses a lower and an equal sequence and
  accepts a higher one; an unsequenced ref accepts any head, proving today's
  behaviour is untouched; a mismatch in either direction is refused;
  `ErrNoSubscribers` is returned for a ref nobody follows.
- **`server`**, regression: a provider whose `Prepare` blocks, a `SetHead` with
  a higher sequence issued inside that window, and an assertion that the ref
  ends at the FSM's head rather than the provider's. The existing slow-provider
  harness in `server_test.go` is the pattern to copy. This test fails before
  the change.
- **`internal/e2e`**: a sequenced server's ordinal reaches `Update.Sequence`
  across a push and a re-push; a forwarded push carries `seq` and `origin`
  together and both arrive; an unsequenced server reports zero.

## Docs

- **`PROTOCOL.md`**: rewrite the `update` section for trailers; add the
  `seq`/`origin` table and the malformed-line rules; update both byte-for-byte
  exchanges. **The prose byte arithmetic must be recomputed, not copied**: the
  `origin=` trailer is 7 bytes longer than the positional field, so "409 plus
  the seven its origin adds" is wrong once the form changes. The e2e byte
  assertion derives its expectation from the line format rather than hardcoding
  it, so it needs no new number.
- **`README.md`**: a section on saying which state is newer — why trees cannot
  be ordered by content, what the ordinal is required to be, and that
  de-duplication across several clients is the application's. The existing
  cluster section gains a line pointing at it. Its byte counts need the same
  recomputation.
- Package docs for `server` (the `Head` pair, the monotonic rule, the two
  sentinels) and `client` (`Update.Sequence`).

## Risks

- **The contract shifts.** Until now treevial decided nothing from anything on
  the wire; now the server compares one field. An application that supplies
  ordinals that are not monotonic per ref — a local counter, a wall clock, a
  restarted node — gets a ref that refuses to move, visible in `SetHead`'s
  error and in `Subscribers()`. That is the right direction to fail in, and it
  is the reason the check lives in the server rather than the client.
- **Breaking change to `Provider` and `SetHead`**, so every server repository
  is touched. Done in one go, as `server.New` returning an error was.
- **The strict parser means no forward compatibility** for trailers added
  later: a client built today refuses an `update` carrying a key it does not
  know. Deliberate, and the same stance the `server` line already takes.
