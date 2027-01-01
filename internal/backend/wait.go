package backend

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/binary"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
)

// A wait reads the forge at most this often; only its last read, at the timeout,
// can follow sooner. That read can take waitMargin longer, which is less than the
// adapter allows on top of timeout_ms. Tests shorten pollInterval.
var pollInterval = 20 * time.Second

const (
	waitMargin        = 30 * time.Second
	maxTokenRefreshes = 3
)

var unknownCursor = contract.Response{Outcome: contract.Refused, Reason: contract.UnknownCursor, Field: "after"}

type waitArguments struct {
	Repository  string `json:"repository"`
	PullRequest int64  `json:"pull_request"`
	After       int64  `json:"after"`
	TimeoutMS   int64  `json:"timeout_ms"`
	Until       string `json:"until"`
}

// waitEvent is wait_event. The backend keeps no watch: this process reads until
// it has an answer or the time is over.
func waitEvent(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	var args waitArguments
	if jsonv2.Unmarshal(req.Arguments, &args) != nil || args.PullRequest < 1 || args.After < 0 ||
		args.TimeoutMS < 1 || args.TimeoutMS > 7_200_000 || args.Until != "" && args.Until != contract.UntilSettled {
		return contract.Response{}, errRequest
	}
	if cfg.Forge == nil {
		return unavailable, nil
	}
	repository, refusal := find(cfg, args.Repository)
	if refusal != nil {
		return *refusal, nil
	}
	end := time.Now().Add(time.Duration(args.TimeoutMS) * time.Millisecond)
	ctx, cancel := context.WithDeadline(ctx, end.Add(waitMargin))
	defer cancel()
	reader, token, err := connect(ctx, cfg)
	if err != nil {
		return unavailable, nil
	}
	return await(ctx, cfg, reader, repository, token, args, end), nil
}

// await reads until it has an event or end has passed. A read that fails is
// tried again, and is never an event.
func await(ctx context.Context, cfg *config.Config, reader forge.Reader, repository config.Repository, token secret.Token,
	args waitArguments, end time.Time) contract.Response {
	// Only an EventReader with ordered status IDs can issue stateless cursors
	// for ci_completed. Without one there is no ci_completed, and so no cursor.
	eventReader, hasEvents := reader.(forge.EventReader)
	hasCursors := hasEvents && eventReader.OrderedStatusIDs()
	jobReader, _ := reader.(forge.JobReader)
	switch {
	case !hasCursors && args.Until == "":
		return unavailable
	case !hasCursors && args.After > 0:
		return unknownCursor
	}
	rev := contract.Revision{Repository: repository.Alias, PullRequest: args.PullRequest}
	event := func(name string) contract.Response {
		return contract.Response{Outcome: contract.OK, Data: contract.Event{Revision: rev, Cursor: args.After, Event: name}}
	}
	refreshes, refreshedStreak := 0, false
	for {
		last := !time.Now().Before(end)
		pull, lost := reader.Pull(ctx, repository.Repository, args.PullRequest)
		err, settled := lost, false
		var done *contract.Event
		switch {
		case errors.Is(lost, forge.ErrNotFound) && rev.Head == "":
			return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "pull_request"}
		case lost == nil:
			rev.Head = pull.Head
			if args.After > 0 && args.After&^maxEntry != cursorMark(repository.Repository, rev.PullRequest, rev.Head) {
				return unknownCursor
			}
			if args.Until == contract.UntilSettled {
				settled, err = isSettled(ctx, cfg, reader, repository, pull, rev, token)
			} else {
				done, err = completed(ctx, jobReader, repository, rev, args.After)
				// A result that was not read is not one that is not there.
				lost = err
			}
		}
		if err == nil {
			refreshedStreak = false
		} else if errors.Is(err, forge.ErrUnauthorized) && (len(cfg.Forge.Token.Command) > 0 || cfg.Forge.Token.File != "") && !refreshedStreak && refreshes < maxTokenRefreshes {
			freshReader, freshToken, cerr := connect(ctx, cfg)
			if cerr != nil || freshToken.Reveal() == token.Reveal() {
				return unavailable
			}
			reader, token = freshReader, freshToken
			eventReader, hasEvents = reader.(forge.EventReader)
			hasCursors = hasEvents && eventReader.OrderedStatusIDs()
			jobReader, _ = reader.(forge.JobReader)
			switch {
			case !hasCursors && args.Until == "":
				return unavailable
			case !hasCursors && args.After > 0:
				return unknownCursor
			}
			refreshes++
			refreshedStreak = true
			continue
		}
		// More requests would not help, a rate limit asks for none, and an
		// oversized reply cannot recover on a retry.
		if errors.Is(err, forge.ErrNotPermitted) || errors.Is(err, forge.ErrRateLimited) || errors.Is(err, forge.ErrTooLarge) {
			return unavailable
		}
		switch {
		case settled:
			return event(contract.EventSettled)
		case done != nil:
			return contract.Response{Outcome: contract.OK, Data: *done}
		}
		// Only a read that began at end or later can give a timeout.
		if last {
			// A timeout names the head at the end of the wait, and says that
			// nothing happened.
			if lost != nil || ctx.Err() != nil {
				return unavailable
			}
			return event(contract.EventTimeout)
		}
		// The next read is at end if another one there would follow too soon.
		rest := time.Until(end)
		interval := getPollInterval(ctx)
		pause := interval
		if rest < 2*interval {
			pause = rest
		}
		select {
		case <-ctx.Done():
			return unavailable
		case <-time.After(pause):
		}
	}
}

