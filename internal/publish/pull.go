package publish

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// PullOutcome is what OpenPull found or did.
type PullOutcome int

const (
	PullUncertain PullOutcome = iota // Look again before any claim of success.
	PullOpen                         // The one open pull request shows the head.
	PullAmbiguous                    // More than one is open.
	PullClosed                       // The one of this publication, or of this branch with none open, is closed or merged.
	PullInTarget                     // The target branch has the commit. None is opened.
)

// PullWant is the pull request of one publication.
type PullWant struct {
	Repository, Branch, Target string
	// Commit is the recorded commit. Head is the tip of Branch, which is Commit
	// or contains it.
	Commit, Head string
	InTarget     bool   // The target branch has Commit.
	Title, Body  string // Those of the record.
}

// PullResult names the pull request. Number is set with PullOpen. Created is
// the number that the forge gave to the create call of this call.
type PullResult struct {
	Outcome         PullOutcome
	Number, Created int64
}

const pullReads = 3

var pullWait = time.Second // Tests shorten it.

var (
	errPull    = errors.New("a pull request needs a repository, two branches and two commits")
	errNotSeen = errors.New("the forge does not show the pull request with the published commit")
)

// Matching returns the open ones of the pull requests of a branch, and reports
// whether the one of a publication of commit, with the tip head, has ended.
// number is the one that the publication opened, or 0.
func Matching(pulls []forge.Pull, commit, head string, number int64) (open []forge.Pull, closed bool) {
	for _, p := range pulls {
		if p.State == contract.StateOpen {
			open = append(open, p)
		} else if p.Head == commit || p.Head == head || p.Number == number {
			closed = true
		}
	}
	return open, closed
}

// OpenPull finds the one pull request of a publication, or opens it. It opens
// at most one and never changes a title or a description that has a text. With
// an error, the outcome is PullUncertain.
func OpenPull(ctx context.Context, reader forge.Reader, writer forge.Writer, want PullWant) (PullResult, error) {
	var result PullResult
	if !config.IsBranch(want.Branch) || !config.IsBranch(want.Target) ||
		strings.EqualFold(want.Branch, want.Target) || !fullID(want.Commit) || !fullID(want.Head) {
		return result, errPull
	}
	number, asked := int64(0), false // number is the one that we opened.
	// Only a create call with an unknown result can leave the description empty.
	// After a confirmed one, a person emptied it.
	unfilled := false
	var lost error // Of a create call with an unknown result.
	for read := 1; ; read++ {
		pulls, err := reader.Pulls(ctx, want.Repository, want.Branch, want.Target)
		if err != nil {
			return result, err
		}
		open, closed := Matching(pulls, want.Commit, want.Head, number)
		switch {
		case len(open) > 1:
			result.Outcome = PullAmbiguous
			return result, nil
		case closed:
			result.Outcome = PullClosed
			return result, nil
		case len(open) == 1 && open[0].Head == want.Head:
			p := open[0]
			// Only this proves that the empty description is of an interrupted
			// call, and not the text of a person.
			if unfilled && p.Number == number && p.Title == want.Title && p.Body == "" && want.Body != "" {
				if err := writer.EditPull(ctx, want.Repository, p.Number, p.Title, want.Body); err != nil {
					return result, err
				}
			}
			result.Outcome, result.Number = PullOpen, p.Number
			return result, nil
		case len(open) == 0 && lost != nil:
			return result, lost
		// A new pull request of this branch would have the old commits again.
		case len(open) == 0 && len(pulls) > 0:
			result.Outcome = PullClosed
			return result, nil
		case len(open) == 1 || asked: // The forge can need a moment.
		case want.InTarget:
			result.Outcome = PullInTarget
			return result, nil
		default:
			asked = true
			result.Created, err = writer.CreatePull(ctx, want.Repository,
				forge.NewPull{Head: want.Branch, Base: want.Target, Title: want.Title, Body: want.Body})
			unfilled = errors.Is(err, forge.ErrUnknown)
			if unfilled {
				lost = err
			} else if err != nil {
				return result, err
			}
			if result.Created != 0 {
				number = result.Created
			}
			read = 0
			continue
		}
		if read == pullReads {
			return result, errNotSeen
		}
		if err := pause(ctx); err != nil {
			return result, err
		}
	}
}

// pause waits for the forge between two reads.
func pause(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(pullWait):
		return nil
	}
}
