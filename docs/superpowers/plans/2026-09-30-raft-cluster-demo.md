# Raft cluster demo Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** A runnable three-node treevial cluster replicated by hashicorp's raft, and a client that survives losing the node it was talking to.

**Architecture:** A module of its own at `demo/cluster`, so `hashicorp/raft` is named in one `go.mod` and never reaches the library's dependents. A `member` package turns applied log entries into published treevial refs — one shared object store, one builder per ref, `Head.Sequence` set to the raft log index. `cmd/node` wires raft up; `cmd/client` follows one ref across members.

**Tech Stack:** Go 1.26, `github.com/hashicorp/raft` v1.8.0 with its in-memory log and snapshot stores, `github.com/zonque/treevial` through a replace directive, `demo/shared` for the value being synchronised.

**Spec:** `docs/superpowers/specs/2026-09-30-raft-cluster-demo-design.md`

## Global Constraints

- `hashicorp/raft` appears only in `demo/cluster/go.mod`. The root module's `go.mod` and `go.sum` do not change.
- No library code changes. Every treevial call the demo makes exists today.
- `Head.Sequence` is always `raft.Log.Index`, never a local counter.
- One `*objects.Store` shared by every ref; one `*structtree.Builder` per ref writing into it.
- Refs are `refs/heads/<device>/config`; the devices are `printer-7`, `sensor-3`, `valve-9`.
- Do not describe previous behaviour in comments or docs — no "used to", "always did", "before this".
- `gofmt`, `go vet` and `go test -race` clean in both modules.

## Review Focus

Five things the spec implies that no task's happy path exercises. Each has a
test in the task that owns the code.

- A `raft.Log` that is not `LogCommand` (raft replicates its own configuration entries through `Apply`) must be ignored rather than decoded. — Task 3.
- An `mtu` entry naming a ref this member does not hold must be swallowed, because a member replicates entries for every ref in the cluster. — Task 3.
- A re-delivered entry, whose index the ref has already passed, must leave the head where it is and not wake subscribers. — Task 3.
- A `Persist` that runs while entries keep being applied must still produce a pack that resolves the roots it named. — Task 4.
- A `Restore` whose rebuilt root does not equal the one the snapshot named must be an error, not a warning. — Task 4.

---

## File Structure

| file | responsibility |
|---|---|
| `demo/cluster/go.mod`, `go.sum` | the module boundary; the only mention of raft |
| `demo/cluster/member/db.go` | the dummy data store and the ref naming |
| `demo/cluster/member/command.go` | the two entries and their encoding |
| `demo/cluster/member/member.go` | refs, shared store, builders, the treevial server |
| `demo/cluster/member/fsm.go` | `Apply`, `Snapshot`, `Restore` |
| `demo/cluster/member/snapshot.go` | `Persist`, `Release` |
| `demo/cluster/member/inject.go` | the leader-only ticker |
| `demo/cluster/member/member_test.go` | applying entries |
| `demo/cluster/member/snapshot_test.go` | persist and restore |
| `demo/cluster/cmd/node/main.go` | flags, raft wiring, logging, signals |
| `demo/cluster/cmd/client/main.go` | the failover client |
| `README.md` | how to run it |
| `.github/workflows/test.yml` | a step for the new module |

---

### Task 1: The module, the dummy store, and the commands

**Files:**
- Create: `demo/cluster/go.mod`, `demo/cluster/go.sum`
- Create: `demo/cluster/member/db.go`
- Create: `demo/cluster/member/command.go`
- Test: `demo/cluster/member/db_test.go`

**Interfaces:**
- Consumes: `github.com/zonque/treevial/demo/shared`.`Config`, `Example(label string) *Config`
- Produces:
  - `member.Devices() map[string]*shared.Config` — the dummy read, a fresh value each call
  - `member.Ref(device string) string` — `refs/heads/<device>/config`
  - `member.Command{Kind string; Devices map[string]*shared.Config; Ref string; MTU int}`
  - `member.KindLoad = "load"`, `member.KindMTU = "mtu"`
  - `member.Load(devices map[string]*shared.Config) ([]byte, error)`
  - `member.SetMTU(ref string, mtu int) ([]byte, error)`
  - `member.decode(data []byte) (Command, error)`

- [ ] **Step 1: Create the module**

```bash
mkdir -p demo/cluster/member demo/cluster/cmd/node demo/cluster/cmd/client
cat > demo/cluster/go.mod <<'EOF'
module github.com/zonque/treevial-cluster-demo

go 1.26.0

require (
	github.com/go-git/go-git/v5 v5.19.2
	github.com/hashicorp/raft v1.8.0
	github.com/zonque/treevial v0.0.0
)

replace github.com/zonque/treevial => ../..
EOF
```

