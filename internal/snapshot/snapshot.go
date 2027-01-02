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
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// Entry records one path as it was before an action.
type Entry struct {
	Path    string `json:"path"`            // absolute path that the action may change
	Existed bool   `json:"existed"`         // whether it existed before the action
	Copy    string `json:"copy,omitempty"`  // where the saved copy lives, if it existed
	After   string `json:"after,omitempty"` // stamp right after the action ran
	// Dir is the real path of the folder holding Path when it was saved,
	// with links resolved. Undo refuses to go through a folder that now
	// leads elsewhere.
	Dir string `json:"dir,omitempty"`
	// Meta marks a folder whose contents are recorded in other entries:
	// only its own settings (permissions, flags, extended attributes) are
	// put back.
	Meta bool `json:"meta,omitempty"`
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
		real, err := realDir(e.Path)
		if err != nil {
			return nil, fmt.Errorf("snapshot %s: %w", e.Path, err)
		}
		e.Dir = real
		if _, err := os.Lstat(e.Path); err == nil {
			e.Existed = true
			e.Copy = filepath.Join(dir, strconv.Itoa(i))
			if err := cloneReadable(e.Path, e.Copy); err != nil {
				os.RemoveAll(e.Copy)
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
		fp, err := stampFor(entries[i])
		if err != nil {
			return err
		}
		entries[i].After = fp
	}
	return nil
}

// Step is one path Restore put back: what it moved aside, if anything, and
// whether it cloned the saved copy into place.
type Step struct {
	Path   string
	Kept   string // where the version it replaced went; "" if nothing was there
	Cloned bool
	prev   *meta // for a Meta entry, the settings it replaced
}

// Restore puts every path back the way it was before the action. A path
// that did not exist before is removed.
//
// Nothing is deleted. Whatever is at a path now is first moved into the
// folder aside, and the saved copy is cloned back after that. If the clone
// fails, the moved version goes back where it was. So a failed restore
// leaves the path as it found it, and a version undo replaces, including a
// change someone made after the action, can still be found in aside.
//
// Paths the action created are moved aside first, then saved paths are put
// back, deepest first, then folder settings. Taking the new paths away
// first matters where names differ only in case or accents, which APFS
// treats as the same name.
//
// Before touching a path, Restore checks that the folders on the way to it
// still lead where they did when it was saved (see Entry.Dir).
//
// Restore returns the steps it took, so Unrestore can take them back.
func Restore(entries []Entry, aside string) ([]Step, error) {
	var order []int
	for pass := 0; pass < 3; pass++ {
		for i := len(entries) - 1; i >= 0; i-- {
			e := entries[i]
			if (pass == 0 && !e.Existed) || (pass == 1 && e.Existed && !e.Meta) || (pass == 2 && e.Meta) {
				order = append(order, i)
			}
		}
	}
	var steps []Step
	for _, i := range order {
		e := entries[i]
		if err := checkDir(e); err != nil {
			return steps, err
		}
		st := Step{Path: e.Path}
		if e.Meta {
			want, err := readMeta(e.Copy)
			if err != nil {
				return steps, fmt.Errorf("restore %s: %w", e.Path, err)
			}
			prev, err := readMeta(e.Path)
			if err != nil {
				return steps, fmt.Errorf("restore %s: %w", e.Path, err)
			}
			if err := want.apply(e.Path); err != nil {
				prev.apply(e.Path)
				return steps, fmt.Errorf("restore %s: %w", e.Path, err)
			}
			st.prev = &prev
			steps = append(steps, st)
			continue
		}
		if _, err := os.Lstat(e.Path); err == nil {
			if err := os.MkdirAll(aside, 0o700); err != nil {
				return steps, err
			}
			st.Kept = filepath.Join(aside, strconv.Itoa(i)+"-"+filepath.Base(e.Path))
			if err := retryUnlocked(e.Path, func() error { return move(e.Path, st.Kept) }); err != nil {
				return steps, fmt.Errorf("restore %s: %w", e.Path, err)
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			return steps, err
		}
		if e.Existed {
			err := os.MkdirAll(filepath.Dir(e.Path), 0o755)
			if err == nil {
				err = retryUnlocked(e.Path, func() error { return cloneReadable(e.Copy, e.Path) })
			}
			if err != nil {
				if !errors.Is(err, fs.ErrExist) {
					os.RemoveAll(e.Path) // a clone that stopped partway
				}
				if st.Kept != "" {
					if merr := retryUnlocked(e.Path, func() error { return move(st.Kept, e.Path) }); merr != nil {
						return steps, fmt.Errorf("restore %s: %w; the version it replaced is in %s", e.Path, err, st.Kept)
					}
				}
				return steps, fmt.Errorf("restore %s: %w", e.Path, err)
			}
			st.Cloned = true
		}
		steps = append(steps, st)
	}
	return steps, nil
}

// Unrestore takes back steps from Restore, newest first: it removes each
// clone Restore put in place (a copy of a saved snapshot), moves the
// version it replaced back, and puts folder settings back.
func Unrestore(steps []Step) error {
	for i := len(steps) - 1; i >= 0; i-- {
		st := steps[i]
		if st.prev != nil {
			if err := st.prev.apply(st.Path); err != nil {
				return err
			}
			continue
		}
		if st.Cloned {
			if err := retryUnlocked(st.Path, func() error { return os.RemoveAll(st.Path) }); err != nil {
				return err
			}
		}
		if st.Kept != "" {
			if err := retryUnlocked(st.Path, func() error { return move(st.Kept, st.Path) }); err != nil {
				return fmt.Errorf("put back %s: %w (it is in %s)", st.Path, err, st.Kept)
			}
		}
	}
	return nil
}

// NanoTimes reports whether every path is on APFS, whose file times have
// nanosecond precision. Narrow relies on that: on a file system with
// coarse times, a change right after the snapshot could carry a time that
// looks older than it.
func NanoTimes(paths []Entry) bool {
	for _, e := range paths {
		p := e.Path
		if !e.Existed {
			p = filepath.Dir(p)
		}
		var st unix.Statfs_t
		if unix.Statfs(p, &st) != nil {
			return false
		}
		if unix.ByteSliceToString(st.Fstypename[:]) != "apfs" {
			return false
		}
	}
	return true
}

// Narrow compares each saved path with what is there now and returns
// entries for only the parts that differ: files and links that were
// created, deleted or changed, and folders that were created or deleted
// whole. Each returned entry points into the saved copy, so nothing new is
// copied. It is used for shell commands, which may write anywhere inside
// their folders: the whole folders are saved first, then narrowed to what
// actually changed, so undo leaves every other file alone.
//
// since is a time from before the paths were saved. A file counts as
// changed if its status-change time (ctime) is after it, or its size,
// time or permissions differ from the saved copy. The kernel sets ctime on
// every write, rename, link, permission or attribute change, and a program
// cannot set it back, so a command that restores a file's size and
// modification time after changing it is still caught. A file touched
// without a real change is listed too; putting its saved copy back
// changes nothing.
//
// A folder that cannot be read, or a file that disappears while it is
// compared, is listed whole, so the doubt falls on the side of undoing too
// much, never too little.
func Narrow(entries []Entry, since time.Time) ([]Entry, error) {
	var out []Entry
	for _, e := range entries {
		got, err := diff(e.Path, e.Copy, e.Existed, since)
		if err != nil {
			return nil, err
		}
		for i := range got {
			if e.Dir != "" {
				rel, _ := filepath.Rel(filepath.Dir(e.Path), filepath.Dir(got[i].Path))
				got[i].Dir = filepath.Join(e.Dir, rel)
			}
		}
		out = append(out, got...)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, nil
}

func diff(now, saved string, existed bool, since time.Time) ([]Entry, error) {
	a, aerr := os.Lstat(now)
	if aerr != nil && !errors.Is(aerr, fs.ErrNotExist) {
		return nil, aerr
	}
	whole := []Entry{{Path: now, Existed: existed, Copy: saved}}
	if !existed {
		if aerr == nil {
			return []Entry{{Path: now}}, nil
		}
		return nil, nil
	}
	if aerr != nil {
		return whole, nil
	}
	b, err := os.Lstat(saved)
	if err != nil {
		return nil, err
	}
	if a.Mode().Type() != b.Mode().Type() || (!a.IsDir() && a.Mode().Perm() != b.Mode().Perm()) {
		return whole, nil
	}
	if !a.IsDir() {
		if sameLeaf(now, saved, a, b, since) {
			return nil, nil
		}
		return whole, nil
	}
	return diffDir(now, saved, since)
}

// metaEntry returns an entry that puts back a folder's own settings, or
// nil if they did not change. ctime tells cheaply which folders to look at.
func metaEntry(now, saved string, ai fs.FileInfo, since time.Time) *Entry {
	if st, ok := ai.Sys().(*syscall.Stat_t); ok && time.Unix(st.Ctimespec.Unix()).Before(since) {
		return nil
	}
	a, aerr := readMeta(now)
	b, berr := readMeta(saved)
	if aerr == nil && berr == nil && a.equal(b) {
		return nil
	}
	return &Entry{Path: now, Existed: true, Copy: saved, Meta: true}
}

// diffDir compares two folders that both exist. Subfolders are compared
// in parallel, a few at a time, since most of the cost is waiting on the
// file system.
func diffDir(now, saved string, since time.Time) ([]Entry, error) {
	w := &walker{sem: make(chan struct{}, 2*runtime.NumCPU()), since: since}
	w.dir(now, saved)
	w.wg.Wait()
	return w.out, w.err
}

type walker struct {
	since time.Time
	sem   chan struct{}
	wg    sync.WaitGroup
	mu    sync.Mutex
	out   []Entry
	err   error
}

func (w *walker) add(e Entry) {
	w.mu.Lock()
	w.out = append(w.out, e)
	w.mu.Unlock()
}

func (w *walker) fail(err error) {
	w.mu.Lock()
	if w.err == nil {
		w.err = err
	}
	w.mu.Unlock()
}

func (w *walker) dir(now, saved string) {
	list := func(dir string) (map[string]fs.DirEntry, error) {
		ents, err := os.ReadDir(dir)
		m := make(map[string]fs.DirEntry, len(ents))
		for _, e := range ents {
			m[e.Name()] = e
		}
		return m, err
	}
	an, err := list(now)
	if err != nil {
		// Cannot look inside (the command may have locked it): undo puts
		// back the whole folder.
		w.add(Entry{Path: now, Existed: true, Copy: saved})
		return
	}
	if info, err := os.Lstat(now); err == nil {
		if m := metaEntry(now, saved, info, w.since); m != nil {
			w.add(*m)
		}
	}
	sn, err := list(saved)
	if err != nil {
		w.fail(err)
		return
	}
	for name, se := range sn {
		np, sp := filepath.Join(now, name), filepath.Join(saved, name)
		ae, ok := an[name]
		if !ok {
			w.add(Entry{Path: np, Existed: true, Copy: sp})
			continue
		}
		ai, err := ae.Info()
		if err != nil {
			// Gone or unreadable since the folder was listed.
			w.add(Entry{Path: np, Existed: true, Copy: sp})
			continue
		}
		si, err := se.Info()
		if err != nil {
			w.fail(err)
			return
		}
		if ai.Mode().Type() != si.Mode().Type() || (!ai.IsDir() && ai.Mode().Perm() != si.Mode().Perm()) {
			w.add(Entry{Path: np, Existed: true, Copy: sp})
			continue
		}
		if ai.IsDir() {
			select {
			case w.sem <- struct{}{}:
				w.wg.Add(1)
				go func() {
					defer func() { <-w.sem; w.wg.Done() }()
					w.dir(np, sp)
				}()
			default:
				w.dir(np, sp)
			}
			continue
		}
		if !sameLeaf(np, sp, ai, si, w.since) {
			w.add(Entry{Path: np, Existed: true, Copy: sp})
		}
	}
	for name := range an {
		if _, ok := sn[name]; !ok {
			w.add(Entry{Path: filepath.Join(now, name)})
		}
	}
}

// sameLeaf reports whether a file or link is surely unchanged: its ctime
// is from before since, and its size, modification time (or link target)
// match the saved copy. Any doubt, including an error, counts as changed.
func sameLeaf(a, b string, ai, bi fs.FileInfo, since time.Time) bool {
	st, ok := ai.Sys().(*syscall.Stat_t)
	if !ok || !time.Unix(st.Ctimespec.Unix()).Before(since) {
		return false
	}
	if ai.Mode()&fs.ModeSymlink != 0 {
		at, aerr := os.Readlink(a)
		bt, berr := os.Readlink(b)
		return aerr == nil && berr == nil && at == bt
	}
	return ai.Size() == bi.Size() && ai.ModTime().Equal(bi.ModTime())
}

// move renames src to dst, or clones and deletes when they are on
// different volumes.
func move(src, dst string) error {
	err := os.Rename(src, dst)
	if errors.Is(err, fs.ErrPermission) {
		// Moving a folder to another parent needs write permission on the
		// folder itself. If a command locked it, unlock it just for the
		// move and lock it again.
		if info, lerr := os.Lstat(src); lerr == nil && info.IsDir() && info.Mode().Perm()&0o200 == 0 {
			if os.Chmod(src, info.Mode().Perm()|0o700) == nil {
				err = os.Rename(src, dst)
				if err == nil {
					return os.Chmod(dst, info.Mode().Perm())
				}
				os.Chmod(src, info.Mode().Perm())
			}
		}
	}
	if err == nil {
		return nil
	} else if !errors.Is(err, unix.EXDEV) {
		return err
	}
	if err := clone(src, dst); err != nil {
		os.RemoveAll(dst)
		return err
	}
	return os.RemoveAll(src)
}

// Changed lists the paths whose current state differs from the stamp taken
// right after the action. If a path changed, undoing the action would also
// throw away that later change.
func Changed(entries []Entry) ([]string, error) {
	var changed []string
	for _, e := range entries {
		var fp string
		var err error
		if strings.HasPrefix(e.After, sealPrefix) || strings.HasPrefix(e.After, "m1:") {
			fp, err = stampFor(e)
		} else {
			fp, err = Stamp(e.Path) // a record written before contents were stamped
		}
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

// stampFor is the stamp Seal keeps for one entry: a folder's own settings
// for a Meta entry, otherwise sealStamp.
func stampFor(e Entry) (string, error) {
	if e.Meta {
		m, err := readMeta(e.Path)
		if errors.Is(err, fs.ErrNotExist) {
			return "absent", nil
		} else if err != nil {
			return "", err
		}
		return m.hash(), nil
	}
	return sealStamp(e.Path)
}

// sealPrefix marks stamps made by sealStamp.
const sealPrefix = "c1:"

// sealStamp is the stamp kept after an action for the conflict check before
// undo. It hashes every name, type and permission, and each file's bytes,
// so an edit that keeps a file's size and time is still seen. Only the
// paths an action changed are stamped, so this stays cheap. Anything it
// cannot read is stamped as unreadable, with the reason, instead of failing.
func sealStamp(path string) (string, error) {
	fp, err := walkMode(path, true, true)
	if err != nil {
		return "", err
	}
	return sealPrefix + fp, nil
}

// Fingerprint is a hash of a path's contents: for a file its bytes, for a
// folder every name, type and file content inside it, in sorted order. A
// path that does not exist has the fingerprint "absent".
func Fingerprint(path string) (string, error) {
	return walk(path, true)
}

func walk(path string, contents bool) (string, error) {
	return walkMode(path, contents, false)
}

// walkMode hashes path. With contents, file bytes are hashed instead of
// sizes and times; with perms, permissions are hashed even then. With
// perms, a part that cannot be read is hashed as unreadable instead of
// stopping the walk.
func walkMode(path string, contents, perms bool) (string, error) {
	if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
		return "absent", nil
	} else if err != nil {
		return "", err
	}
	h := sha256.New()
	var names []string
	unreadable := map[string]string{}
	err := filepath.WalkDir(path, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if perms {
				unreadable[p] = err.Error()
				names = append(names, p)
				if d != nil && d.IsDir() {
					return fs.SkipDir
				}
				return nil
			}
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
		if !contents || perms {
			fmt.Fprintf(h, "%o\x00", info.Mode().Perm())
		}
		if why, ok := unreadable[p]; ok {
			fmt.Fprintf(h, "unreadable %s\x00", why)
			continue
		}
		switch {
		case info.Mode().IsRegular() && !contents:
			fmt.Fprintf(h, "%d\x00%d", info.Size(), info.ModTime().UnixNano())
		case info.Mode().IsRegular():
			f, err := os.Open(p)
			if err != nil && perms {
				fmt.Fprintf(h, "unreadable %s\x00", err)
				continue
			} else if err != nil {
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
	cerr := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if cerr == nil {
		return nil
	}
	// -c still asks for clones file by file; -R handles folders; -P copies
	// symlinks as links.
	out, err := exec.Command("/bin/cp", "-c", "-R", "-P", "-p", src, dst).CombinedOutput()
	if err != nil {
		// Keep clonefile's error, so callers can tell a permission problem.
		return fmt.Errorf("%w; cp: %s", cerr, strings.TrimSpace(string(out)))
	}
	return nil
}
