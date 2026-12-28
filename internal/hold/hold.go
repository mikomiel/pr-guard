// Package hold places and releases holds that share one label of a pull request.
// It keeps one record for each pull request. Its errors hold no path, no token
// and no text of a server. All installations that write with one account must share one
// state directory: a release does not see the holds of another one.
//
// The label has no owner in the forge, so these limits stay:
//   - Give pr-guard an account of its own. A label that a person adds with that
//     account while a Place runs, or after a request with an unknown result,
//     counts as ours.
//   - The forge cannot remove a label on a condition. If a person takes it off and
//     puts it on again between the last read and the request of Release, Release
//     removes the new one.
//   - If persons change the label while a Place runs, Release can answer
//     contract.RemainingOther although only our label is left. It stays on until a
//     new Place and Release, or until a person removes it.
//   - Change the account of the token only while no hold exists. Otherwise a person
//     has to remove the label.
package hold

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Match these with errors.Is. store.ErrBusy says that another call runs. Only
// after ErrUncertain can a request have had an effect that is not reported.
var (
	ErrNotFound    = errors.New("the caller has no such hold")
	ErrUncertain   = errors.New("the change of the hold is not confirmed")
	ErrUnavailable = errors.New("cannot read the holds, so assume one")
	// ErrNoAccount: Release changed nothing.
	ErrNoAccount = errors.New("no comment shows which account added the label: place the hold again, then release it")
)

const (
	recordVersion = 1
	maxID         = 1<<53 - 1 // The limit of the contract.
)

// Holds are the holds of one repository.
type Holds struct {
	Reader   forge.HistoryReader
	Writer   forge.Writer // Not for Held.
	StateDir string
	// Repository is the name on the forge. Do not change it while holds exist:
	// their records are then not found, and the label stays on.
	Repository string
	// Label is not empty for Place and Release. Do not change it while holds
	// exist: their records name events of the old label, so every call for such a
	// pull request then fails.
	Label string
}

// Request names the caller's principal and an open pull request. The caller of
// this package matches the pull request and checks the holder of the workspace.
type Request struct {
	Owner       string
	PullRequest int64
	Reason      string // Only for Place. One line, can be empty.
	// Scan judges Reason for secrets, only for Place and only before it posts
	// the comment. With an error, nothing is written. It can be nil.
	Scan func() error
	Hold int64 // Only for Release.
}

type record struct {
	// Actor is the account that last asked to add the label, as the forge showed
	// it on a comment. 0: not seen yet.
	Actor int64 `json:"actor"`
	// Asked is the hold that last asked to add the label.
	Asked int64 `json:"asked"`
	// Since is the last event of the label before we last asked to add it.
	Since *int64 `json:"since"`
	// Until is the last event of the label at the first read after that request
	// succeeded: a later addition is not ours. It is Since before that read, and
	// nil without a reply, because the request can then still arrive.
	Until *int64  `json:"until"`
	Holds []entry `json:"holds"`
}

type entry struct {
	ID    int64  `json:"id"`
	Owner string `json:"owner"`
	// Mark is the last event of the label when the hold was made, then when it
	// was confirmed. A later removal ends the hold.
	Mark      int64 `json:"mark"`
	Confirmed bool  `json:"confirmed"`
}

type turn struct {
	Holds
	records *store.Dir // The lock writes through it.
	lock    *store.Lock
	number  int64
	record  record
}

// recordName is the name of the record of one pull request.
func (h Holds) recordName(number int64) string {
	sum := sha256.Sum256([]byte(strings.ToLower(h.Repository) + "#" + strconv.FormatInt(number, 10)))
	return fmt.Sprintf("p-%x", sum[:16])
}

// read reads the record of one pull request, which can be none. The turn owns
// records, which it closes also after an error.
func (h Holds) read(records *store.Dir, number int64) (*turn, error) {
	t := &turn{Holds: h, records: records, number: number}
	if err := records.Read(h.recordName(number), recordVersion, &t.record); err != nil && !errors.Is(err, fs.ErrNotExist) {
		records.Close()
		return nil, err
	}
	if t.record.Until != nil && t.record.Since == nil {
		records.Close()
		return nil, errors.New("a record of a hold is damaged")
	}
	return t, nil
}

