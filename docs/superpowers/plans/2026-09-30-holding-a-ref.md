# Holding a Ref Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Let an application hold a ref itself — front-loaded at startup, moved by log entries, restorable from a snapshot — instead of a ref existing only while somebody is subscribed to it.

**Architecture:** `objects.Store` becomes safe to read while it is appended to, gains pack import and the read side `structtree.Source` wants, and the server gains `Publish`/`Unpublish` so a ref's lifetime can belong to the application. The whole forwarding surface goes, along with the `origin=` trailer.

**Tech Stack:** Go 1.26, `github.com/go-git/go-git/v5` plumbing, pkt-line framing, standard-library testing.

**Spec:** `docs/superpowers/specs/2026-09-30-holding-a-ref-design.md`

## Global Constraints

- A ref is **published** or **provider-backed**, never both. Provider-backed behaviour is unchanged in every respect.
- `Publish` never replaces: a ref the server already holds is refused. A restore on a node that already holds the ref is `LoadPack` + `SetHead`.
- Heads always move through the existing compare-and-set, `Publish` included.
- `LoadPack` verifies every object's hash against the one the pack declared.
- The store lock is never held across a call into go-git; the view locks per object access.
- Nothing here is required: a server that publishes nothing behaves exactly as one today.
- Four sentinels, each answering one question: `ErrUnknownRef`, `ErrRefHeld`, `ErrNotPublished`, `ErrNotAdvancing`.

## Review Focus

- **An empty pack, and a pack with a truncated body.** `LoadPack` must report zero and an error respectively, not panic or half-fill a store. Task 2.
- **A pack whose trees are not in git's canonical order.** `AddTree` sorts before hashing, so such a tree would be stored under a hash its sender never used. `LoadPack` compares and refuses. Task 2.
- **`Publish` with a head of the wrong kind or a zero hash.** A sequenced head on nothing, or `Head{}` — the kind rule and the compare-and-set have to apply on the way in, before any store is installed. Task 4.
- **`Unpublish` while a push is in flight.** Closing a subscriber's connection mid-pack must end that subscription rather than wedge the goroutine holding it. Task 4.
- **A client subscribing to a ref that is neither published nor provider-backed**, on a server with no provider at all: refused with `invalid`, connection closed, no nil dereference. Task 4.

---

### Task 1: A store that is safe to read while it is written

**Files:**
- Modify: `objects/store.go` — `Store`, `NewStore`, `AddBlob`, `AddTree`, `Tree`, `EncodePack`
- Test: `objects/store_test.go`, `objects/concurrent_test.go` (create)

**Interfaces:**
- Consumes: nothing.
- Produces: no new exported names. `Store` becomes safe for concurrent reads and appends.

- [ ] **Step 1: Write the failing test**

Create `objects/concurrent_test.go`:

```go
package objects_test

import (
	"io"
	"sync"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/zonque/treevial/objects"
)

// Adding to a store while it is being read is what a server behind a consensus
// layer does continuously: an apply appends, a push encodes, and a snapshot
// walks. Adding cannot change what an existing root reaches, so all three may
// overlap — provided the store says so.
func TestAStoreMayBeReadWhileItIsAppendedTo(t *testing.T) {
	store := objects.NewStore()

	root := treeOf(t, store, "settled", 8)

	var wg sync.WaitGroup

	// The apply side: new objects, none of them under root.
	wg.Add(1)
	go func() {
		defer wg.Done()

		for i := 0; i < 200; i++ {
			treeOf(t, store, "moving", i)
		}
	}()

	// The push side: encode the settled root over and over.
	wg.Add(1)
	go func() {
		defer wg.Done()

		for i := 0; i < 200; i++ {
			hashes, err := store.SelectSince(plumbing.ZeroHash, root)
			if err != nil {
				t.Errorf("SelectSince: %v", err)

				return
			}
			if _, err := store.EncodePack(io.Discard, hashes); err != nil {
				t.Errorf("EncodePack: %v", err)

				return
			}
		}
	}()

	wg.Wait()
}

// treeOf stores one blob under a one-entry tree and returns the tree's hash.
func treeOf(t *testing.T, store *objects.Store, name string, n int) plumbing.Hash {
	t.Helper()

	blob, err := store.AddBlob([]byte{byte(n), byte(n >> 8)})
	if err != nil {
		t.Errorf("AddBlob: %v", err)

		return plumbing.ZeroHash
	}

	tree, err := store.AddTree([]object.TreeEntry{
		{Name: name, Mode: filemode.Regular, Hash: blob},
	})
	if err != nil {
		t.Errorf("AddTree: %v", err)
	}

	return tree
}
```

- [ ] **Step 2: Run it to verify it fails**

Run: `go test -race ./objects/ -run TestAStoreMayBeReadWhileItIsAppendedTo`
Expected: `WARNING: DATA RACE`, reading `memory.ObjectStorage`'s map in `EncodedObject` against a write in `SetEncodedObject`.

- [ ] **Step 3: Put the storage behind a lock**

In `objects/store.go`, give `Store` a second mutex and a view to hand go-git:

