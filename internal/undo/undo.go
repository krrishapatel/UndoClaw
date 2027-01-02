// Package undo reverses actions recorded in the journal, newest first.
package undo

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/krrishapatel/UndoClaw/internal/journal"
	"github.com/krrishapatel/UndoClaw/internal/snapshot"
)

// Result describes what one undo call did.
type Result struct {
	Undone  []journal.Entry // actions reversed, newest first
	Skipped []journal.Entry // newer actions that could not be reversed (external effects, or a damaged record)
	Kept    string          // folder holding the versions undo replaced, if it replaced any
}

// ConflictError means a path was changed by something else after the action
// ran, so undoing would also throw that change away.
type ConflictError struct {
	Action journal.Entry
	Paths  []string
}

// ErrBusy means an action is running right now. Undo waits for it to
// finish rather than reversing anything underneath it.
var ErrBusy = errors.New("an action is running; try again when it finishes")

func (e *ConflictError) Error() string {
	return fmt.Sprintf("%s (%s) changed since it ran: %s; use force to undo anyway",
		e.Action.ID, e.Action.Summary, strings.Join(e.Paths, ", "))
}

// Last undoes the n most recent undoable actions. Actions that cannot be
// undone (they reached outside the disk, or their record is damaged) are skipped and reported, never
// silently counted.
//
// An undo of 3 either reverses all 3 or none: if any of them conflicts with
// a later change, nothing is touched. With force, conflicts are ignored.
func Last(j *journal.Journal, store snapshot.Store, n int, force bool) (Result, error) {
	if !j.TryAct() {
		return Result{}, ErrBusy
	}
	defer j.DoneAct()
	actions, err := j.Actions()
	if err != nil {
		return Result{}, err
	}
	var res Result
	var chosen []journal.Entry
	for i := len(actions) - 1; i >= 0 && len(chosen) < n; i-- {
		a := actions[i]
		switch {
		case a.Undoable():
			chosen = append(chosen, a)
		case (a.Status == journal.Done || a.Status == journal.Running) && a.External, a.Status == journal.Damaged:
			res.Skipped = append(res.Skipped, a)
		}
	}
	return res, apply(j, store, chosen, force, &res)
}

// One undoes a single action by id, along with nothing else.
func One(j *journal.Journal, store snapshot.Store, id string, force bool) (Result, error) {
	if !j.TryAct() {
		return Result{}, ErrBusy
	}
	defer j.DoneAct()
	actions, err := j.Actions()
	if err != nil {
		return Result{}, err
	}
	for _, a := range actions {
		if a.ID != id {
			continue
		}
		if !a.Undoable() {
			return Result{}, fmt.Errorf("%s cannot be undone (status %s)", id, a.Status)
		}
		var res Result
		return res, apply(j, store, []journal.Entry{a}, force, &res)
	}
	return Result{}, fmt.Errorf("no action %s", id)
}

// apply reverses the chosen actions, newest first.
//
// Each action is checked for conflicts right before it is reversed, after
// the newer ones are already back. At that moment its paths should look
// exactly as the action left them, so the check is exact even when actions
// touched overlapping paths (one a folder, another a file inside it).
//
// The whole call is all or nothing. Every version undo replaces is moved
// aside, not copied, so if a conflict or error turns up partway through,
// those moves are taken back in reverse order and nothing has changed.
func apply(j *journal.Journal, store snapshot.Store, chosen []journal.Entry, force bool, res *Result) error {
	if len(chosen) == 0 {
		return nil
	}
	// What undo replaces is moved here, so a change made after the action
	// (or while it ran) can still be found.
	kept := filepath.Join(store.Dir, "replaced", "undo-"+j.NewID())
	var steps []snapshot.Step
	fail := func(cause error) error {
		if err := snapshot.Unrestore(steps); err != nil {
			return fmt.Errorf("%w; putting things back also failed: %v (what undo moved is in %s)", cause, err, kept)
		}
		removeEmpty(kept) // every moved version went back; anything left stays
		return cause
	}
	for _, a := range chosen {
		if !force {
			changed, err := snapshot.Changed(a.Paths)
			if err != nil {
				return fail(err)
			}
			if len(changed) > 0 {
				return fail(&ConflictError{Action: a, Paths: changed})
			}
		}
		st, err := snapshot.Restore(a.Paths, filepath.Join(kept, a.ID))
		steps = append(steps, st...)
		if err != nil {
			return fail(fmt.Errorf("undo %s: %w", a.ID, err))
		}
	}
	records := make([]journal.Entry, len(chosen))
	for i, a := range chosen {
		records[i] = journal.Entry{ID: j.NewID(), Tool: "undo", Summary: "undo " + a.Summary, Status: journal.Done, Undoes: a.ID}
	}
	if err := j.Append(records...); err != nil {
		return fail(err)
	}
	res.Undone = append(res.Undone, chosen...)
	for _, st := range steps {
		if st.Kept != "" {
			res.Kept = kept
			break
		}
	}
	return nil
}

// removeEmpty removes dir and the folders inside it, deepest first, as
// long as they are empty. Anything still in them is kept.
func removeEmpty(dir string) {
	var dirs []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.IsDir() {
			dirs = append(dirs, p)
		}
		return nil
	})
	for i := len(dirs) - 1; i >= 0; i-- {
		os.Remove(dirs[i])
	}
}
