package snapshot

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"syscall"

	"golang.org/x/sys/unix"
)

// realDir returns the real path of the folder that holds path, with every
// link resolved. If that folder is gone, it resolves the nearest folder
// above it that still exists and adds the missing part back.
func realDir(path string) (string, error) {
	dir, rest := filepath.Dir(path), ""
	for {
		if _, err := os.Lstat(dir); err == nil {
			break
		} else if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		rest = filepath.Join(filepath.Base(dir), rest)
		next := filepath.Dir(dir)
		if next == dir {
			break
		}
		dir = next
	}
	real, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", err
	}
	return filepath.Join(real, rest), nil
}

// checkDir refuses to touch an entry if a folder on the way to it now
// leads somewhere else than when it was saved: a folder replaced by a
// link after the action could otherwise make undo write outside the
// folders it was allowed to.
func checkDir(e Entry) error {
	if e.Dir == "" {
		return nil // saved by an older version
	}
	got, err := realDir(e.Path)
	if err != nil {
		return fmt.Errorf("restore %s: %w", e.Path, err)
	}
	if got != e.Dir {
		return fmt.Errorf("restore %s: a folder on the way to it now leads to %s; undo stopped so it does not write there", e.Path, got)
	}
	return nil
}

// locks are the flags the owner of a file can set that stop it being
// changed or moved.
const locks = unix.UF_IMMUTABLE | unix.UF_APPEND

// retryUnlocked runs fn. If it fails for lack of permission, it lets the
// owner change the folder holding path for a moment (clears its lock flags
// and adds write permission), runs fn again, and then puts that folder's
// flags and permissions back.
func retryUnlocked(path string, fn func() error) error {
	err := fn()
	if !errors.Is(err, fs.ErrPermission) && !errors.Is(err, unix.EPERM) && !errors.Is(err, unix.EACCES) {
		return err
	}
	dir := filepath.Dir(path)
	var st unix.Stat_t
	if unix.Lstat(dir, &st) != nil {
		return err
	}
	mode := uint32(st.Mode & 0o7777)
	if unix.Chflags(dir, int(st.Flags&^locks)) != nil || unix.Chmod(dir, mode|0o700) != nil {
		return err
	}
	// The path itself may be locked too.
	var ps unix.Stat_t
	if unix.Lstat(path, &ps) == nil && ps.Flags&locks != 0 {
		lchflags(path, ps.Flags&^locks)
	}
	err = fn()
	unix.Chmod(dir, mode)
	unix.Chflags(dir, int(st.Flags))
	return err
}

// lchflags sets flags on path. A link is left alone, since chflags would
// follow it.
func lchflags(path string, flags uint32) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Mode&syscall.S_IFMT == syscall.S_IFLNK {
		return nil
	}
	return unix.Chflags(path, int(flags))
}

// meta is what undo puts back for a folder whose own settings changed:
// permissions with the special bits, file flags, and extended attributes.
type meta struct {
	mode  uint32
	flags uint32
	attrs map[string][]byte
}

func readMeta(path string) (meta, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return meta{}, err
	}
	m := meta{mode: uint32(st.Mode & 0o7777), flags: st.Flags, attrs: map[string][]byte{}}
	names, err := listAttrs(path)
	if err != nil {
		return meta{}, err
	}
	for _, n := range names {
		v, err := getAttr(path, n)
		if err != nil {
			return meta{}, err
		}
		m.attrs[n] = v
	}
	return m, nil
}

func (m meta) equal(o meta) bool {
	if m.mode != o.mode || m.flags != o.flags || len(m.attrs) != len(o.attrs) {
		return false
	}
	for k, v := range m.attrs {
		if w, ok := o.attrs[k]; !ok || !bytes.Equal(v, w) {
			return false
		}
	}
	return true
}

func (m meta) hash() string {
	h := sha256.New()
	fmt.Fprintf(h, "%o\x00%x\x00", m.mode, m.flags)
	names := make([]string, 0, len(m.attrs))
	for n := range m.attrs {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		fmt.Fprintf(h, "%s\x00%x\x00", n, m.attrs[n])
	}
	return "m1:" + hex.EncodeToString(h.Sum(nil))
}

// apply sets path's settings to m. Flags go last, since a lock flag would
// stop the other changes.
func (m meta) apply(path string) error {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return err
	}
	if st.Flags != 0 {
		if err := lchflags(path, 0); err != nil {
			return err
		}
	}
	if err := unix.Chmod(path, m.mode|0o700); err != nil {
		return err
	}
	names, err := listAttrs(path)
	if err != nil {
		return err
	}
	for _, n := range names {
		if _, ok := m.attrs[n]; !ok {
			if err := unix.Lremovexattr(path, n); err != nil {
				return err
			}
		}
	}
	for n, v := range m.attrs {
		if err := unix.Lsetxattr(path, n, v, 0); err != nil {
			return err
		}
	}
	if err := unix.Chmod(path, m.mode); err != nil {
		return err
	}
	return lchflags(path, m.flags)
}

func listAttrs(path string) ([]string, error) {
	sz, err := unix.Llistxattr(path, nil)
	if err != nil || sz == 0 {
		return nil, err
	}
	buf := make([]byte, sz)
	sz, err = unix.Llistxattr(path, buf)
	if err != nil {
		return nil, err
	}
	var out []string
	for _, n := range bytes.Split(buf[:sz], []byte{0}) {
		if len(n) > 0 {
			out = append(out, string(n))
		}
	}
	return out, nil
}

func getAttr(path, name string) ([]byte, error) {
	sz, err := unix.Lgetxattr(path, name, nil)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, sz)
	sz, err = unix.Lgetxattr(path, name, buf)
	return buf[:sz], err
}

// cloneReadable clones src to dst. If src holds files or folders its owner
// cannot read (a command may have set them to 000), it gives the owner
// read access for the copy and then puts every permission back, on both
// the original and the copy.
func cloneReadable(src, dst string) error {
	err := clone(src, dst)
	if err == nil {
		return nil
	}
	if errors.Is(err, fs.ErrExist) {
		return err // something else is at dst; leave it
	}
	os.RemoveAll(dst) // a clone that stopped partway
	type fix struct {
		rel  string
		mode uint32
	}
	var fixes []fix
	filepath.WalkDir(src, func(p string, d fs.DirEntry, werr error) error {
		var st unix.Stat_t
		if unix.Lstat(p, &st) != nil || st.Mode&syscall.S_IFMT == syscall.S_IFLNK {
			return nil
		}
		mode := uint32(st.Mode & 0o7777)
		need := uint32(0o400)
		if st.Mode&syscall.S_IFMT == syscall.S_IFDIR {
			need = 0o500
		}
		if mode&need != need {
			rel, _ := filepath.Rel(src, p)
			if unix.Chmod(p, mode|need) == nil {
				fixes = append(fixes, fix{rel, mode})
			}
		}
		return nil
	})
	if len(fixes) == 0 {
		return err
	}
	err = clone(src, dst)
	for i := len(fixes) - 1; i >= 0; i-- {
		f := fixes[i]
		unix.Chmod(filepath.Join(src, f.rel), f.mode)
		unix.Chmod(filepath.Join(dst, f.rel), f.mode)
	}
	return err
}
