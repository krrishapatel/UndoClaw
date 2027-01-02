package tools

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/unix"

	"github.com/krrishapatel/UndoClaw/internal/snapshot"
	"github.com/krrishapatel/UndoClaw/internal/undo"
)

// Commands below try to change files in ways undo might miss, or to make
// undo itself do harm. Each one runs in the sandbox, then undo runs (with
// undo! if it asks first), and ~/notes must be exactly as before.

func unlockAll(t *testing.T, root string) {
	t.Cleanup(func() {
		filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
			unix.Chflags(p, 0)
			os.Chmod(p, 0o755)
			return nil
		})
	})
}

func undoAll(t *testing.T, f *fixture) {
	t.Helper()
	_, err := undo.Last(f.j, f.store, 1, false)
	var c *undo.ConflictError
	if errors.As(err, &c) {
		_, err = undo.Last(f.j, f.store, 1, true)
	}
	if err != nil {
		t.Fatalf("undo: %v", err)
	}
}

// state is a fingerprint of ~/notes that also covers what Fingerprint
// leaves out: permissions, flags and extended attributes of every path.
func state(t *testing.T, root string) string {
	t.Helper()
	fp, err := snapshot.Fingerprint(root)
	if err != nil {
		fp = "unreadable" // the command locked something; modes below still differ
	}
	filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		var st unix.Stat_t
		if unix.Lstat(p, &st) != nil {
			return nil
		}
		rel, _ := filepath.Rel(root, p)
		fp += fmt.Sprintf("\n%s %o %x", rel, st.Mode&0o7777, st.Flags)
		sz, _ := unix.Llistxattr(p, nil)
		if sz > 0 {
			buf := make([]byte, sz)
			n, _ := unix.Llistxattr(p, buf)
			fp += " x:" + string(buf[:n])
		}
		return nil
	})
	return fp
}

func TestHostileCommandsAreUndone(t *testing.T) {
	cases := map[string]string{
		"same size and time":      "cp -p a ref && printf 'evil' > a && touch -r ref a && rm ref",
		"swap two files":          "touch -r a b; mv a t; mv b a; mv t b",
		"case-only rename":        "mv a A",
		"case-only folder rename": "mv d D",
		"accent form rename":      "mv caf\u00e9 cafe\u0301",
		"attribute on a file":     "xattr -w user.evil yes a",
		"attribute on a folder":   "xattr -w user.evil yes d",
		"attribute on the root":   "xattr -w user.evil yes .",
		"sticky folder":           "chmod +t d",
		"hidden folder":           "chflags hidden d",
		"locked folder":           "echo evil > d/x; rm b; chflags uchg d",
		"locked file":             "echo evil > d/x; chflags uchg d/x",
		"locked root":             "echo evil > d/x; rm b; chflags uchg .",
		"unreadable file":         "echo evil > a; chmod 000 a",
		"unreadable folder":       "echo evil > d/x; chmod 000 d",
		"read-only root":          "echo evil > a; chmod 555 .",
		"symlink over a file":     "rm a; ln -s b a",
	}
	for name, cmd := range cases {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			unlockAll(t, f.home)
			os.WriteFile(f.p("notes/a"), []byte("good"), 0o644)
			os.WriteFile(f.p("notes/b"), []byte("bad!"), 0o644)
			os.WriteFile(f.p("notes/caf\u00e9"), []byte("latte"), 0o644)
			os.MkdirAll(f.p("notes/d"), 0o755)
			os.WriteFile(f.p("notes/d/x"), []byte("inside"), 0o644)
			before := state(t, f.p("notes"))
			f.call(t, "run_shell", false, map[string]any{"command": cmd, "dir": f.p("notes")})
			if state(t, f.p("notes")) == before {
				t.Fatal("the command changed nothing, so this case tests nothing")
			}
			undoAll(t, f)
			if got := state(t, f.p("notes")); got != before {
				t.Errorf("after undo:\n%s\nwant:\n%s", got, before)
			}
		})
	}
}

// A folder replaced by a link after an action must not lead undo into a
// folder it may not write, such as ~/.ssh.
func TestUndoDoesNotFollowALaterLink(t *testing.T) {
	f := newFixture(t)
	os.MkdirAll(f.p("notes/d"), 0o755)
	f.call(t, "run_shell", false, map[string]any{"command": "echo cmd > d/id_ed25519", "dir": f.p("notes")})
	f.call(t, "run_shell", false, map[string]any{"command": "rm -r d && ln -s ../.ssh d", "dir": f.p("notes")})
	acts, _ := f.j.Actions()
	if _, err := undo.One(f.j, f.store, acts[0].ID, true); err == nil {
		t.Error("forced undo went through the link")
	}
	if got := read(t, f.p(".ssh/id_ed25519")); got != "PRIVATE KEY" {
		t.Errorf("~/.ssh/id_ed25519 is now %q", got)
	}
}

// One unreadable file must not stop every later command from running.
func TestUnreadableFileDoesNotBlockLaterCommands(t *testing.T) {
	f := newFixture(t)
	unlockAll(t, f.home)
	f.call(t, "run_shell", false, map[string]any{"command": "echo x > s; chmod 000 s", "dir": f.p("notes")})
	f.call(t, "run_shell", false, map[string]any{"command": "echo hi > t", "dir": f.p("notes")})
	if got := read(t, f.p("notes/t")); got != "hi\n" {
		t.Errorf("second command: t is %q", got)
	}
}