```go
type Store struct {
	storage *memory.Storage
	// objects guards storage. go-git reads it on its own account — the
	// packfile encoder and the tree decoder are both handed a storer — so
	// what they get is a view that takes this lock per access rather than
	// the storage itself.
	//
	// Reads are shared because they are what overlaps: a push encoding, a
	// snapshot walking, an apply appending. Appending cannot change what an
	// existing root reaches, which is what makes the overlap safe to allow
	// rather than something to forbid.
	objects sync.RWMutex

	// mu guards decoded, which remembers what a tree object parses to.
	mu      sync.RWMutex
	decoded map[plumbing.Hash][]object.TreeEntry
}

// view is the storage as go-git sees it: every access takes the store's lock.
// The lock is never held across a call into go-git, only inside one.
type view struct {
	storage *memory.Storage
	mu      *sync.RWMutex
}

func (v view) NewEncodedObject() plumbing.EncodedObject {
	return v.storage.NewEncodedObject()
}

func (v view) SetEncodedObject(obj plumbing.EncodedObject) (plumbing.Hash, error) {
	v.mu.Lock()
	defer v.mu.Unlock()

	return v.storage.SetEncodedObject(obj)
}

func (v view) EncodedObject(t plumbing.ObjectType, h plumbing.Hash) (plumbing.EncodedObject, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	return v.storage.EncodedObject(t, h)
}

func (v view) IterEncodedObjects(t plumbing.ObjectType) (storer.EncodedObjectIter, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	return v.storage.IterEncodedObjects(t)
}

func (v view) HasEncodedObject(h plumbing.Hash) error {
	v.mu.RLock()
	defer v.mu.RUnlock()

	return v.storage.HasEncodedObject(h)
}

func (v view) EncodedObjectSize(h plumbing.Hash) (int64, error) {
	v.mu.RLock()
	defer v.mu.RUnlock()

	return v.storage.EncodedObjectSize(h)
}

// storer returns the view to hand go-git.
func (s *Store) storer() view {
	return view{storage: s.storage, mu: &s.objects}
}
```

Add `"github.com/go-git/go-git/v5/plumbing/storer"` to the imports. Then route
every access through it: `AddBlob` and `AddTree` call
`s.storer().SetEncodedObject(obj)` and `s.storer().NewEncodedObject()`, `Tree`
calls `s.storer().EncodedObject(...)` and `object.DecodeTree(s.storer(), obj)`,
and `EncodePack` calls `packfile.NewEncoder(w, s.storer(), false)`.

- [ ] **Step 4: Run the test to verify it passes**

Run: `go test -race ./objects/ -run TestAStoreMayBeReadWhileItIsAppendedTo -count 3`
Expected: PASS, no race report.

- [ ] **Step 5: Loosen the rule the provider documentation states**

In `server/server.go`, `Provider`'s comment says a store "must not be written to
while any of them may be reading it". Replace that sentence with what is
actually true: objects may be added to a store while it is being read, because
adding cannot change what an existing root reaches; nothing can be removed,
which is why reclaiming memory means a new store rather than a pruned one.
Leave the pointer to `Server.Subscribers` for callers who want to know a ref is
quiet for their own reasons.

- [ ] **Step 6: Run everything**

Run: `go test -race ./...`
Expected: PASS.

- [ ] **Step 7: Commit**

```bash
git add objects server/server.go
git commit -m "Let a store be read while it is written"
```

---

### Task 2: Objects in, blobs out

**Files:**
- Create: `internal/packread/packread.go`
- Modify: `receive/receive.go` — `Interpret` delegates
- Modify: `objects/store.go` — `LoadPack`, `Tree`, `Blob`, `TreeObject`
- Test: `objects/loadpack_test.go` (create), `objects/store_test.go`

**Interfaces:**
- Consumes: the locked store from Task 1.
- Produces: `packread.Scan(r io.Reader, h Handler) error` and `packread.Handler`; `(*objects.Store).LoadPack(io.Reader) (int, error)`; `(*objects.Store).Tree(plumbing.Hash) ([]object.TreeEntry, bool)`; `(*objects.Store).Blob(plumbing.Hash) ([]byte, bool)`; `(*objects.Store).TreeObject(plumbing.Hash) (*object.Tree, error)`.

- [ ] **Step 1: Write the failing tests**

Create `objects/loadpack_test.go`:

