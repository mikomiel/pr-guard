package backend

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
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
	"github.com/mikomiel/pr-guard/internal/nextstep"
	"github.com/mikomiel/pr-guard/internal/redact"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// For all of one read, with the token. It is shorter than the 5 minutes of the
// adapter, so that the backend still answers. Tests shorten it.
var readLimit = 4 * time.Minute

var (
	unavailable       = contract.Response{Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	unknownRepository = contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "repository"}
)

// view makes the result of one operation. rev has the head of pull. token is the
// one of the reader, so that no text of the server can show it.
type view func(ctx context.Context, cfg *config.Config, reader forge.Reader, repository config.Repository, pull forge.Pull, rev contract.Revision, token secret.Token, raw jsontext.Value) (contract.Payload, error)

// pullRead reads the pull request of a request, also if the result needs only
// its head.
func pullRead(result view) handler {
	return func(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
		var args struct {
			Repository  string `json:"repository"`
			PullRequest int64  `json:"pull_request"`
		}
		if jsonv2.Unmarshal(req.Arguments, &args) != nil || args.PullRequest < 1 {
			return contract.Response{}, errRequest
		}
		if cfg.Forge == nil {
			return unavailable, nil
		}
		repository, refusal := find(cfg, args.Repository)
		if refusal != nil {
			return *refusal, nil
		}
		ctx, cancel := context.WithTimeout(ctx, getReadLimit(ctx))
		defer cancel()
		reader, token, err := connect(ctx, cfg)
		if err != nil {
			return unavailable, nil
		}
		pull, err := reader.Pull(ctx, repository.Repository, args.PullRequest)
		switch {
		case errors.Is(err, forge.ErrNotFound):
			return contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "pull_request"}, nil
		case err != nil:
			return unavailable, nil
		}
		rev := contract.Revision{Repository: repository.Alias, PullRequest: pull.Number, Head: pull.Head}
		data, err := result(ctx, cfg, reader, repository, pull, rev, token, req.Arguments)
		if errors.Is(err, errRequest) {
			return contract.Response{}, errRequest
		}
		if err != nil { // Also not found: the pull request exists.
			return unavailable, nil
		}
		return contract.Response{Outcome: contract.OK, Data: data}, nil
	}
}

// connect reads the token and makes the reader of the forge.
func connect(ctx context.Context, cfg *config.Config) (forge.Reader, secret.Token, error) {
	token, err := secret.Read(ctx, cfg.Forge.Token)
	if err != nil {
		return nil, token, err
	}
	reader, err := openReaderCtx(ctx, cfg.Forge.Kind, cfg.Forge.URL, token.Reveal())
	return reader, token, err
}

// find returns the entry of alias. Without an alias, there must be only one.
func find(cfg *config.Config, alias string) (config.Repository, *contract.Response) {
	if alias == "" {
		if len(cfg.Repositories) == 1 {
			return cfg.Repositories[0], nil
		}
		return config.Repository{}, &contract.Response{Outcome: contract.Invalid, Reason: contract.MissingField, Field: "repository"}
	}
	i := slices.IndexFunc(cfg.Repositories, func(r config.Repository) bool { return r.Alias == alias })
	if i < 0 {
		return config.Repository{}, &unknownRepository
	}
	return cfg.Repositories[i], nil
}

func workflowStatus(ctx context.Context, cfg *config.Config, reader forge.Reader, repository config.Repository, pull forge.Pull, rev contract.Revision, token secret.Token, _ jsontext.Value) (contract.Payload, error) {
	// A read that fails leaves its part out, so the reply is still true.
	state, _ := pullState(ctx, cfg, reader, repository, pull, rev, token)
	return state, nil
}

// stopPolling reports whether err asks the caller to stop sending forge reads.
func stopPolling(err error) bool {
	return errors.Is(err, forge.ErrRateLimited) || errors.Is(err, forge.ErrNotPermitted)
}

