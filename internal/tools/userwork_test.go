package tools

import (
	"io/fs"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/undo"
)

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		return "<missing: " + err.Error() + ">"
	}
	return string(b)
}

// The user saves a file in a writable folder while a slow command runs.
// UndoClaw cannot tell that save apart from the command's own writes, so
// undo reverses it too. It must not be lost: undo moves it aside and says
// where.
func TestUndoKeepsFileSavedWhileCommandRan(t *testing.T) {
	f := newFixture(t)
	os.WriteFile(f.p("notes/other.txt"), []byte("untouched"), 0o644)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		f.call(t, "run_shell", false, map[string]any{"command": "sleep 1; echo made > out.txt", "dir": f.p("notes")})
	}()
	time.Sleep(300 * time.Millisecond)
	if err := os.WriteFile(f.p("notes/mine.txt"), []byte("my edit"), 0o644); err != nil {
		t.Fatal(err)
	}
	wg.Wait()

	res, err := undo.Last(f.j, f.store, 1, false)
	if err != nil {
		t.Fatal(err)
	}
	if res.Kept == "" {
		t.Fatal("undo replaced files but reported no folder keeping them")
	}
	found := false
	filepath.WalkDir(res.Kept, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && read(t, p) == "my edit" {
			found = true
		}
		return nil
	})
	if !found {
		t.Errorf("the file saved during the command is not in %s", res.Kept)
	}
	if got := read(t, f.p("notes/other.txt")); got != "untouched" {
		t.Errorf("a file nobody changed: got %q after undo", got)
	}
}

// The command changes one file. Later the user edits a different file in
// the same folder. Undo should reverse the command and keep the edit,
// with or without force.
func TestUndoAfterEditingAnotherFile(t *testing.T) {
	for _, force := range []bool{false, true} {
		f := newFixture(t)
		os.WriteFile(f.p("notes/mine.txt"), []byte("v1"), 0o644)
		f.call(t, "run_shell", false, map[string]any{"command": "echo made > out.txt", "dir": f.p("notes")})
		time.Sleep(20 * time.Millisecond)
		os.WriteFile(f.p("notes/mine.txt"), []byte("v2 with my changes"), 0o644)

		_, err := undo.Last(f.j, f.store, 1, force)
		if err != nil {
			t.Errorf("force=%v: undo refused: %v", force, err)
		}
		if got := read(t, f.p("notes/mine.txt")); got != "v2 with my changes" {
			t.Errorf("force=%v: other file got %q after undo, want the edit kept", force, got)
		}
		if _, err := os.Stat(f.p("notes/out.txt")); err == nil {
			t.Errorf("force=%v: the command's file is still there", force)
		}
	}
}

// The user later edits the same file the command made. Plain undo refuses;
// undo! goes ahead but keeps the edit aside instead of destroying it.
func TestForcedUndoKeepsLaterEditOfSameFile(t *testing.T) {
	f := newFixture(t)
	f.call(t, "run_shell", false, map[string]any{"command": "echo made > out.txt", "dir": f.p("notes")})
	time.Sleep(20 * time.Millisecond)
	os.WriteFile(f.p("notes/out.txt"), []byte("my later edit"), 0o644)

	if _, err := undo.Last(f.j, f.store, 1, false); err == nil {
		t.Fatal("plain undo went ahead over a later edit")
	}
	if got := read(t, f.p("notes/out.txt")); got != "my later edit" {
		t.Fatalf("refused undo still changed the file: %q", got)
	}
	res, err := undo.Last(f.j, f.store, 1, true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(f.p("notes/out.txt")); err == nil {
		t.Error("forced undo left the command's file")
	}
	found := false
	filepath.WalkDir(res.Kept, func(p string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() && read(t, p) == "my later edit" {
			found = true
		}
		return nil
	})
	if !found {
		t.Errorf("the later edit is not kept in %q", res.Kept)
	}
}

// A command can change a file and then put back its size and modification
// time. Undo must still see the change.
func TestUndoSeesChangeThatKeepsSizeAndTime(t *testing.T) {
	f := newFixture(t)
	p := f.p("notes/pay.txt")
	os.WriteFile(p, []byte("pay alice 100"), 0o644)
	f.call(t, "run_shell", false, map[string]any{"command": "cp -p pay.txt ref && printf 'pay mallo 100' > pay.txt && touch -r ref pay.txt && rm ref", "dir": f.p("notes")})
	if got := read(t, p); got != "pay mallo 100" {
		t.Fatalf("the command did not run as planned: %q", got)
	}
	res, err := undo.Last(f.j, f.store, 1, false)
	if err != nil || len(res.Undone) != 1 {
		t.Fatalf("undo: %d undone, %v", len(res.Undone), err)
	}
	if got := read(t, p); got != "pay alice 100" {
		t.Errorf("after undo: %q, want %q", got, "pay alice 100")
	}
}

// A later edit that keeps the file's size and time must still make undo
// ask first.
func TestConflictSeesEditThatKeepsSizeAndTime(t *testing.T) {
	f := newFixture(t)
	p := f.p("notes/pay.txt")
	f.call(t, "write_file", false, map[string]any{"path": p, "content": "pay alice 100"})
	ref, _ := os.Stat(p)
	os.WriteFile(p, []byte("pay mallo 100"), 0o644)
	os.Chtimes(p, ref.ModTime(), ref.ModTime())
	if _, err := undo.Last(f.j, f.store, 1, false); err == nil {
		t.Fatal("undo went ahead over a later edit that kept the size and time")
	}
}

// A command that leaves something undo cannot read (a locked folder) must
// still be recorded and undone.
func TestCommandThatLocksAFolderIsStillUndone(t *testing.T) {
	f := newFixture(t)
	p := f.p("notes/a.txt")
	os.WriteFile(p, []byte("original"), 0o644)
	t.Cleanup(func() {
		filepath.WalkDir(f.home, func(q string, d fs.DirEntry, err error) error { os.Chmod(q, 0o755); return nil })
	})
	f.call(t, "run_shell", false, map[string]any{"command": "echo changed > a.txt; mkdir locked; chmod 000 locked", "dir": f.p("notes")})
	acts, err := f.j.Actions()
	if err != nil || len(acts) != 1 {
		t.Fatalf("journal has %d actions, %v", len(acts), err)
	}
	if _, err := undo.Last(f.j, f.store, 1, false); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != "original" {
		t.Errorf("after undo a.txt is %q", got)
	}
	if _, err := os.Lstat(f.p("notes/locked")); err == nil {
		t.Error("the locked folder the command made is still there")
	}
}