- [ ] **Step 2: Write `member/db.go`**

Three devices; `Devices` returns fresh `shared.Example` values so no caller can
mutate the database through the copy it was handed.

- [ ] **Step 3: Write `member/command.go`**

`Command` as in the Interfaces block, `encoding/json` both ways, and a `decode`
that reports an unknown kind rather than silently doing nothing.

- [ ] **Step 4: Write the failing test**

```go
func TestACommandSurvivesTheLog(t *testing.T) {
	data, err := member.SetMTU(member.Ref("printer-7"), 9000)
	if err != nil {
		t.Fatalf("SetMTU: %v", err)
	}

	got, err := member.Decode(data)
	if err != nil {
		t.Fatalf("Decode: %v", err)
	}
	if got.Kind != member.KindMTU || got.Ref != "refs/heads/printer-7/config" || got.MTU != 9000 {
		t.Errorf("round trip gave %+v", got)
	}
}

func TestTheDatabaseHandsOutItsOwnValues(t *testing.T) {
	first := member.Devices()
	first["printer-7"].Network.Primary.MTU = 1

	if second := member.Devices(); second["printer-7"].Network.Primary.MTU == 1 {
		t.Error("a caller mutated the database through the value it was given")
	}
}
```

- [ ] **Step 5: Run it**

Run: `cd demo/cluster && go mod tidy && go test ./member/ -run 'Command|Database' -count=1 -v`
Expected: PASS. Fix `go.sum` through `go mod tidy` if the module cache is cold.

- [ ] **Step 6: Commit**

```bash
git add demo/cluster/go.mod demo/cluster/go.sum demo/cluster/member
git commit -m "Give the cluster demo a module and a database to read"
```

---

### Task 2: A member that holds refs

**Files:**
- Create: `demo/cluster/member/member.go`
- Test: `demo/cluster/member/member_test.go`

**Interfaces:**
- Consumes: Task 1's `Ref`, `Devices`
- Produces:
  - `member.New(srv *server.Server, log *log.Logger) *Member`
  - `(*Member).Roots() map[string]plumbing.Hash` — what each ref points at
  - `(*Member).loaded() bool`
  - internal: `(*Member).load(devices map[string]*shared.Config, index uint64) error`, `(*Member).setMTU(ref string, mtu int, index uint64) error`, `(*Member).install(ref string, root plumbing.Hash, index uint64) error`

The member takes a `*server.Server` rather than making one, so a test can hand
it one that listens nowhere.

- [ ] **Step 1: Write `member/member.go`**

One `mu sync.Mutex`, one shared `*objects.Store`, `refs map[string]*refData`
where `refData` is `{config *shared.Config; builder *structtree.Builder}`, and
`index uint64` for the last entry applied. `install` publishes a ref the member
does not hold and moves the head of one it does, tolerating `ErrNotAdvancing`.

- [ ] **Step 2: Write the failing test**

```go
// quiet returns a server that holds refs and listens nowhere.
func quiet(t *testing.T) *server.Server {
	t.Helper()

	srv, err := server.New()
	if err != nil {
		t.Fatalf("server.New: %v", err)
	}
	t.Cleanup(srv.Stop)

	return srv
}

func TestLoadingPublishesEveryDeviceAtTheEntrysIndex(t *testing.T) {
	srv := quiet(t)
	m := member.New(srv, discard())

	if err := m.Apply(entry(t, 7, member.Load(member.Devices()))); err != nil {
		t.Fatalf("apply load: %v", err)
	}

	for device := range member.Devices() {
		head, held := srv.Head(member.Ref(device))
		if !held {
			t.Errorf("%s is not held", device)
			continue
		}
		if head.Hash.IsZero() {
			t.Errorf("%s is held at no hash", device)
		}
		if head.Sequence != 7 {
			t.Errorf("%s is at sequence %d, want the entry's index 7", device, head.Sequence)
		}
	}
}
```

`entry` and `discard` are helpers in the test file: `entry` builds a
`*raft.Log` with an index and a command, failing the test if encoding did; `Apply`
here is the FSM's, so this test depends on Task 3 and the two are written
together.

- [ ] **Step 3: Run it**

Run: `cd demo/cluster && go test ./member/ -run Loading -count=1 -v`
Expected: FAIL until Task 3 supplies `Apply`.

- [ ] **Step 4: Commit with Task 3**

---

### Task 3: The FSM's Apply

**Files:**
- Create: `demo/cluster/member/fsm.go`
- Modify: `demo/cluster/member/member_test.go`

