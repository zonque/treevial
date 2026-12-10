package treediff

import (
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
)

func blob(name, hash string) object.TreeEntry {
	return object.TreeEntry{Name: name, Mode: filemode.Regular, Hash: h(hash)}
}

func dir(name, hash string) object.TreeEntry {
	return object.TreeEntry{Name: name, Mode: filemode.Dir, Hash: h(hash)}
}

// h makes a distinct hash of a single digit.
func h(digit string) plumbing.Hash {
	return plumbing.NewHash(strings.Repeat(digit, 40))
}

// describe renders a pair as "-name", "+name", "=name" or "~name".
func describe(p Pair) string {
	switch {
	case p.After == nil:
		return "-" + p.Before.Name
	case p.Before == nil:
		return "+" + p.After.Name
	case p.Unchanged():
		return "=" + p.After.Name
	default:
		return "~" + p.After.Name
	}
}

func TestPairsMergesBothSidesInGitOrder(t *testing.T) {
	was := []object.TreeEntry{blob("a", "1"), blob("b", "2"), dir("d", "3"), blob("gone", "4")}
	now := []object.TreeEntry{blob("a", "1"), blob("b", "5"), blob("c", "6"), dir("d", "3")}

	var got []string
	for p := range Pairs(was, now) {
		got = append(got, describe(p))
	}

	want := []string{"=a", "~b", "+c", "=d", "-gone"}
	if len(got) != len(want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("pair %d: got %q, want %q", i, got[i], want[i])
		}
	}
}

// A path that changed kind is two entries, not one that changed: git sorts a
// blob and a directory of one name apart, and nothing about either survived.
func TestPairsKeepsAPathThatChangedKindApart(t *testing.T) {
	was := []object.TreeEntry{blob("thing", "1")}
	now := []object.TreeEntry{dir("thing", "2")}

	var got []string
	for p := range Pairs(was, now) {
		got = append(got, describe(p))
	}

	if len(got) != 2 || got[0] != "-thing" || got[1] != "+thing" {
		t.Errorf("got %v, want [-thing +thing]", got)
	}
}

// "a.b" sorts before the directory "a" (as "a/"), since '.' < '/', and after
// the blob "a". A comparison on bare names would get both of those wrong.
func TestCompareSortsADirectoryAsThoughItEndedInASlash(t *testing.T) {
	sorted := []object.TreeEntry{blob("a", "1"), blob("a.b", "2"), dir("a", "3"), blob("a0", "4")}

	if !Canonical(sorted) {
		t.Errorf("%v is git's order but was not accepted as canonical", sorted)
	}

	if Canonical([]object.TreeEntry{dir("a", "1"), blob("a.b", "2")}) {
		t.Error("a directory sorted as a bare name was accepted")
	}

	if Canonical([]object.TreeEntry{blob("a", "1"), blob("a", "2")}) {
		t.Error("a repeated name was accepted")
	}
}

func TestPairsStopsWhenTold(t *testing.T) {
	now := []object.TreeEntry{blob("a", "1"), blob("b", "2")}

	n := 0
	for range Pairs(nil, now) {
		n++
		break
	}

	if n != 1 {
		t.Errorf("yielded %d pairs after being told to stop at one", n)
	}
}