```go
package objects_test

import (
	"bytes"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/zonque/treevial/objects"
)

// A store's whole graph, out through a pack and back into a store that had
// nothing. This is a raft snapshot and its restore, with the transport left
// out.
func TestAPackRoundTripsBetweenStores(t *testing.T) {
	from := objects.NewStore()

	blob, err := from.AddBlob([]byte("9000"))
	if err != nil {
		t.Fatalf("AddBlob: %v", err)
	}

	inner, err := from.AddTree([]object.TreeEntry{
		{Name: "mtu", Mode: filemode.Regular, Hash: blob},
	})
	if err != nil {
		t.Fatalf("AddTree: %v", err)
	}

	root, err := from.AddTree([]object.TreeEntry{
		{Name: "network", Mode: filemode.Dir, Hash: inner},
	})
	if err != nil {
		t.Fatalf("AddTree: %v", err)
	}

	hashes, err := from.SelectSince(plumbing.ZeroHash, root)
	if err != nil {
		t.Fatalf("SelectSince: %v", err)
	}

	var pack bytes.Buffer
	if _, err := from.EncodePack(&pack, hashes); err != nil {
		t.Fatalf("EncodePack: %v", err)
	}

	into := objects.NewStore()

	n, err := into.LoadPack(&pack)
	if err != nil {
		t.Fatalf("LoadPack: %v", err)
	}
	if n != len(hashes) {
		t.Errorf("loaded %d objects, want %d", n, len(hashes))
	}

	// The restored store reaches the same graph from the same root, which is
	// the only assertion content addressing needs.
	restored, err := into.SelectSince(plumbing.ZeroHash, root)
	if err != nil {
		t.Fatalf("SelectSince on the restored store: %v", err)
	}
	if len(restored) != len(hashes) {
		t.Errorf("restored store reaches %d objects from %s, want %d", len(restored), root, len(hashes))
	}

	if got, ok := into.Blob(blob); !ok || string(got) != "9000" {
		t.Errorf("Blob(%s) = %q, %v; want %q, true", blob, got, ok, "9000")
	}
}

func TestLoadPackReadsAnEmptyPack(t *testing.T) {
	store := objects.NewStore()

	var pack bytes.Buffer
	if _, err := store.EncodePack(&pack, nil); err != nil {
		t.Fatalf("EncodePack: %v", err)
	}

	n, err := objects.NewStore().LoadPack(&pack)
	if err != nil {
		t.Fatalf("LoadPack: %v", err)
	}
	if n != 0 {
		t.Errorf("loaded %d objects from an empty pack, want 0", n)
	}
}

func TestLoadPackRefusesATruncatedPack(t *testing.T) {
	store := objects.NewStore()

	blob, err := store.AddBlob([]byte("something long enough to be cut in half"))
	if err != nil {
		t.Fatalf("AddBlob: %v", err)
	}

	var pack bytes.Buffer
	if _, err := store.EncodePack(&pack, []plumbing.Hash{blob}); err != nil {
		t.Fatalf("EncodePack: %v", err)
	}

	cut := pack.Bytes()[:pack.Len()/2]

	if _, err := objects.NewStore().LoadPack(bytes.NewReader(cut)); err == nil {
		t.Error("LoadPack accepted a truncated pack")
	}
}

// AddTree sorts entries into git's canonical order before hashing, so a tree
// arriving in any other order would be stored under a hash its sender never
// used. That is what the check in LoadPack is for, and it is the one thing a
// pack can get wrong that its own checksum will not catch.
func TestLoadPackRefusesATreeThatIsNotInCanonicalOrder(t *testing.T) {
	// Built outside a Store, because a Store cannot store a tree in the
	// wrong order — which is exactly the assumption under test.
	storage := memory.NewStorage()

	blob := storage.NewEncodedObject()
	blob.SetType(plumbing.BlobObject)

	w, err := blob.Writer()
	if err != nil {
		t.Fatalf("Writer: %v", err)
	}
	if _, err := w.Write([]byte("1500")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	blobHash, err := storage.SetEncodedObject(blob)
	if err != nil {
		t.Fatalf("SetEncodedObject: %v", err)
	}

	// "b" before "a": a tree git would read and treevial would rename.
	tree := &object.Tree{Entries: []object.TreeEntry{
		{Name: "b", Mode: filemode.Regular, Hash: blobHash},
		{Name: "a", Mode: filemode.Regular, Hash: blobHash},
	}}

	obj := storage.NewEncodedObject()
	if err := tree.Encode(obj); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	treeHash, err := storage.SetEncodedObject(obj)
	if err != nil {
		t.Fatalf("SetEncodedObject: %v", err)
	}

	var pack bytes.Buffer
	if _, err := packfile.NewEncoder(&pack, storage, false).Encode([]plumbing.Hash{treeHash, blobHash}, 0); err != nil {
		t.Fatalf("Encode: %v", err)
	}

	_, err = objects.NewStore().LoadPack(&pack)
	if err == nil {
		t.Fatal("LoadPack accepted a tree that was not in canonical order")
	}
	if !strings.Contains(err.Error(), treeHash.String()) {
		t.Errorf("the error does not name the hash the pack used: %v", err)
	}
}
```

Add to `objects/store_test.go`:

```go
// The read side structtree.Source wants, so a whole value can be decoded
// straight out of a store.
func TestTreeAndBlobReadBackWhatWasAdded(t *testing.T) {
	store := objects.NewStore()

	blob, err := store.AddBlob([]byte("1500"))
	if err != nil {
		t.Fatalf("AddBlob: %v", err)
	}

	entries := []object.TreeEntry{{Name: "mtu", Mode: filemode.Regular, Hash: blob}}

	tree, err := store.AddTree(entries)
	if err != nil {
		t.Fatalf("AddTree: %v", err)
	}

	got, ok := store.Tree(tree)
	if !ok {
		t.Fatalf("Tree(%s) reported nothing", tree)
	}
	if len(got) != 1 || got[0].Name != "mtu" || got[0].Hash != blob {
		t.Errorf("Tree(%s) = %+v, want the one entry it was given", tree, got)
	}

	content, ok := store.Blob(blob)
	if !ok {
		t.Fatalf("Blob(%s) reported nothing", blob)
	}
	if string(content) != "1500" {
		t.Errorf("Blob(%s) = %q, want %q", blob, content, "1500")
	}

	missing := plumbing.NewHash("1111111111111111111111111111111111111111")

	if _, ok := store.Tree(missing); ok {
		t.Error("Tree reported a tree it never had")
	}
	if _, ok := store.Blob(missing); ok {
		t.Error("Blob reported a blob it never had")
	}
}
```

And, in `structtree`'s test package, the assertion that ties the two together —
add to `structtree/apply_test.go`:

```go
// A store is a Source, which is what lets a restored snapshot's objects be
// decoded back into the value they came from.
var _ structtree.Source = (*objects.Store)(nil)
```

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./objects/ ./structtree/`
Expected: compile failures — `store.LoadPack undefined`, `store.Blob undefined`, and `*objects.Store does not implement structtree.Source`.

- [ ] **Step 3: Move the pack scanner into `internal/packread`**

Create `internal/packread/packread.go` holding what `receive.Interpret` does
today: the `Handler` method set and a `Scan(r io.Reader, h Handler) error` that
drives `packfile.NewScanner`, inflating blobs and trees and refusing any other
object type. Move the body of `receive.Interpret` verbatim, renaming it `Scan`,
and keep its package comment's reasoning about why `packfile.Parser`'s Observer
is not used.

In `receive/receive.go`, `Interpret` becomes the delegation, and `Handler` keeps
its own declaration so the public shape does not move:

```go
// Interpret reads a packfile from r and hands every object to h as it is
// inflated. Only blobs and trees are expected: the sender encodes without
// deltas, and treevial transfers no commits or tags.
func Interpret(r io.Reader, h Handler) error {
	return packread.Scan(r, h)
}
```

- [ ] **Step 4: Add `LoadPack`, `Tree`, `Blob` and `TreeObject`**

In `objects/store.go`, rename `Tree` to `TreeObject` (its one internal caller is
`entries`), and add:

```go
// Tree returns the entries of the tree at h, and whether the store has it.
// This is the shape structtree.Source asks for, so a whole value can be
// decoded straight out of a store.
func (s *Store) Tree(h plumbing.Hash) ([]object.TreeEntry, bool) {
	entries, err := s.entries(h)
	if err != nil {
		return nil, false
	}

	return entries, true
}

