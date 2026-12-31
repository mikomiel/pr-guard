package github

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.BaseReader = (*Client)(nil)

// PullsInto reads the open pull requests into base with one request. More than
// one page of them is an error. A server can ignore the state and base filters,
// so each row is checked again. Pull requests from forks, including deleted
// ones, are kept.
func (c *Client) PullsInto(ctx context.Context, repo, base string) ([]forge.Pull, error) {
	const what = "pull requests into a branch"
	if CheckRepository(repo) != nil || base == "" {
		return nil, errors.New("read " + what + ": bad repository name or branch")
	}
	type row struct {
		Number  int64          `json:"number"`
		State   string         `json:"state"`
		Merged  jsontext.Value `json:"merged_at"` // null if it is not merged
		Draft   *bool          `json:"draft"`
		Title   *string        `json:"title"`
		Body    jsontext.Value `json:"body"` // can be null
		Updated time.Time      `json:"updated_at"`
		Head    struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	query := url.Values{"state": {"open"}, "base": {base},
		"per_page": {strconv.Itoa(pageSize)}, "page": {"1"}}.Encode()
	var rows *[]*row
	header, err := c.get(ctx, what, c.path(repo, "pulls"), query, &rows)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if rows == nil || strings.Contains(header.Get("Link"), `rel="next"`) {
		return nil, invalid
	}
	var found []forge.Pull
	for _, r := range *rows {
		if r == nil || r.Number <= 0 || r.Base.Ref == "" || !strings.EqualFold(r.Base.Repo.FullName, repo) {
			return nil, invalid
		}
		if r.Base.Ref != base {
			continue
		}
		var merged *time.Time
		var body *string
		if r.Draft == nil || r.Title == nil || !contract.IsCommit(r.Head.SHA) ||
			json.Unmarshal(r.Merged, &merged) != nil || json.Unmarshal(r.Body, &body) != nil ||
			r.State != contract.StateOpen && r.State != contract.StateClosed ||
			r.State == contract.StateOpen && merged != nil {
			return nil, invalid
		}
		if r.State != contract.StateOpen {
			continue
		}
		pull := forge.Pull{Number: r.Number, Head: r.Head.SHA, Base: r.Base.Ref, State: r.State,
			Draft: *r.Draft, Changed: r.Updated, Title: *r.Title}
		if body != nil {
			pull.Body = *body
		}
		found = append(found, pull)
	}
	return found, nil
}
