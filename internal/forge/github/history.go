package github

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"

	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.HistoryReader = (*Client)(nil)

// History reads the labels, label events and comments of a pull request for one
// repository label. It uses the issue events endpoint rather than the timeline
// endpoint because GitHub timeline committed rows have no id.
func (c *Client) History(ctx context.Context, repo string, number int64, name string) (forge.History, error) {
	const what = "label history"
	var none forge.History
	if CheckRepository(repo) != nil || number <= 0 || name == "" {
		return none, errors.New("read " + what + ": bad repository name, number or label")
	}
	found, err := c.repoLabel(ctx, what, repo, name)
	if err != nil {
		return none, err
	}
	n := strconv.FormatInt(number, 10)
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	// Labels are read before events so mid-read label toggles appear in events
	// and fail closed in hold.
	on, err := readPages(ctx, c, what, c.path(repo, "issues", n, "labels"), url.Values{}, func(l ghLabel) int64 { return l.ID })
	if err != nil {
		return none, err
	}
	if slices.ContainsFunc(on, func(l ghLabel) bool { return l.Name == nil }) {
		return none, invalid
	}
	present := slices.ContainsFunc(on, func(l ghLabel) bool { return l.ID == found.ID || *l.Name == *found.Name })

	type issueEvent struct {
		ID    int64          `json:"id"`
		Event string         `json:"event"`
		Actor jsontext.Value `json:"actor"` // null for a deleted user
		Label *struct {
			Name *string `json:"name"`
		} `json:"label"`
	}
	events, err := readPages(ctx, c, what, c.path(repo, "issues", n, "events"), url.Values{}, func(e issueEvent) int64 { return e.ID })
	if err != nil {
		return none, err
	}
	history := forge.History{Present: present, Unusable: !removable(name)}
	for _, e := range events {
		if e.Event == "" {
			return none, invalid
		}
		if e.Event != "labeled" && e.Event != "unlabeled" {
			continue
		}
		if e.Label == nil || e.Label.Name == nil {
			return none, invalid
		}
		if *e.Label.Name != *found.Name {
			continue
		}
		userID, err := actorID(e.Actor, invalid)
		if err != nil {
			return none, err
		}
		history.Events = append(history.Events, forge.LabelEvent{ID: e.ID, User: userID, Added: e.Event == "labeled"})
	}

	type issueComment struct {
		ID   int64          `json:"id"`
		Body *string        `json:"body"`
		User jsontext.Value `json:"user"` // null for a deleted user
	}
	comments, err := readPages(ctx, c, what, c.path(repo, "issues", n, "comments"), url.Values{}, func(cm issueComment) int64 { return cm.ID })
	if err != nil {
		return none, err
	}
	for _, cm := range comments {
		if cm.Body == nil {
			return none, invalid
		}
		userID, err := actorID(cm.User, invalid)
		if err != nil {
			return none, err
		}
		history.Comments = append(history.Comments, forge.Comment{ID: cm.ID, User: userID, Body: *cm.Body})
	}
	slices.SortFunc(history.Events, func(a, b forge.LabelEvent) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(history.Comments, func(a, b forge.Comment) int { return cmp.Compare(a.ID, b.ID) })
	return history, nil
}

func actorID(raw jsontext.Value, invalid error) (int64, error) {
	if len(raw) == 0 {
		return 0, invalid
	}
	var user *account
	if json.Unmarshal(raw, &user) != nil || user != nil && user.ID <= 0 {
		return 0, invalid
	}
	if user == nil {
		return 0, nil
	}
	return user.ID, nil
}