// Blob returns the content of the blob at h, and whether the store has it. The
// slice is the caller's; nothing else holds it.
func (s *Store) Blob(h plumbing.Hash) ([]byte, bool) {
	obj, err := s.storer().EncodedObject(plumbing.BlobObject, h)
	if err != nil {
		return nil, false
	}

	r, err := obj.Reader()
	if err != nil {
		return nil, false
	}
	defer r.Close()

	content, err := io.ReadAll(r)
	if err != nil {
		return nil, false
	}

	return content, true
}

// LoadPack adds every object in a packfile to the store and returns how many.
//
// This is the receiving half of [Store.EncodePack]: together they move a whole
// graph from one store to another, which is what a snapshot and its restore
// are. Nothing is assumed about the order objects arrive in — a tree may be
// stored before the objects beneath it, since storing one only records its
// entries.
//
// Every object is checked against the name the pack gave it. Content
// addressing makes that free, and it turns a foreign or corrupt pack into a
// refusal rather than a store that disagrees with its own hashes.
func (s *Store) LoadPack(r io.Reader) (int, error) {
	l := &loader{store: s}

	if err := packread.Scan(r, l); err != nil {
		return l.loaded, err
	}

	return l.loaded, nil
}

// loader adds to a store what a pack carries.
type loader struct {
	store  *Store
	loaded int
}

func (l *loader) OnPackHeader(uint32) error { return nil }

func (l *loader) OnBlob(h plumbing.Hash, content []byte) error {
	// The handler's content is reused after the call returns, and AddBlob
	// copies it into the object it stores.
	got, err := l.store.AddBlob(content)
	if err != nil {
		return err
	}

	return l.check(h, got)
}

func (l *loader) OnTree(h plumbing.Hash, entries []object.TreeEntry) error {
	got, err := l.store.AddTree(entries)
	if err != nil {
		return err
	}

	return l.check(h, got)
}

func (l *loader) OnPackFooter(plumbing.Hash) error { return nil }

