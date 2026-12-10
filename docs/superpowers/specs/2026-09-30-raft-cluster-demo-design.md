# A raft cluster demo

Design spec, 2026-09-30. Deliberately uncommitted — a working document, not part
of the repository.

## What this is for

The library now has everything a cluster member needs: a published ref the
application owns, a head that carries an ordinal, a store that can be read
while it is written, and a root hash that is already a point-in-time snapshot.
The README argues all of that. Nothing runs it.

This builds the thing the README describes: three processes replicating one
dataset through hashicorp's raft, each serving its own treevial clients from
its own store, and a client that survives the loss of the node it was talking
to. It is a demo — its job is to be read and run, not to be depended on.

## What it is not

- **Not part of the library.** It lives in a module of its own. Nothing in the
  root module imports it, and nothing in it is API.
- **Not a database integration.** The state comes from a hardcoded map, and
  changes come from a ticker. Both stand in for what a real member would have:
  an expensive query, and a message bus.
- **Not a new library feature.** Every treevial call it makes exists today. If
  the demo needs something the library does not have, that is a finding to
  report, not a change to make here.

## Constraints

- `hashicorp/raft` is named in exactly one `go.mod`, the demo's own. The root
  module's dependencies do not change.
- Readable above all. A person who knows neither raft nor treevial should be
  able to follow what one applied entry does.
- No new library code, no changes to the existing single-node demo.

## Layout

A new module at `demo/cluster`, module path
`github.com/zonque/treevial-cluster-demo`, with
`replace github.com/zonque/treevial => ../..` — the arrangement
`examples/consumer` already uses. `demo/cluster` holding a `go.mod` takes the
whole subtree out of the root module, so `go test ./...` at the root does not
reach it and CI needs a step of its own.

| file | what it holds |
|---|---|
| `member/db.go` | the dummy data store: the devices and their configurations |
| `member/command.go` | the two log entries and their encoding |
| `member/member.go` | per-ref config, store and builder; the treevial server |
| `member/fsm.go` | `raft.FSM`: `Apply`, `Snapshot`, `Restore` |
| `member/snapshot.go` | `raft.FSMSnapshot`: root hashes and one packfile |
| `member/inject.go` | the ticker that proposes changes while this node leads |
| `cmd/node/main.go` | flags, raft wiring, logging, signals |
| `cmd/client/main.go` | a client that fails over between members |

`member` is one package because the pieces are one idea — what a member does
with an entry. `cmd/node` knows raft's wiring and nothing about the entries;
`cmd/client` knows neither.

## The dummy data store

A map from device name to the `demo/shared.Config` the existing demo already
synchronises, so the two halves of the repository's examples describe the same
value. Three devices, named in the README so a reader knows what to ask for:
`printer-7`, `sensor-3`, `valve-9`. The ref for a device is
`refs/heads/<name>/config`, which is `demo/cmd/client`'s convention and stays
the demo's own business.

`Load()` returns the whole set. It is called on one node, once, and its result
travels to the others as a log entry — and to a node that arrives later as a
snapshot. That is the front-loading the design asked for: the expensive, rare
read happens in one place.

## Two entries

JSON, because a person reading a log line should be able to see what was
applied.

```go
type Command struct {
	Kind string `json:"kind"`           // "load" or "mtu"

	// load
	Devices map[string]*shared.Config `json:"devices,omitempty"`

	// mtu
	Ref string `json:"ref,omitempty"`
	MTU int    `json:"mtu,omitempty"`
}
```

`mtu` names one concrete field rather than a path and a value of any type. A
real member would carry whatever its bus delivered; naming the field keeps the
incremental build — `Build(&cfg.Network.Primary.MTU)` — visible as itself
instead of behind a layer of reflection.

The value is computed by the leader and carried in the entry. Followers apply
what they are given, so no member has to agree with another about what "the
next MTU" is.

## Applying an entry

`Apply` is called on one goroutine, never concurrently with `Restore`, and
concurrently only with `Persist`. That is the whole of the concurrency story,
and it is why the member needs no locking beyond what it holds for `Snapshot`
and `Persist` to read.

```
Apply(log)
  log.Type != raft.LogCommand   -> nil        (configuration entries arrive too)
  kind == "load"                -> for each device, in sorted order:
                                     build the config into the shared store
                                     full Build()
                                     Publish or SetHead at Head{root, log.Index}
  kind == "mtu"                 -> set the field
                                   Build(&cfg.Network.Primary.MTU)
                                   SetHead at Head{root, log.Index}
```

**`Head.Sequence` is `log.Index`.** It is the one number every member agrees
on for a given state, which is exactly what the wire's `seq=` trailer needs. A
`load` gives every ref the same sequence, its own entry's index, which is
correct: they all reached that state at that entry.

One store is shared by all refs, each ref with a builder of its own writing
into it. That is the arrangement the sweeping design chose, and it makes a
snapshot one pack rather than one per ref.

`ErrUnknownRef` and `ErrNotAdvancing` are logged and swallowed. The README
names both as ordinary traffic in a cluster: a re-delivered entry carries a
head that has been passed, and a restore can leave the ref ahead of the entry
that follows it.

## Snapshots

