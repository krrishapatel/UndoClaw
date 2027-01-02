package undo

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"testing"

	"github.com/krrishapatel/UndoClaw/internal/journal"
	"github.com/krrishapatel/UndoClaw/internal/snapshot"
)

type env struct {
	t     *testing.T
	root  string // the folder the actions change
	j     *journal.Journal
	store snapshot.Store
}

func newEnv(t *testing.T) *env {
	t.Helper()
	base := t.TempDir()
	root := filepath.Join(base, "work")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	j, err := journal.Open(filepath.Join(base, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, root: root, j: j, store: snapshot.Store{Dir: filepath.Join(base, "snapshots")}}
}

func (e *env) path(name string) string { return filepath.Join(e.root, name) }

func (e *env) fp() string {
	e.t.Helper()
	fp, err := snapshot.Fingerprint(e.root)
	if err != nil {
		e.t.Fatal(err)
	}
	return fp
}

// act records fn as an action touching the given names.
func (e *env) act(summary string, fn func() error, names ...string) error {
	e.t.Helper()
	var paths []string
	for _, n := range names {
		paths = append(paths, e.path(n))
	}
	_, err := e.j.Record(e.store, journal.Entry{Tool: "test", Summary: summary}, paths, false, fn)
	return err
}

func (e *env) write(name, body string) {
	e.t.Helper()
	err := e.act("write "+name, func() error {
		if err := os.MkdirAll(filepath.Dir(e.path(name)), 0o755); err != nil {
			return err
		}
		return os.WriteFile(e.path(name), []byte(body), 0o644)
	}, name)
	if err != nil {
		e.t.Fatal(err)
	}
}

func TestUndoWriteRestoresOldContent(t *testing.T) {
	e := newEnv(t)
	e.write("a.txt", "first")
	before := e.fp()
	e.write("a.txt", "second")
	if _, err := Last(e.j, e.store, 1, false); err != nil {
		t.Fatal(err)
	}
	if got := e.fp(); got != before {
		t.Fatal("folder differs after undo")
	}
	b, _ := os.ReadFile(e.path("a.txt"))
	if string(b) != "first" {
		t.Fatalf("got %q", b)
	}
}

func TestUndoCreateRemovesFile(t *testing.T) {
	e := newEnv(t)
	e.write("new/deep/file.txt", "x")
	// The action recorded only the file, so the parent folders it created
	// stay behind. Recording the top folder instead removes those too.
	if _, err := Last(e.j, e.store, 1, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(e.path("new/deep/file.txt")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("file still there")
	}
}

func TestUndoDeleteOfFolderBringsItBack(t *testing.T) {
	e := newEnv(t)
	e.write("photos/1.jpg", "one")
	e.write("photos/2.jpg", "two")
	before := e.fp()
	if err := e.act("delete photos", func() error { return os.RemoveAll(e.path("photos")) }, "photos"); err != nil {
		t.Fatal(err)
	}
	if _, err := Last(e.j, e.store, 1, false); err != nil {
		t.Fatal(err)
	}
	if e.fp() != before {
		t.Fatal("folder not restored")
	}
}

func TestFailedActionIsRolledBackImmediately(t *testing.T) {
	e := newEnv(t)
	e.write("a.txt", "keep me")
	before := e.fp()
	err := e.act("half write", func() error {
		os.WriteFile(e.path("a.txt"), []byte("garbage"), 0o644)
		return fmt.Errorf("disk full")
	}, "a.txt")
	if err == nil {
		t.Fatal("expected error")
	}
	if e.fp() != before {
		t.Fatal("failed action left changes behind")
	}
	acts, _ := e.j.Actions()
	if acts[len(acts)-1].Status != journal.Failed {
		t.Fatal("not recorded as failed")
	}
}

func TestConflictBlocksUndoUnlessForced(t *testing.T) {
	e := newEnv(t)
	e.write("notes.txt", "v1")
	e.write("notes.txt", "v2")
	// Someone edits the file by hand after the assistant did.
	os.WriteFile(e.path("notes.txt"), []byte("v3 by hand"), 0o644)

	_, err := Last(e.j, e.store, 1, false)
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("want conflict, got %v", err)
	}
	if b, _ := os.ReadFile(e.path("notes.txt")); string(b) != "v3 by hand" {
		t.Fatal("conflicting undo changed the file anyway")
	}
	if _, err := Last(e.j, e.store, 1, true); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(e.path("notes.txt")); string(b) != "v1" {
		t.Fatalf("forced undo gave %q", b)
	}
}

func TestExternalActionsAreSkippedAndReported(t *testing.T) {
	e := newEnv(t)
	e.write("a.txt", "1")
	e.j.Append(journal.Entry{ID: e.j.NewID(), Tool: "send", Summary: "sent an email", External: true, Status: journal.Done})
	res, err := Last(e.j, e.store, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Undone) != 1 || len(res.Skipped) != 1 {
		t.Fatalf("undone %d skipped %d", len(res.Undone), len(res.Skipped))
	}
}

func TestUndoIsNotRepeated(t *testing.T) {
	e := newEnv(t)
	e.write("a.txt", "1")
	e.write("a.txt", "2")
	e.write("a.txt", "3")
	Last(e.j, e.store, 1, false) // back to 2
	Last(e.j, e.store, 1, false) // back to 1, skipping the already undone action
	if b, _ := os.ReadFile(e.path("a.txt")); string(b) != "1" {
		t.Fatalf("got %q", b)
	}
}

// TestRandomActionsUndoToTheStart runs many random sequences of file actions
// (create, overwrite, delete, move, make folders, delete folders), then
// undoes all of them and checks the folder is byte-for-byte what it was.
func TestRandomActionsUndoToTheStart(t *testing.T) {
	seeds := 40
	if testing.Short() {
		seeds = 5
	}
	for seed := 0; seed < seeds; seed++ {
		t.Run(fmt.Sprint("seed", seed), func(t *testing.T) {
			e := newEnv(t)
			rng := rand.New(rand.NewSource(int64(seed)))
			names := []string{"a", "b", "c", "d/x", "d/y", "e/f/g"}
			pick := func() string { return names[rng.Intn(len(names))] }
			// Start from a random populated folder.
			for i := 0; i < 4; i++ {
				n := pick()
				os.MkdirAll(filepath.Dir(e.path(n)), 0o755)
				os.WriteFile(e.path(n), []byte(fmt.Sprint("seed", i)), 0o644)
			}
			start := e.fp()
			steps := 25
			for i := 0; i < steps; i++ {
				n, m := pick(), pick()
				switch rng.Intn(5) {
				case 0, 1: // write (create or overwrite); record the top folder so new parents are undone too
					dir := topDir(n)
					e.act("write", func() error {
						os.MkdirAll(filepath.Dir(e.path(n)), 0o755)
						return os.WriteFile(e.path(n), []byte(fmt.Sprint(rng.Int())), 0o644)
					}, dir)
				case 2: // delete
					e.act("delete", func() error { return os.RemoveAll(e.path(n)) }, n)
				case 3: // move n to m
					if n == m {
						continue
					}
					e.act("move", func() error {
						if _, err := os.Stat(e.path(n)); err != nil {
							return err // fails, gets rolled back
						}
						os.MkdirAll(filepath.Dir(e.path(m)), 0o755)
						os.RemoveAll(e.path(m))
						return os.Rename(e.path(n), e.path(m))
					}, topDir(n), topDir(m))
				case 4: // delete a whole top folder
					e.act("rmdir", func() error { return os.RemoveAll(e.path(topDir(n))) }, topDir(n))
				}
			}
			if _, err := Last(e.j, e.store, steps, false); err != nil {
				t.Fatal(err)
			}
			if got := e.fp(); got != start {
				t.Fatalf("after undoing everything the folder differs from the start")
			}
		})
	}
}

// topDir returns the first path element ("d/x" -> "d").
func topDir(name string) string {
	for i, c := range name {
		if c == '/' {
			return name[:i]
		}
	}
	return name
}

// TestConflictPartwayChangesNothing undoes three actions where only the
// oldest conflicts with a hand edit. The two newer ones must not be undone
// either: an undo is all or nothing.
func TestConflictPartwayChangesNothing(t *testing.T) {
	e := newEnv(t)
	e.write("old.txt", "v1")
	e.write("old.txt", "v2") // oldest of the three to undo
	e.write("mid.txt", "m")  // newer
	e.write("new.txt", "n")  // newest
	os.WriteFile(e.path("old.txt"), []byte("hand edit"), 0o644)
	before := e.fp()

	_, err := Last(e.j, e.store, 3, false)
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("want conflict, got %v", err)
	}
	if e.fp() != before {
		t.Fatal("a failed undo changed the folder")
	}
	acts, _ := e.j.Actions()
	for _, a := range acts {
		if a.Status == journal.Undone {
			t.Fatalf("%s marked undone after a failed undo", a.Summary)
		}
	}
}

