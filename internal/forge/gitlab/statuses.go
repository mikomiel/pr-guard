package gitlab

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

type statusRow struct {
	ID           int64   `json:"id"`
	Name         *string `json:"name"`
	Status       *string `json:"status"`
	SHA          string  `json:"sha"`
	AllowFailure *bool   `json:"allow_failure"`
}

// Statuses returns every commit status entry for commit, preserving native
// GitLab IDs so checks.Newest selects the latest entry per name. AllowFailure
// is decoded for type validation only: a failed entry stays a failure so a
// required check cannot pass on a failed run.
func (c *Client) Statuses(ctx context.Context, repo, commit string) ([]forge.Status, error) {
	const what = "statuses"
	if CheckRepository(repo) != nil || !contract.IsCommit(commit) {
		return nil, errors.New("read statuses: bad repository name or commit ID")
	}
	target := c.apiURL("projects", repo, "repository", "commits", commit, "statuses")
	query := url.Values{
		"all":      {"true"},
		"order_by": {"id"},
		"sort":     {"asc"},
	}
	rows, err := readPages(ctx, c, what, target, query, func(r statusRow) int64 { return r.ID })
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	entries := make([]forge.Status, 0, len(rows))
	for _, row := range rows {
		if row.ID <= 0 || row.Name == nil || row.Status == nil || (row.SHA != "" && row.SHA != commit) {
			return nil, invalid
		}
		conclusion, known, queued := conclude(*row.Status)
		entries = append(entries, forge.Status{
			ID:         row.ID,
			Name:       *row.Name,
			Conclusion: conclusion,
			Unknown:    !known,
			Queued:     queued,
		})
	}
	return entries, nil
}

// conclude maps a GitLab commit status state to its conclusion, whether the
// state is known without human action, and whether the job has not started yet.
// Unknown states fail closed as failure.
func conclude(state string) (conclusion string, known bool, queued bool) {
	switch state {
	case "success":
		return contract.ConclusionSuccess, true, false
	case "running", "canceling":
		return contract.ConclusionPending, true, false
	case "pending", "created", "waiting_for_resource", "preparing":
		return contract.ConclusionPending, true, true
	case "manual", "scheduled":
		return contract.ConclusionPending, false, true
	case "failed":
		return contract.ConclusionFailure, true, false
	case "canceled":
		return contract.ConclusionCanceled, true, false
	case "skipped":
		return contract.ConclusionSkipped, true, false
	default:
		// Unknown states fail closed because nothing says they will finish.
		return contract.ConclusionFailure, false, false
	}
}
