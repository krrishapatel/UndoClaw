// Package snapshot saves copies of paths before an action changes them, and
// puts them back.
//
// On APFS (the Mac file system) a copy is made with clonefile(2), which
// clones a whole folder tree in one system call. A clone shares disk blocks
// with the original until one of them changes, so cloning a large folder is
// close to instant and takes almost no space. Where clonefile is not
// possible (another file system, another volume) it falls back to `cp`.
package snapshot

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"

	"golang.org/x/sys/unix"
)

// Entry records one path as it was before an action.
type Entry struct {
	Path    string `json:"path"`            // absolute path that the action may change
	Existed bool   `json:"existed"`         // whether it existed before the action
	Copy    string `json:"copy,omitempty"`  // where the saved copy lives, if it existed
	After   string `json:"after,omitempty"` // stamp right after the action ran
}

// Store keeps snapshots under one directory, one subfolder per action.
type Store struct {
	Dir string
}

// Take saves every path in paths into a new folder named id. Paths that do
// not exist are recorded as such, so undo knows to delete what the action
// created.
func (s Store) Take(id string, paths []string) ([]Entry, error) {
	dir := filepath.Join(s.Dir, id)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	entries := make([]Entry, 0, len(paths))
	for i, p := range paths {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("snapshot: path must be absolute: %s", p)
		}
		e := Entry{Path: filepath.Clean(p)}
		if _, err := os.Lstat(e.Path); err == nil {
			e.Existed = true
			e.Copy = filepath.Join(dir, strconv.Itoa(i))
			if err := clone(e.Path, e.Copy); err != nil {
				return nil, fmt.Errorf("snapshot %s: %w", e.Path, err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		entries = append(entries, e)
	}
	return entries, nil
}

// Seal records each path's stamp after the action ran. Undo uses it to
// notice when something else changed the path since.
func Seal(entries []Entry) error {
	for i := range entries {
		fp, err := Stamp(entries[i].Path)
		if err != nil {
			return err
		}
		entries[i].After = fp
	}
	return nil
}

// Restore puts every path back the way it was before the action, in reverse
// order. A path that did not exist before is removed. The saved copies are
// cloned back, so the snapshot itself stays intact.
func Restore(entries []Entry) error {
	for i := len(entries) - 1; i >= 0; i-- {
		e := entries[i]
		if err := os.RemoveAll(e.Path); err != nil {
			return err
		}
		if !e.Existed {
			continue
		}
		if err := os.MkdirAll(filepath.Dir(e.Path), 0o755); err != nil {
			return err
		}
		if err := clone(e.Copy, e.Path); err != nil {
			return fmt.Errorf("restore %s: %w", e.Path, err)
		}
	}
	return nil
}

// Changed lists the paths whose current state differs from the stamp taken
// right after the action. If a path changed, undoing the action would also
// throw away that later change.
func Changed(entries []Entry) ([]string, error) {
	var changed []string
	for _, e := range entries {
		fp, err := Stamp(e.Path)
		if err != nil {
			return nil, err
		}
		if fp != e.After {
			changed = append(changed, e.Path)
		}
	}
	return changed, nil
}

// Stamp is a quick hash of a path's shape: every name, type and permission
// inside it, each file's size and modification time, and each link's
// target. It reads no file contents, so it stays fast on large folders. It
// is used to spot later edits before an undo, which is a guard against
// losing the user's work, not a security check: a program that resets a
// file's time on purpose could slip past it.
func Stamp(path string) (string, error) {
	return walk(path, false)
}

// Fingerprint is a hash of a path's contents: for a file its bytes, for a
// folder every name, type and file content inside it, in sorted order. A
// path that does not exist has the fingerprint "absent".
func Fingerprint(path string) (string, error) {
	return walk(path, true)
}

func walk(path string, contents bool) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "absent", nil
	} else if err != nil {
		return "", err
	}
	h := sha256.New()
	var names []string
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		names = append(names, p)
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(names)
	for _, p := range names {
		info, err := os.Lstat(p)
		if err != nil {
			return "", err
		}
		rel, _ := filepath.Rel(path, p)
		fmt.Fprintf(h, "%s\x00%v\x00", rel, info.Mode().Type())
		if !contents {
			fmt.Fprintf(h, "%o\x00", info.Mode().Perm())
		}
		switch {
		case info.Mode().IsRegular() && !contents:
			fmt.Fprintf(h, "%d\x00%d", info.Size(), info.ModTime().UnixNano())
		case info.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil {
				return "", err
			}
			_, err = io.Copy(h, f)
			f.Close()
			if err != nil {
				return "", err
			}
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return "", err
			}
			io.WriteString(h, target)
		}
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// clone copies src to dst, keeping permissions and timestamps. Symlinks are
// copied as links, never followed.
func clone(src, dst string) error {
	if err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW); err == nil {
		return nil
	}
	// -c still asks for clones file by file; -R handles folders; -P copies
	// symlinks as links.
	out, err := exec.Command("/bin/cp", "-c", "-R", "-P", "-p", src, dst).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}
