// Package journal is the append-only record of every action the assistant
// takes. Each action is one JSON line. Undoing an action appends a new line
// that marks it undone; nothing is ever rewritten in place.
package journal

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/snapshot"
)

// Status of an action.
const (
	Done   = "done"   // ran and changed (or may have changed) the paths
	Failed = "failed" // the tool returned an error; paths were restored
	Undone = "undone" // a later undo put the paths back
)

// Entry is one line of the journal.
type Entry struct {
	ID       string           `json:"id"`
	Time     time.Time        `json:"time"`
	Session  string           `json:"session,omitempty"`
	Tool     string           `json:"tool"`
	Summary  string           `json:"summary"`            // short human description, shown by "history"
	Paths    []snapshot.Entry `json:"paths,omitempty"`    // what was saved before running
	External bool             `json:"external,omitempty"` // has effects outside the disk (cannot be undone)
	Status   string           `json:"status"`
	Note     string           `json:"note,omitempty"`
	Undoes   string           `json:"undoes,omitempty"` // set on the line that records an undo
}

// Undoable reports whether undo can reverse this action.
func (e Entry) Undoable() bool { return e.Status == Done && !e.External && len(e.Paths) > 0 }

// Journal is a JSONL file. It is safe for use by several goroutines.
type Journal struct {
	path string
	mu   sync.Mutex
	seq  int
}

// Open opens (or creates) the journal at path.
func Open(path string) (*Journal, error) {
	j := &Journal{path: path}
	entries, err := j.Read()
	if err != nil {
		return nil, err
	}
	j.seq = len(entries)
	return j, nil
}

// NewID returns a sortable id for the next action.
func (j *Journal) NewID() string {
	j.mu.Lock()
	defer j.mu.Unlock()
	j.seq++
	return fmt.Sprintf("%s-%04d", time.Now().UTC().Format("20060102T150405"), j.seq)
}

// Append writes entries, in order, and syncs them to disk before returning,
// so a crash right after an action cannot lose the record of it. Several
// entries share one write and one sync.
func (j *Journal) Append(entries ...Entry) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	var lines []byte
	for _, e := range entries {
		if e.Time.IsZero() {
			e.Time = time.Now().UTC()
		}
		line, err := json.Marshal(e)
		if err != nil {
			return err
		}
		lines = append(append(lines, line...), '\n')
	}
	f, err := os.OpenFile(j.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(lines); err != nil {
		return err
	}
	return f.Sync()
}

// Read returns every line in order.
func (j *Journal) Read() ([]Entry, error) {
	f, err := os.Open(j.path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	defer f.Close()
	var out []Entry
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<24)
	for sc.Scan() {
		var e Entry
		if err := json.Unmarshal(sc.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("journal line %d: %w", len(out)+1, err)
		}
		out = append(out, e)
	}
	return out, sc.Err()
}

// Actions folds the log into the current state of each action: an action
// later marked undone shows status Undone. Undo records themselves are left
// out. Order is oldest first.
func (j *Journal) Actions() ([]Entry, error) {
	lines, err := j.Read()
	if err != nil {
		return nil, err
	}
	undone := map[string]bool{}
	for _, e := range lines {
		if e.Undoes != "" {
			undone[e.Undoes] = true
		}
	}
	var out []Entry
	for _, e := range lines {
		if e.Undoes != "" {
			continue
		}
		if undone[e.ID] {
			e.Status = Undone
		}
		out = append(out, e)
	}
	return out, nil
}

// Record runs fn as one journaled action. It saves every path in paths
// first, then runs fn. If fn fails, the paths are put back and the action is
// recorded as failed, so a half-finished action never lingers. If fn
// succeeds, each path's new fingerprint is stored for later conflict checks.
//
// e.ID, e.Time and e.Status are filled in.
func (j *Journal) Record(store snapshot.Store, e Entry, paths []string, fn func() error) (Entry, error) {
	if e.ID == "" {
		e.ID = j.NewID()
	}
	var err error
	if len(paths) > 0 {
		e.Paths, err = store.Take(e.ID, paths)
		if err != nil {
			return e, err
		}
	}
	runErr := fn()
	if runErr != nil {
		e.Status = Failed
		e.Note = runErr.Error()
		if rerr := snapshot.Restore(e.Paths); rerr != nil {
			e.Note += "; restore after failure also failed: " + rerr.Error()
		}
	} else {
		e.Status = Done
		if err := snapshot.Seal(e.Paths); err != nil {
			return e, err
		}
	}
	if err := j.Append(e); err != nil {
		return e, err
	}
	return e, runErr
}
