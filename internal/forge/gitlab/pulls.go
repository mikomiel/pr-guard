package gitlab

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.BaseReader = (*Client)(nil)

type mrRow struct {
	IID                 int64          `json:"iid"`
	State               string         `json:"state"`
	Draft               *bool          `json:"draft"`
	SHA                 string         `json:"sha"`
	SourceBranch        string         `json:"source_branch"`
	TargetBranch        string         `json:"target_branch"`
	SourceProjectID     jsontext.Value `json:"source_project_id"`
	TargetProjectID     *int64         `json:"target_project_id"`
	HasConflicts        *bool          `json:"has_conflicts"`
	DetailedMergeStatus string         `json:"detailed_merge_status"`
	UpdatedAt           time.Time      `json:"updated_at"`
	Title               *string        `json:"title"`
	Description         jsontext.Value `json:"description"`
}

func mapState(s string) (string, error) {
	switch s {
	case "opened":
		return contract.StateOpen, nil
	case "closed":
		return contract.StateClosed, nil
	case "merged":
		return contract.StateMerged, nil
	case "locked":
		return "", forge.ErrUnavailable
	default:
		return "", forge.ErrInvalid
	}
}

func mapConflict(detailed string, hasConflicts *bool) string {
	switch detailed {
	case "", "unchecked", "checking", "approvals_syncing", "broken_status", "preparing":
		return forge.ConflictUnknown
	case "conflict":
		return forge.ConflictFound
	}
	if hasConflicts == nil {
		return forge.ConflictUnknown
	}
	if *hasConflicts {
		return forge.ConflictFound
	}
	switch detailed {
	case "mergeable", "ci_must_pass", "ci_still_running", "discussions_not_resolved",
		"draft_status", "not_approved", "requested_changes", "need_rebase",
		"external_status_checks", "status_checks_must_pass", "blocked_status",
		"commits_status", "jira_association_missing", "merge_time", "not_open":
		return forge.ConflictNone
	default:
		return forge.ConflictUnknown
	}
}

// projectID resolves repo to its numeric GitLab project ID without caching.
func (c *Client) projectID(ctx context.Context, repo string) (int64, error) {
	const what = "repository"
	var reply struct {
		ID                int64  `json:"id"`
		PathWithNamespace string `json:"path_with_namespace"`
	}
	if _, err := c.get(ctx, what, c.apiURL("projects", repo), "", &reply); err != nil {
		return 0, err
	}
	if reply.ID <= 0 || !strings.EqualFold(reply.PathWithNamespace, repo) {
		return 0, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return reply.ID, nil
}

// branchTip reads the commit of branch in projectSeg. A missing branch on an
// existing merge request fails closed as ErrUnavailable, not ErrNotFound.
func (c *Client) branchTip(ctx context.Context, projectSeg, branch string) (string, error) {
	const what = "source branch"
	var reply struct {
		Name   string `json:"name"`
		Commit struct {
			ID string `json:"id"`
		} `json:"commit"`
	}
	if _, err := c.get(ctx, what, c.apiURL("projects", projectSeg, "repository", "branches", branch), "", &reply); err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			return "", fmt.Errorf("read %s: %w", what, forge.ErrUnavailable)
		}
		return "", err
	}
	if reply.Name != branch || !contract.IsCommit(reply.Commit.ID) {
		return "", fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return reply.Commit.ID, nil
}

