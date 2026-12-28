package forgejo

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"

	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.HistoryReader = (*Client)(nil)

// repoLabel finds name in the labels of the repository, without those of its
// organization.
func (c *Client) repoLabel(ctx context.Context, what string, parts []string, name string) (label, error) {
	list := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "labels")
	// The list is in the order of the names, so only a repeated ID shows a move.
	// A delete and an add between two pages can still hide a label, which is then
	// a missing one: nothing is written.
	all, err := readAll(what, unique(func(l label) int64 { return l.ID }), func(page int) ([]label, string, error) {
		list.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var rows []label
		header, err := c.get(ctx, what, list, &rows)
		if err != nil {
			return nil, "", err
		}
		if slices.ContainsFunc(rows, func(l label) bool { return l.ID <= 0 || l.Name == nil || l.Exclusive == nil }) {
			return nil, "", fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
		}
		return rows, header.Get("X-Total-Count"), nil
	})
	if err != nil {
		return label{}, err
	}
	var matches []label
	for _, l := range all {
		if *l.Name == name {
			matches = append(matches, l)
		}
	}
	switch len(matches) {
	case 0:
		return label{}, fmt.Errorf("%s: %w", what, forge.MissingLabel{Name: name})
	case 1:
		return matches[0], nil
	}
	return label{}, fmt.Errorf("%s: more than one label has this name: %w", what, forge.ErrRefused)
}

// History reads the labels of a pull request and all pages of its timeline.
// Pages are re-read from the start if the list moves across requests; a page
// larger than maxBody fails with forge.ErrTooLarge.
func (c *Client) History(ctx context.Context, repo string, number int64, name string) (forge.History, error) {
	const what = "label history"
	var none forge.History
	parts, err := split(repo)
	if err != nil || number <= 0 || name == "" {
		return none, errors.New("read " + what + ": bad repository name, number or label")
	}
	found, err := c.repoLabel(ctx, what, parts, name)
	if err != nil {
		return none, err
	}
	issue := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "issues", strconv.FormatInt(number, 10))
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	// The labels are read before the timeline. If somebody takes the label off and
	// puts it on again in between, the timeline then shows it.
	var on *[]label
	if _, err := c.get(ctx, what, issue.JoinPath("labels"), &on); err != nil {
		return none, err
	}
	if on == nil || slices.ContainsFunc(*on, func(l label) bool { return l.ID <= 0 }) {
		return none, invalid
	}
	type timelineRow struct {
		ID    int64   `json:"id"`
		Type  string  `json:"type"`
		Body  *string `json:"body"`
		Label *label  `json:"label"`
		User  *struct {
			ID int64 `json:"id"`
		} `json:"user"`
	}
	timeline := issue.JoinPath("timeline")
	all, err := readAll(what, unique(func(r *timelineRow) int64 { return r.ID }), func(page int) ([]*timelineRow, string, error) {
		timeline.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var rows *[]*timelineRow
		header, err := c.get(ctx, what, timeline, &rows)
		if err != nil {
			return nil, "", err
		}
		count := header.Get("X-Total-Count")
		// Forgejo answers null for an empty timeline, and a null row for an
		// entry that it could not load.
		if rows == nil {
			if count == "0" {
				return nil, "0", nil
			}
			return nil, "", invalid
		}
		seen := map[int64]bool{}
		for _, row := range *rows {
			if row == nil || row.ID <= 0 || seen[row.ID] || row.Type == "" {
				return nil, "", invalid
			}
			seen[row.ID] = true
		}
		return *rows, count, nil
	})
	if err != nil {
		return none, err
	}
	history := forge.History{Unusable: found.replaces() || !removable(name)}
	for _, row := range all {
		if row.Type != "comment" && row.Type != "label" {
			continue
		}
		if row.Body == nil || row.User == nil || row.User.ID == 0 {
			return none, invalid
		}
		if row.Type == "comment" {
			history.Comments = append(history.Comments, forge.Comment{ID: row.ID, User: row.User.ID, Body: *row.Body})
			continue
		}
		// The body is "1" for an added label and empty for a removed one.
		if row.Label == nil || row.Label.ID <= 0 || *row.Body != "1" && *row.Body != "" {
			return none, invalid
		}
		if row.Label.ID == found.ID {
			history.Events = append(history.Events, forge.LabelEvent{ID: row.ID, User: row.User.ID, Added: *row.Body == "1"})
		}
	}
	slices.SortFunc(history.Events, func(a, b forge.LabelEvent) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(history.Comments, func(a, b forge.Comment) int { return cmp.Compare(a.ID, b.ID) })
	history.Present = slices.ContainsFunc(*on, func(l label) bool { return l.ID == found.ID })
	return history, nil
}

// Comment adds one comment to a pull request.
func (w *Writer) Comment(ctx context.Context, repo string, number int64, body string) error {
	const what = "add comment"
	parts, err := split(repo)
	if err != nil || number <= 0 || body == "" {
		return errors.New(what + ": bad repository name, number or text")
	}
	base := w.client.base.JoinPath("api/v1/repos", parts[0], parts[1])
	n := strconv.FormatInt(number, 10)
	// The comment path is that of issues, which also serves a plain issue.
	if _, err := w.client.get(ctx, what, base.JoinPath("pulls", n), &pullReply{}); err != nil {
		return err
	}
	type comment struct {
		ID   int64   `json:"id"`
		Body *string `json:"body"`
	}
	var created, got comment
	in := map[string]string{"body": body}
	if err := w.send(ctx, what, http.MethodPost, base.JoinPath("issues", n, "comments"), in, &created, http.StatusCreated); err != nil {
		return err
	}
	if created.ID <= 0 {
		return unknown(ctx, what)
	}
	path := base.JoinPath("issues/comments", strconv.FormatInt(created.ID, 10))
	if _, err := w.client.get(ctx, what, path, &got); err != nil || got.Body == nil || *got.Body != body {
		return unknown(ctx, what)
	}
	return nil
}