// damage rewrites the journal file with fn.
func (e *env) damage(fn func([]byte) []byte) {
	e.t.Helper()
	p := filepath.Join(filepath.Dir(e.root), "journal.jsonl")
	b, err := os.ReadFile(p)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := os.WriteFile(p, fn(b), 0o600); err != nil {
		e.t.Fatal(err)
	}
	if e.j, err = journal.Open(p); err != nil {
		e.t.Fatalf("damaged journal does not open: %v", err)
	}
}

// A crash can cut the last line short at any byte. Every action writes a
// "running" line first and its final line after, so a cut final line still
// leaves the running line: that action shows as stopped partway, undo
// asks before reversing it (nothing was stamped), and undo! reverses it.
// Everything before it, and everything done after it, must still undo.
func TestHalfWrittenLastLineAtEveryLength(t *testing.T) {
	probe := newEnv(t)
	probe.write("b.txt", "1")
	raw, _ := os.ReadFile(filepath.Join(filepath.Dir(probe.root), "journal.jsonl"))
	lines := bytes.Split(bytes.TrimSuffix(raw, []byte("\n")), []byte("\n"))
	last := len(lines[len(lines)-1]) + 1
	for cut := 1; cut <= last; cut += 1 + last/40 {
		e := newEnv(t)
		e.write("a.txt", "1")
		e.write("b.txt", "1")
		e.damage(func(b []byte) []byte { return b[:len(b)-cut] })
		e.write("c.txt", "1")
		res, err := Last(e.j, e.store, 2, false)
		var conflict *ConflictError
		if cut > 1 {
			if !errors.As(err, &conflict) {
				t.Fatalf("cut %d: want undo to ask first about the action stopped partway, got %v", cut, err)
			}
			res, err = Last(e.j, e.store, 2, true)
		}
		if err != nil {
			t.Fatalf("cut %d: %v", cut, err)
		}
		if len(res.Undone) != 2 {
			t.Fatalf("cut %d: undid %d", cut, len(res.Undone))
		}
		for _, n := range []string{"c.txt", "b.txt", "a.txt"} {
			_, err := os.Stat(e.path(n))
			if gone := os.IsNotExist(err); gone != (n != "a.txt") {
				t.Fatalf("cut %d: %s gone=%v", cut, n, gone)
			}
		}
		if want := cut > 1; (len(res.Skipped) == 1) != want {
			t.Fatalf("cut %d: reported %d damaged records", cut, len(res.Skipped))
		}
	}
}

// Losing the record of an undo must not lead to a second undo that throws
// away newer work.
func TestDamagedUndoRecordDoesNotOverwriteNewerWork(t *testing.T) {
	e := newEnv(t)
	e.write("a.txt", "1")
	e.write("a.txt", "2")
	if _, err := Last(e.j, e.store, 1, false); err != nil {
		t.Fatal(err)
	}
	e.damage(func(b []byte) []byte { return b[:len(b)-20] })
	if err := os.WriteFile(e.path("a.txt"), []byte("mine"), 0o644); err != nil {
		t.Fatal(err)
	}
	var conflict *ConflictError
	if _, err := Last(e.j, e.store, 1, false); !errors.As(err, &conflict) {
		t.Fatalf("want a conflict, got %v", err)
	}
	if b, _ := os.ReadFile(e.path("a.txt")); string(b) != "mine" {
		t.Fatalf("newer work lost: %q", b)
	}
}
