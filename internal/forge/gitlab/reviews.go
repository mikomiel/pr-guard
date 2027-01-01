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
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.Reader = (*Client)(nil)

// reviewerStates maps GitLab merge request reviewer states to forge review
// states. GitLab's /reviewers endpoint holds each reviewer's current state only
// (with no updated_at and no reliable verdict history), and submitting
// "reviewed" replaces "requested_changes". System notes cannot safely
// reconstruct historical verdicts because approval notes can arrive after a
// subsequent change request. An empty value skips a state without emitting a
// synthetic review or pending request.
var reviewerStates = map[string]string{
	"unreviewed":        forge.ReviewRequested,
	"review_started":    forge.ReviewRequested,
	"requested_changes": forge.ReviewChangesRequested,
	"approved":          forge.ReviewApproved,
	"unapproved":        forge.ReviewApproved, // revoked approval; emitted with Dismissed: true
	"reviewed":          "",                   // replaces requested_changes; comments come from /notes
	"review_failed":     "",                   // documented bot-failure state
}

type reviewerRow struct {
	State string `json:"state"`
	User  *struct {
		ID int64 `json:"id"`
	} `json:"user"`
}

type reviewNoteRow struct {
	ID        int64          `json:"id"`
	Body      *string        `json:"body"`
	System    *bool          `json:"system"`
	CreatedAt *time.Time     `json:"created_at"`
	Author    jsontext.Value `json:"author"`   // optional or null
	Position  jsontext.Value `json:"position"` // optional or null
}

// Reviews returns non-system merge request notes ordered by creation time and
// note ID, followed by each reviewer's current verdict ordered by user ID, and
// then pending review requests ordered by user ID. Reviewers are read before
// the head and notes so a reviewer who answers between reads is not lost.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	if CheckRepository(repo) != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	pid, err := c.projectID(ctx, repo)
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
		IID                 int64  `json:"iid"`
		SHA                 string `json:"sha"`
		TargetProjectID     *int64 `json:"target_project_id"`
		DetailedMergeStatus string `json:"detailed_merge_status"`
	}
	if _, err := c.get(ctx, "reviews", c.apiURL("projects", repo, "merge_requests", mrNum), "", &mr); err != nil {
		return nil, err
	}
	if mr.IID != number || mr.TargetProjectID == nil || *mr.TargetProjectID != pid || !contract.IsCommit(mr.SHA) {
		return nil, invalid
	}

	var verdicts []forge.Review
	var requests []forge.Review
	hasChangesRequested := false
	for _, r := range reviewers {
		state, known := reviewerStates[r.State]
		if !known {
			return nil, invalid
		}
		if r.State == "requested_changes" {
			hasChangesRequested = true
		}
		switch state {
		case "":
		case forge.ReviewRequested:
			requests = append(requests, forge.Review{State: forge.ReviewRequested, Author: r.User.ID})
		default:
			verdicts = append(verdicts, forge.Review{
				State:     state,
				Commit:    mr.SHA,
				Author:    r.User.ID,
				Dismissed: r.State == "unapproved",
			})
		}
	}
	if mr.DetailedMergeStatus == "requested_changes" && !hasChangesRequested {
		return nil, fmt.Errorf("read reviews: reviewer state disagrees with merge request: %w", forge.ErrUnavailable)
	}

	notes, err := readPages(ctx, c, "review notes", c.apiURL("projects", repo, "merge_requests", mrNum, "notes"), url.Values{"order_by": {"created_at"}, "sort": {"asc"}}, func(n reviewNoteRow) int64 { return n.ID })
	if err != nil {
		return nil, err
	}
	type orderedNote struct {
		ts     time.Time
		rawID  int64
		review forge.Review
	}
	var commentRows []orderedNote
	for _, n := range notes {
		if n.Body == nil || n.System == nil {
			return nil, invalid
		}
		if *n.System {
			continue
		}
		if n.CreatedAt == nil || n.CreatedAt.IsZero() {
			return nil, invalid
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
		commentRows = append(commentRows, orderedNote{
			ts:     *n.CreatedAt,
			rawID:  n.ID,
			review: forge.Review{State: forge.ReviewComment, Commit: commit, Author: author, Body: *n.Body},
		})
	}

	slices.SortFunc(commentRows, func(a, b orderedNote) int {
		if c := a.ts.Compare(b.ts); c != 0 {
			return c
		}
		return cmp.Compare(a.rawID, b.rawID)
	})
	slices.SortFunc(verdicts, func(a, b forge.Review) int {
		return cmp.Compare(a.Author, b.Author)
	})
	slices.SortFunc(requests, func(a, b forge.Review) int {
		return cmp.Compare(a.Author, b.Author)
	})

	rows := make([]forge.Review, 0, len(commentRows)+len(verdicts)+len(requests))
	var id int64
	for _, item := range commentRows {
		id++
		item.review.ID = id
		rows = append(rows, item.review)
	}
	for _, v := range verdicts {
		id++
		v.ID = id
		rows = append(rows, v)
	}
	return append(rows, requests...), nil
}