**Interfaces:**
- Consumes: Task 2's `load`, `setMTU`, Task 1's `Decode`
- Produces: `(*Member).Apply(l *raft.Log) any` — returns an `error` for a
  malformed entry and `nil` otherwise. `Member` satisfies `raft.FSM` once Task 4
  adds `Snapshot` and `Restore`.

- [ ] **Step 1: Write `fsm.go`'s `Apply`**

Ignore anything that is not `raft.LogCommand`. Decode, dispatch on kind, record
`l.Index`. Log and swallow `server.ErrUnknownRef` and `server.ErrNotAdvancing`;
return anything else.

- [ ] **Step 2: Run Task 2's test**

Run: `cd demo/cluster && go test ./member/ -run Loading -count=1 -v`
Expected: PASS

- [ ] **Step 3: Write the Review Focus tests**

```go
func TestAConfigurationEntryIsNotAnApplication(t *testing.T) {
	m := member.New(quiet(t), discard())

	l := &raft.Log{Index: 1, Type: raft.LogConfiguration, Data: []byte("not a command")}
	if got := m.Apply(l); got != nil {
		t.Errorf("Apply of a configuration entry = %v, want nil", got)
	}
}

func TestAnEntryForARefThisMemberDoesNotHoldIsSwallowed(t *testing.T) {
	m := member.New(quiet(t), discard())

	if got := m.Apply(entry(t, 3, member.SetMTU(member.Ref("nobody"), 9000))); got != nil {
		t.Errorf("Apply = %v, want the unknown ref swallowed", got)
	}
}

func TestARedeliveredEntryLeavesTheHeadAlone(t *testing.T) {
	srv := quiet(t)
	m := member.New(srv, discard())

	m.Apply(entry(t, 7, member.Load(member.Devices())))
	ref := member.Ref("printer-7")

	m.Apply(entry(t, 9, member.SetMTU(ref, 9000)))
	after, _ := srv.Head(ref)

	// The same entry again, as a member catching up would see it.
	if got := m.Apply(entry(t, 9, member.SetMTU(ref, 9000))); got != nil {
		t.Errorf("Apply of a re-delivered entry = %v, want it swallowed", got)
	}

	if now, _ := srv.Head(ref); now != after {
		t.Errorf("the head moved to %+v on a re-delivered entry, want it left at %+v", now, after)
	}
}

func TestAChangeCostsOneBlobAndTheTreesAboveIt(t *testing.T) {
	srv := quiet(t)
	m := member.New(srv, discard())

	m.Apply(entry(t, 7, member.Load(member.Devices())))

	ref := member.Ref("printer-7")
	before, _ := srv.Head(ref)

	m.Apply(entry(t, 8, member.SetMTU(ref, 9000)))

	after, _ := srv.Head(ref)
	if after.Hash == before.Hash {
		t.Fatal("the head did not move")
	}
	if after.Sequence != 8 {
		t.Errorf("sequence %d, want the entry's index 8", after.Sequence)
	}

	moved, err := m.Store().SelectSince(before.Hash, after.Hash)
	if err != nil {
		t.Fatalf("SelectSince: %v", err)
	}
	// One blob, and Network/Primary, Network and the root above it.
	if len(moved) != 4 {
		t.Errorf("a one-field change moved %d objects, want 4", len(moved))
	}
}
```

- [ ] **Step 4: Run them**

Run: `cd demo/cluster && go test ./member/ -count=1 -race`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add demo/cluster/member
git commit -m "Turn a replicated entry into a published ref"
```

---

### Task 4: Snapshot and restore

**Files:**
- Create: `demo/cluster/member/snapshot.go`
- Modify: `demo/cluster/member/fsm.go`
- Test: `demo/cluster/member/snapshot_test.go`

**Interfaces:**
- Produces:
  - `(*Member).Snapshot() (raft.FSMSnapshot, error)`
  - `(*Member).Restore(r io.ReadCloser) error`
  - `(*Member).Store() *objects.Store` — for the tests and for `Persist`
  - internal `snapshot{index uint64; roots map[string]plumbing.Hash; store *objects.Store}` with `Persist(sink raft.SnapshotSink) error` and `Release()`

- [ ] **Step 1: Write `snapshot.go`**

`Snapshot` copies index, roots and the store pointer under the lock. `Persist`
writes the JSON header line, unions and sorts `SelectSince(zero, root)` over the
roots, `EncodePack`s them, and cancels the sink on any error.

- [ ] **Step 2: Write `Restore`**

Discard the refs, `LoadPack` into the member's store, and per ref `ApplySince`,
`NewBuilder`, full `Build`, compare to the root the header named, then install.

- [ ] **Step 3: Write the failing tests**

```go
// sink is the smallest raft.SnapshotSink: a buffer that remembers whether it
// was cancelled.
type sink struct {
	bytes.Buffer
	cancelled bool
}

