package publish

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// The steps of a publication, and what Settle finds after a crash behind each:
//  1. The record of Start is stored: NoCommit.
//  2. Commit builds the commit, which no ref names: NoCommit.
//  3. The commit is stored in the record: NoCommit, HEAD is the parent. If
//     Commit sees that HEAD does not move, it takes the commit out again.
//  4. index.lock is written: NoCommit. The lock stays and stops the next write.
//  5. HEAD moves: ErrIndexLocked while the lock stays, then Settle updates the
//     index and finds Unpushed.
//  6. The index is replaced, then Before is taken out of the record: Unpushed.
//  7. Push: Pushed, or Unpushed if nothing arrived.

// Outcome is a row of the table "An unfinished publication" of the contract.
type Outcome int

const (
	Unproven   Outcome = iota // Writes are refused.
	Unreadable                // The remote cannot be read. Writes are refused.
	Unpushed                  // The commit is only in the workspace.
	Pushed                    // The remote branch has the commit. The caller closes the record.
	NoCommit                  // No commit was made.
)

var errSettle = errors.New("cannot compare the publication with Git")

// Start is the record to store before the first effect of a publication. below
// is the record of the publication that it is on top of, or nil.
func Start(req contract.PublishRequest, below *workspace.Pending) *workspace.Pending {
	p := &workspace.Pending{Request: req}
	for below != nil && below.Commit == "" {
		below = below.Previous // It made nothing.
	}
	if below != nil {
		kept := *below
		kept.Previous = nil // The commit of below contains the older ones.
		p.Previous = &kept
	}
	return p
}

// Settle compares an unfinished publication with the workspace and the remote
// branch of d, of which it uses Git, the clone, the remote and the branch. tip is
// what was just read there: a commit, contract.TipAbsent or "" if the read
// failed. The caller holds the lock of the record of the workspace.
//
// It pushes nothing, makes no commit and writes no file of the work tree. It
// updates the index if a crash left it behind HEAD, and returns the record to
// store, which is nil if no commit is left. Unresolved stays set for Unproven,
// Unreadable and Unpushed of p itself; a record below p is closed. With an error,
// the outcome is Unproven.
func Settle(ctx context.Context, repo gitcmd.Repo, d Delivery, p *workspace.Pending, tip string) (Outcome, *workspace.Pending, error) {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return Unproven, p, errSettle
	}
	defer os.RemoveAll(temp)
	w := writer{git: d.Hooks.Git, repo: repo, temp: temp}
	// The index of the workspace can be locked, so this uses one that is not there.
	out, err := w.run(ctx, filepath.Join(temp, "none"), nil, "rev-parse", "--verify", "HEAD^{commit}")
	if err != nil {
		return Unproven, p, workspace.Hide(ctx, errSettle, err)
	}
	head := strings.TrimSpace(out)
	// Only the remote can tell whether a commit arrived there. The workspace can
	// have dropped it since.
	found := NoCommit
	for ; p != nil; p = p.Previous {
		if p.Commit == "" {
			continue
		}
		if found = d.look(ctx, p.Commit, tip); found != Unpushed || p.Parent != head {
			break
		}
	}
	if p == nil {
		return NoCommit, nil, nil
	}
	switch {
	case head == p.Commit && p.Before != nil:
		if err := w.finish(ctx, p); errors.Is(err, gitcmd.ErrIndexLocked) {
			return Unproven, p, gitcmd.ErrIndexLocked
		} else if _, ok := err.(workspace.Refusal); ok || err == ErrStale {
			return Unproven, p, err
		} else if err != nil {
			return Unproven, p, workspace.Hide(ctx, errSettle, err)
		}
		done := *p
		done.Before = nil // Later changes of the index are of the user.
		p = &done
	case head != p.Commit && found == Unpushed:
		if below, err := d.contains(ctx, p.Commit, head); err != nil {
			return Unproven, p, workspace.Hide(ctx, errSettle, err)
		} else if !below {
			return Unproven, p, nil
		}
	}
	return found, p, nil
}

// Fetch gets the history of tip, a commit of the remote branch, into the clone.
// After it, Settle with this tip asks the server for nothing, so the caller can
// read before it takes a lock.
func (d Delivery) Fetch(ctx context.Context, tip string) error {
	_, err := d.Below(ctx, tip, tip)
	return err
}

// look says where the remote branch has the commit: Pushed, Unreadable, or Unpushed
// if it does not have it.
func (d Delivery) look(ctx context.Context, commit, tip string) Outcome {
	switch {
	case tip == commit:
		return Pushed
	case tip == contract.TipAbsent:
		return Unpushed
	case !fullID(tip):
		return Unreadable
	}
	switch found, err := d.Below(ctx, commit, tip); {
	case err != nil:
		return Unreadable
	case found:
		return Pushed
	}
	return Unpushed
}

// finish is the end of Commit after HEAD has moved. It records the commit in the
// index for each path that still has the entry from before. Another entry is a
// change of the user and stays, also one that is only in the way of a path.
func (w writer) finish(ctx context.Context, p *workspace.Pending) error {
	committed := filepath.Join(w.temp, "tree")
	if _, err := w.run(ctx, committed, nil, "read-tree", p.Commit); err != nil {
		return err
	}
	want, err := w.entries(ctx, committed)
	if err != nil {
		return err
	}
	// info has the lines for "update-index --index-info" for index.
	info := func(index string) (string, error) {
		now, err := w.entries(ctx, index)
		var lines strings.Builder
	paths:
		for _, name := range slices.Sorted(slices.Values(p.Request.Paths)) {
			if now[name] != p.Before[name] || now[name] == want[name] {
				continue
			}
			for other := range now { // update-index removes what is in the way.
				if now[other] != p.Before[other] && (strings.HasPrefix(other, name+"/") || strings.HasPrefix(name, other+"/")) {
					continue paths
				}
			}
			if f := strings.Fields(want[name]); len(f) == 4 { // flag mode id stage
				fmt.Fprintf(&lines, "%s %s\t%s\x00", f[1], f[2], name)
			} else {
				fmt.Fprintf(&lines, "0 %s\t%s\x00", zeroID, name)
			}
		}
		return lines.String(), err
	}
	// Look first: an index that needs nothing gets no lock. Git refuses here
	// with ErrIndexLocked if a lock exists.
	if lines, err := info(""); err != nil || lines == "" {
		return err
	}
	step("finish")
	lock, err := w.lockIndex()
	if err != nil {
		return err
	}
	defer lock.close()
	// The user can have moved HEAD since it was read.
	if head, err := w.run(ctx, lock.next, nil, "rev-parse", "--verify", "HEAD"); err != nil {
		return err
	} else if strings.TrimSpace(head) != p.Commit {
		return ErrStale
	}
	lines, err := info(lock.next)
	if err != nil {
		return err
	}
	if _, err := w.run(ctx, lock.next, []byte(lines), "update-index", "-z", "--index-info"); err != nil {
		return err
	}
	if err := lock.fill(); err != nil {
		return err
	}
	return lock.replace()
}
