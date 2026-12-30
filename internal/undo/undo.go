// Package undo reverses actions recorded in the journal, newest first.
package undo

import (
	"fmt"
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
}

// ConflictError means a path was changed by something else after the action
// ran, so undoing would also throw that change away.
type ConflictError struct {
	Action journal.Entry
	Paths  []string
}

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
		case a.Status == journal.Done && a.External, a.Status == journal.Damaged:
			res.Skipped = append(res.Skipped, a)
		}
	}
	return res, apply(j, store, chosen, force, &res)
}

// One undoes a single action by id, along with nothing else.
func One(j *journal.Journal, store snapshot.Store, id string, force bool) (Result, error) {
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
// To make the whole call all-or-nothing, everything it might touch is saved
// first. If a conflict turns up partway through, that save is put back and
// nothing has changed.
func apply(j *journal.Journal, store snapshot.Store, chosen []journal.Entry, force bool, res *Result) error {
	if len(chosen) == 0 {
		return nil
	}
	var all []string
	seen := map[string]bool{}
	for _, a := range chosen {
		for _, p := range a.Paths {
			if !seen[p.Path] {
				seen[p.Path] = true
				all = append(all, p.Path)
			}
		}
	}
	safetyID := "undo-" + j.NewID()
	safety, err := store.Take(safetyID, all)
	if err != nil {
		return err
	}
	defer os.RemoveAll(filepath.Join(store.Dir, safetyID))

	for _, a := range chosen {
		if !force {
			changed, err := snapshot.Changed(a.Paths)
			if err != nil {
				return rollback(safety, err)
			}
			if len(changed) > 0 {
				return rollback(safety, &ConflictError{Action: a, Paths: changed})
			}
		}
		if err := snapshot.Restore(a.Paths); err != nil {
			return rollback(safety, fmt.Errorf("undo %s: %w", a.ID, err))
		}
	}
	records := make([]journal.Entry, len(chosen))
	for i, a := range chosen {
		records[i] = journal.Entry{ID: j.NewID(), Tool: "undo", Summary: "undo " + a.Summary, Status: journal.Done, Undoes: a.ID}
	}
	if err := j.Append(records...); err != nil {
		return err
	}
	res.Undone = append(res.Undone, chosen...)
	return nil
}

func rollback(safety []snapshot.Entry, cause error) error {
	if err := snapshot.Restore(safety); err != nil {
		return fmt.Errorf("%w; putting things back also failed: %v", cause, err)
	}
	return cause
}
