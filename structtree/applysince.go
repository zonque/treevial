package structtree

import (
	"fmt"
	"maps"
	"slices"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/zonque/treevial/internal/treediff"
)

// Source reads the objects of a tree. *receive.Graph implements it, so a
// client can hand over what it has been pushed.
type Source interface {
	// Tree returns the entries of the tree at h.
	Tree(h plumbing.Hash) ([]object.TreeEntry, bool)
	// Blob returns the content of the blob at h.
	Blob(h plumbing.Hash) ([]byte, bool)
}

// ApplySince brings dst from the tree at old to the tree at new, using the
// default rules. It is shorthand for a zero [Mapper]'s ApplySince.
func ApplySince(dst any, src Source, old, new plumbing.Hash) error {
	return Mapper{}.ApplySince(dst, src, old, new)
}

// ApplySince brings dst from the tree at old to the tree at new, decoding only
// what moved between them.
//
// A subtree whose hash is unchanged is skipped whole, however many leaves are
// under it — the mirror of the pruning the sending side does to decide what to
// transmit. Changing one field of a large struct therefore costs one decode.
//
// dst must already hold the value at old. That is the price of the shortcut:
// the hashes say what moved between the two trees, not what dst contains, so
// applying against a baseline dst is not at will leave the untouched parts of
// dst as they were. Pass plumbing.ZeroHash as old to decode everything, which
// is always safe; a baseline the source cannot resolve is treated the same
// way.
func (m Mapper) ApplySince(dst any, src Source, old, new plumbing.Hash) error {
	v, err := destination(dst)
	if err != nil {
		return err
	}

	if new.IsZero() {
		return fmt.Errorf("structtree: target tree is the zero hash")
	}

	if old == new {
		return nil
	}

	root, err := newTreeView(src, old, new)
	if err != nil {
		return err
	}

	return m.apply(v, "", root)
}

// treeView reads from a tree, comparing it against a baseline tree so that
// anything whose hash has not moved can be skipped.
type treeView struct {
	src Source
	// entries holds what the tree has, by name, each paired with what the
	// baseline had under that name and kind. With no usable baseline every
	// pair has nothing before it, so nothing reads as unchanged.
	entries map[string]treediff.Pair
}

// newTreeView pairs the tree at now with the one at was, tolerating a baseline
// the source cannot resolve: without it every field simply counts as changed.
func newTreeView(src Source, was, now plumbing.Hash) (treeView, error) {
	entries, ok := src.Tree(now)
	if !ok {
		return treeView{}, fmt.Errorf("structtree: tree %s is not in the source", now)
	}

	var baseline []object.TreeEntry
	if !was.IsZero() {
		baseline, _ = src.Tree(was)
	}

	view := treeView{src: src, entries: make(map[string]treediff.Pair, len(entries))}

	// What the baseline alone had is of no interest: a field the tree no
	// longer holds reads as missing whatever it was before.
	for p := range treediff.Pairs(baseline, entries) {
		if p.After != nil {
			view.entries[p.After.Name] = p
		}
	}

	return view, nil
}

// entry looks up a field, reporting whether the baseline had it unchanged.
// wantDir tells a subtree apart from a leaf, so a path whose kind has changed
// reads as missing rather than being decoded as the wrong thing.
func (t treeView) entry(name string, wantDir bool) (treediff.Pair, state) {
	p, ok := t.entries[name]
	if !ok || (p.After.Mode == filemode.Dir) != wantDir {
		return treediff.Pair{}, missing
	}

	if p.Unchanged() {
		return p, unchanged
	}

	return p, changed
}

func (t treeView) leaf(name string) ([]byte, state, error) {
	p, st := t.entry(name, false)
	if st != changed {
		return nil, st, nil
	}

	data, ok := t.src.Blob(p.After.Hash)
	if !ok {
		return nil, missing, fmt.Errorf("blob %s is not in the source", p.After.Hash)
	}

	return data, changed, nil
}

func (t treeView) subtree(name string) (view, state, error) {
	p, st := t.entry(name, true)
	if st != changed {
		return nil, st, nil
	}

	// A pair only ever joins entries of one kind, so a baseline here is a
	// subtree of the same name.
	was := plumbing.ZeroHash
	if p.Before != nil {
		was = p.Before.Hash
	}

	sub, err := newTreeView(t.src, was, p.After.Hash)
	if err != nil {
		return nil, missing, fmt.Errorf("tree %s is not in the source", p.After.Hash)
	}

	return sub, changed, nil
}

// children implements view.
func (t treeView) children() ([]string, error) {
	return slices.Sorted(maps.Keys(t.entries)), nil
}
