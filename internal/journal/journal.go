// Package journal is the append-only record of every action the assistant
// takes. Each action is one JSON line. Undoing an action appends a new line
// that marks it undone; nothing is ever rewritten in place.
package journal

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/krrishapatel/UndoClaw/internal/jsonl"
	"github.com/krrishapatel/UndoClaw/internal/snapshot"
)

// Status of an action.
const (
	Done   = "done"   // ran and changed (or may have changed) the paths
	Failed = "failed" // the tool returned an error; paths were restored
	Undone = "undone" // a later undo put the paths back
	// Running is written before an action starts. If it is the last line
	// for an action, the process stopped while the action ran.
	Running = "running"
	// Damaged marks a line that could not be read. What it did is unknown,
	// so it is shown and never undone.
	Damaged = "damaged"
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
func (e Entry) Undoable() bool {
	return (e.Status == Done || e.Status == Running) && !e.External && len(e.Paths) > 0
}

// Journal is a JSONL file. It is safe for use by several goroutines.
type Journal struct {
	path string
	mu   sync.Mutex
	seq  int
	// act is held while an action runs, from its snapshot to its record.
	// Undo takes it too, so it never reverses anything under a running
	// action, and two actions never snapshot the same folder at once.
	act sync.Mutex
}

// TryAct takes the action lock if no action is running. It returns false
// if one is.
func (j *Journal) TryAct() bool { return j.act.TryLock() }

// DoneAct releases the lock TryAct took.
func (j *Journal) DoneAct() { j.act.Unlock() }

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
	return jsonl.Append(j.path, lines)
}

// Read returns every line in order. A line that cannot be read comes back
// as an entry with status Damaged, in its place, so the rest of the history
// still works and nobody has to guess that something is missing.
func (j *Journal) Read() ([]Entry, error) {
	var out []Entry
	err := jsonl.Each(j.path, func(line []byte) {
		var e Entry
		if json.Unmarshal(line, &e) != nil || e.ID == "" {
			e = Entry{Status: Damaged, Summary: "a damaged history record"}
		}
		out = append(out, e)
	})
	return out, err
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
	// An action has a "running" line and then its final line, with the
	// same id. The last one wins, in the place of the first.
	var out []Entry
	at := map[string]int{}
	for _, e := range lines {
		if e.Undoes != "" {
			continue
		}
		if undone[e.ID] {
			e.Status = Undone
		}
		if i, ok := at[e.ID]; ok && e.Status != Damaged {
			out[i] = e
			continue
		}
		if e.Status != Damaged {
			at[e.ID] = len(out)
		}
		out = append(out, e)
	}
	return out, nil
}

// Record runs fn as one journaled action. It saves every path in paths
// first, writes a "running" line, then runs fn. If the process dies while
// fn runs, that line stays in the history, and undo can still put the
// saved paths back.
//
// With narrow, the saved paths are then cut down to the parts fn actually
// changed (see snapshot.Narrow), so undo touches only those. If that
// comparison cannot be made, the record keeps every saved path and its
// note says so.
//
// If fn fails, the changed paths are put back and the action is recorded
// as failed, so a half-finished action never lingers; what was there is
// moved aside into the snapshot folder, never deleted. If fn succeeds,
// each path's new stamp is stored for later conflict checks.
//
// Once fn has run, its line is always written, whatever else goes wrong.
//
// e.ID, e.Time and e.Status are filled in.
func (j *Journal) Record(store snapshot.Store, e Entry, paths []string, narrow bool, fn func() error) (Entry, error) {
	j.act.Lock()
	defer j.act.Unlock()
	if e.ID == "" {
		e.ID = j.NewID()
	}
	since := time.Now()
	var err error
	if len(paths) > 0 {
		e.Paths, err = store.Take(e.ID, paths)
		if err != nil {
			return e, err
		}
	}
	e.Status = Running
	if err := j.Append(e); err != nil {
		return e, err
	}
	var notes []string
	runErr := fn()
	if narrow && len(e.Paths) > 0 {
		if !snapshot.NanoTimes(e.Paths) {
			notes = append(notes, "not on APFS, so undo covers every saved folder")
		} else if n, err := snapshot.Narrow(e.Paths, since); err != nil {
			notes = append(notes, "could not tell which files changed ("+err.Error()+"), so undo covers every saved folder")
		} else {
			e.Paths = n
		}
	}
	if runErr != nil {
		e.Status = Failed
		notes = append([]string{runErr.Error()}, notes...)
		aside := filepath.Join(store.Dir, e.ID, "replaced")
		if steps, rerr := snapshot.Restore(e.Paths, aside); rerr != nil {
			notes = append(notes, "restore after failure also failed: "+rerr.Error())
		} else if kept(steps) {
			notes = append(notes, "what it left is in "+aside)
		}
	} else {
		e.Status = Done
		if err := snapshot.Seal(e.Paths); err != nil {
			// Without a stamp, undo treats every path as changed since and
			// asks before going ahead.
			notes = append(notes, "could not stamp the result: "+err.Error())
		}
	}
	e.Note = strings.Join(notes, "; ")
	if err := j.Append(e); err != nil {
		return e, err
	}
	return e, runErr
}

func kept(steps []snapshot.Step) bool {
	for _, st := range steps {
		if st.Kept != "" {
			return true
		}
	}
	return false
}