func (s *sink) ID() string      { return "test" }
func (s *sink) Cancel() error   { s.cancelled = true; return nil }
func (s *sink) Close() error    { return nil }

func TestAMemberRestoredFromASnapshotHoldsTheSameRoots(t *testing.T) {
	first := member.New(quiet(t), discard())
	first.Apply(entry(t, 7, member.Load(member.Devices())))
	first.Apply(entry(t, 8, member.SetMTU(member.Ref("sensor-3"), 9000)))

	snap, err := first.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	var out sink
	if err := snap.Persist(&out); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	snap.Release()

	srv := quiet(t)
	second := member.New(srv, discard())

	if err := second.Restore(io.NopCloser(bytes.NewReader(out.Bytes()))); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	if got, want := second.Roots(), first.Roots(); !reflect.DeepEqual(got, want) {
		t.Errorf("the restored member holds %v, want %v", got, want)
	}

	for ref, root := range first.Roots() {
		head, held := srv.Head(ref)
		if !held {
			t.Errorf("%s was not published after the restore", ref)
			continue
		}
		if head.Hash != root {
			t.Errorf("%s is at %s, want %s", ref, head.Hash, root)
		}
		if head.Sequence != 8 {
			t.Errorf("%s is at sequence %d, want the snapshot's index 8", ref, head.Sequence)
		}
	}
}

// A restored member goes on applying entries incrementally, which is what the
// full Build in Restore buys.
func TestARestoredMemberBuildsIncrementally(t *testing.T) {
	first := member.New(quiet(t), discard())
	first.Apply(entry(t, 7, member.Load(member.Devices())))

	var out sink
	snap, _ := first.Snapshot()
	if err := snap.Persist(&out); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	second := member.New(quiet(t), discard())
	if err := second.Restore(io.NopCloser(bytes.NewReader(out.Bytes()))); err != nil {
		t.Fatalf("Restore: %v", err)
	}

	ref := member.Ref("valve-9")
	first.Apply(entry(t, 8, member.SetMTU(ref, 9000)))
	second.Apply(entry(t, 8, member.SetMTU(ref, 9000)))

	if got, want := second.Roots()[ref], first.Roots()[ref]; got != want {
		t.Errorf("after the same entry the restored member is at %s, want %s", got, want)
	}
}

// Persist runs while Apply keeps going, and must still produce a pack that
// resolves the roots it named.
func TestPersistIsSafeAgainstEntriesStillArriving(t *testing.T) {
	m := member.New(quiet(t), discard())
	m.Apply(entry(t, 7, member.Load(member.Devices())))

	snap, err := m.Snapshot()
	if err != nil {
		t.Fatalf("Snapshot: %v", err)
	}

	done := make(chan struct{})
	go func() {
		defer close(done)

		for i := uint64(8); i < 40; i++ {
			m.Apply(entry(t, i, member.SetMTU(member.Ref("printer-7"), 1500+int(i))))
		}
	}()

	var out sink
	if err := snap.Persist(&out); err != nil {
		t.Fatalf("Persist: %v", err)
	}
	<-done

	restored := member.New(quiet(t), discard())
	if err := restored.Restore(io.NopCloser(bytes.NewReader(out.Bytes()))); err != nil {
		t.Fatalf("Restore of a snapshot taken under load: %v", err)
	}
}

