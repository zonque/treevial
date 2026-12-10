// Package treediff pairs up the entries of two git trees, which is the one
// comparison treevial makes everywhere it compares trees: deciding what to
// send, reporting what changed, and decoding only what moved.
//
// Pairing is by name and kind together. A blob and a directory of the same
// name are different entries — git sorts them apart, as though a directory's
// name ended in a slash — so a path that changed kind arrives as two pairs,
// one removed and one added, which is how every caller wants to treat it.
//
// Both entry lists must be in git's canonical order, which every tree git
// writes is in and which [Compare] defines. Trees read off the wire are held
// to it as they are decoded.
package treediff

import (
	"iter"

	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

// Pair is one entry as two trees hold it. Before is nil for an entry only the
// newer tree has, and After is nil for one only the older tree had. When both
// are set they share a name and a kind.
//
// The entries point into the slices Pairs was given and must not be modified.
type Pair struct {
	Before, After *object.TreeEntry
}

// Unchanged reports whether both trees hold the entry with the same content.
// For a directory that means everything beneath it too, which is what lets a
// comparison skip it whole.
func (p Pair) Unchanged() bool {
	return p.Before != nil && p.After != nil &&
		p.Before.Hash == p.After.Hash && p.Before.Mode == p.After.Mode
}

// Pairs walks two trees' entries side by side, in git's canonical order, and
// yields every entry either holds — unchanged ones included, since some callers
// need to know an entry is unchanged rather than merely not hear about it.
//
// Both lists are already sorted, so this is a merge: one pass, no map.
func Pairs(was, now []object.TreeEntry) iter.Seq[Pair] {
	return func(yield func(Pair) bool) {
		i, j := 0, 0

		for i < len(was) || j < len(now) {
			var p Pair

			switch {
			case j == len(now):
				p.Before = &was[i]
				i++
			case i == len(was):
				p.After = &now[j]
				j++
			default:
				switch c := Compare(was[i], now[j]); {
				case c < 0:
					p.Before = &was[i]
					i++
				case c > 0:
					p.After = &now[j]
					j++
				default:
					p.Before, p.After = &was[i], &now[j]
					i++
					j++
				}
			}

			if !yield(p) {
				return
			}
		}
	}
}

// Compare orders two entries the way git does, which is as though a
// directory's name ended in a slash.
//
// It is [object.TreeEntrySorter]'s rule without that name being built: the
// sorter returns name + "/" for a directory, so sorting a tree of ten thousand
// subtrees allocates a string for every comparison it makes. The slash is
// compared where it would have been instead.
func Compare(a, b object.TreeEntry) int {
	la, lb := sortLen(a), sortLen(b)

	for i := range min(la, lb) {
		ca, cb := sortByte(a, i), sortByte(b, i)
		if ca != cb {
			return int(ca) - int(cb)
		}
	}

	return la - lb
}

// Canonical reports whether entries are in git's order with no name repeated,
// which is what every tree git writes is, and what [Pairs] relies on.
func Canonical(entries []object.TreeEntry) bool {
	for i := 1; i < len(entries); i++ {
		if Compare(entries[i-1], entries[i]) >= 0 {
			return false
		}
	}

	return true
}

// sortLen is the length of the name an entry sorts under.
func sortLen(e object.TreeEntry) int {
	if e.Mode == filemode.Dir {
		return len(e.Name) + 1
	}

	return len(e.Name)
}

// sortByte is one byte of the name an entry sorts under. Only a directory is
// ever asked past the end of its own name, and the byte there is the slash.
func sortByte(e object.TreeEntry, i int) byte {
	if i < len(e.Name) {
		return e.Name[i]
	}

	return '/'
}