// pullState is the state with all that can be read. The error is that of a read
// that failed.
func pullState(ctx context.Context, cfg *config.Config, reader forge.Reader, repository config.Repository, pull forge.Pull, rev contract.Revision, token secret.Token) (contract.PullState, error) {
	state := contract.PullState{Revision: rev, State: pull.State, Draft: pull.Draft}
	// Without all reviews, the findings are absent; a conflict or a failed
	// required check can still decide the next step.
	reviews, reviewsErr := reader.Reviews(ctx, repository.Repository, pull.Number)
	if stopPolling(reviewsErr) {
		if pull.State == contract.StateOpen {
			state.NextStepReason = contract.ReasonReviewsUnavailable
		}
		return state, reviewsErr
	}
	if reviewsErr == nil {
		state.Findings = findings(reviews, rev.Head, token.Reveal())
	}
	// Until it ends, every other step would be refused. The forge can have seen no
	// conflict, or not say it.
	if cfg.StateDir != "" {
		var handle string
		var holds bool
		if cfg.Principal != "" {
			handle, holds = workspace.OfPull(cfg.StateDir, cfg.Principal, repository.Alias, pull.Number)
		}
		if holds || plannable(cfg, repository, pull) && planConflict(ctx, cfg, repository, pull.Number, pull.Head, handle, token) {
			pull.Conflict = forge.ConflictFound
		}
	}
	if pull.State != contract.StateOpen {
		return state, reviewsErr
	}
	if pull.Conflict == forge.ConflictFound && reviewsErr != nil {
		state.NextStep = contract.NextRefresh
		return state, nil
	}
	// Otherwise the step is absent for any statuses.
	if pull.Conflict == forge.ConflictUnknown {
		state.NextStepReason = contract.ReasonConflictUnknown
		return state, reviewsErr
	}
	statuses, err := reader.Statuses(ctx, repository.Repository, rev.Head)
	if err != nil {
		state.NextStepReason = contract.ReasonChecksUnavailable
		if stopPolling(err) || reviewsErr == nil {
			return state, err
		}
		return state, errors.Join(reviewsErr, err)
	}
	for _, entry := range statuses {
		if stopPolling(entry.Unread) {
			state.NextStepReason = contract.ReasonChecksUnavailable
			return state, entry.Unread
		}
	}
	now := time.Now()
	if reviewsErr != nil {
		if nextstep.Decide(pull, statuses, nil, false, repository, now) == contract.NextFixChecks {
			state.NextStep = contract.NextFixChecks
			return state, unreadRequired(statuses, repository)
		}
		state.NextStepReason = contract.ReasonReviewsUnavailable
		return state, reviewsErr
	}
	var unresolved map[int64]bool
	var unread error
	if nextstep.Late(pull, repository, now) {
		unresolved, unread = markQueued(ctx, reader, repository, rev, statuses)
		if stopPolling(unread) {
			state.NextStepReason = contract.ReasonRequiredCheckUnread
			return state, unread
		}
	}
	held, holdErr := holdsOf(cfg, repository, reader).Held(ctx, cfg.Principal, pull.Number)
	if stopPolling(holdErr) {
		state.NextStepReason = contract.ReasonHoldUnavailable
		return state, holdErr
	}
	state.NextStep = nextstep.Decide(pull, statuses, reviews, held, repository, now)
	// What was not read can change any step that depends on whether an
	// unresolved late pending required check has started (such as wait, or
	// release_hold with an unanswered prior-head change request).
	err = holdErr
	if err == nil && unread != nil && queuedChangesStep(pull, statuses, unresolved, reviews, held, repository, now, state.NextStep) {
		err = unread
	}
	run := unreadRequired(statuses, repository)
	switch {
	// The steps above release_hold do not depend on a hold.
	case state.NextStep == contract.NextRefresh, state.NextStep == contract.NextFixChecks,
		state.NextStep == contract.NextAddressReview:
		err = nil
	case err != nil:
		state.NextStep = ""
		if holdErr != nil {
			state.NextStepReason = contract.ReasonHoldUnavailable
		} else {
			state.NextStepReason = contract.ReasonRequiredCheckUnread
		}
	}
	// The unread result can hide a failure, which comes before every other step.
	if run != nil && state.NextStep != contract.NextRefresh && state.NextStep != contract.NextFixChecks {
		state.NextStep = ""
		if state.NextStepReason == "" {
			state.NextStepReason = contract.ReasonRequiredCheckUnread
		}
	}
	// Also a step that stays is not final then.
	return state, errors.Join(err, run)
}

func queuedChangesStep(pull forge.Pull, statuses []forge.Status, unresolved map[int64]bool,
	reviews []forge.Review, held bool, repository config.Repository, now time.Time, step string) bool {
	alt := slices.Clone(statuses)
	for i := range alt {
		if unresolved[alt[i].ID] {
			alt[i].Queued = true
		}
	}
	return nextstep.Decide(pull, alt, reviews, held, repository, now) != step
}

// unreadRequired is why a result of a required check is not final, or nil.
func unreadRequired(entries []forge.Status, repository config.Repository) error {
	newest := checks.Newest(entries)
	for _, name := range repository.RequiredChecks {
		if err := newest[name].Unread; err != nil {
			return err
		}
	}
	return nil
}

// The limits of the contract for findings.
const (
	maxFindings = 20
	maxFinding  = 1000
)

const (
	noText       = "A review requests changes without a text."
	lineComments = "This review has comments on lines that are not shown here."
	leftOut      = "%d more findings are not shown."
	continued    = "[continued] "
)