// begin takes the lock of the record of a pull request and reads it and the
// history of the label.
func (h Holds) begin(ctx context.Context, req Request) (*turn, forge.History, error) {
	var none forge.History
	if h.Label == "" || !contract.IsAlias(req.Owner) {
		return nil, none, ErrNotFound
	}
	records, err := store.Open(h.StateDir, "holds")
	if err != nil {
		return nil, none, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	lock, err := records.Lock(h.recordName(req.PullRequest))
	if err != nil {
		records.Close()
		return nil, none, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	t, err := h.read(records, req.PullRequest)
	if err != nil {
		lock.Close()
		return nil, none, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	t.lock = lock
	history, err := t.look(ctx)
	if err != nil {
		t.close()
		return nil, none, err
	}
	return t, history, nil
}

// Held reports whether a hold of owner keeps the pull request out now. It reads
// the forge only if a record has a hold of owner, and it writes nothing. A
// hold of another owner and a label of a person are not reported.
func (h Holds) Held(ctx context.Context, owner string, number int64) (bool, error) {
	if h.Label == "" || h.StateDir == "" || owner == "" {
		return false, nil
	}
	records, err := store.OpenExisting(h.StateDir, "holds")
	if errors.Is(err, fs.ErrNotExist) {
		root, rerr := store.OpenExistingRoot(h.StateDir)
		if rerr == nil {
			root.Close()
			return false, nil
		}
		if !errors.Is(rerr, fs.ErrNotExist) {
			return false, fmt.Errorf("%w: %w", ErrUnavailable, rerr)
		}
		records, err = store.Open(h.StateDir, "holds")
	}
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	t, err := h.read(records, number)
	if err != nil {
		return false, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	defer t.records.Close()
	hasOwner := func(e entry) bool { return e.Owner == owner }
	if !slices.ContainsFunc(t.record.Holds, hasOwner) {
		return false, nil
	}
	history, err := t.look(ctx)
	if err != nil {
		return false, err
	}
	t.prune(history)
	if !history.Present {
		return false, nil
	}
	if slices.ContainsFunc(t.record.Holds, func(e entry) bool { return e.Owner == owner && e.Confirmed }) {
		return true, nil
	}
	if slices.ContainsFunc(t.record.Holds, hasOwner) && t.ours(history) != 0 {
		return false, ErrUnavailable
	}
	return false, nil
}

func (t *turn) close() {
	t.lock.Close()
	t.records.Close()
}

// look reads the history and refuses one that lacks an event which the label or
// a record shows.
func (t *turn) look(ctx context.Context) (forge.History, error) {
	history, err := t.Reader.History(ctx, t.Repository, t.number, t.Label)
	if err != nil {
		return history, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	last, ok := lastEvent(history)
	if ok && last.Added != history.Present || !ok && history.Present && t.record.Since != nil {
		return history, ErrUnavailable
	}
	for _, e := range t.record.Holds {
		known := e.Mark == 0 || slices.ContainsFunc(history.Events, func(v forge.LabelEvent) bool { return v.ID == e.Mark })
		if !known || e.Confirmed && !history.Present && !removedSince(history, e.Mark) {
			return history, ErrUnavailable
		}
	}
	if t.record.Until != nil && t.record.Since != nil && *t.record.Until == *t.record.Since {
		t.record.Until = &last.ID
	}
	// The comment of the hold that asked for the label counts first. If it never
	// arrived, that of another hold does.
	ids := []int64{t.record.Asked}
	for _, e := range t.record.Holds {
		ids = append(ids, e.ID)
	}
	for _, id := range ids {
		if c, ok := comment(history, id); ok && t.record.Actor == 0 {
			t.record.Actor = c.User
		}
	}
	return history, nil
}

func lastEvent(h forge.History) (forge.LabelEvent, bool) {
	if len(h.Events) == 0 {
		return forge.LabelEvent{}, false
	}
	return h.Events[len(h.Events)-1], true
}

func removedSince(h forge.History, id int64) bool {
	return slices.ContainsFunc(h.Events, func(v forge.LabelEvent) bool { return !v.Added && v.ID > id })
}

func marker(id int64) string { return fmt.Sprintf("<!-- pr-guard:hold:%d -->", id) }

// comment returns the oldest comment of a hold: a copy is later.
func comment(h forge.History, id int64) (forge.Comment, bool) {
	i := slices.IndexFunc(h.Comments, func(c forge.Comment) bool { return strings.HasPrefix(c.Body, marker(id)) })
	if i < 0 {
		return forge.Comment{}, false
	}
	return h.Comments[i], true
}

// ours returns the event of the label that is on the pull request, if it is the
// first addition of our account since we asked for one, and not later than Until.
// Otherwise it returns 0. While the account is not known, any account can be ours.
func (t *turn) ours(h forge.History) int64 {
	last, ok := lastEvent(h)
	if !ok || !h.Present || t.record.Since == nil {
		return 0
	}
	i := slices.IndexFunc(h.Events, func(v forge.LabelEvent) bool {
		return v.Added && v.ID > *t.record.Since && (t.record.Actor == 0 || v.User == t.record.Actor)
	})
	if i < 0 || h.Events[i].ID != last.ID || t.record.Until != nil && last.ID > *t.record.Until {
		return 0
	}
	return last.ID
}

// prune drops the holds that a removal of the label has ended.
func (t *turn) prune(h forge.History) {
	t.record.Holds = slices.DeleteFunc(t.record.Holds, func(e entry) bool { return removedSince(h, e.Mark) })
}

func (t *turn) drop(id int64) {
	t.record.Holds = slices.DeleteFunc(t.record.Holds, func(e entry) bool { return e.ID == id })
}

func (t *turn) find(id int64) *entry {
	i := slices.IndexFunc(t.record.Holds, func(e entry) bool { return e.ID == id })
	if i < 0 {
		return nil
	}
	return &t.record.Holds[i]
}

func (t *turn) save() error { return t.lock.Write(recordVersion, t.record) }

// newID returns a random ID. Its lock file stays, so no hold gets it again.
func (h Holds) newID() (int64, error) {
	ids, err := store.Open(h.StateDir, "hold-ids")
	if err != nil {
		return 0, err
	}
	defer ids.Close()
	n, err := rand.Int(rand.Reader, big.NewInt(maxID))
	if err != nil {
		return 0, ErrUnavailable
	}
	id := n.Int64() + 1
	lock, err := ids.Reserve("h-" + strconv.FormatInt(id, 10))
	if err != nil {
		return 0, err
	}
	return id, lock.Close()
}

// Place gives the caller one hold on the pull request. It writes the record,
// the comment and the label in this order, and only what is missing. With
// ErrUncertain the ID is 0 if the label was not seen; a repeat finishes the hold.
func (h Holds) Place(ctx context.Context, req Request) (int64, error) {
	t, history, err := h.begin(ctx, req)
	if err != nil {
		return 0, err
	}
	defer t.close()
	t.prune(history)
	if !history.Present && history.Unusable { // Refuse before the comment.
		return 0, fmt.Errorf("the label for a hold cannot be put on or taken off again: %w", forge.ErrRefused)
	}
	last, _ := lastEvent(history)
	// An owner has one record at most.
	var id int64
	if i := slices.IndexFunc(t.record.Holds, func(e entry) bool { return e.Owner == req.Owner }); i >= 0 {
		id = t.record.Holds[i].ID
	}
	fresh := id == 0
	if fresh {
		if id, err = h.newID(); err != nil {
			return 0, fmt.Errorf("%w: %w", ErrUnavailable, err)
		}
		t.record.Holds = append(t.record.Holds, entry{ID: id, Owner: req.Owner, Mark: last.ID})
	}
	mine := t.find(id)
	_, posted := comment(history, id)
	post := !mine.Confirmed && !posted
	if post && req.Scan != nil {
		if err := req.Scan(); err != nil { // Nothing is saved yet.
			return 0, err
		}
	}
	if t.save() != nil {
		return 0, ErrUnavailable
	}
	if mine.Confirmed {
		return id, nil
	}
	if post {
		body := marker(id) + "\nThis pull request is on hold."
		if req.Reason != "" {
			body += " Reason: " + req.Reason
		}
		// After an unknown result the label is still added: it blocks the queue.
		if err := h.Writer.Comment(ctx, h.Repository, req.PullRequest, body); err != nil && !errors.Is(err, forge.ErrUnknown) {
			// Nothing was written, so a new record is undone.
			if fresh {
				t.drop(id)
				if t.save() != nil {
					return 0, ErrUnavailable
				}
			}
			return 0, err
		}
	}
	// From here the comment can be on the pull request. The record stays, so
	// that a repeat finds the comment by its ID.
	if !history.Present {
		since := last.ID
		before := t.record
		t.record.Actor, t.record.Asked, t.record.Since, t.record.Until = 0, id, &since, nil
		if t.save() != nil {
			return 0, ErrUncertain
		}
		err := h.Writer.AddLabel(ctx, h.Repository, req.PullRequest, h.Label)
		if err == nil {
			t.record.Until = &since
		} else if !errors.Is(err, forge.ErrUnknown) {
			// This request added nothing, so a later label is not ours because of it.
			t.record = before
			if t.save() != nil {
				return 0, ErrUncertain
			}
			return 0, fmt.Errorf("%w: %w", ErrUncertain, err)
		}
	}
	history, err = t.look(ctx)
	seen := err == nil && history.Present
	if _, ok := comment(history, id); ok && seen {
		last, _ = lastEvent(history)
		mine.Mark, mine.Confirmed = last.ID, true
	}
	saved := t.save() // Also without the hold: Until must not get lost.
	switch {
	case !seen:
		return 0, ErrUncertain
	case !mine.Confirmed || saved != nil:
		return id, ErrUncertain
	}
	return id, nil
}

// Release removes the caller's hold req.Hold. It removes the label only if no
// other hold is recorded and the label is provably ours. remaining is one of the
// contract.Remaining values, or empty if it is not known.
func (h Holds) Release(ctx context.Context, req Request) (remaining string, err error) {
	t, history, err := h.begin(ctx, req)
	if err != nil {
		return "", err
	}
	defer t.close()
	target := t.find(req.Hold)
	if target == nil || target.Owner != req.Owner {
		return "", ErrNotFound
	}
	ended := removedSince(history, target.Mark)
	t.prune(history)
	if ended { // The label was removed, which ends the hold.
		switch {
		case t.save() != nil:
			return "", ErrUnavailable
		case history.Present: // It is on again: that hold stays.
			return contract.RemainingOther, nil
		}
		return "", ErrNotFound
	}
	if event := t.ours(history); event != 0 && len(t.record.Holds) == 1 {
		// It can be ours, but no comment shows our account. Place posts it again.
		if t.record.Actor == 0 {
			return "", ErrNoAccount
		}
		lost := h.Writer.RemoveLabel(ctx, h.Repository, req.PullRequest, h.Label)
		if lost != nil && !errors.Is(lost, forge.ErrUnknown) {
			return "", lost
		}
		if history, err = t.look(ctx); err != nil {
			return "", ErrUncertain
		}
		if !removedSince(history, event) {
			return contract.RemainingSelf, ErrUncertain
		}
		// Without a reply, the removal by another account does not prove that our
		// request has ended: it can still arrive and take a new label off.
		if lost != nil && !slices.ContainsFunc(history.Events, func(v forge.LabelEvent) bool {
			return !v.Added && v.ID > event && v.User == t.record.Actor
		}) {
			return "", ErrUncertain
		}
	}
	t.drop(req.Hold)
	if t.save() != nil {
		return "", ErrUncertain
	}
	// An owner has one record at most, so a hold that is left is not the caller's.
	if history.Present || len(t.record.Holds) > 0 {
		return contract.RemainingOther, nil
	}
	return contract.RemainingNone, nil
}