func TestARestoreThatDoesNotReproduceTheRootFails(t *testing.T) {
	m := member.New(quiet(t), discard())
	m.Apply(entry(t, 7, member.Load(member.Devices())))

	var out sink
	snap, _ := m.Snapshot()
	if err := snap.Persist(&out); err != nil {
		t.Fatalf("Persist: %v", err)
	}

	// Name a root the pack does not carry: the objects arrive, the walk
	// rebuilds something else, and the member says so rather than
	// publishing a head it cannot serve.
	tampered := retarget(t, out.Bytes(), member.Ref("printer-7"),
		"1111111111111111111111111111111111111111")

	if err := member.New(quiet(t), discard()).Restore(io.NopCloser(bytes.NewReader(tampered))); err == nil {
		t.Error("Restore accepted a snapshot whose root it did not reproduce")
	}
}
```

`retarget` is a test helper: it splits the header line off, rewrites one ref's
hash in the JSON, and puts the pack back.

- [ ] **Step 4: Run them**

Run: `cd demo/cluster && go test ./member/ -count=1 -race`
Expected: PASS

- [ ] **Step 5: Commit**

```bash
git add demo/cluster/member
git commit -m "Carry a member's state to its peers as a pack"
```

---

### Task 5: The node

**Files:**
- Create: `demo/cluster/member/inject.go`
- Create: `demo/cluster/cmd/node/main.go`

**Interfaces:**
- Produces:
  - `member.Proposer` — `Apply(cmd []byte, timeout time.Duration) raft.ApplyFuture`, `State() raft.RaftState`, satisfied by `*raft.Raft`
  - `(*Member).Inject(ctx context.Context, p Proposer, every time.Duration)` — the ticker
  - `(*Member).LoadOnce(p Proposer) error` — proposes a `load` if the member holds nothing
  - `(*Member).Observe(e server.Event)` — `server.Watcher`, so the node prints subscriptions

- [ ] **Step 1: Write `inject.go`**

The ticker returns immediately on a member that is not the leader. `LoadOnce`
checks `loaded()` first, so a leader elected later does not read the database
again.

- [ ] **Step 2: Write `cmd/node/main.go`**

Flags `-id`, `-raft`, `-listen`, `-peers`, `-interval`. Parse `-peers` into a
`raft.Configuration` in the order given, `BootstrapCluster` it, `NewRaft` with
`NewInmemStore` and `NewInmemSnapshotStore`, `SnapshotThreshold` and
`TrailingLogs` low, `LogLevel` `WARN`. Watch `LeaderCh` for `LoadOnce`, start
`Inject`, `srv.Watch(m)`, then `srv.Serve`. SIGINT stops the server and shuts
raft down.

- [ ] **Step 3: Build and vet**

Run: `cd demo/cluster && go vet ./... && go build ./...`
Expected: no output

- [ ] **Step 4: Run a single-node cluster by hand**

Run: `cd demo/cluster && go run ./cmd/node -id solo -raft 127.0.0.1:7001 -listen 127.0.0.1:9418 -peers solo=127.0.0.1:7001 -interval 2s`
Expected: it wins the election, loads three devices, and prints an `mtu` entry
every two seconds. Kill it.

- [ ] **Step 5: Commit**

```bash
git add demo/cluster/member demo/cluster/cmd/node
git commit -m "Run a treevial member inside a raft node"
```

---

### Task 6: The failover client

**Files:**
- Create: `demo/cluster/cmd/client/main.go`

**Interfaces:**
- Consumes: `client.Dial`, `client.Resume`, `receive.NewGraph`, Task 1's `Ref`

- [ ] **Step 1: Write `cmd/client/main.go`**

Flags `-id`, `-servers`. A `follower` struct holding the graph, the hash last
received and the highest sequence seen. An outer loop over the addresses: dial,
`Resume` from the held hash, range the updates, print each one and whether it
was applied, and on the channel closing move to the next address after a short
wait.

- [ ] **Step 2: Build and vet**

Run: `cd demo/cluster && go vet ./... && go build ./...`
Expected: no output

- [ ] **Step 3: Run the demo for real**

Three nodes and two clients, per the README section in Task 7. Kill the leader;
the client on it reconnects to another member and resumes, and the remaining
nodes elect a new leader that goes on injecting changes.

- [ ] **Step 4: Commit**

```bash
git add demo/cluster/cmd/client
git commit -m "Follow one ref across the members of a cluster"
```

---

### Task 7: The README and CI

**Files:**
- Modify: `README.md` — a section after "A ref that holds nothing"
- Modify: `README.md` — the Layout table
- Modify: `.github/workflows/test.yml`

- [ ] **Step 1: Write the README section**

`### Running it` under the cluster material: the three node commands, the client
command, the device names, and what to kill to see which behaviour. Point at
`demo/cluster` for the code and do not restate what its doc comments say.

- [ ] **Step 2: Add the Layout rows**

`demo/cluster/` — the raft cluster demo, a module of its own.

- [ ] **Step 3: Add the CI step**

A step for `demo/cluster`: `go vet ./...`, `go test -race ./...`, `go build
./...`. Add its `go.mod`/`go.sum` to the tidy step's `git diff`.

- [ ] **Step 4: Check everything**

Run: `gofmt -l . && go vet ./... && go test -count=1 -race ./... && (cd demo/cluster && go vet ./... && go test -count=1 -race ./...)`
Expected: no failures

- [ ] **Step 5: Commit**

```bash
git add README.md .github/workflows/test.yml
git commit -m "Say how to run a cluster"
```
