// Package forge is the interface of a forge: the server that holds pull
// requests and the results of their checks.
package forge

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// Match an error of a Reader or a Writer with errors.Is. A canceled context of
// the caller also matches context.Canceled or context.DeadlineExceeded.
var (
	ErrNotFound     = errors.New("not found on the forge, or hidden")
	ErrNotPermitted = errors.New("the forge does not permit this")
	// ErrUnauthorized is an ErrNotPermitted for HTTP 401 responses, separating
	// expired or invalid credentials from HTTP 403 permission denials.
	ErrUnauthorized = fmt.Errorf("unauthorized: %w", ErrNotPermitted)
	ErrUnavailable  = errors.New("the forge is not available")
	ErrInvalid      = errors.New("the answer of the forge is not valid")
	// ErrTooLarge is an ErrInvalid for a response body or list that exceeds the driver limit.
	ErrTooLarge = fmt.Errorf("reply too large: %w", ErrInvalid)
	ErrRefused  = errors.New("the forge refuses the change")
	// ErrUnknown means that the change can be made or not. Look before you
	// write again.
	ErrUnknown = errors.New("the result of the write is not known")
	// ErrRateLimited is an ErrUnavailable. From a write it means that nothing was
	// changed. A forge can also answer a rate limit as ErrNotPermitted.
	ErrRateLimited = fmt.Errorf("rate limit: %w", ErrUnavailable)
)

// MissingLabel is the error for a label that the repository does not have.
// Match it with errors.As.
type MissingLabel struct{ Name string }

func (e MissingLabel) Error() string { return fmt.Sprintf("the repository has no label %q", e.Name) }

// Prober verifies read-only access to a repository without requiring any pull
// request to exist.
type Prober interface {
	Probe(ctx context.Context, repo string) error
}

// Writer changes pull requests. A nil error means that a read shows the change.
// Every error that is not ErrUnknown means that nothing was changed. A Writer
// sends each write once.
type Writer interface {
	// CreatePull returns the number of the new pull request. With ErrUnknown a
	// number that is not 0 is the one the forge gave, which no read confirmed.
	CreatePull(ctx context.Context, repo string, pull NewPull) (int64, error)
	// EditPull with an empty title keeps the title.
	EditPull(ctx context.Context, repo string, number int64, title, body string) error
	// AddLabel and RemoveLabel leave the other labels as they are.
	AddLabel(ctx context.Context, repo string, number int64, name string) error
	RemoveLabel(ctx context.Context, repo string, number int64, name string) error
	// Comment adds a comment. Every call adds another one.
	Comment(ctx context.Context, repo string, number int64, body string) error
}

// BaseReader reads the pull requests into a branch.
type BaseReader interface {
	// PullsInto returns every open pull request that has the branch base of the
	// repository as its base, from any head, or an error. It is also an error if
	// there are more than the driver can read at one moment.
	PullsInto(ctx context.Context, repo, base string) ([]Pull, error)
}

// HistoryReader reads what a pull request has had of one label. A Reader of a
// forge whose writer pr-guard uses for holds is also one.
type HistoryReader interface {
	// History returns the whole answer or an error, also if the answer is larger
	// than the limit of the driver: then no hold of that pull request can be
	// placed, checked or released, and a person has to remove the label. name is a
	// label of the repository.
	History(ctx context.Context, repo string, number int64, name string) (History, error)
}

// History is whether a label is on a pull request, when it was put on and taken
// off, and the comments. Both lists have the oldest first. The label and the
// lists are read one after the other, so they can disagree.
type History struct {
	Present bool
	// Unusable: AddLabel or RemoveLabel refuses the label, so it cannot be put
	// on and taken off again.
	Unusable bool
	Events   []LabelEvent
	Comments []Comment
}

// LabelEvent is one time the label was put on or taken off. IDs are never used
// again and grow with time. User is the account that did it.
type LabelEvent struct {
	ID, User int64
	Added    bool
}

// Comment is one comment of a pull request.
type Comment struct {
	ID, User int64
	Body     string
}

// MaxTitle is in bytes. Forgejo cuts a longer title.
const MaxTitle = 255

// NewPull is a pull request between two branches of one repository.
type NewPull struct{ Head, Base, Title, Body string }

