// Package forge is the interface of a forge: the server that holds pull
// requests and the results of their checks.
package forge

import (
	"context"
	"errors"
	"fmt"
)

// Match an error of a Reader or a Writer with errors.Is. A canceled context of
// the caller also matches context.Canceled or context.DeadlineExceeded.
var (
	ErrNotFound     = errors.New("not found on the forge, or hidden")
	ErrNotPermitted = errors.New("the forge does not permit this")
	ErrUnavailable  = errors.New("the forge is not available")
	ErrInvalid      = errors.New("the answer of the forge is not valid")
	ErrRefused      = errors.New("the forge refuses the change")
	// ErrUnknown means that the change can be made or not. Look before you
	// write again.
	ErrUnknown = errors.New("the result of the write is not known")
)

// MissingLabel is the error for a label that the repository does not have.
// Match it with errors.As.
type MissingLabel struct{ Name string }

func (e MissingLabel) Error() string { return fmt.Sprintf("the repository has no label %q", e.Name) }

// Writer changes pull requests. A nil error means that a read shows the change.
// Every error that is not ErrUnknown means that nothing was changed. A Writer
// sends each write once.
type Writer interface {
	// CreatePull returns the number of the new pull request. With ErrUnknown a
	// number that is not 0 is the one the forge gave, which no read confirmed.
	CreatePull(ctx context.Context, repo string, pull NewPull) (int64, error)
	EditPull(ctx context.Context, repo string, number int64, title, body string) error
	// AddLabel and RemoveLabel leave the other labels as they are.
	AddLabel(ctx context.Context, repo string, number int64, name string) error
	RemoveLabel(ctx context.Context, repo string, number int64, name string) error
}

// NewPull is a pull request between two branches of one repository.
type NewPull struct{ Head, Base, Title, Body string }

// Reader reads one forge. Every method returns the whole answer or an error.
// repo is a repository name in the form of the kind of the forge.
type Reader interface {
	Pull(ctx context.Context, repo string, number int64) (Pull, error)
	// Statuses returns the entries that count for the commit, those of one name
	// oldest first. A driver can leave out an entry that a later one replaces, and
	// can give one entry for a name that has several, if its forge does not say
	// which is newer. An entry does not repeat the commit. A driver gives the
	// conclusion of the entry itself, so a failed entry is a failure if its name is required, even if the
	// forge lets it fail.
	Statuses(ctx context.Context, repo, commit string) ([]Status, error)
	// Reviews returns every submitted review of a pull request. A review that
	// is not submitted never leaves the driver.
	Reviews(ctx context.Context, repo string, number int64) ([]Review, error)
}

// Pull is a pull request.
type Pull struct {
	Number int64
	Head   string // full commit ID
	Base   string // branch name
	State  string // contract.StateOpen, StateClosed or StateMerged
	Draft  bool
}

// The states of a submitted review.
const (
	ReviewApproved         = "approved"
	ReviewComment          = "comment"
	ReviewChangesRequested = "changes_requested"
)

// Review is one review of a pull request. Anyone who can comment writes Body.
type Review struct {
	ID           int64  // the newest review has the largest
	State        string // a Review constant
	Commit       string // the commit ID that was reviewed
	Dismissed    bool
	Body         string
	LineComments int64 // comments on lines, which Body does not have
}

// Status is one entry of the check results of a commit.
type Status struct {
	ID         int64 // of the entries of a name, the newest has the largest
	Name       string
	Conclusion string // a contract.Conclusion constant
}