// isSettled reports whether the pull request is not open, or its next step is
// known and is not wait.
func isSettled(ctx context.Context, cfg *config.Config, reader forge.Reader, repository config.Repository, pull forge.Pull,
	rev contract.Revision, token secret.Token) (bool, error) {
	if pull.State != contract.StateOpen {
		return true, nil
	}
	state, err := pullState(ctx, cfg, reader, repository, pull, rev, token)
	return err == nil && state.NextStep != "" && state.NextStep != contract.NextWait, err
}

// A cursor is the ID of the status entry that ended a job, below a mark of the
// repository, pull request and commit. So it is all that a later wait needs,
// and IDs of the entries of a commit only grow. Together they fit the 53 bits of
// a cursor.
const (
	entryBits = 20
	markBits  = 53 - entryBits
	maxEntry  = 1<<entryBits - 1
)

func cursorMark(repository string, number int64, head string) int64 {
	sum := sha256.Sum256(fmt.Appendf(nil, "%s %d %s", strings.ToLower(repository), number, head))
	return int64(binary.BigEndian.Uint64(sum[:])>>(64-markBits)) << entryBits
}

var errEntry = errors.New("a status entry has too large an ID for a cursor")

// completed returns the event of the oldest current result after the cursor
// after whose run can be proven, or nil. Current is the newest entry of a name,
// as in ci_status. So a job that ends late has a new, higher ID, and a result
// that another run or attempt replaced is never reported.
func completed(ctx context.Context, reader forge.JobReader, repository config.Repository, rev contract.Revision,
	after int64) (*contract.Event, error) {
	entries, err := reader.Statuses(ctx, repository.Repository, rev.Head)
	if err != nil {
		return nil, err
	}
	rawNewest := checks.Newest(entries)
	// An older result can take the place of this one on the next read, and a
	// later event would move the cursor past it.
	for _, entry := range rawNewest {
		if entry.Unread != nil {
			return nil, entry.Unread
		}
	}
	var ended []forge.Status
	for _, entry := range uniqueShown(rawNewest, repository.RequiredChecks) {
		if entry.ID > after&maxEntry && entry.Conclusion != contract.ConclusionPending {
			ended = append(ended, entry)
		}
	}
	slices.SortFunc(ended, func(a, b forge.Status) int { return cmp.Compare(a.ID, b.ID) })
	jobOf := reader.Jobs(ctx, repository.Repository, rev.PullRequest, rev.Head)
	// Oldest first, so a wait reads no more runs than its event needs.
	for _, entry := range ended {
		job, proven, err := jobOf(entry)
		// A later event would move the cursor past this one.
		if err != nil {
			return nil, err
		}
		// Another conclusion: the job was started again after the entry.
		if !proven || !jobMatchesConclusion(entry.Conclusion, job) {
			continue
		}
		if entry.ID > maxEntry {
			return nil, errEntry
		}
		return &contract.Event{Revision: rev, RunID: job.Run, Attempt: job.Attempt, Event: contract.EventCompleted,
			Cursor: cursorMark(repository.Repository, rev.PullRequest, rev.Head) | entry.ID}, nil
	}
	return nil, nil
}
