# Head Sequence Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Carry an optional, monotonically increasing ordinal with a ref's head, so that an application running several treevial clients behind a consensus layer can tell which of two arriving heads supersedes the other.

**Architecture:** The `update` line's optional fields become named `key=value` trailers (`seq=`, `origin=`), replacing the positional origin field. A ref's head becomes `server.Head{Hash, Sequence}` on every interface that carries it, and the server moves a sequenced ref's head only when the sequence advances. The client reports the ordinal on each `Update` and does nothing else with it.

**Tech Stack:** Go 1.26, `github.com/go-git/go-git/v5` plumbing, pkt-line framing, standard-library testing.

**Spec:** `docs/superpowers/specs/2026-09-30-head-sequence-design.md`

## Global Constraints

- The wire format **breaks**: `update <hash> <count> <origin-id>` positional form is not accepted. There are no release tags; nothing is owed compatibility.
- Trailers are strict: unknown key, duplicate key, empty value, and `seq=0` are all malformed lines.
- `Sequence == 0` means "unsequenced" everywhere in Go and is never written to the wire.
- A ref is sequenced or unsequenced; the kind is fixed by whichever of `Prepare` and `SetHead` installs a head first, and a later disagreement is refused.
- An unsequenced ref keeps today's behaviour exactly: `SetHead` is unconditional and always wakes subscribers.
- `Subscription.Synced` stays a `plumbing.Hash`. `server.Pack` is untouched.
- No client-side filtering, no option, no new `Client` state. No new demo; the demo changes only as far as it must to compile.
- Prose in `README.md` is a transcript of the *unsequenced* demo, so its byte counts stay correct. Only `PROTOCOL.md`'s named-server/forwarded exchange changes.

## Review Focus

- **A trailer value containing `=`.** `ValidateServerID` permits `=`, so `origin=a=b` is a legal origin named `a=b`. Split on the *first* `=` only. Pinned in Task 1.
- **The `uint64` ceiling.** `seq=18446744073709551615` parses; `seq=18446744073709551616` is out of range and must be a malformed line, not a silently clamped `MaxUint64`. Pinned in Task 1.
- **Non-canonical decimals.** `strconv.ParseUint` refuses `+98`, `-1`, ` 98`, `0x5`, `9_8` and accepts `098` as 98 — the same leniency the object count already has via `Atoi`. Pin the behaviour so it is decided rather than accidental. Task 1.
- **A refused `SetHead` must not wake anybody.** A non-advancing head that still woke subscribers would push a zero-object update at a sequence already reported, on every apply the FSM makes for a ref that did not move. Pinned in Task 3.
- **A kind mismatch inside the `Prepare` window.** A sequenced `SetHead` landing on a ref whose provider then returns an unsequenced head must fail the preparation loudly, not leave a ref whose ordering is undefined. Pinned in Task 3.

---

### Task 1: Named trailers on the `update` line

**Files:**
- Modify: `internal/wire/wire.go` — `ServerMessage` (lines 91-103), `WriteUpdate` (lines 225-232), the `update` case of the parser (lines 329-358)
- Modify: `server/server.go:1000` and `server/server.go:1073` — the two `WriteUpdate` call sites, passing `0` for now so the tree builds
- Test: `internal/wire/wire_test.go`

**Interfaces:**
- Consumes: nothing.
- Produces: `wire.ServerMessage.Sequence uint64`; `func (c *Conn) WriteUpdate(hash plumbing.Hash, objects int, seq uint64, origin string) error`.

- [ ] **Step 1: Write the failing tests**

Add to `internal/wire/wire_test.go`:

