package gitlab

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// reviewerStates maps GitLab merge request reviewer states to forge review
// states. An empty value marks a documented non-blocking state that is skipped.
var reviewerStates = map[string]string{
	"unreviewed":        forge.ReviewRequested,
	"review_started":    forge.ReviewRequested,
	"unapproved":        forge.ReviewRequested,
	"requested_changes": forge.ReviewChangesRequested,
	"approved":          forge.ReviewApproved,
	"reviewed":          forge.ReviewComment,
	"review_failed":     "",
}

type reviewerRow struct {
	State     string    `json:"state"`
	CreatedAt time.Time `json:"created_at"`
	User      *struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

type noteRow struct {
	ID       int64          `json:"id"`
	Body     *string        `json:"body"`
	System   *bool          `json:"system"`
	Author   jsontext.Value `json:"author"`   // optional or null
	Position jsontext.Value `json:"position"` // optional or null
}

// reviewProjectID resolves repo to its numeric project ID so Reviews can verify
// that the merge request belongs to the requested project.
func (c *Client) reviewProjectID(ctx context.Context, repo string) (int64, error) {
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

// Reviews returns non-system merge request notes, submitted reviewer verdicts
// on the merge request head, and pending review requests. Reviewers are read
// before the head and notes so a reviewer who answers between reads is not lost.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	if CheckRepository(repo) != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	pid, err := c.reviewProjectID(ctx, repo)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read reviews: %w", forge.ErrInvalid)
	mrNum := strconv.FormatInt(number, 10)
	reviewers, err := readPages(ctx, c, "reviewers", c.apiURL("projects", repo, "merge_requests", mrNum, "reviewers"), nil, func(r reviewerRow) int64 {
		if r.User == nil {
			return 0
		}
		return r.User.ID
	})
	if err != nil {
		return nil, err
	}
	var mr struct {
		IID             int64  `json:"iid"`
		SHA             string `json:"sha"`
		TargetProjectID *int64 `json:"target_project_id"`
	}
	if _, err := c.get(ctx, "reviews", c.apiURL("projects", repo, "merge_requests", mrNum), "", &mr); err != nil {
		return nil, err
	}
	if mr.IID != number || mr.TargetProjectID == nil || *mr.TargetProjectID != pid || !contract.IsCommit(mr.SHA) {
		return nil, invalid
	}
	notes, err := readPages(ctx, c, "review notes", c.apiURL("projects", repo, "merge_requests", mrNum, "notes"), url.Values{"order_by": {"created_at"}, "sort": {"asc"}}, func(n noteRow) int64 { return n.ID })
	if err != nil {
		return nil, err
	}

	var rows []forge.Review
	var maxNoteID int64
	for _, n := range notes {
		if n.Body == nil || n.System == nil {
			return nil, invalid
		}
		if *n.System {
			continue
		}
		var author int64
		if len(n.Author) > 0 {
			var a *struct {
				ID int64 `json:"id"`
			}
			if json.Unmarshal(n.Author, &a) != nil || (a != nil && a.ID <= 0) {
				return nil, invalid
			}
			if a != nil {
				author = a.ID
			}
		}
		var commit string
		if len(n.Position) > 0 {
			var pos *struct {
				HeadSHA string `json:"head_sha"`
			}
			if json.Unmarshal(n.Position, &pos) != nil {
				return nil, invalid
			}
			if pos != nil && pos.HeadSHA != "" {
				if !contract.IsCommit(pos.HeadSHA) {
					return nil, invalid
				}
				commit = pos.HeadSHA
			}
		}
		maxNoteID = max(maxNoteID, n.ID)
		rows = append(rows, forge.Review{ID: n.ID, State: forge.ReviewComment, Commit: commit, Author: author, Body: *n.Body})
	}

	type submittedReviewer struct {
		userID    int64
		createdAt time.Time
		state     string
	}
	var submitted []submittedReviewer
	var requests []forge.Review
	for _, r := range reviewers {
		state, known := reviewerStates[r.State]
		if !known {
			return nil, invalid
		}
		switch state {
		case "":
		case forge.ReviewRequested:
			requests = append(requests, forge.Review{State: forge.ReviewRequested, Author: r.User.ID})
		default:
			submitted = append(submitted, submittedReviewer{userID: r.User.ID, createdAt: r.CreatedAt, state: state})
		}
	}
	slices.SortFunc(submitted, func(a, b submittedReviewer) int {
		if c := a.createdAt.Compare(b.createdAt); c != 0 {
			return c
		}
		return cmp.Compare(a.userID, b.userID)
	})
	if len(submitted) > 0 && maxNoteID > math.MaxInt64-int64(len(submitted)) {
		return nil, invalid
	}
	nextID := maxNoteID + 1
	for _, s := range submitted {
		rows = append(rows, forge.Review{ID: nextID, State: s.state, Commit: mr.SHA, Author: s.userID})
		nextID++
	}
	return append(rows, requests...), nil
}