// findings has the reviews of head that say something: blocking ones first, and
// then the newest first. A change request that its author answered on head is
// not there. A long text has more than one entry if the list has room. It is not
// nil.
func findings(reviews []forge.Review, head, token string) []contract.Finding {
	reviews = slices.Clone(reviews)
	slices.SortFunc(reviews, func(a, b forge.Review) int { return cmp.Compare(b.ID, a.ID) })
	var blockers, others []contract.Finding
	for _, review := range reviews {
		blocking := review.State == forge.ReviewChangesRequested
		if review.Commit != head || review.State == forge.ReviewRequested || review.Dismissed ||
			blocking && nextstep.Answered(reviews, review, head) {
			continue
		}
		text := strings.TrimSpace(redact.Text(review.Body, token))
		if text == "" && blocking {
			text = noText
		}
		if review.LineComments != 0 {
			text = strings.TrimSpace(text + "\n" + lineComments)
		}
		switch {
		case text == "":
		case blocking:
			blockers = append(blockers, contract.Finding{Blocking: true, Text: text})
		default:
			others = append(others, contract.Finding{Text: text})
		}
	}
	list := append(append([]contract.Finding{}, blockers...), others...)
	var last []contract.Finding
	if len(list) > maxFindings {
		rest := list[maxFindings-1:]
		// The blocking entries are first, so the first one left out tells for all.
		last = []contract.Finding{{Blocking: rest[0].Blocking, Text: fmt.Sprintf(leftOut, len(rest))}}
		list = list[:maxFindings-1]
	}
	// Each review has one entry before a long one gets more.
	spare := maxFindings - len(list) - len(last)
	split := []contract.Finding{}
	for _, finding := range list {
		parts := splitFinding(finding.Text, 1+spare)
		spare -= len(parts) - 1
		for _, part := range parts {
			split = append(split, contract.Finding{Blocking: finding.Blocking, Text: part})
		}
	}
	return append(split, last...)
}

// splitFinding cuts text, which is not blank, into at most limit parts that each
// fit in a finding. It cuts at the end of a line or a word if one is near. The
// last part says so if text has more, and keeps the note about line comments.
func splitFinding(text string, limit int) []string {
	var parts []string
	prefix := ""
	for {
		room := maxFinding - len(prefix)
		runes := []rune(text)
		if len(runes) <= room {
			return append(parts, prefix+text)
		}
		if len(parts) == limit-1 {
			note := ""
			if body, found := strings.CutSuffix(text, "\n"+lineComments); found {
				text, note = body, "\n"+lineComments
			}
			return append(parts, prefix+redact.Shorten(text, room-len(note))+note)
		}
		end := room
		for _, mark := range []rune{'\n', ' '} {
			if i := lastRune(runes[:room], mark); i >= room/2 {
				end = i
				break
			}
		}
		parts = append(parts, prefix+strings.TrimSpace(string(runes[:end])))
		text = strings.TrimSpace(string(runes[end:]))
		prefix = continued
	}
}

// lastRune is the index of the last r in runes, or -1.
func lastRune(runes []rune, r rune) int {
	for i, c := range slices.Backward(runes) {
		if c == r {
			return i
		}
	}
	return -1
}

func requirements(_ context.Context, _ *config.Config, _ forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision, _ secret.Token, _ jsontext.Value) (contract.Payload, error) {
	required := []contract.RequiredCheck{}
	for _, name := range repository.RequiredChecks {
		required = append(required, contract.RequiredCheck{Name: name})
	}
	return contract.RequiredChecks{Revision: rev, Checks: required}, nil
}

func status(ctx context.Context, _ *config.Config, reader forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision, _ secret.Token, _ jsontext.Value) (contract.Payload, error) {
	entries, err := reader.Statuses(ctx, repository.Repository, rev.Head)
	if err != nil {
		return nil, err
	}
	_, conclusion := checks.Decide(entries, repository.RequiredChecks)
	return contract.CheckSummary{Revision: rev, Conclusion: conclusion}, nil
}

func ciStatus(ctx context.Context, _ *config.Config, reader forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision, token secret.Token, raw jsontext.Value) (contract.Payload, error) {
	var args struct {
		Compact         bool  `json:"compact"`
		IncludeExcerpts *bool `json:"include_excerpts"`
	}
	if jsonv2.Unmarshal(raw, &args) != nil {
		return nil, errRequest
	}
	entries, err := reader.Statuses(ctx, repository.Repository, rev.Head)
	if err != nil {
		return nil, err
	}
	list, _ := checks.Decide(entries, repository.RequiredChecks)
	includeExcerpts := !args.Compact && (args.IncludeExcerpts == nil || *args.IncludeExcerpts)
	addRunsExcerpts(ctx, reader, repository, rev, entries, list, token.Reveal(), includeExcerpts)
	if args.Compact {
		if list == nil {
			list = []contract.Check{}
		}
		list = slices.DeleteFunc(list, func(c contract.Check) bool {
			return c.Conclusion == contract.ConclusionSuccess || c.Conclusion == contract.ConclusionSkipped
		})
	}
	return contract.CheckList{Revision: rev, Checks: list}, nil
}