```go
func TestAnUpdateCarriesItsOptionalTrailers(t *testing.T) {
	for _, tc := range []struct {
		name   string
		seq    uint64
		origin string
	}{
		{"neither", 0, ""},
		{"sequenced", 98, ""},
		{"forwarded", 0, "node-5"},
		{"both", 98, "node-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, server := pair(t)

			writing(t, func() error { return server.WriteUpdate(someHash, 17, tc.seq, tc.origin) })

			msg, err := client.ReadServerMessage()
			if err != nil {
				t.Fatalf("ReadServerMessage: %v", err)
			}

			if msg.Type != wire.Update {
				t.Errorf("type = %v, want Update", msg.Type)
			}
			if msg.Hash != someHash {
				t.Errorf("Hash = %s, want %s", msg.Hash, someHash)
			}
			if msg.ObjectCount != 17 {
				t.Errorf("ObjectCount = %d, want 17", msg.ObjectCount)
			}
			if msg.Sequence != tc.seq {
				t.Errorf("Sequence = %d, want %d", msg.Sequence, tc.seq)
			}
			if msg.OriginID != tc.origin {
				t.Errorf("OriginID = %q, want %q", msg.OriginID, tc.origin)
			}
		})
	}
}

// Trailers are named, so their order on the line carries no meaning.
func TestUpdateTrailersAreOrderIndependent(t *testing.T) {
	client, server := pair(t)

	writing(t, func() error {
		return server.WriteLine("update " + someHash.String() + " 4 origin=node-5 seq=98")
	})

	msg, err := client.ReadServerMessage()
	if err != nil {
		t.Fatalf("ReadServerMessage: %v", err)
	}
	if msg.Sequence != 98 || msg.OriginID != "node-5" {
		t.Errorf("got seq %d origin %q, want 98 and node-5", msg.Sequence, msg.OriginID)
	}
}

// A server ID may contain '=', so only the first one separates key from value.
func TestATrailerValueMayContainAnEqualsSign(t *testing.T) {
	client, server := pair(t)

	writing(t, func() error { return server.WriteUpdate(someHash, 4, 0, "a=b") })

	msg, err := client.ReadServerMessage()
	if err != nil {
		t.Fatalf("ReadServerMessage: %v", err)
	}
	if msg.OriginID != "a=b" {
		t.Errorf("OriginID = %q, want %q", msg.OriginID, "a=b")
	}
}

func TestTheLargestSequenceSurvivesTheRoundTrip(t *testing.T) {
	client, server := pair(t)

	writing(t, func() error { return server.WriteUpdate(someHash, 4, math.MaxUint64, "") })

	msg, err := client.ReadServerMessage()
	if err != nil {
		t.Fatalf("ReadServerMessage: %v", err)
	}
	if msg.Sequence != math.MaxUint64 {
		t.Errorf("Sequence = %d, want %d", msg.Sequence, uint64(math.MaxUint64))
	}
}

func TestMalformedUpdateTrailersAreRefused(t *testing.T) {
	for _, line := range []string{
		"update " + someHash.String() + " 4 seq=98 seq=99",          // duplicate key
		"update " + someHash.String() + " 4 origin=a origin=b",       // duplicate key
		"update " + someHash.String() + " 4 what=98",                 // unknown key
		"update " + someHash.String() + " 4 node-5",                  // the old positional form
		"update " + someHash.String() + " 4 seq=",                    // empty value
		"update " + someHash.String() + " 4 origin=",                 // empty value
		"update " + someHash.String() + " 4 seq=0",                   // absent is how unsequenced is said
		"update " + someHash.String() + " 4 seq=+98",                 // not canonical decimal
		"update " + someHash.String() + " 4 seq=-1",                  // not a uint64
		"update " + someHash.String() + " 4 seq=0x5",                 // not decimal
		"update " + someHash.String() + " 4 seq=9_8",                 // not decimal
		"update " + someHash.String() + " 4 seq=18446744073709551616", // past the uint64 ceiling
	} {
		t.Run(line, func(t *testing.T) {
			client, server := pair(t)

			writing(t, func() error { return server.WriteLine(line) })

			if _, err := client.ReadServerMessage(); err == nil {
				t.Errorf("ReadServerMessage accepted %q", line)
			}
		})
	}
}

// A leading zero is accepted, exactly as the object count's own Atoi accepts
// one. Pinned so the leniency is a decision rather than an accident.
func TestASequenceWithALeadingZeroIsAccepted(t *testing.T) {
	client, server := pair(t)

	writing(t, func() error {
		return server.WriteLine("update " + someHash.String() + " 4 seq=098")
	})

	msg, err := client.ReadServerMessage()
	if err != nil {
		t.Fatalf("ReadServerMessage: %v", err)
	}
	if msg.Sequence != 98 {
		t.Errorf("Sequence = %d, want 98", msg.Sequence)
	}
}
```

Add `"math"` to that file's imports. Update the two existing tests that call
`WriteUpdate` with the old signature — `TestUpdateCarriesTheHashAndObjectCount`
(line 168), `TestPackDataSurvivesTheRoundTrip` (line 186),
`TestAnUpdateWithNoPackEndsImmediately` (line 223),
`TestTheConnectionCarriesOneUpdateAfterAnother` (line 248) — by inserting `0`
before the origin argument. Delete `TestAnUpdateCarriesAnOptionalOrigin` (line
381), which the table above replaces, and delete
`TestAThreeFieldUpdateStillParses` (line 417): "what every server before this
change sent" is no longer a compatibility promise, and the `neither` row covers
the three-field form. In `TestMalformedServerAndUpdateLinesAreRefused` (line
433), drop the `"update … 4 a b"` row — the new table covers unknown keys.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/wire/`
Expected: compile failure — `too many arguments in call to server.WriteUpdate` and `msg.Sequence undefined`.

- [ ] **Step 3: Add the field and the writer**

In `internal/wire/wire.go`, extend `ServerMessage`:

```go
	// Sequence is the ordinal of the head an Update carries, or zero if the
	// server sent none. It is the one field a client may act on, and
	// treevial itself does not: it is read off the line and reported.
	Sequence uint64
