package snapshot

import (
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// If the saved copy cannot be put back, the current file must still be
// there: restore must not delete first and then fail.
func TestRestoreKeepsFileWhenCopyFails(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "a.txt")
	os.WriteFile(p, []byte("before"), 0o644)
	s := Store{Dir: filepath.Join(dir, "snaps")}
	entries, err := s.Take("1", []string{p})
	if err != nil {
		t.Fatal(err)
	}
	os.WriteFile(p, []byte("after"), 0o644)
	os.RemoveAll(entries[0].Copy) // the copy is lost, so restore must fail

	if _, err := Restore(entries, filepath.Join(dir, "aside")); err == nil {
		t.Fatal("restore with a missing copy did not report an error")
	}
	if b, err := os.ReadFile(p); err != nil || string(b) != "after" {
		t.Fatalf("file after a failed restore: %q, %v; want it left as %q", b, err, "after")
	}
}

// Random changes inside a saved folder are narrowed to just what changed,
// and restoring those brings the folder back exactly, without touching the
// files that did not change.
func TestNarrowThenRestoreGetsTheFolderBack(t *testing.T) {
	for seed := int64(0); seed < 30; seed++ {
		dir := t.TempDir()
		root := filepath.Join(dir, "work")
		r := rand.New(rand.NewSource(seed))
		names := []string{"a", "b", "sub/c", "sub/d", "sub/deep/e"}
		for _, n := range names {
			os.MkdirAll(filepath.Dir(filepath.Join(root, n)), 0o755)
			os.WriteFile(filepath.Join(root, n), []byte("start "+n), 0o644)
		}
		start, _ := Fingerprint(root)
		s := Store{Dir: filepath.Join(dir, "snaps")}
		since := time.Now()
		entries, err := s.Take("1", []string{root})
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(2 * time.Millisecond)
		for i := 0; i < 4; i++ {
			n := filepath.Join(root, names[r.Intn(len(names))])
			switch r.Intn(4) {
			case 0:
				os.WriteFile(n, []byte("changed"), 0o644)
			case 1:
				os.RemoveAll(n)
			case 2:
				os.MkdirAll(filepath.Join(root, "new/inner"), 0o755)
				os.WriteFile(filepath.Join(root, "new/inner/f"), []byte("new"), 0o644)
			case 3:
				os.RemoveAll(filepath.Join(root, "sub"))
			}
		}
		narrowed, err := Narrow(entries, since)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range narrowed {
			if e.Path == root {
				t.Fatalf("seed %d: narrowed to the whole folder", seed)
			}
		}
		if _, err := Restore(narrowed, filepath.Join(dir, "aside")); err != nil {
			t.Fatal(err)
		}
		if got, _ := Fingerprint(root); got != start {
			t.Fatalf("seed %d: folder differs after restoring %d narrowed paths", seed, len(narrowed))
		}
	}
}
