package packread

import (
	"bytes"
	"fmt"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/format/packfile"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/storage/memory"
)

// counter is a Handler that counts the trees it is given.
type counter struct{ trees int }

func (*counter) OnPackHeader(uint32) error                        { return nil }
func (*counter) OnBlob(plumbing.Hash, []byte) error               { return nil }
func (c *counter) OnTree(plumbing.Hash, []object.TreeEntry) error { c.trees++; return nil }
func (*counter) OnPackFooter(plumbing.Hash) error                 { return nil }

// packOf encodes one tree, its entries exactly as given, into a pack. Nothing
// sorts them on the way: this is how a tree no git would write is made.
func packOf(t *testing.T, entries ...object.TreeEntry) []byte {
	t.Helper()

	storage := memory.NewStorage()

	// Written out by hand, since go-git refuses to encode an unsorted tree:
	// "<mode> <name>", a NUL, then the twenty bytes of the hash.
	var body bytes.Buffer
	for _, e := range entries {
		fmt.Fprintf(&body, "%o %s\x00", uint32(e.Mode), e.Name)
		body.Write(e.Hash[:])
	}

	obj := &plumbing.MemoryObject{}
	obj.SetType(plumbing.TreeObject)
	if _, err := obj.Write(body.Bytes()); err != nil {
		t.Fatal(err)
	}

	hash, err := storage.SetEncodedObject(obj)
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if _, err := packfile.NewEncoder(&buf, storage, false).Encode([]plumbing.Hash{hash}, 0); err != nil {
		t.Fatal(err)
	}

	return buf.Bytes()
}

func entry(name string, mode filemode.FileMode) object.TreeEntry {
	return object.TreeEntry{Name: name, Mode: mode, Hash: plumbing.NewHash(strings.Repeat("1", 40))}
}

func TestScanTakesATreeInGitsOrder(t *testing.T) {
	var c counter

	pack := packOf(t, entry("a", filemode.Regular), entry("a.b", filemode.Regular), entry("a", filemode.Dir))
	if err := Scan(bytes.NewReader(pack), &c); err != nil {
		t.Fatalf("Scan: %v", err)
	}

	if c.trees != 1 {
		t.Errorf("handed %d trees, want 1", c.trees)
	}
}

func TestScanRefusesATreeOutOfOrder(t *testing.T) {
	for name, entries := range map[string][]object.TreeEntry{
		"reversed": {entry("b", filemode.Regular), entry("a", filemode.Regular)},
		"repeated": {entry("a", filemode.Regular), entry("a", filemode.Regular)},
		// The directory "a" sorts as "a/", after "a.b".
		"bare name": {entry("a", filemode.Dir), entry("a.b", filemode.Regular)},
	} {
		t.Run(name, func(t *testing.T) {
			var c counter

			err := Scan(bytes.NewReader(packOf(t, entries...)), &c)
			if err == nil {
				t.Fatal("Scan accepted a tree out of git's order")
			}

			if c.trees != 0 {
				t.Error("the tree was handed on before it was refused")
			}
		})
	}
}