```

Replace `WriteUpdate`:

```go
// WriteUpdate announces a new head and the size of the pack that follows it.
//
// Both trailers are optional and named, so a server that has neither sends the
// three-field line it always did. A zero sequence and an empty origin are how
// "none" is said; neither is ever written as an empty value.
func (c *Conn) WriteUpdate(hash plumbing.Hash, objects int, seq uint64, origin string) error {
	line := fmt.Sprintf("update %s %d", hash, objects)
	if seq != 0 {
		line += fmt.Sprintf(" seq=%d", seq)
	}
	if origin != "" {
		line += " origin=" + origin
	}

	return c.WriteLine(line)
}
```

- [ ] **Step 4: Parse the trailers**

Replace the `update` case's body in `ReadServerMessage`:

```go
	case "update":
		if len(fields) < 3 {
			return ServerMessage{}, treevial.Errorf(treevial.CodeInvalid, "wire: malformed update line %q", line)
		}

		hash, err := parseHash(fields[1])
		if err != nil {
			return ServerMessage{}, err
		}

		objects, err := strconv.Atoi(fields[2])
		if err != nil {
			return ServerMessage{}, treevial.Errorf(treevial.CodeInvalid, "wire: malformed object count in %q", line)
		}

		msg := ServerMessage{Type: Update, Hash: hash, ObjectCount: objects}

		if err := parseTrailers(&msg, fields[3:], line); err != nil {
			return ServerMessage{}, err
		}

		return msg, nil
