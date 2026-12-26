package backend

import (
	"context"
	jsonv2 "encoding/json/v2"
	"errors"
	"slices"
	"time"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/secret"
)

// For all of one read, with the token. It is shorter than the 5 minutes of the
// adapter, so that the backend still answers. Tests shorten it.
var readLimit = 4 * time.Minute

var (
	unavailable       = contract.Response{Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	unknownRepository = contract.Response{Outcome: contract.Refused, Reason: contract.NotFound, Field: "repository"}
)

// view makes the result of one operation. rev has the head of pull.
type view func(ctx context.Context, reader forge.Reader, repository config.Repository, pull forge.Pull, rev contract.Revision) (contract.Payload, error)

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
		ctx, cancel := context.WithTimeout(ctx, readLimit)
		defer cancel()
		token, err := secret.Read(ctx, cfg.Forge.Token)
		if err != nil {
			return unavailable, nil
		}
		reader, err := open.Reader(cfg.Forge.Kind, cfg.Forge.URL, token.Reveal())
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
		data, err := result(ctx, reader, repository, pull, rev)
		if err != nil { // Also not found: the pull request exists.
			return unavailable, nil
		}
		return contract.Response{Outcome: contract.OK, Data: data}, nil
	}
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

func workflowStatus(_ context.Context, _ forge.Reader, _ config.Repository, pull forge.Pull, rev contract.Revision) (contract.Payload, error) {
	return contract.PullState{Revision: rev, State: pull.State, Draft: pull.Draft}, nil
}

func requirements(_ context.Context, _ forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision) (contract.Payload, error) {
	required := []contract.RequiredCheck{}
	for _, name := range repository.RequiredChecks {
		required = append(required, contract.RequiredCheck{Name: name})
	}
	return contract.RequiredChecks{Revision: rev, Checks: required}, nil
}

func status(ctx context.Context, reader forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision) (contract.Payload, error) {
	_, conclusion, err := decide(ctx, reader, repository, rev.Head)
	return contract.CheckSummary{Revision: rev, Conclusion: conclusion}, err
}

func ciStatus(ctx context.Context, reader forge.Reader, repository config.Repository, _ forge.Pull, rev contract.Revision) (contract.Payload, error) {
	list, _, err := decide(ctx, reader, repository, rev.Head)
	return contract.CheckList{Revision: rev, Checks: list}, err
}

// decide reads every entry of the commit and no entry of another one.
func decide(ctx context.Context, reader forge.Reader, repository config.Repository, commit string) ([]contract.Check, string, error) {
	entries, err := reader.Statuses(ctx, repository.Repository, commit)
	if err != nil {
		return nil, "", err
	}
	list, conclusion := checks.Decide(entries, repository.RequiredChecks)
	return list, conclusion, nil
}
