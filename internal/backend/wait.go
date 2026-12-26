package backend

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
)

// A wait reads the forge at most this often; only its last read, at the timeout,
// can follow sooner. That read can take waitMargin longer, which is less than the
// adapter allows on top of timeout_ms. Tests shorten pollInterval.
var pollInterval = 20 * time.Second

const waitMargin = 30 * time.Second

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
	// Without until, the backend has no event yet.
	if cfg.Forge == nil || args.Until == "" {
		return unavailable, nil
	}
	repository, refusal := find(cfg, args.Repository)
	if refusal != nil {
		return *refusal, nil
	}
	if args.After > 0 { // The backend has given no cursor.
		return unknownCursor, nil
	}
	end := time.Now().Add(time.Duration(args.TimeoutMS) * time.Millisecond)
	ctx, cancel := context.WithDeadline(ctx, end.Add(waitMargin))
	defer cancel()
	reader, token, err := connect(ctx, cfg)
	if err != nil {
		return unavailable, nil
	}
	return await(ctx, reader, repository, token, args, end), nil
}

// await reads until the pull request settles or end has passed. A read that
// fails is tried again, and is never an event.
func await(ctx context.Context, reader forge.Reader, repository config.Repository, token secret.Token,
	args waitArguments, end time.Time) contract.Response {
	rev := contract.Revision{Repository: repository.Alias, PullRequest: args.PullRequest}
	event := func(name string) contract.Response {
		return contract.Response{Outcome: contract.OK, Data: contract.Event{Revision: rev, Cursor: args.After, Event: name}}
	}
	for {
		last := !time.Now().Before(end)
		pull, lost := reader.Pull(ctx, repository.Repository, args.PullRequest)
		err, settled := lost, false
		switch {
		case errors.Is(lost, forge.ErrNotFound) && rev.Head == "":
			return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "pull_request"}
		case lost == nil:
			rev.Head = pull.Head
			settled, err = isSettled(ctx, reader, repository, pull, rev, token)
		}
		// More requests would not help, and a rate limit asks for none.
		if errors.Is(err, forge.ErrNotPermitted) || errors.Is(err, forge.ErrRateLimited) {
			return unavailable
		}
		if settled {
			return event(contract.EventSettled)
		}
		// Only a read that began at end or later can give a timeout.
		if last {
			// A timeout names the head at the end of the wait.
			if lost != nil {
				return unavailable
			}
			return event(contract.EventTimeout)
		}
		// The next read is at end if another one there would follow too soon.
		rest := time.Until(end)
		pause := pollInterval
		if rest < 2*pollInterval {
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
func isSettled(ctx context.Context, reader forge.Reader, repository config.Repository, pull forge.Pull,
	rev contract.Revision, token secret.Token) (bool, error) {
	if pull.State != contract.StateOpen {
		return true, nil
	}
	state, err := pullState(ctx, reader, repository, pull, rev, token)
	return state.NextStep != "" && state.NextStep != contract.NextWait, err
}