```

And add, below `parseHash`:

```go
// parseTrailers reads an update's optional named fields. They may come in any
// order and each may appear once; an unknown key, a repeat, an empty value or
// a sequence of zero is a malformed line rather than something to overlook,
// because a client that acted on half a line it did not understand would be
// worse than one that refused it.
func parseTrailers(msg *ServerMessage, fields []string, line string) error {
	malformed := func() error {
		return treevial.Errorf(treevial.CodeInvalid, "wire: malformed update line %q", line)
	}

	for _, field := range fields {
		// A value may itself contain '=' — a server ID is allowed to —
		// so only the first one separates the key from the value.
		key, value, ok := strings.Cut(field, "=")
		if !ok || value == "" {
			return malformed()
		}

		switch key {
		case "seq":
			// Absent is how an unsequenced head is said, so zero is
			// not another way of saying it.
			if msg.Sequence != 0 {
				return malformed()
			}

			seq, err := strconv.ParseUint(value, 10, 64)
			if err != nil || seq == 0 {
				return malformed()
			}
			msg.Sequence = seq
		case "origin":
			if msg.OriginID != "" {
				return malformed()
			}
			msg.OriginID = value
		default:
			return malformed()
		}
	}

	return nil
}
```

`strings` is already imported by `wire.go`.

- [ ] **Step 5: Keep the server building**

In `server/server.go`, pass a zero sequence at both call sites, to be replaced in Task 2:

- `push`: `conn.WriteUpdate(hash, len(missing), 0, "")`
- `sendPack`: `conn.WriteUpdate(hash, pack.Objects, 0, pack.OriginID)`

- [ ] **Step 6: Run the tests to verify they pass**

Run: `go test ./internal/wire/ ./...`
Expected: PASS throughout.

- [ ] **Step 7: Commit**

```bash
git add internal/wire server/server.go
git commit -m "Name the update line's optional fields"
```

---

### Task 2: A head is a hash and a sequence

**Files:**
- Modify: `server/server.go` — `Provider` (lines 57-65), `Subscription` (lines 67-92), `refState` (lines 224-245), `newRefState`, `currentHead`, `setHead`, `snapshot` (lines 247-280), `SetHead` (lines 597-620), `Head` (lines 625-635), `serve` (lines 768-789), `push` (lines 983-1013), `sendPack` (lines 1046-1080), `prepare` (lines 891-915)
- Modify: `internal/e2e/harness_test.go` — `testProvider.Prepare`, `retune`
- Modify: `demo/cmd/server/provider.go` — `Prepare`, `Retune`
- Modify: `demo/cmd/server/main.go:250` — the `SetHead` call
- Test: `server/server_test.go`, and every existing test that names a head

**Interfaces:**
- Consumes: `wire.WriteUpdate(hash, objects, seq, origin)` from Task 1.
- Produces: `server.Head{Hash plumbing.Hash; Sequence uint64}`; `Provider.Prepare(ref string) (*objects.Store, Head, error)`; `(*Server).SetHead(ref string, head Head) error`; `(*Server).Head(ref string) Head`; `Subscription.Head Head`.

- [ ] **Step 1: Write the failing test**

Add to `server/server_test.go`:

```go
func TestHeadIsUnknownForARefNobodyFollows(t *testing.T) {
	srv, err := server.New(stubProvider{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if got := srv.Head("refs/heads/nobody/config"); got != (server.Head{}) {
		t.Errorf("Head() = %+v, want the zero Head", got)
	}
}

func TestSetHeadReportsThatNobodyIsSubscribed(t *testing.T) {
	srv, err := server.New(stubProvider{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	err = srv.SetHead("refs/heads/nobody/config", server.Head{Hash: someHash, Sequence: 1})
	if !errors.Is(err, server.ErrNoSubscribers) {
		t.Errorf("SetHead = %v, want ErrNoSubscribers", err)
	}
}
```

Add to that file's imports: `"errors"`. Add above the tests:

```go
var someHash = plumbing.NewHash("35ae729ecbb6c621dc5bc6ac2d8efec6f83c2805")
```

and change `stubProvider.Prepare` to the new signature:

```go
func (stubProvider) Prepare(string) (*objects.Store, server.Head, error) {
	return objects.NewStore(), server.Head{}, nil
}
```

- [ ] **Step 2: Run the test to verify it fails**

Run: `go test ./server/`
Expected: compile failure — `undefined: server.Head`, `undefined: server.ErrNoSubscribers`.

- [ ] **Step 3: Add the type and the sentinels**

In `server/server.go`, above `Provider`:

```go
// Head is where a ref points, and — behind a consensus layer — which state
// that is.
//
// Sequence is an ordinal supplied by whatever owns the ref: a log index, or a
// revision the state machine keeps. treevial requires one property of it and
// checks exactly that one: per ref, it must increase whenever the head moves.
// It must therefore come out of the replicated state, not from a counter a
// node keeps locally — a node that counts its own pushes agrees with its peers
// until one of them restores from a snapshot.
//
// A zero Sequence means the ref is unsequenced, which is what a server with
// nothing to order against uses. Such a ref behaves exactly as every ref did
// before sequences existed, and nothing is written on the wire for it.
//
// Equal sequences mean equal heads. Unequal sequences do not mean unequal
// heads: with a log index used directly, two nodes at different indices hold
// the same head for every ref the entries between them did not touch. An
// application comparing two clients should test Hash for agreement and
// Sequence only for ordering.
type Head struct {
	Hash     plumbing.Hash
	Sequence uint64
}

// Errors reported by [Server.SetHead]. Both happen in the ordinary running of
// a cluster, so both are named rather than left to be matched on text: a node
// applies entries for every ref it replicates while only some of them have
// subscribers here, and a head that has already been passed is exactly what a
// re-delivered entry carries.
var (
	ErrNoSubscribers = errors.New("treevial/server: nobody is subscribed to that ref")
	ErrNotAdvancing  = errors.New("treevial/server: head does not advance")
)
```

- [ ] **Step 4: Thread the pair through**

`Provider.Prepare`:

```go
	// Prepare builds the objects behind ref and returns the store holding
	// them together with the head the ref points at.
	//
	// The head must be reachable in the store returned alongside it, and so
	// must every head later given to [Server.SetHead] for this ref: the
	// server computes a subscriber's objects from it, and one that is not
	// there refuses the subscriber rather than merely leaving it behind.
	Prepare(ref string) (*objects.Store, Head, error)
```

`Subscription.Head` becomes a `Head`, with its doc adjusted:

```go
	// Head is where ref points. Subscribers of one ref all see the same
	// head; what differs is how much of it they have taken up.
	Head Head
```

`refState`: `head plumbing.Hash` becomes `head Head`, `currentHead() Head`,
and `setHead(Head)` for now keeps its unconditional body (Task 3 replaces it).
`subscriber.snapshot` takes `Head: c.state.currentHead()` unchanged.

`SetHead`:

```go
func (s *Server) SetHead(ref string, head Head) error {
	...
	if !ok {
		return fmt.Errorf("set head of %q: %w", ref, ErrNoSubscribers)
	}

	st.setHead(head)
	...
}
```

`Head(ref string) Head` returns `Head{}` instead of `plumbing.ZeroHash` when
the ref is not living.

`serve`, `push`, `awaitAck` and `sendPack` carry a `Head` instead of a hash:
`pending := c.state.currentHead()`, `s.push(ctx, conn, c, pending)`,
`c.state.store.SelectSince(c.held(), head.Hash)`,
`conn.WriteUpdate(head.Hash, len(missing), head.Sequence, "")`,
`sendPack(conn, head, pack)` and inside it
`conn.WriteUpdate(head.Hash, pack.Objects, head.Sequence, pack.OriginID)`.
`awaitAck(c, head.Hash, acks, recvErr)` keeps comparing hashes, since that is
what a client acks.

`prepare` installs `head` as it does today, still via `st.setHead(head)`.

- [ ] **Step 5: Update the callers that name a head**

`internal/e2e/harness_test.go`: `Prepare` returns `(*objects.Store, server.Head, error)`, so its three early returns become `server.Head{}` and its success `server.Head{Hash: root}`; `retune` returns a `server.Head{Hash: root}`. Every `srv.SetHead(ref, hash)` in `internal/e2e/*_test.go` takes that value; `sub.Head` comparisons become `sub.Head.Hash`.

`demo/cmd/server/provider.go`: `Prepare` returns `server.Head{Hash: root}` (and `server.Head{}` on its two error returns); `Retune` returns `(server.Head, error)` as `server.Head{Hash: root}`. `demo/cmd/server/main.go`: `next` at line 241 is now a `server.Head`, so the log at line 248 prints `next.Hash`, `SetHead(ref, next)` at line 250 is unchanged, and `reportCost` (line 264) takes a `server.Head` — its `awaitQuiet(ref, head)` call and its log both use `head.Hash`.

- [ ] **Step 6: Run everything**

Run: `go build ./... && go test ./...`
Expected: PASS throughout. Behaviour is unchanged: nothing sets a sequence yet, so every ref is unsequenced and every `update` line is byte for byte what it was.

- [ ] **Step 7: Commit**

```bash
git add server internal/e2e demo
git commit -m "Let a head say which state it is"
```

---

### Task 3: A sequenced ref only moves forward

**Files:**
- Modify: `server/server.go` — `refState` (the head fields), `setHead` → `moveHead`, `SetHead`, `prepare`
- Test: `server/server_test.go`, `internal/e2e/sequence_test.go` (create)

**Interfaces:**
- Consumes: `server.Head`, `ErrNoSubscribers`, `ErrNotAdvancing` from Task 2.
- Produces: no new exported names. `(*Server).SetHead` now returns `ErrNotAdvancing` for a head that does not advance, and a `*treevial.Error` with `treevial.CodeInvalid` for a head whose kind disagrees with its ref's.

- [ ] **Step 1: Write the failing tests**

Create `internal/e2e/sequence_test.go`:

```go
package e2e

import (
	"context"
	"errors"
	"testing"

	"github.com/zonque/treevial"
	"github.com/zonque/treevial/server"
)

// A sequenced ref moves forward and nowhere else. Everything here is asserted
// through the server's own view of the ref, so no client has to be racing to
// see it.
func TestASequencedRefOnlyMovesForward(t *testing.T) {
	h := newHarness(t)
	h.provider.sequenced = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)
	first := nextUpdate(t, updates)

	if first.Sequence != 1 {
		t.Fatalf("first update carried sequence %d, want the prepared 1", first.Sequence)
	}

	ahead := h.provider.retune(t, refA, 9000)
	ahead.Sequence = 2
	if err := h.server.SetHead(refA, ahead); err != nil {
		t.Fatalf("SetHead: %v", err)
	}

	behind := h.provider.retune(t, refA, 1500)

	for _, tc := range []struct {
		name string
		seq  uint64
	}{
		{"an older sequence", 1},
		{"the sequence it is already at", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stale := behind
			stale.Sequence = tc.seq

			err := h.server.SetHead(refA, stale)
			if !errors.Is(err, server.ErrNotAdvancing) {
				t.Errorf("SetHead = %v, want ErrNotAdvancing", err)
			}
			if got := h.server.Head(refA); got != ahead {
				t.Errorf("head moved to %+v, want it left at %+v", got, ahead)
			}
		})
	}
}

// A refused SetHead must not wake anybody: waking on every apply that did not
// move a ref would push a zero-object update at a sequence the subscriber has
// already been told, over and over.
func TestARefusedSetHeadWakesNobody(t *testing.T) {
	h := newHarness(t)
	h.provider.sequenced = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)
	first := nextUpdate(t, updates)
	waitForSync(t, h.server, refA, first.Hash)

	stale := h.provider.retune(t, refA, 9000)
	stale.Sequence = 1

	if err := h.server.SetHead(refA, stale); !errors.Is(err, server.ErrNotAdvancing) {
		t.Fatalf("SetHead = %v, want ErrNotAdvancing", err)
	}

	select {
	case u := <-updates:
		t.Fatalf("a refused SetHead pushed %s at sequence %d", u.Hash, u.Sequence)
	case <-time.After(250 * time.Millisecond):
	}
}

// Ordering across a mixture is undefined, so a head of the wrong kind is
// refused rather than taken.
func TestAHeadOfTheWrongKindIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name      string
		sequenced bool
		head      uint64
	}{
		{"sequenced head on an unsequenced ref", false, 7},
		{"unsequenced head on a sequenced ref", true, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.provider.sequenced = tc.sequenced

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			_, updates := h.subscribe(t, ctx, refA)
			nextUpdate(t, updates)

			before := h.server.Head(refA)

			next := h.provider.retune(t, refA, 9000)
			next.Sequence = tc.head

			err := h.server.SetHead(refA, next)
			if got := treevial.CodeOf(err); got != treevial.CodeInvalid {
				t.Errorf("SetHead = %v (code %s), want a refusal with %s", err, got, treevial.CodeInvalid)
			}
			if got := h.server.Head(refA); got != before {
				t.Errorf("head moved to %+v, want it left at %+v", got, before)
			}
		})
	}
}

// The regression this whole mechanism buys: a SetHead arriving while the first
// subscriber is still inside Prepare used to be overwritten by whatever the
// provider then returned, leaving the ref behind what consensus said and
// reporting success for it.
func TestAHeadSetDuringPreparationIsNotOverwritten(t *testing.T) {
	h := newHarness(t)
	h.provider.sequenced = true
	h.provider.preparing = make(chan struct{})
	h.provider.prepareGate = make(chan struct{})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)

	// The subscriber is in the ref's member list by now, which is what
	// makes the ref visible to SetHead while the provider still has not
	// answered.
	<-h.provider.preparing

	// The same head the provider is about to return, at a sequence
	// consensus has since reached. Same hash, so the push is serveable and
	// the test is about the ordinal and nothing else: before the fix the
	// client is told 1, after it 9.
	ahead := server.Head{Hash: initialRoot(t, refA), Sequence: 9}
	if err := h.server.SetHead(refA, ahead); err != nil {
		t.Fatalf("SetHead during preparation: %v", err)
	}

	close(h.provider.prepareGate)

	if got := nextUpdate(t, updates); got.Sequence != 9 {
		t.Errorf("client was pushed sequence %d, want the 9 consensus set", got.Sequence)
	}
	if got := h.server.Head(refA); got != ahead {
		t.Errorf("head = %+v, want %+v", got, ahead)
	}
}

// The other half of that window: the kind is fixed by whichever lands first,
// so a provider whose head then disagrees fails the preparation rather than
// leaving a ref whose ordering is undefined. Read off the wire directly,
// because a refused subscription yields no Update to carry the refusal.
func TestAPreparedHeadOfTheWrongKindFailsThePreparation(t *testing.T) {
	h := newHarness(t)
	h.provider.preparing = make(chan struct{})
	h.provider.prepareGate = make(chan struct{})

	nc, err := net.Dial("tcp", h.addr)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer nc.Close()

	conn := wire.NewConn(nc)
	if err := conn.WriteRegister(refA, plumbing.ZeroHash, "probe"); err != nil {
		t.Fatalf("WriteRegister: %v", err)
	}

	<-h.provider.preparing

	// Sequenced, while the provider is unsequenced.
	if err := h.server.SetHead(refA, server.Head{Hash: initialRoot(t, refA), Sequence: 9}); err != nil {
		t.Fatalf("SetHead during preparation: %v", err)
	}

	close(h.provider.prepareGate)

	_, err = conn.ReadServerMessage()
	if err == nil {
		t.Fatal("the subscription was served despite a head of the wrong kind")
	}
	if got := treevial.CodeOf(err); got != treevial.CodeInternal {
		t.Errorf("code = %s, want %s", got, treevial.CodeInternal)
	}
}
```

The harness needs three new fields and one helper. In
`internal/e2e/harness_test.go`, add to `testProvider`:

```go
	// sequenced makes this provider hand out sequenced heads, starting at
	// 1, the way one backed by a consensus layer would.
	sequenced bool
	// preparing is closed-over by Prepare to say it has been entered, and
	// prepareGate holds it there, so a test can act in the window between
	// a subscriber joining a ref and the provider answering for it.
	preparing   chan struct{}
	prepareGate chan struct{}
```

and, in `Prepare`, immediately after the `fail` check:

```go
	if p.preparing != nil {
		close(p.preparing)
		<-p.prepareGate
	}
```

with the success return becoming, inside the existing
`p.mu.Lock(); defer p.mu.Unlock()` block at the end of `Prepare` so that
`sequenced` is read under the same lock the tests set it through:

```go
	head := server.Head{Hash: root}
	if p.sequenced {
		head.Sequence = 1
	}

	return data.store, head, nil
```

and `retune` returning `server.Head{Hash: root}` as in Task 2 — tests set the
sequence on the value they get back.

`initialRoot` lets a test name the head the provider is *about* to build,
before it has built it — which the prepare-window tests need, because a head
given to `SetHead` has to be reachable in that ref's store or the subscriber
is refused with `objects since …` instead:

```go
// initialRoot is the root the provider's first build of ref produces, computed
// here in a store of its own. structtree is deterministic — map keys sorted,
// tree entries in git's canonical order, no timestamps — so the same value
// hashes the same way wherever it is built, which is the property the whole
// cluster arrangement rests on.
func initialRoot(t *testing.T, ref string) plumbing.Hash {
	t.Helper()

	builder, err := structtree.NewBuilder(objects.NewStore(), shared.Example(ref))
	if err != nil {
		t.Fatalf("NewBuilder: %v", err)
	}

	root, err := builder.Build()
	if err != nil {
		t.Fatalf("Build: %v", err)
	}

	return root
}
```

`sequence_test.go` therefore imports `context`, `errors`, `net`, `testing`,
`time`, `github.com/go-git/go-git/v5/plumbing`, and the `treevial`,
`treevial/demo/shared`, `treevial/internal/wire`, `treevial/objects`,
`treevial/server` and `treevial/structtree` packages.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/e2e/ -run 'Sequenced|WrongKind|Preparation|Refused'`
Expected: FAIL — `ErrNotAdvancing` is never returned, the wrong-kind cases are accepted, and the prepare-window test reports sequence 1 rather than 9.

- [ ] **Step 3: Make the head move only forward**

In `refState`, replace `head plumbing.Hash` with:

```go
	mu   sync.Mutex
	head Head
	// sequenced says whether this ref is ordered, and installed whether
	// anybody has set a head at all. The kind is fixed by whichever of the
	// provider and the application installs first: a SetHead may arrive
	// before Prepare has answered and must not block waiting for it.
	sequenced bool
	installed bool
```

Replace `setHead` with:

```go
// moveHead points the ref at head, if head is allowed to move it, and says
// whether it did.
//
// A sequenced ref moves only forward: a head whose sequence has been reached
// already is a re-delivered one, and taking it would push a state the
// subscribers have been told about. An unsequenced ref moves unconditionally,
// exactly as every ref did before sequences existed — with nothing to compare,
// there is no way to know which of two heads is the newer, which is precisely
// what an ordinal buys.
func (st *refState) moveHead(head Head) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	if !st.installed {
		st.head = head
		st.sequenced = head.Sequence != 0
		st.installed = true

		return true, nil
	}

	if st.sequenced != (head.Sequence != 0) {
		return false, treevial.Errorf(treevial.CodeInvalid,
			"a %s head on a %s ref: ordering across a mixture is undefined",
			kind(head.Sequence != 0), kind(st.sequenced))
	}

	if st.sequenced && head.Sequence <= st.head.Sequence {
		return false, nil
	}

	st.head = head

	return true, nil
}

// kind names what moveHead refused, so the message reads as a sentence.
func kind(sequenced bool) string {
	if sequenced {
		return "sequenced"
	}

	return "unsequenced"
}
```

`SetHead` wakes only what it moved:

```go
	moved, err := st.moveHead(head)
	if err != nil {
		return fmt.Errorf("set head of %q: %w", ref, err)
	}
	if !moved {
		return fmt.Errorf("set head of %q to %d: %w", ref, head.Sequence, ErrNotAdvancing)
	}

	for _, c := range following {
		c.wake()
	}

	return nil
```

`prepare` installs through the same door, and a head whose kind disagrees with
one already installed fails the preparation rather than leaving the ref in a
state whose ordering is undefined:

```go
	} else if _, err := st.moveHead(head); err != nil {
		st.err = treevial.Errorf(treevial.CodeInternal,
			"prepare data for %q: %v", ref, err)
		s.forget(ref, st)
	} else {
		st.store = store
		st.prepared = true
	}
```

where `forget` is the existing "a failed preparation is not remembered" block,
lifted into a method so both branches can use it:

```go
// forget drops a ref whose preparation failed, so the next client to ask for
// it has the provider tried again rather than inheriting this answer.
func (s *Server) forget(ref string, st *refState) {
	s.mu.Lock()
	if s.refs[ref] == st {
		delete(s.refs, ref)
	}
	s.mu.Unlock()
}
```

A non-advancing head from `prepare` is not an error: it means consensus has
already moved this ref past what the provider built, and the ref is where it
should be.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/e2e/ ./server/`
Expected: PASS.

- [ ] **Step 5: Run everything, with the race detector**

Run: `go test -race ./...`
Expected: PASS. `moveHead` is called from both the connection's goroutine and
whatever calls `SetHead`, so this is the run that matters.

- [ ] **Step 6: Commit**

```bash
git add server internal/e2e
git commit -m "Move a sequenced ref forward and nowhere else"
```

---

### Task 4: The client reports the ordinal

**Files:**
- Modify: `client/client.go` — `Update` (lines 46-83), `consume` (lines 332-435)
- Test: `internal/e2e/sequence_test.go`

**Interfaces:**
- Consumes: `wire.ServerMessage.Sequence` from Task 1; a sequenced harness from Task 3.
- Produces: `client.Update.Sequence uint64`.

- [ ] **Step 1: Write the failing test**

Append to `internal/e2e/sequence_test.go`:

```go
// What the client does with the ordinal is nothing: it reports it. An
// application running several clients is what compares them.
func TestAnUpdateCarriesTheHeadsSequence(t *testing.T) {
	h := newHarness(t)
	h.provider.sequenced = true

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)

	if got := nextUpdate(t, updates); got.Sequence != 1 {
		t.Errorf("first update carried sequence %d, want 1", got.Sequence)
	}

	next := h.provider.retune(t, refA, 9000)
	next.Sequence = 2
	if err := h.server.SetHead(refA, next); err != nil {
		t.Fatalf("SetHead: %v", err)
	}

	second := nextUpdate(t, updates)
	if second.Sequence != 2 {
		t.Errorf("second update carried sequence %d, want 2", second.Sequence)
	}
	if second.Hash != next.Hash {
		t.Errorf("second update carried %s, want %s", second.Hash, next.Hash)
	}
}

// A server with nothing to order against sends no trailer, and its client
// reports none.
func TestAnUnsequencedServerReportsNoSequence(t *testing.T) {
	h := newHarness(t)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)

	if got := nextUpdate(t, updates); got.Sequence != 0 {
		t.Errorf("an unsequenced server reported sequence %d, want 0", got.Sequence)
	}
}
```

And in `internal/e2e/forward_test.go`, extend the forwarding case so one line
carries both trailers. Add to the existing forwarded-origin test, or as its own
test beside it:

```go
// Both trailers on one line: the sequence the ref was moved to, and the origin
// the objects were fetched from.
func TestAForwardedPushCarriesBothTrailers(t *testing.T) {
	h := newHarness(t)
	h.provider.sequenced = true

	remote := newElsewhere(t, refA)
	hook := &forwarder{remote: remote, origin: "node-5"}
	h.server.Forward(hook)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	_, updates := h.subscribe(t, ctx, refA)
	nextUpdate(t, updates)

	hook.set(func(f *forwarder) { f.on = true })

	moved := remote.move(t, 9000)
	if err := h.server.SetHead(refA, server.Head{Hash: moved, Sequence: 2}); err != nil {
		t.Fatalf("SetHead: %v", err)
	}

	u := nextUpdate(t, updates)
	if u.Sequence != 2 {
		t.Errorf("Sequence = %d, want 2", u.Sequence)
	}
	if u.OriginID != "node-5" {
		t.Errorf("OriginID = %q, want node-5", u.OriginID)
	}
}
```

`forwarder.set` (`internal/e2e/forward_test.go:151`) is how that file already
flips `on` under the mutex, and `newElsewhere` / `move` / `pack` are its
existing helpers for the node that owns the ref.

- [ ] **Step 2: Run the tests to verify they fail**

Run: `go test ./internal/e2e/ -run Sequence`
Expected: FAIL — `got.Sequence undefined`.

- [ ] **Step 3: Report it**

In `client/client.go`, add to `Update`, after `OriginID`:

```go
	// Sequence is the ordinal of the head this update carries, or zero if
	// the server sent none.
	//
	// It is non-decreasing on one connection, and may repeat: a wake that
	// finds the head unmoved produces a zero-object update at the sequence
	// already reported. Across connections it is comparable only insofar as
	// whatever owns the ref makes it so — see [github.com/zonque/treevial/server.Head].
	//
	// One client is one connection to one server, so nothing here acts on
	// it. An application that runs several clients for redundancy is what
	// compares them and decides which arriving head supersedes which.
	Sequence uint64
```

and in `consume`'s `Update` literal, `Sequence: msg.Sequence,`.

- [ ] **Step 4: Run the tests to verify they pass**

Run: `go test ./internal/e2e/`
Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add client internal/e2e
git commit -m "Tell a client which state it was pushed"
```

---

### Task 5: Say all of this in the documentation

**Files:**
- Modify: `PROTOCOL.md` — the `update` message (lines 88-110), the second exchange (lines 150-177)
- Modify: `README.md` — a new section after "Serving a ref this server does not own" (line 682), and the `Forwarder` paragraph on `OriginID`
- Modify: `server/server.go` and `client/client.go` package doc comments

**Interfaces:**
- Consumes: everything above. Produces: no code.

- [ ] **Step 1: Rewrite the `update` message in `PROTOCOL.md`**

Replace the positional origin description with the trailer form:

````
```
update <hash> <object-count> [<key>=<value> ...]
<pack data as pkt-lines>
0000
```
````

State: the trailers are `seq` and `origin`; they may appear in either order and
each at most once; an unknown key, a repeat, an empty value or `seq=0` is a
malformed line; a value may contain `=`, so only the first one separates key
from value; absent is how both "unsequenced" and "no origin" are said. Say what
`seq` is for — that trees carry no ancestry, so nothing but an ordinal can say
which of two heads is newer — and that it must increase per ref whenever the
head moves. Say that a server with neither trailer sends the three-field line
it always did.

- [ ] **Step 2: Update the second exchange and its arithmetic**

The forwarded update in the second exchange becomes a line carrying both
trailers. Verify every length rather than copying the old ones:

```bash
printf 'update 30e5ce8082820717b3fb5fec3e962c1d62103e14 4 seq=99 origin=node-5\n' | wc -c   # 71
printf 'update 35ae729ecbb6c621dc5bc6ac2d8efec6f83c2805 17 seq=98\n' | wc -c                # 58
```

A pkt-line's four-digit prefix counts itself, so the lines read `004b` (71+4 =
75) and `003e` (58+4 = 62). The prose at lines 169-176 then says: the server's
name still costs 18 bytes once on the connection; `seq=98` adds seven bytes to
the first update, taking it from 949 to 956; and the forwarded second update
adds seven for its sequence and fourteen for `origin=node-5`, taking 409 to
430. Do not reuse "the seven its origin adds" — the named form is fourteen.

- [ ] **Step 3: Write the README section**

After the forwarding section, add one on saying which state is newer. It has to
cover, in the README's voice: treevial pushes trees and trees have no parents,
so two heads cannot be ordered by content; `Head.Sequence` is what orders them,
supplied by whatever owns the ref and required only to increase per ref; it
must come out of the replicated state rather than a local counter; equal
sequences mean equal heads but not the reverse, so a redundant pair compares
hashes for agreement and sequences for ordering; the server refuses a head that
does not advance, which is what closes the window where a `SetHead` during
`Prepare` used to be overwritten; an unsequenced ref is unchanged in every
respect; and de-duplication across several clients is the application's, because
one client is one connection to one server.

Two things that belong in it because they are easy to get wrong and cost a
subscription when they are: `structtree.ApplySince(cfg, u.Graph, u.Previous,
u.Hash)` is valid only while consecutive applied updates come from the same
client — when the winning client changes, the baseline must be
`plumbing.ZeroHash`, a full decode from that client's graph, which always holds
everything reachable from the head it just pushed. And `receive.Graph` has no
locking, so one graph must not be shared between clients.

- [ ] **Step 4: Update the package docs**

`server`: the package comment gains a sentence on a head being a hash and an
ordinal, and on a sequenced ref moving only forward. `client`: the sentence
about being told the server's and the origin's names gains the sequence, still
as something nothing is decided by.

- [ ] **Step 5: Check the docs against the code**

Run: `go doc ./server Head && go doc ./server SetHead && go doc ./client Update`
Expected: the doc comments read as intended, with no stale references to a head
being a hash.

Run: `go build ./... && go test ./...`
Expected: PASS — doc-only changes, but the fences in the README are compiled by
`consumer_test.go`, so a snippet that drifted shows up here.

- [ ] **Step 6: Commit**

```bash
git add PROTOCOL.md README.md server client
git commit -m "Say which state is newer"
```
