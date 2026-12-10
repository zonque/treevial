package receive

import (
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"

	"github.com/zonque/treevial/internal/treediff"
)

// visitor is told about one entry the comparison or the walk below reached: how
// it changed, the entry itself, and the slash-separated path leading to it. A
// directory entry arrives before anything beneath it.
//
// Whether a tree is interesting is the visitor's business: [Graph.Diff] reports
// paths and so ignores them, while [Graph.ListingSince] names them precisely
// because that is what shows a change dragging every tree above it along.
type visitor func(kind ChangeKind, e object.TreeEntry, path string) error

// compare walks two trees side by side and reports every entry that differs,
// in git's canonical order, which interleaves what has gone with what has
// arrived just as "git diff-tree" does.
//
// A subtree whose hash and mode have not moved is skipped whole, so the work is
// proportional to the change rather than to the tree. That is the same pruning
// the sending side does to decide what to transmit — both are
// [treediff.Pairs] — and it is why reporting a small change is cheap however
// large the whole is.
//
// A path that swapped between blob and tree is two entries to git, so it reads
// as the old thing going away and the new one arriving, since nothing about it
// survived.
//
// A zero hash on either side stands for an empty tree, so comparing against one
// reports the other whole.
//
// Both [Graph.Diff] and [Graph.ListingSince] are this walk with a visitor of
// their own.
func (g *Graph) compare(old, new plumbing.Hash, prefix string, visit visitor) error {
	if old == new {
		return nil
	}

	was, err := g.entriesOrEmpty(old)
	if err != nil {
		return err
	}

	now, err := g.entriesOrEmpty(new)
	if err != nil {
		return err
	}

	for p := range treediff.Pairs(was, now) {
		var err error

		switch {
		case p.Unchanged():
			continue
		case p.After == nil:
			err = g.whole(Deleted, *p.Before, prefix+p.Before.Name, visit)
		case p.Before == nil:
			err = g.whole(Added, *p.After, prefix+p.After.Name, visit)
		default:
			path := prefix + p.After.Name

			err = visit(Modified, *p.After, path)
			if err == nil && p.After.Mode == filemode.Dir {
				err = g.compare(p.Before.Hash, p.After.Hash, path+"/", visit)
			}
		}

		if err != nil {
			return err
		}
	}

	return nil
}

// whole reports one entry as kind and, if it is a tree, everything beneath it
// as the same thing: a subtree that has arrived or gone did so with all of its
// contents.
func (g *Graph) whole(kind ChangeKind, e object.TreeEntry, path string, visit visitor) error {
	if err := visit(kind, e, path); err != nil {
		return err
	}

	if e.Mode != filemode.Dir {
		return nil
	}

	return g.descend(e.Hash, path+"/", func(p string, child object.TreeEntry) (bool, error) {
		return true, visit(kind, child, p)
	})
}

// entriesOrEmpty is a tree's entries, with the zero hash standing for an empty
// tree, which is how an added or removed subtree is expanded.
func (g *Graph) entriesOrEmpty(h plumbing.Hash) ([]object.TreeEntry, error) {
	if h.IsZero() {
		return nil, nil
	}

	return g.entries(h)
}
