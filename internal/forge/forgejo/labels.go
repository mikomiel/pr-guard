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
// Forgejo sets timeline X-Total-Count to the returned page length rather than
// the global total, so page-local reads continue until an empty page and
// re-read non-empty pages to detect mid-read deletions. A server returning a
// global X-Total-Count is also accepted. A page larger than maxBody or a list
// larger than maxRows fails with forge.ErrTooLarge.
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
	type timelineSnap struct {
		id      int64
		kind    string
		body    string
		labelID int64
		userID  int64
	}
	timeline := issue.JoinPath("timeline")
	readTimelinePage := func(page int) ([]timelineSnap, int64, error) {
		timeline.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var raw *[]*timelineRow
		header, err := c.get(ctx, what, timeline, &raw)
		if err != nil {
			return nil, 0, err
		}
		count, err := strconv.ParseUint(header.Get("X-Total-Count"), 10, 63)
		if err != nil {
			return nil, 0, invalid
		}
		if count > maxRows {
			return nil, 0, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
		}
		// Forgejo answers null for an empty timeline, and a null row for an
		// entry that it could not load.
		if raw == nil {
			if page == 1 && count != 0 {
				return nil, 0, invalid
			}
			return nil, int64(count), nil
		}
		if int64(len(*raw)) > int64(count) {
			return nil, 0, invalid
		}
		seen := map[int64]bool{}
		snaps := make([]timelineSnap, len(*raw))
		for i, row := range *raw {
			if row == nil || row.ID <= 0 || seen[row.ID] || row.Type == "" {
				return nil, 0, invalid
			}
			seen[row.ID] = true
			snap := timelineSnap{id: row.ID, kind: row.Type}
			if row.Type == "comment" || row.Type == "label" {
				if row.Body == nil || row.User == nil || row.User.ID == 0 {
					return nil, 0, invalid
				}
				snap.body, snap.userID = *row.Body, row.User.ID
				if row.Type == "label" {
					// The body is "1" for an added label and empty for a removed one.
					if row.Label == nil || row.Label.ID <= 0 || snap.body != "1" && snap.body != "" {
						return nil, 0, invalid
					}
					snap.labelID = row.Label.ID
				}
			}
			snaps[i] = snap
		}
		return snaps, int64(count), nil
	}
next:
	for range maxReads {
		all := []timelineSnap{}
		var pageSnaps [][]timelineSnap
		seen := map[int64]bool{}
		isGlobal := false
		var globalTotal int64
		for n := 1; ; n++ {
			snaps, count, err := readTimelinePage(n)
			if err != nil {
				return none, err
			}
			if len(snaps) == 0 {
				switch {
				case n == 1 && count == 0:
					break
				case n == 1:
					continue next
				case isGlobal && count == globalTotal && int64(len(all)) == globalTotal:
					break
				case isGlobal:
					continue next
				case count == 0 || count == int64(len(all)):
					break
				default:
					continue next
				}
				break
			}
			if count > int64(len(snaps)) {
				if isGlobal && count != globalTotal {
					continue next
				}
				if !isGlobal && n > 1 {
					continue next
				}
				isGlobal, globalTotal = true, count
			} else if isGlobal && count != globalTotal {
				continue next
			}
			if len(all)+len(snaps) > maxRows {
				return none, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
			}
			for _, s := range snaps {
				if seen[s.id] {
					continue next
				}
				seen[s.id] = true
			}
			pageSnaps = append(pageSnaps, snaps)
			all = append(all, snaps...)
			if isGlobal {
				if int64(len(all)) == globalTotal {
					break
				}
				if int64(len(all)) > globalTotal {
					continue next
				}
			}
		}
		recheckPages := len(pageSnaps)
		if isGlobal {
			recheckPages = len(pageSnaps) - 1
		}
		for p := 1; p <= recheckPages; p++ {
			snaps, count, err := readTimelinePage(p)
			if err != nil {
				return none, err
			}
			if isGlobal && count != globalTotal || !isGlobal && count != int64(len(snaps)) || !slices.Equal(snaps, pageSnaps[p-1]) {
				continue next
			}
		}
		history := forge.History{Unusable: found.replaces() || !removable(name)}
		for _, s := range all {
			switch s.kind {
			case "comment":
				history.Comments = append(history.Comments, forge.Comment{ID: s.id, User: s.userID, Body: s.body})
			case "label":
				if s.labelID == found.ID {
					history.Events = append(history.Events, forge.LabelEvent{ID: s.id, User: s.userID, Added: s.body == "1"})
				}
			}
		}
		slices.SortFunc(history.Events, func(a, b forge.LabelEvent) int { return cmp.Compare(a.ID, b.ID) })
		slices.SortFunc(history.Comments, func(a, b forge.Comment) int { return cmp.Compare(a.ID, b.ID) })
		history.Present = slices.ContainsFunc(*on, func(l label) bool { return l.ID == found.ID })
		return history, nil
	}
	return none, fmt.Errorf("read %s: the list kept changing: %w", what, forge.ErrUnavailable)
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