// Reader reads one forge. Every method returns the whole answer or an error.
// repo is a repository name in the form of the kind of the forge.
type Reader interface {
	// Pull returns one pull request. The head of one that is not open is the
	// commit that it had when it ended. ErrNotFound means the repository or pull
	// request itself was not found, not a missing ref on an existing one.
	Pull(ctx context.Context, repo string, number int64) (Pull, error)
	// Pulls returns every pull request, in every state, that merges the branch
	// head of the repository into its branch base, or into any branch if base is
	// empty. The head of one that is not open is the commit that it had when it
	// ended.
	Pulls(ctx context.Context, repo, head, base string) ([]Pull, error)
	// Statuses returns the entries that count for the commit, in any order. A
	// driver can leave out an entry that a later one replaces, and can give one
	// entry for a name that has several, if its forge does not say which is
	// newer. An entry does not repeat the commit. A driver gives the conclusion
	// of the entry itself, so a failed entry is a failure if its name is
	// required, even if the forge lets it fail.
	Statuses(ctx context.Context, repo, commit string) ([]Status, error)
	// Reviews returns every submitted review of a pull request and every request
	// for one that has no answer. A review that is not submitted never leaves
	// the driver. A forge that stores only each reviewer's current state without
	// a reliable verdict history returns each active verdict, any dismissed
	// revocation it exposes, unanswered requests, and standalone review comments.
	Reviews(ctx context.Context, repo string, number int64) ([]Review, error)
}

// Pull is a pull request.
type Pull struct {
	Number int64
	Head   string // full commit ID
	Base   string // branch name
	State  string // contract.StateOpen, StateClosed or StateMerged
	Draft  bool
	// Conflict is a Conflict constant: what the forge knows about the base.
	Conflict string
	// Changed is the time of the last change of any kind, by the clock of the
	// forge. Zero: not known.
	// A driver gives Conflict and Changed only if they belong to Head, as far as
	// its forge can tell: right after a push they can be of the earlier head.
	Changed time.Time
	// Title and Body are set by Pulls and PullsInto. Pull of a driver can leave them empty.
	Title string
	Body  string // the description
}

// Whether the pull request has a conflict with its base branch.
const (
	ConflictUnknown = "" // also while the forge computes it
	ConflictNone    = "none"
	ConflictFound   = "found"
)

// The states of a submitted review.
const (
	ReviewApproved         = "approved"
	ReviewComment          = "comment"
	ReviewChangesRequested = "changes_requested"
	// ReviewRequested is not a review: somebody is asked for one and has not
	// answered.
	ReviewRequested = "requested"
)

// Review is one review of a pull request. Anyone who can comment writes Body.
type Review struct {
	ID     int64  // the newest review has the largest; a request can have 0
	State  string // a Review constant
	Commit string // the commit ID that was reviewed, or empty
	// Author is equal for two reviews of one user. 0: not known, also for a
	// request to a team. A client never sees it.
	Author       int64
	Dismissed    bool // State then need not be what the review was
	Body         string
	LineComments int64 // comments on lines, which Body does not have
}

// Status is one entry of the check results of a commit.
type Status struct {
	ID         int64 // positive and of one entry; the newest of a name has the largest
	Name       string
	Conclusion string // a contract.Conclusion constant
	// Link names the job that wrote the entry, in a form that only the driver
	// reads. It is empty if the driver does not know the job.
	Link string
	// Unknown: the entry does not say that something failed or runs, because
	// the driver does not know the state or a person must act first. Conclusion
	// is only the safe one.
	Unknown bool
	// Running: a result of this name still runs, and Conclusion is a worse one.
	Running bool
	// Unread is why the driver could not read whether this result must be left
	// out. It counts, but the next read can change it.
	Unread error
	// Queued: Conclusion is pending, and the forge says that no job of this name
	// has started. False also if it does not say. A JobReader can leave it unset
	// and say it in Job.
	Queued bool
}

// JobReader is a Reader that can say which job wrote an entry and read its log.
type JobReader interface {
	Reader
	// Jobs returns a lookup of the job that wrote an entry of commit of pull
	// request number. proven is true only with proof that the job ran for them.
	// An error says that the proof could not be read: such an entry can have a
	// job. The lookup reads only what its entry needs, and each run once.
	Jobs(ctx context.Context, repo string, number int64, commit string) func(Status) (job Job, proven bool, err error)
	// Log returns the whole log of that attempt of job. A log of more than
	// limit bytes is an error.
	Log(ctx context.Context, repo string, job Job, limit int) (string, error)
}

// EventReader is a JobReader whose Status.ID values grow with
// completion order across reads of one commit, so wait_event can issue
// stateless cursors for ci_completed.
type EventReader interface {
	JobReader
	OrderedStatusIDs() bool
}

// Job is one attempt of a job of a run.
type Job struct {
	ID, Run, Attempt int64
	Conclusion       string // a contract.Conclusion constant, or empty
	Ran              bool   // false: it has no log
	Queued           bool   // it waits to run, or for another job or a person
}
