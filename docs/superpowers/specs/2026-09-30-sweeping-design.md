# Sweeping the server's state

Design spec, 2026-09-30. Deliberately uncommitted — a working document, not part
of the repository.

## What this is for

The database behind a member's refs changes in bulk from time to time — a
re-import, a migration, a tenant reloaded. At that moment most heads move, some
refs stop existing altogether, and the objects behind the old state become
garbage that nothing will ever ask for again.

Nothing today can say so. A store only grows; a ref's head can move but its old
objects stay; and a ref whose state is gone has no way to tell the clients
following it, because every head a client has ever been sent named a tree that
existed. A client on such a ref would simply stop hearing anything, which is
indistinguishable from a ref with nothing to say.

This adds the moment: one call that installs a compacted store and a new set of
heads, resets the subscribers whose state it dropped, and tells a client whose
ref is now empty that what it holds is void.

## What it is not

- **Not garbage collection.** Nothing scans for garbage and nothing is deleted.
  A sweep is a deliberate moment the application chooses, and what it reclaims
  is whatever the new store does not reach.
- **Not eviction.** A ref whose state is gone is still held: its subscribers
  keep their connections and will be sent a whole tree if it is given one
  again. [Server.Unpublish] is still how a ref is taken away.
- **Not a protocol change.** `parseHash` has always accepted forty zeros, and
  `PROTOCOL.md` has always said they mean "no hash". A void head is a line the
  wire can already carry.
- **Not automatic.** A server that never sweeps behaves exactly as it does now.

## Compacting, not deleting

```go
func (s *Store) Compact(roots ...plumbing.Hash) (*Store, int, error)
func (s *Store) Has(h plumbing.Hash) bool
```

`Compact` walks the roots and inserts what they reach into a new store,
returning it and how many objects it left behind. It is nearly free:
`memory.Storage.EncodedObject` hands back the stored `*plumbing.MemoryObject`
itself and `SetEncodedObject` stores whatever pointer it is given, while
`MemoryObject.Hash` caches, so moving an object is a map insert with a shared
pointer — no content copied, no hash recomputed. The tree-entry memo is carried
across for what survives, so the walks that follow are as fast as they were.

**Why not delete in place.** Everything about concurrent access rests on
adding being unable to change what an existing root reaches. Removal breaks
that: a push that has already selected its objects and is halfway through
encoding would ask for one that had just gone, and end its subscription with
`invalid` — the wrong answer when the right one is a full resend. Making it
safe would mean every push holding a read lease for its whole duration, so a
sweep would wait for the slowest client and, for a wedged one, for the whole
dead-peer budget.

A fresh store needs none of that. An in-flight push holds the old store through
its own pointer and finishes undisturbed; the objects it is reading stay alive
because it is reading them. When the last such push is done, nothing references
the old store and Go frees exactly what the new one did not take.

## One call, because the store is shared

```go
func (s *Server) Sweep(store *objects.Store, heads map[string]Head) (int, error)
```

One store stands behind many refs, so a sweep cannot be done a ref at a time
without a window in which some refs point at the new store and some at the old.
`Sweep` is therefore the whole moment, under one lock, and returns how many
subscribers lost their state.

`heads` names only the refs whose heads move — a zero hash for one whose state
is gone. Every other published ref keeps the head it has.

**Validated before anything changes**, so a refused sweep leaves the world
exactly as it was:

- every named ref is published — a provider-backed one is [ErrNotPublished],
  an unheld one [ErrUnknownRef];
- every resulting non-zero head is present in the new store, named or not. This
  is what turns "the application forgot to retain a surviving ref's head" into
  a refusal instead of a handful of dead subscriptions;
- every named head advances its ref, by the rule that already governs
  [Server.SetHead].

**Then applied**: the store is installed for every published ref, the named
heads are installed, every subscriber whose acknowledged tree the new store no
longer holds has its baseline reset to nothing, and everyone whose ref moved or
whose baseline went is woken. A subscriber whose ref did not move and whose
tree survived is not woken at all — an unchanged ref costs its followers
nothing.

Provider-backed refs are untouched: their stores came from `Prepare` and are
that provider's business.

### The acknowledgement a sweep has to outrun

A push in flight when a sweep lands was encoding from the old store, and the
client will acknowledge the head it was sent. Recording that as the
subscriber's baseline would undo the reset: the next push would compute a delta
from a tree the new store does not hold, and the subscription would die of it.

The store the push read is what tells the two apart, so no counter is needed —
a sweep is the only thing that replaces a ref's store. A push carries the store
it encoded from into the acknowledgement, and the subscriber records a baseline
only if that store is still the ref's. An acknowledgement of a push made from a
store the ref has since replaced is stale, exactly as an acknowledgement of an
earlier head already is, and is dropped the same way.

The push still completes and the client's acknowledgement still matches the
head it was sent, so nothing waits forever; the baseline simply stays where the
sweep put it, and the subscriber is sent its tree in full on the next push.

For the same reason `push` takes the store and the head as one pair, read
together under the ref's lock: reading them separately could pair a new head
with the old store, or the reverse, and either is a head the store cannot
serve.

## A void ref

`Head{Hash: plumbing.ZeroHash, Sequence: n}` is a ref that is held and empty.

`push` serves it by announcing no objects and writing an empty pack, because
`SelectSince` cannot walk a hash that is not there — it fails on both
`SelectSince(held, zero)` and `SelectSince(zero, zero)` today. The client is
sent `update 0000…0000 0 seq=n`, acknowledges the zero hash as it would any
other head, and stays subscribed. Give the ref a real head later and it is sent
the whole tree, exactly as a new subscriber would be.

