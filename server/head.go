package server

// Where a ref points, and the state the server keeps behind one: the head
// itself, the refusals a head can meet, and the locking that keeps a ref's
// objects and its head answering as a pair.

import (
	"errors"
	"sync"

	"github.com/go-git/go-git/v5/plumbing"

	"github.com/zonque/treevial"
	"github.com/zonque/treevial/objects"
)

// Head is where a ref points, and — behind a consensus layer — which state
// that is.
//
// Sequence is an ordinal supplied by whatever owns the ref: a log index, or a
// revision its state machine keeps. treevial requires one property of it and
// checks exactly that one — per ref, it must increase whenever the head moves
// — and derives nothing else from its value. It must therefore come out of the
// replicated state rather than from a counter a node keeps locally: a node
// that counts its own pushes agrees with its peers until one of them restores
// from a snapshot, and never again after.
//
// A zero Sequence means the ref is unsequenced, which is what a server with
// nothing to order against uses. Nothing about such a ref is checked, and
// nothing about it is written on the wire.
//
// Equal sequences mean equal heads. Unequal sequences do not mean unequal
// heads: with a log index used directly, two nodes at different indices hold
// the same head for every ref the entries between them did not touch. So an
// application comparing two of its clients tests Hash for agreement and
// Sequence only for ordering.
type Head struct {
	Hash     plumbing.Hash
	Sequence uint64
}

// The errors this package reports for a ref, each answering one question.
// They are named rather than left to be matched on text because a cluster hits
// them in its ordinary running: a node applies entries for every ref it
// replicates while it may hold only some of them, and a head that has already
// been passed is what a re-delivered entry carries.
var (
	// ErrUnknownRef is reported for a ref this server does not hold at all:
	// one nobody has published and nobody is subscribed to.
	ErrUnknownRef = errors.New("treevial/server: this server does not hold that ref")
	// ErrRefHeld is reported by [Server.Publish] for a ref the server
	// already holds, whether published or prepared for a subscriber.
	ErrRefHeld = errors.New("treevial/server: this server already holds that ref")
	// ErrNotPublished is reported by [Server.Unpublish] for a ref the
	// server holds through a provider, whose lifetime is not the caller's
	// to end.
	ErrNotPublished = errors.New("treevial/server: that ref was not published")
	// ErrNotAdvancing is reported for a head that does not move its ref.
	ErrNotAdvancing = errors.New("treevial/server: head does not advance")
)

// phase is where a ref stands in its life. A published ref is born live and
// stays so until it is unpublished. A provider-backed one goes
//
//	preparing ──► live ──► retiring ──► (gone from the registry)
//	    │
//	    └──► failed ──► (gone from the registry)
//
// preparing while [Provider.Prepare] runs, live while it has subscribers, and
// retiring while [Provider.Release] runs after its last one has left. The
// entry stays in the registry while it retires, so the ref cannot be prepared
// again until its release is done; a failed one is taken out at once, so the
// next client to ask has the provider tried again.
type phase int

const (
	preparing phase = iota
	live
	failed
	retiring
)

// refState is everything the server holds for one ref: the objects behind it,
// the head they are at, and the subscribers following it.
//
// Two locks guard it, and they are taken in this order, never the other:
// the server's mutex, then the ref's own, then a subscriber's. The server's
// guards what changes as connections come and go — the phase and the members
// — and the ref's guards what changes as the ref moves: its head and store.
type refState struct {
	// published says the application holds this ref, so no provider is
	// asked for it, no release is made of it, and it outlives every
	// subscription to it. Set before the entry is reachable and never
	// written again.
	published bool

	// phase and members are guarded by the server's mutex.
	phase   phase
	members map[*subscriber]struct{}

	// ready is closed as the ref leaves preparing, and err says why it
	// failed if it did; err is written before ready is closed and only
	// read after. retired is closed once a retiring ref is gone.
	ready   chan struct{}
	err     error
	retired chan struct{}

	mu    sync.Mutex
	head  Head
	store *objects.Store
	// installed says whether anybody has given the ref a head yet. Until
	// then it is neither sequenced nor not: the first head installed —
	// the provider's or the application's, whichever comes first, since
	// a SetHead may arrive while a preparation is running — decides.
	installed bool
}

// newRefState returns a ref about to be prepared.
func newRefState() *refState {
	return &refState{
		ready:   make(chan struct{}),
		retired: make(chan struct{}),
		members: map[*subscriber]struct{}{},
	}
}

// newPublished returns a ref the application holds, complete and live before
// anything else can see it.
func newPublished(store *objects.Store, head Head) *refState {
	st := newRefState()
	st.published = true
	st.phase = live
	st.store = store
	st.head = head
	st.installed = true
	close(st.ready)

	return st
}

// current returns the objects behind the ref and the head they are at, which
// have to be read together: separately, a caller could pair a new head with
// the store it replaced, or the reverse, and either is a head that store
// cannot serve.
func (st *refState) current() (*objects.Store, Head) {
	st.mu.Lock()
	defer st.mu.Unlock()

	return st.store, st.head
}

// setStore replaces the objects behind the ref and leaves its head alone.
func (st *refState) setStore(store *objects.Store) {
	st.mu.Lock()
	defer st.mu.Unlock()

	st.store = store
}

// check reports whether head would move this ref: nil if it would,
// [ErrNotAdvancing] if a sequenced ref has already reached it, and a refusal
// if it is of the other kind from the heads the ref already has. The caller
// holds st.mu.
//
// A sequenced ref moves only forward: a head at a sequence the ref has reached
// already is a re-delivered one, and taking it would announce a state the
// subscribers have been told about. An unsequenced ref moves unconditionally,
// because with nothing to compare there is no way to tell which of two heads
// is the newer — which is what an ordinal is for.
func (st *refState) check(head Head) error {
	if !st.installed {
		return nil
	}

	sequenced := st.head.Sequence != 0

	switch {
	case sequenced != (head.Sequence != 0):
		return treevial.Errorf(treevial.CodeInvalid,
			"a %s head on a %s ref: ordering across a mixture is undefined",
			kind(head.Sequence != 0), kind(sequenced))
	case sequenced && head.Sequence <= st.head.Sequence:
		return ErrNotAdvancing
	}

	return nil
}

// admits is check for a caller that holds no lock of the ref's: what
// [Server.Sweep] asks of every named head before it installs any of them.
func (st *refState) admits(head Head) error {
	st.mu.Lock()
	defer st.mu.Unlock()

	return st.check(head)
}

// install puts head in place if it moves the ref, and store — unless it is
// nil — whether or not it does, since a sweep or a preparation replaces a
// ref's objects even when the application has already moved its head past
// what they were built for. It reports whether the head moved.
//
// A head of the wrong kind is refused and changes nothing; one that merely
// does not advance is not an error here, because that is not an error in
// every caller's eyes.
func (st *refState) install(store *objects.Store, head Head) (bool, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	err := st.check(head)
	if err != nil && !errors.Is(err, ErrNotAdvancing) {
		return false, err
	}

	if store != nil {
		st.store = store
	}

	if err != nil {
		return false, nil
	}

	st.head = head
	st.installed = true

	return true, nil
}

// kind names what check refused, so its message reads as a sentence.
func kind(sequenced bool) string {
	if sequenced {
		return "sequenced"
	}

	return "unsequenced"
}
