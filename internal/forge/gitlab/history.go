package gitlab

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
	"strings"

	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.HistoryReader = (*Client)(nil)

type glLabel struct {
	ID   int64   `json:"id"`
	Name *string `json:"name"`
}

type historyLabelEvent struct {
	ID     int64          `json:"id"`
	Action string         `json:"action"`
	Label  jsontext.Value `json:"label"` // null after a label is deleted
	User   jsontext.Value `json:"user"`  // null for a deleted user
}

type historyNoteRow struct {
	ID     int64          `json:"id"`
	Body   *string        `json:"body"`
	System *bool          `json:"system"`
	Author jsontext.Value `json:"author"` // null for a deleted user
}

// usableLabel reports whether name can be toggled safely via GitLab's
// comma-delimited add_labels/remove_labels parameters without scoped "::"
// replacement.
func usableLabel(name string) bool {
	return name != "" && !strings.Contains(name, ",") && !strings.Contains(name, "::")
}

// repoLabel finds name in the project's labels including ancestor group labels.
func (c *Client) repoLabel(ctx context.Context, what, repo, name string) (glLabel, error) {
	query := url.Values{"include_ancestor_groups": {"true"}}
	all, err := readPages(ctx, c, what, c.apiURL("projects", repo, "labels"), query, func(l glLabel) int64 { return l.ID })
	if err != nil {
		return glLabel{}, err
	}
	var matches []glLabel
	for _, l := range all {
		if l.Name == nil {
			return glLabel{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
		}
		if *l.Name == name {
			matches = append(matches, l)
		}
	}
	switch len(matches) {
	case 0:
		return glLabel{}, fmt.Errorf("%s: %w", what, forge.MissingLabel{Name: name})
	case 1:
		return matches[0], nil
	}
	return glLabel{}, fmt.Errorf("%s: more than one label has this name: %w", what, forge.ErrRefused)
}

func parseActorID(raw jsontext.Value, invalid error) (int64, error) {
	if len(raw) == 0 {
		return 0, invalid
	}
	var actor *struct {
		ID int64 `json:"id"`
	}
	if json.Unmarshal(raw, &actor) != nil || actor != nil && actor.ID <= 0 {
		return 0, invalid
	}
	if actor == nil {
		return 0, nil
	}
	return actor.ID, nil
}

// History reads the current labels, label events, and non-system notes of a
// merge request for one repository or ancestor-group label.
func (c *Client) History(ctx context.Context, repo string, number int64, name string) (forge.History, error) {
	const what = "label history"
	var none forge.History
	if CheckRepository(repo) != nil || number <= 0 || name == "" {
		return none, errors.New("read " + what + ": bad repository name, number or label")
	}
	pid, err := c.projectID(ctx, repo)
	if err != nil {
		return none, err
	}
	found, err := c.repoLabel(ctx, what, repo, name)
	if err != nil {
		return none, err
	}
	mrNum := strconv.FormatInt(number, 10)
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	// Read the merge request before events and notes so mid-read label toggles
	// appear in resource_label_events and fail closed in hold.
	var mr struct {
		IID             int64     `json:"iid"`
		TargetProjectID *int64    `json:"target_project_id"`
		Labels          *[]string `json:"labels"`
	}
	if _, err := c.get(ctx, what, c.apiURL("projects", repo, "merge_requests", mrNum), "", &mr); err != nil {
		return none, err
	}
	if mr.IID != number || mr.TargetProjectID == nil || *mr.TargetProjectID != pid || mr.Labels == nil {
		return none, invalid
	}
	events, err := readPages(ctx, c, what, c.apiURL("projects", repo, "merge_requests", mrNum, "resource_label_events"), nil, func(e historyLabelEvent) int64 { return e.ID })
	if err != nil {
		return none, err
	}
	history := forge.History{Present: slices.Contains(*mr.Labels, *found.Name), Unusable: !usableLabel(name)}
	for _, e := range events {
		if e.Action != "add" && e.Action != "remove" || len(e.Label) == 0 {
			return none, invalid
		}
		var lbl *glLabel
		if json.Unmarshal(e.Label, &lbl) != nil || lbl != nil && (lbl.ID <= 0 || lbl.Name == nil) {
			return none, invalid
		}
		if lbl == nil || lbl.ID != found.ID && *lbl.Name != *found.Name {
			continue
		}
		userID, err := parseActorID(e.User, invalid)
		if err != nil {
			return none, err
		}
		history.Events = append(history.Events, forge.LabelEvent{ID: e.ID, User: userID, Added: e.Action == "add"})
	}
	noteQuery := url.Values{"order_by": {"created_at"}, "sort": {"asc"}}
	notes, err := readPages(ctx, c, what, c.apiURL("projects", repo, "merge_requests", mrNum, "notes"), noteQuery, func(n historyNoteRow) int64 { return n.ID })
	if err != nil {
		return none, err
	}
	for _, n := range notes {
		if n.Body == nil || n.System == nil {
			return none, invalid
		}
		if *n.System {
			continue
		}
		userID, err := parseActorID(n.Author, invalid)
		if err != nil {
			return none, err
		}
		history.Comments = append(history.Comments, forge.Comment{ID: n.ID, User: userID, Body: *n.Body})
	}
	slices.SortFunc(history.Events, func(a, b forge.LabelEvent) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(history.Comments, func(a, b forge.Comment) int { return cmp.Compare(a.ID, b.ID) })
	return history, nil
}