Two consequences:

- **A client has to act on it, and the documented sweep is not enough.**
  `u.Graph.Retain(u.Previous, u.Hash)` keeps `Previous`, which on a void update
  is precisely the state that was dropped — so a client sweeping that way holds
  one dead state until its next update rather than nothing. Letting go of it
  too is `Retain(u.Hash)`, which with a zero head retains nothing, since Retain
  ignores a zero root. `WithHistory(1)` reaches the same place on its own,
  because the void head is then the only state in its window. Either way the
  client must also reset the Go value it has been applying into: `ApplySince`
  cannot decode a tree that does not exist.

  This was wrong in an earlier draft, which claimed the documented pair emptied
  the graph by itself. It does not, and the test says what it actually keeps.
- **`Server.Head` grows a second return.** `Head(ref) (Head, bool)` — a
  held-but-empty ref and a ref this server does not hold would otherwise both
  report `Head{}`.

## Retargeting a builder

```go
func (b *Builder) Retarget(store *objects.Store) error
```

A builder holds the store it writes into and, apart from that, nothing that
depends on which store it is: its node tree holds hashes and its index holds
addresses. After a compaction the objects it last built are still there, under
the same hashes, in a different store.

Without this, every surviving ref would need a new builder and a full `Build()`
— the whole hashing walk — because the store changed identity and for no other
reason. That is the expensive work this design exists to avoid paying twice, so
`Retarget` keeps the builder and changes where it writes. It verifies that the
new store holds the tree the builder last built, which by the reachability
closure of `Compact` implies the whole of it, and refuses otherwise rather than
writing into a store that cannot serve what it thinks is there.

## Registration tolerates a baseline that is gone

`connect` checks the store for the hash a client registers with and treats an
absent one as nothing held, sending the whole tree.

After a sweep that is the ordinary state of every reconnecting client, and
refusing them all — which is what happens today, since `SelectSince` fails on a
baseline it cannot walk — would turn a reclaim into an outage. A resend is a
superset and never silently short, so this is safe in the direction that
matters.

It does give up a little strictness: a client arriving with a hash from a
different cluster or a mismatched build is resynchronised rather than refused.
That is the cost, and it is worth it, because after this change a hash the
server has never heard of is far more likely to be one it has simply dropped.

## Code

- **`objects`**: `Compact`, `Has`. `Compact` walks with the existing `walk` and
  inserts through the locked view; the memo is copied for retained trees.
- **`server`**: `Sweep`; `Head` returns `(Head, bool)`; `push` serves a void
  head; `connect` zeroes an unknown baseline; `refState.store` moves under the
  ref's own mutex, since a sweep replaces it while pushes read it; `push` takes
  the store and the head as one pair so it can never encode a head against a
  store that does not hold it; and an acknowledgement names the store its push
  read, so one that a sweep has overtaken is dropped rather than undoing the
  reset.
- **`structtree`**: `Retarget`.
- **`client`**: `Update.Hash` documents what a zero hash means; no new field,
  since `u.Hash.IsZero()` says it.
- **`examples/consumer`**: pins `Compact`, `Has`, `Sweep`, `Retarget` and
  `Head`'s new shape.

## Tests

- **`objects`**: `Compact` keeps what a root reaches and drops the rest, and
  reports both counts; the compacted store serves `SelectSince` and
  `EncodePack` for the retained root; compacting from nothing gives an empty
  store; a tree retained through a compaction reads back with the same entries
  and blobs, so the memo carried across agrees with the objects; `Has` answers
  for a present and an absent hash.
- **`objects`**, under `-race`: a push-shaped read of the old store running
  while the new one is compacted out of it, proving nothing in the old store is
  disturbed by a compaction.
- **`server`**: `Sweep` refuses a head not in the new store, a non-advancing
  head, a provider-backed ref and an unheld ref, and in each case changes
  nothing — asserted through `Head`; a sweep with no named heads still installs
  the new store; the count of reset subscribers.
- **`internal/e2e`**: a sweep landing while a push is in flight, held open by a
  provider-shaped delay, and the subscriber afterwards served its tree in full
  rather than losing its subscription to a baseline the sweep dropped.
- **`internal/e2e`**: the whole moment end to end — three refs, one surviving
  unchanged, one moving, one going void; the survivor's subscriber gets no
  push, the mover's gets its delta, the void one's gets a zero-hash update and
  stays connected; then the void ref is given a real head and its subscriber is
  sent the whole tree.
- **`internal/e2e`**: a client reconnecting after a sweep with the hash it used
  to hold is served the whole tree rather than refused.
- **`internal/e2e`**: a client that sweeps its graph the documented way holds
  nothing after a void update.

## Docs

- **README**: a section on sweeping, in the part about holding a ref — the
  moment, what `Sweep` validates, what a void head means to a client, and that
  a client following the documented `Retain` call needs no new code. The
  reclaiming trade currently described as "Unpublish then Publish" is replaced
  by this, since it is the answer that keeps the subscribers.
- **PROTOCOL.md**: what an update carrying forty zeros means, beside the
  existing note that forty zeros mean "no hash".
- Package docs for `objects`, `server` and `structtree`.

## Risks

- **A sweep doubles the live set for its duration.** Two maps hold the same
  objects until the old store is released. Proportional to what survives, not
  to what is dropped, which is the right way round for the case this is for.
- **`Head`'s signature changes again**, and `Sweep` is a broad new method on a
  surface that has already moved twice in this branch.
- **A sweep that names no heads and retains everything is a no-op that still
  swaps the store**, so every builder must be retargeted whether or not
  anything moved. Documented on `Sweep`.
