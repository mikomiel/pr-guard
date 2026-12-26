// Package forge is the read interface of a forge: the server that holds pull
// requests and the results of their checks.
package forge

import (
	"context"
	"errors"
)

// Match an error of a Reader with errors.Is. A canceled context of the caller
// also matches context.Canceled or context.DeadlineExceeded.
var (
	ErrNotFound     = errors.New("not found on the forge, or hidden")
	ErrNotPermitted = errors.New("the forge does not permit this")
	ErrUnavailable  = errors.New("the forge is not available")
	ErrInvalid      = errors.New("the answer of the forge is not valid")
)

// Reader reads one forge. Every method returns the whole answer or an error.
// repo is "owner/name" on the forge.
type Reader interface {
	Pull(ctx context.Context, repo string, number int64) (Pull, error)
	// Statuses returns every entry of the commit, the oldest first. An entry
	// does not repeat the commit.
	Statuses(ctx context.Context, repo, commit string) ([]Status, error)
}

// Pull is a pull request.
type Pull struct {
	Number int64
	Head   string // full commit ID
	Base   string // branch name
	State  string // contract.StateOpen, StateClosed or StateMerged
	Draft  bool
}

// Status is one entry of the check results of a commit.
type Status struct {
	ID          int64 // counts per commit
	Name        string
	State       string // as the forge sends it
	Description string
	URL         string
	FromUser    bool // written by a user or program, not by the forge itself
}