The interesting half, because the library's claim is that this part is free.

`Snapshot()` takes the member's lock, copies the ref→root map and the store
pointer, and returns. Nothing is walked and nothing is copied; a root hash is
already a point-in-time view of an append-only store.

`Persist` writes one JSON header line and then one packfile:

```
{"index":42,"refs":{"refs/heads/printer-7/config":"<hash>", ...}}\n
<packfile>
```

The pack is the union of `SelectSince(zero, root)` over the roots, deduplicated
and sorted, encoded with `EncodePack`. Entries keep being applied while this
runs, which is safe: appending to a store cannot change what an existing root
reaches.

The header carries the index because raft does not hand `Restore` one — it
restores the FSM and sets `lastApplied` from the snapshot's own metadata,
separately. The heads need a sequence, so the member tracks the index it last
applied and the snapshot carries it. The number still comes out of the
replicated state rather than a local counter: it is the index of the entry whose
application the snapshot captures.

`Restore` discards the member's refs, loads the pack into its store, and for
each ref:

```go
err = structtree.ApplySince(&cfg, store, plumbing.ZeroHash, root)  // the value
b, err := structtree.NewBuilder(store, cfg)
got, err := b.Build()                                              // the walk
if got != root { /* this member did not reproduce the snapshot */ }
```

That equality test is the point of the whole exercise and the demo should fail
loudly if it does not hold. Then `Publish` the ref, or `SetHead` it if the
member already holds it, at the snapshot's index.

The pack goes into the store the member already has rather than a fresh one,
which is what the README prescribes: a restore leaves the objects it replaced
behind, and reclaiming them is a sweep the demo does not do.

## Who serves clients

Every member, whatever its role. Subscribing is a read, and determinism means
all three hold byte-identical objects for a given state, so a client is served
the same hashes wherever it connects. Only proposing needs the leader.

The node watches `LeaderCh()`. On winning an election it proposes a `load`, but
only if the FSM holds nothing yet — a member that already has state got it from
the log or a snapshot, and reading the database again would be the expensive
thing this design exists to avoid.

The ticker proposes an `mtu` entry for the next device round-robin, and does
nothing at all on a member that is not the leader. Nothing coordinates the
ticker with leadership beyond that check: an entry proposed by a node that has
just lost the leadership is refused by raft, which is the correct answer and
worth seeing in the log.

## Forming the cluster

Every node is started with its own `-id` and an identical `-peers` list, and
each bootstraps that configuration into its own empty in-memory log. No join
step, no ordering between the three commands. Log and snapshot stores are
in-memory, so a restarted node comes back with nothing and has to be brought up
by its peers — which is how the snapshot path gets exercised by running the
demo rather than only by its tests. `SnapshotThreshold` and `TrailingLogs` are
set low for the same reason.

Flags: `-id`, `-raft`, `-listen`, `-peers`, `-interval`. Raft's own logging is
turned down to `WARN` so that what the demo prints is what a reader wanted.

## Failing over

The client keeps three things across reconnects: its `receive.Graph`, the hash
it last received, and the highest sequence it has seen. On losing a connection
it moves to the next address in `-servers` and `Resume`s from the hash it holds.
The objects behind that hash were built identically on every member, so the
delta is empty or tiny — the resume costs nothing because the state is content
addressed, not because anything was coordinated.

An update whose `Sequence` is below the highest seen is **reported and not
applied**. That is what landing on a member a few entries behind looks like,
and it is the application-side job `seq` exists for. Two details follow:

- Such an update is still acknowledged, because acknowledging is about what
  arrived, not about what the application did with it.
- The hash the client resumes from is the last one it *received*, not the
  highest-sequenced one, since that is what the next server has to compute a
  delta against.

A member that has not applied the `load` yet holds no refs, so `Subscribe`
fails with the server's unknown-ref error. The client treats that as this
address not being ready, waits, and tries the next one.

## Errors

The demo has one failure it must not paper over — a restore that does not
reproduce the root the snapshot named — and it returns that from `Restore`,
which raft treats as fatal. Everything else it prints and carries on with:
proposing on a node that just lost leadership, a ref an entry names that this
member does not hold, a head that does not advance, a client's server going
away.

## Tests

In the demo module, run by its own CI step.

- **One member, two entries.** Build a member, apply a `load` and an `mtu`,
  assert the heads moved and that each sequence is the index of the entry that
  moved it.
- **Persist and restore.** Apply entries, `Persist` into a buffer, `Restore`
  into a fresh member, assert its roots equal the first member's — which is the
  cross-member agreement the whole design rests on, tested without a network.
- **An entry for a ref nobody holds** is swallowed rather than returned, since a
  member replicates entries for refs it may not hold.
- **A re-delivered entry** leaves the head where it was.

The client's failover loop is not unit-tested: it is a `main` whose interesting
behaviour is a process dying, and the README's instructions are how it is
exercised.

## Documentation

A section in the root README under the cluster material, showing the three node
commands, the client command, and what to kill to see what. The demo's own
packages carry their explanations in their doc comments; the README does not
repeat them.

CI gains a step for the new module — vet, test, build — and the tidy step gains
its `go.mod`.