// check confirms an object landed at the hash the pack named it by.
func (l *loader) check(want, got plumbing.Hash) error {
	if got != want {
		return fmt.Errorf("pack says %s but its bytes hash to %s", want, got)
	}

	l.loaded++

	return nil
}
```

Add `"io"` and the `packread` import to `objects/store.go`.

- [ ] **Step 5: Run the tests to verify they pass**

Run: `go test -race ./objects/ ./structtree/ ./receive/`
Expected: PASS.

- [ ] **Step 6: Write the restore recipe as a test**

Add to `structtree/apply_test.go` — the end-to-end claim the whole design rests
on, in the package that owns both halves:

```go
// The restore a raft snapshot performs: objects in, the Go value out of them,
// one full rebuild, and a root that has to match what the snapshot named.
func TestAValueSurvivesAStoreRoundTrip(t *testing.T) {
	from := objects.NewStore()

	original := &Config{Name: "printer-7", MTU: 9000, Tags: []string{"a", "b"}}

	builder, err := structtree.NewBuilder(from, original)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	root, err := builder.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	hashes, err := from.SelectSince(plumbing.ZeroHash, root)
	if err != nil {
		t.Fatalf("SelectSince: %v", err)
	}

	var pack bytes.Buffer
	if _, err := from.EncodePack(&pack, hashes); err != nil {
		t.Fatalf("EncodePack: %v", err)
	}

	// The restoring side has the pack, the root and nothing else.
	into := objects.NewStore()
	if _, err := into.LoadPack(&pack); err != nil {
		t.Fatalf("LoadPack: %v", err)
	}

	restored := &Config{}
	if err := structtree.ApplySince(restored, into, plumbing.ZeroHash, root); err != nil {
		t.Fatalf("ApplySince: %v", err)
	}

	rebuilt, err := structtree.NewBuilder(into, restored)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	got, err := rebuilt.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	if got != root {
		t.Errorf("the restored value rebuilt to %s, want the %s the snapshot named", got, root)
	}
}
```

Use whatever struct type that file's existing tests use rather than declaring a
new `Config`, and match its field names.

- [ ] **Step 7: Run it, then everything**

Run: `go test -race ./structtree/ -run RoundTrip -v` then `go test -race ./...`
Expected: PASS.

- [ ] **Step 8: Commit**

```bash
git add internal/packread objects receive structtree
git commit -m "Let a whole graph move from one store to another"
```

---

### Task 3: Remove forwarding, and the origin with it

**Files:**
- Modify: `server/server.go` — delete `Forwarder`, `ForwarderFunc`, `Push`, `Pack`, `Server.Forward`, `Server.forward`, `Server.fetch`, `sendPack`, the `forwarder` field, and the forwarding branch of `push`
- Modify: `internal/wire/wire.go` — `ServerMessage.OriginID`, `WriteUpdate`'s origin parameter, the `origin` trailer
- Modify: `client/client.go` — `Update.OriginID`
- Delete: `internal/e2e/forward_test.go`
- Modify: `internal/wire/wire_test.go`, `internal/e2e/*_test.go`, `examples/consumer/serverside/serverside.go`, `examples/consumer/clientside/clientside.go`
- Test: the existing suites, minus what they no longer describe

**Interfaces:**
- Consumes: nothing.
- Produces: `func (c *wire.Conn) WriteUpdate(hash plumbing.Hash, objects int, seq uint64) error`.

- [ ] **Step 1: Delete the forwarding surface**

In `server/server.go` remove the `Forwarder` and `ForwarderFunc` declarations,
the `Push` and `Pack` types, `Server.Forward`, `Server.forward`, `Server.fetch`,
`sendPack` and the `forwarder` field. `push` loses its `fetch` branch and
becomes the local path alone:

```go
func (s *Server) push(conn *wire.Conn, c *subscriber, head Head) error {
	missing, err := c.state.store.SelectSince(c.held(), head.Hash)
	if err != nil {
		return treevial.Errorf(treevial.CodeInvalid, "objects since %s: %v", c.held(), err)
	}

	if err := conn.WriteUpdate(head.Hash, len(missing), head.Sequence); err != nil {
		return err
	}

	w := conn.PackWriter()

	if len(missing) > 0 {
		if _, err := c.state.store.EncodePack(w, missing); err != nil {
			return treevial.Errorf(treevial.CodeInternal, "encode pack: %v", err)
		}
	}

	return w.Close()
}
```

The context goes with it. It existed so that a fetch on behalf of a client that
had hung up could be cancelled, and nothing else ever consumed it: remove the
`ctx` parameter from `push` and from `serve`, the inner `context.WithCancel`
and its `hungUp` calls, and the `context.WithCancel` in `handle`. The read side
still notices a client going away — that is what `recvErr` is — so nothing is
lost but the plumbing. Drop `"context"` from the imports if nothing else uses
it.

The package comment loses its paragraph about a server not owning what it
serves.

- [ ] **Step 2: Remove the origin from the wire and the client**

`internal/wire/wire.go`: drop `ServerMessage.OriginID`, drop the `origin` case
from `parseTrailers` (so `origin=` joins every other unknown key in being
refused), and make `WriteUpdate` take `(hash, objects, seq)`.

`client/client.go`: drop `Update.OriginID` and its line in `consume`'s literal,
and the sentence about it from the package comment.

- [ ] **Step 3: Bring the tests and the consumer example along**

Delete `internal/e2e/forward_test.go` whole — `elsewhere`, `forwarder`,
`stubProvider` and all. Check what else uses those: `grep -rn 'stubProvider\|newElsewhere\|forwarder{' internal/e2e/`, and move anything still needed into `harness_test.go`.

In `internal/wire/wire_test.go`: `WriteUpdate` calls lose their origin
argument; the trailer table's `origin=` rows become one row asserting that
`origin=node-5` is refused as an unknown key; `TestATrailerValueMayContainAnEqualsSign`
goes, since no trailer value can contain one any more — replace it with a
`seq=9=8` row in the refusal table.

In `examples/consumer`: remove the `Forwarder`, `ForwarderFunc`, `Push` and
`Pack` pins and `update.OriginID`; add `(*objects.Store).LoadPack`,
`(*objects.Store).Tree`, `(*objects.Store).Blob`,
`(*objects.Store).TreeObject`.

- [ ] **Step 4: Run everything**

Run: `go build ./... && go vet ./... && go test -race ./...`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add -A server client internal examples
git commit -m "Stop fetching a ref's objects from somewhere else"
```

---

### Task 4: Publish, and a provider that is optional

**Files:**
- Modify: `server/server.go` — `New`, `WithProvider`, `Publish`, `Unpublish`, the sentinels, `refState`, `living`, `connect`, `disconnect`, `Subscribers`, `prepare`
- Modify: `internal/e2e/harness_test.go`, `server/server_test.go`, `demo/cmd/server/main.go`, `examples/consumer/serverside/serverside.go`
- Test: `server/publish_test.go` (create), `internal/e2e/publish_test.go` (create)

**Interfaces:**
- Consumes: `objects.Store` from Tasks 1 and 2; `Head` and `moveHead` as they stand.
- Produces: `func New(opts ...Option) (*Server, error)`; `func WithProvider(p Provider) Option`; `func (s *Server) Publish(ref string, store *objects.Store, head Head) error`; `func (s *Server) Unpublish(ref string) error`; `ErrUnknownRef`, `ErrRefHeld`, `ErrNotPublished`, `ErrNotAdvancing`.

- [ ] **Step 1: Write the failing tests**

Create `server/publish_test.go`:

```go
package server_test

import (
	"errors"
	"testing"

	"github.com/zonque/treevial/objects"
	"github.com/zonque/treevial/server"
)

const someRef = "refs/heads/printer-7/config"

func TestAServerNeedsNoProvider(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Publish(someRef, objects.NewStore(), server.Head{Hash: someHash, Sequence: 1}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if got := srv.Head(someRef); got.Sequence != 1 || got.Hash != someHash {
		t.Errorf("Head() = %+v, want the published head", got)
	}
}

// The point of publishing: the ref exists because this node holds it, so its
// head moves whether or not anybody is connected.
func TestAPublishedRefMovesWithNobodyConnected(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Publish(someRef, objects.NewStore(), server.Head{Hash: someHash, Sequence: 1}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	next := server.Head{Hash: otherHash, Sequence: 2}
	if err := srv.SetHead(someRef, next); err != nil {
		t.Errorf("SetHead on a published ref: %v", err)
	}
	if got := srv.Head(someRef); got != next {
		t.Errorf("Head() = %+v, want %+v", got, next)
	}
}

func TestPublishRefusesARefTheServerAlreadyHolds(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	head := server.Head{Hash: someHash, Sequence: 1}
	if err := srv.Publish(someRef, objects.NewStore(), head); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	if err := srv.Publish(someRef, objects.NewStore(), server.Head{Hash: otherHash, Sequence: 2}); !errors.Is(err, server.ErrRefHeld) {
		t.Errorf("a second Publish = %v, want ErrRefHeld", err)
	}
}

// A ref may be published unsequenced, exactly as one may be prepared that way.
func TestARefMayBePublishedUnsequenced(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Publish(someRef, objects.NewStore(), server.Head{Hash: someHash}); err != nil {
		t.Fatalf("publishing an unsequenced ref: %v", err)
	}

	if err := srv.Unpublish(someRef); err != nil {
		t.Fatalf("Unpublish: %v", err)
	}
}

// A refused Publish leaves nothing behind, so the ref is free for the next
// attempt rather than half-held by the one that failed.
func TestARefusedPublishLeavesTheRefUnheld(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Publish(someRef, nil, server.Head{Hash: someHash, Sequence: 1}); err == nil {
		t.Fatal("Publish accepted a nil store")
	}

	if got := srv.Head(someRef); got != (server.Head{}) {
		t.Errorf("Head() = %+v after a refused Publish, want the zero Head", got)
	}

	if err := srv.Publish(someRef, objects.NewStore(), server.Head{Hash: someHash, Sequence: 1}); err != nil {
		t.Errorf("Publish after a refused one: %v", err)
	}
}

func TestUnpublishRefusesWhatItDoesNotHold(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Unpublish(someRef); !errors.Is(err, server.ErrUnknownRef) {
		t.Errorf("Unpublish of an unheld ref = %v, want ErrUnknownRef", err)
	}
}

func TestPublishRefusesAnUnusableRef(t *testing.T) {
	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := srv.Publish("not-a-ref", objects.NewStore(), server.Head{Hash: someHash, Sequence: 1}); err == nil {
		t.Error("Publish accepted a ref name the protocol would refuse")
	}
}


```

Add `var otherHash = plumbing.NewHash("30e5ce8082820717b3fb5fec3e962c1d62103e14")` beside `someHash` in `server/server_test.go`.

Create `internal/e2e/publish_test.go`:

```go
package e2e

import (
	"context"
	"errors"
	"net"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/zonque/treevial/client"
	"github.com/zonque/treevial/demo/shared"
	"github.com/zonque/treevial/objects"
	"github.com/zonque/treevial/receive"
	"github.com/zonque/treevial/server"
	"github.com/zonque/treevial/structtree"
)

// node is a member holding one ref of its own: the value, its store, the
// builder that keeps the two in step, and the sequence its log is at. No
// provider — the ref exists because this node holds it.
type node struct {
	t       *testing.T
	srv     *server.Server
	addr    string
	config  *shared.Config
	store   *objects.Store
	builder *structtree.Builder
	seq     uint64
}

func newNode(t *testing.T, ref string) *node {
	t.Helper()

	n := &node{t: t, config: shared.Example(ref), store: objects.NewStore(), seq: 1}

	builder, err := structtree.NewBuilder(n.store, n.config)
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}
	n.builder = builder

	root, err := builder.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	srv, err := server.New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	n.srv = srv

	if err := srv.Publish(ref, n.store, server.Head{Hash: root, Sequence: n.seq}); err != nil {
		t.Fatalf("Publish: %v", err)
	}

	n.addr = serve(t, srv)

	return n
}

// apply is one log entry: change a field, rebuild the path to it, move the ref.
func (n *node) apply(ref string, mtu int) server.Head {
	n.t.Helper()

	n.config.Network.Primary.MTU = mtu

	root, err := n.builder.Build(&n.config.Network.Primary.MTU)
	if err != nil {
		n.t.Fatalf("Build: %v", err)
	}

	n.seq++
	head := server.Head{Hash: root, Sequence: n.seq}

	if err := n.srv.SetHead(ref, head); err != nil {
		n.t.Fatalf("SetHead: %v", err)
	}

	return head
}

// A client following a published ref across several applies, with the ref
// having existed before it arrived and no provider anywhere.
func TestAClientFollowsAPublishedRef(t *testing.T) {
	n := newNode(t, refA)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, updates := dial(t, ctx, n.addr, refA)

	first := nextUpdate(t, updates)
	if first.Sequence != 1 {
		t.Errorf("first update carried sequence %d, want the published 1", first.Sequence)
	}
	waitForSync(t, n.srv, refA, first.Hash)

	for _, mtu := range []int{4000, 9000} {
		head := n.apply(refA, mtu)

		u := followTo(t, updates, head)
		if u.Sequence != head.Sequence {
			t.Errorf("update carried sequence %d, want %d", u.Sequence, head.Sequence)
		}
		waitForSync(t, n.srv, refA, head.Hash)
	}
}

// A ref nobody holds is refused, on a server with no provider to ask.
func TestSubscribingToARefNobodyHoldsIsRefused(t *testing.T) {
	n := newNode(t, refA)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	c, err := client.Dial(ctx, n.addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer c.Close()

	updates, err := c.Subscribe(ctx, refB)
	if err != nil {
		t.Fatalf("Subscribe: %v", err)
	}

	if _, ok := <-updates; ok {
		t.Fatal("a ref the server does not hold was served")
	}
	if got := treevial.CodeOf(c.Err()); got != treevial.CodeInvalid {
		t.Errorf("code = %s, want %s", got, treevial.CodeInvalid)
	}
}

// Unpublishing says the node no longer holds the objects its subscribers are
// being served from, so their subscriptions end rather than following a ref
// that cannot be pushed.
func TestUnpublishEndsTheSubscriptions(t *testing.T) {
	n := newNode(t, refA)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	_, updates := dial(t, ctx, n.addr, refA)
	first := nextUpdate(t, updates)
	waitForSync(t, n.srv, refA, first.Hash)

	if err := n.srv.Unpublish(refA); err != nil {
		t.Fatalf("Unpublish: %v", err)
	}

	select {
	case _, ok := <-updates:
		if ok {
			t.Error("an unpublished ref pushed an update")
		}
	case <-time.After(10 * time.Second):
		t.Error("the subscription outlived the ref it was following")
	}

	if got := n.srv.Head(refA); got != (server.Head{}) {
		t.Errorf("Head() = %+v after Unpublish, want the zero Head", got)
	}
}

// The cluster claim, end to end: two members build the same state from the same
// data, so a client synced from one resumes onto the other and is served
// incrementally there rather than resynchronised whole.
func TestAClientResumesOntoAnotherMember(t *testing.T) {
	first := newNode(t, refA)
	second := newNode(t, refA)

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	graph := receive.NewGraph()

	one, err := client.Dial(ctx, first.addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}

	updates, err := one.Resume(ctx, refA, plumbing.ZeroHash, graph)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	u := nextUpdate(t, updates)

	// Both members apply the same entry, so both reach the same head.
	head := first.apply(refA, 9000)
	if other := second.apply(refA, 9000); other != head {
		t.Fatalf("the two members built different heads: %+v and %+v", head, other)
	}

	u = followTo(t, updates, head)

	if err := one.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Onto the other member, declaring what it already holds.
	two, err := client.Dial(ctx, second.addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer two.Close()

	resumed, err := two.Resume(ctx, refA, u.Hash, graph)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}

	moved := second.apply(refA, 1500)

	next := followTo(t, resumed, moved)
	if next.ObjectCount == 0 {
		t.Error("the resumed subscription was sent nothing for a move")
	}
	if next.ObjectCount > 8 {
		t.Errorf("the resumed subscription was sent %d objects for one field, want a handful", next.ObjectCount)
	}
}
```

Add `"github.com/zonque/treevial"` to that file's imports for `treevial.CodeOf`.

- [ ] **Step 2: Run them to verify they fail**

Run: `go test ./server/ ./internal/e2e/`
Expected: compile failures — `server.New()` takes an argument, `Publish`,
`Unpublish`, `ErrRefHeld`, `ErrNotPublished` and `ErrUnknownRef` all undefined.

- [ ] **Step 3: Make the provider an option**

In `server/server.go`:

```go
// New returns a server that serves the refs it is given.
//
// With no [WithProvider], it serves only what [Server.Publish] has given it:
// refs the application holds itself, whose lifetime is the application's and
// which need no subscriber to exist. With a provider, a ref the application
// has not published is prepared when its first client subscribes and released
// after its last one leaves.
func New(opts ...Option) (*Server, error) {
	s := &Server{
		refs:  map[string]*refState{},
		conns: map[*wire.Conn]struct{}{},
	}

	for _, opt := range opts {
		if err := opt(s); err != nil {
			return nil, err
		}
	}

	return s, nil
}

// WithProvider gives the server a provider to ask for the objects behind a ref
// no client has published, when its first client subscribes.
func WithProvider(p Provider) Option {
	return func(s *Server) error {
		if p == nil {
			return treevial.Errorf(treevial.CodeInvalid, "a nil provider")
		}

		s.provider = p

		return nil
	}
}
```

Rename `ErrNoSubscribers` to `ErrUnknownRef` and add the other two:

```go
var (
	// ErrUnknownRef is reported for a ref this server does not hold: one
	// nobody has published and nobody is subscribed to.
	ErrUnknownRef = errors.New("treevial/server: this server does not hold that ref")
	// ErrRefHeld is reported by Publish for a ref the server already holds,
	// whether published or prepared for a subscriber.
	ErrRefHeld = errors.New("treevial/server: this server already holds that ref")
	// ErrNotPublished is reported by Unpublish for a ref the server holds
	// through a provider, whose lifetime is not the caller's to end.
	ErrNotPublished = errors.New("treevial/server: that ref was not published")
	// ErrNotAdvancing is reported for a head that does not move its ref.
	ErrNotAdvancing = errors.New("treevial/server: head does not advance")
)
```

- [ ] **Step 4: Publish and Unpublish**

`refState` gains `published bool`. A published entry is created ready:

```go
// Publish gives the server a ref the application holds itself, with the objects
// behind it and the head it points at.
//
// The ref then exists because this node holds it: it needs no subscriber, it
// outlives every subscription, and [Server.SetHead] moves it whether or not
// anybody is connected. A client that subscribes joins what is already there.
// Neither [Provider.Prepare] nor [Provider.Release] is called for it.
//
// Publishing does not replace. A ref the server already holds is refused, so
// there is no moment at which a subscriber's acknowledged tree stops existing
// underneath it. Loading more objects into the store a ref already has and
// moving its head with SetHead is how a ref takes on new state — a snapshot's
// restore included. Reclaiming what the store no longer needs is Unpublish and
// then Publish with a new one, which costs that ref's subscribers a reconnect.
//
// The head goes in through the same rule as SetHead's: a ref starts out
// sequenced or unsequenced by what is given here, and [ErrNotAdvancing] is
// reported for a head that cannot move it.
func (s *Server) Publish(ref string, store *objects.Store, head Head) error {
	if err := treevial.ValidateRef(ref); err != nil {
		return treevial.Errorf(treevial.CodeInvalid, "%v", err)
	}

	if store == nil {
		return treevial.Errorf(treevial.CodeInvalid, "publish %q: a nil store", ref)
	}

	st := newRefState()
	st.published = true
	st.store = store
	st.prepared = true

	s.mu.Lock()
	if _, held := s.refs[ref]; held {
		s.mu.Unlock()

		return fmt.Errorf("publish %q: %w", ref, ErrRefHeld)
	}
	s.refs[ref] = st
	s.mu.Unlock()

	// Checked after the entry is in place so that nothing else can take the
	// ref in between, and undone rather than left behind if it is refused.
	if _, err := st.moveHead(head); err != nil {
		s.forget(ref, st)

		return fmt.Errorf("publish %q: %w", ref, err)
	}

	close(st.ready)

	return nil
}

// Unpublish gives up a ref the application published, and ends the
// subscriptions to it: the node is saying it no longer holds the objects those
// subscribers are being served from, so leaving them following it would leave
// them following something that can never be pushed.
func (s *Server) Unpublish(ref string) error {
	s.mu.Lock()
	st, held := s.refs[ref]

	if !held {
		s.mu.Unlock()

		return fmt.Errorf("unpublish %q: %w", ref, ErrUnknownRef)
	}
	if !st.published {
		s.mu.Unlock()

		return fmt.Errorf("unpublish %q: %w", ref, ErrNotPublished)
	}

	delete(s.refs, ref)

	conns := make([]*wire.Conn, 0, len(st.members))
	for c := range st.members {
		conns = append(conns, c.conn)
	}
	s.mu.Unlock()

	for _, conn := range conns {
		conn.Close()
	}

	return nil
}
```

`moveHead` on a fresh entry always installs, so `Publish`'s only refusal from
it is a kind mismatch — which cannot happen on an entry nobody has touched.
Keep the check anyway: it costs nothing and it means `Publish` and `SetHead`
share one rule rather than two.

- [ ] **Step 5: Teach the ref lifecycle about published refs**

- `living`: a published entry is live (it is never retiring).
- `connect`: if the joined entry is published, skip `prepare` entirely — the
  entry is already ready. If the ref is not held and there is no provider,
  refuse with `treevial.Errorf(treevial.CodeInvalid, "this server does not serve %q", ref)`.
- `disconnect`: a published entry is never retired and its provider is never
  called; the subscriber simply leaves the member list and the entry stays.
- `Subscribers`: unchanged — a published entry has `prepared` true and a closed
  `ready`.
- `SetHead`: `ErrUnknownRef` instead of `ErrNoSubscribers`; a published ref with
  no members wakes nobody and returns nil.

- [ ] **Step 6: Run the tests to verify they pass**

Run: `go test -race ./server/ ./internal/e2e/`
Expected: PASS.

- [ ] **Step 7: Bring the callers along**

`internal/e2e/harness_test.go` and `server/server_test.go`:
`server.New(provider)` becomes `server.New(server.WithProvider(provider))`, and
`ErrNoSubscribers` becomes `ErrUnknownRef`. Same in
`demo/cmd/server/main.go` and `examples/consumer/serverside/serverside.go`,
which also pins `New`'s new signature, `WithProvider`, `Publish`, `Unpublish`
and the four sentinels.

- [ ] **Step 8: Run everything**

Run: `go build ./... && go vet ./... && go test -race ./...`
Expected: PASS.

- [ ] **Step 9: Commit**

```bash
git add -A server internal demo examples
git commit -m "Let an application hold a ref of its own"
```

---

### Task 5: Say what a member does

**Files:**
- Modify: `README.md` — remove the forwarding section, add one on holding a ref
- Modify: `PROTOCOL.md` — the origin trailer and the exchange
- Modify: `server/server.go`, `objects/store.go` — package docs

**Interfaces:**
- Consumes: everything above. Produces: no code.

- [ ] **Step 1: Replace the forwarding section in the README**

Delete "Serving a ref this server does not own" whole, along with the pointer
to it added to the previous section. In its place, a section on holding a ref
the application owns, covering: `Publish`/`Unpublish` and that a published ref
needs no subscriber; that a provider is now an option and what each of the two
lifetimes is for; the FSM table from the spec; the restore recipe, both the
publishing and the `SetHead` form; and the reclaiming trade stated plainly.

Include the sentence that the whole arrangement rests on: every member builds
its own objects from the same replicated data, and determinism makes the hashes
agree, so no objects need to cross between members while the cluster runs.

- [ ] **Step 2: Update the API table and the store's row**

The `server` row gains `Publish`, `Unpublish`, `WithProvider`; the `objects`
row gains `LoadPack`. Drop `Forwarder` from the `server` row.

- [ ] **Step 3: Remove the origin from PROTOCOL.md**

The trailer table keeps `seq` alone; the paragraph on `origin` goes, and the
sentence about a value containing `=` goes with it, since no value can any
more. The named-server exchange keeps `seq=98` and `seq=99` and loses
`origin=node-5`, so its two lines become `003e` and `0042` — verify both:

```bash
printf 'update 35ae729ecbb6c621dc5bc6ac2d8efec6f83c2805 17 seq=98\n' | wc -c   # 58 -> 003e
printf 'update 30e5ce8082820717b3fb5fec3e962c1d62103e14 4 seq=99\n' | wc -c    # 57 -> 003d
```

Use what those print rather than the numbers written here, and redo the byte
arithmetic beneath the exchange from them.

- [ ] **Step 4: Package docs**

`server`: the comment loses its paragraph on not owning what it serves and
gains one on the two lifetimes a ref can have. `objects`: the comment says the
store moves a whole graph in and out, and that it may be read while it is
appended to.

- [ ] **Step 5: Check the docs against the code**

Run: `go doc ./server | head -40`, `go doc ./objects Store`, then
`go build ./... && go test -race ./...`
Expected: PASS, with no stale mention of forwarding or origins.

Run: `grep -rn 'Forward\|OriginID\|origin=' --include='*.go' --include='*.md' .`
Expected: no hits outside `docs/`.

- [ ] **Step 6: Commit**

```bash
git add -A README.md PROTOCOL.md server objects
git commit -m "Say what a member holds"
```