func parseListedMR(what string, r mrRow) (forge.Pull, error) {
	var body *string
	if r.Draft == nil || r.Title == nil || !contract.IsCommit(r.SHA) || json.Unmarshal(r.Description, &body) != nil {
		return forge.Pull{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	state, err := mapState(r.State)
	if err != nil {
		return forge.Pull{}, fmt.Errorf("read %s: %w", what, err)
	}
	p := forge.Pull{Number: r.IID, Head: r.SHA, Base: r.TargetBranch, State: state, Draft: *r.Draft, Changed: r.UpdatedAt, Title: *r.Title}
	if body != nil {
		p.Body = *body
	}
	return p, nil
}

// Pull reads one merge request. For an open merge request it verifies the
// source branch tip so a stale sha cannot mask a newer push.
func (c *Client) Pull(ctx context.Context, repo string, number int64) (forge.Pull, error) {
	const what = "pull request"
	if CheckRepository(repo) != nil || number <= 0 {
		return forge.Pull{}, errors.New("read pull request: bad repository name or number")
	}
	pid, err := c.projectID(ctx, repo)
	if err != nil {
		return forge.Pull{}, err
	}
	var r mrRow
	if _, err := c.get(ctx, what, c.apiURL("projects", repo, "merge_requests", strconv.FormatInt(number, 10)), "", &r); err != nil {
		return forge.Pull{}, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if r.IID != number || r.Draft == nil || r.TargetBranch == "" || r.TargetProjectID == nil || *r.TargetProjectID != pid || !contract.IsCommit(r.SHA) {
		return forge.Pull{}, invalid
	}
	state, err := mapState(r.State)
	if err != nil {
		return forge.Pull{}, fmt.Errorf("read %s: %w", what, err)
	}
	pull := forge.Pull{Number: number, Head: r.SHA, Base: r.TargetBranch, State: state, Draft: *r.Draft}
	if state != contract.StateOpen {
		return pull, nil
	}
	var srcID *int64
	if r.SourceBranch == "" || json.Unmarshal(r.SourceProjectID, &srcID) != nil {
		return forge.Pull{}, invalid
	}
	if srcID == nil || *srcID <= 0 {
		return forge.Pull{}, fmt.Errorf("read %s: %w", what, forge.ErrUnavailable)
	}
	projectSeg := repo
	if *srcID != pid {
		projectSeg = strconv.FormatInt(*srcID, 10)
	}
	tip, err := c.branchTip(ctx, projectSeg, r.SourceBranch)
	if err != nil {
		return forge.Pull{}, err
	}
	if tip != r.SHA {
		pull.Head = tip
		return pull, nil
	}
	pull.Changed = r.UpdatedAt
	pull.Conflict = mapConflict(r.DetailedMergeStatus, r.HasConflicts)
	return pull, nil
}

// Pulls reads every merge request from head in repo into base (or any branch
// if base is empty). Fork merge requests are skipped after re-checking every row.
func (c *Client) Pulls(ctx context.Context, repo, head, base string) ([]forge.Pull, error) {
	const what = "pull requests"
	if CheckRepository(repo) != nil || head == "" {
		return nil, errors.New("read pull requests: bad repository name or branch")
	}
	pid, err := c.projectID(ctx, repo)
	if err != nil {
		return nil, err
	}
	query := url.Values{"state": {"all"}, "source_branch": {head}, "order_by": {"created_at"}, "sort": {"asc"}}
	if base != "" {
		query.Set("target_branch", base)
	}
	all, err := readPages(ctx, c, what, c.apiURL("projects", repo, "merge_requests"), query, func(r mrRow) int64 { return r.IID })
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	var found []forge.Pull
	for _, r := range all {
		var srcID *int64
		if r.SourceBranch == "" || r.TargetBranch == "" || r.TargetProjectID == nil || *r.TargetProjectID != pid || json.Unmarshal(r.SourceProjectID, &srcID) != nil {
			return nil, invalid
		}
		if srcID == nil || *srcID != pid || r.SourceBranch != head || base != "" && r.TargetBranch != base {
			continue
		}
		pull, err := parseListedMR(what, r)
		if err != nil {
			return nil, err
		}
		found = append(found, pull)
	}
	if slices.ContainsFunc(found, func(p forge.Pull) bool { return p.State == contract.StateOpen }) {
		tip, err := c.branchTip(ctx, repo, head)
		if err != nil {
			return nil, err
		}
		for i := range found {
			if found[i].State == contract.StateOpen && found[i].Head != tip {
				found[i].Head, found[i].Changed = tip, time.Time{}
			}
		}
	}
	return found, nil
}

// PullsInto reads open merge requests into base in one request. More than one
// page fails closed. Merge requests from forks, including deleted ones, are kept.
func (c *Client) PullsInto(ctx context.Context, repo, base string) ([]forge.Pull, error) {
	const what = "pull requests into a branch"
	if CheckRepository(repo) != nil || base == "" {
		return nil, errors.New("read " + what + ": bad repository name or branch")
	}
	pid, err := c.projectID(ctx, repo)
	if err != nil {
		return nil, err
	}
	query := url.Values{"state": {"opened"}, "target_branch": {base}, "per_page": {strconv.Itoa(pageSize)}, "page": {"1"}}.Encode()
	var rows *[]*mrRow
	header, err := c.get(ctx, what, c.apiURL("projects", repo, "merge_requests"), query, &rows)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if rows == nil || header.Get("X-Next-Page") != "" {
		return nil, invalid
	}
	if h := header.Get("X-Total"); h != "" {
		total, err := strconv.ParseUint(h, 10, 64)
		if err != nil || total != uint64(len(*rows)) {
			return nil, invalid
		}
	}
	var found []forge.Pull
	for _, r := range *rows {
		if r == nil || r.IID <= 0 || r.TargetBranch == "" || r.TargetProjectID == nil || *r.TargetProjectID != pid {
			return nil, invalid
		}
		if r.TargetBranch != base {
			continue
		}
		pull, err := parseListedMR(what, *r)
		if err != nil {
			return nil, err
		}
		if pull.State == contract.StateOpen {
			found = append(found, pull)
		}
	}
	return found, nil
}
