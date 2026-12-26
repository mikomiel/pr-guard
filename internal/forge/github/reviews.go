package github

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

	"github.com/mikomiel/pr-guard/internal/forge"
)

// reviewStates has every review state of GitHub. An empty value is a review that
// is not submitted. GitHub does not say what a dismissed review was.
var reviewStates = map[string]string{
	"APPROVED":          forge.ReviewApproved,
	"CHANGES_REQUESTED": forge.ReviewChangesRequested,
	"COMMENTED":         forge.ReviewComment,
	"DISMISSED":         forge.ReviewComment,
	"PENDING":           "",
}

// Reviews reads the reviews of a pull request and then its comments on lines,
// which GitHub does not count for a review.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	if forge.CheckRepository(forge.GitHub, repo) != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	type review struct {
		ID     int64          `json:"id"`
		State  string         `json:"state"`
		Commit jsontext.Value `json:"commit_id"` // can be null
		Body   *string        `json:"body"`
	}
	type comment struct {
		ID     int64          `json:"id"`
		Review jsontext.Value `json:"pull_request_review_id"` // can be null
	}
	pull := strconv.FormatInt(number, 10)
	reviews, err := readPages(ctx, c, "reviews", c.path(repo, "pulls", pull, "reviews"), func(r review) int64 { return r.ID })
	if err != nil {
		return nil, err
	}
	comments, err := readPages(ctx, c, "review comments", c.path(repo, "pulls", pull, "comments"), func(l comment) int64 { return l.ID })
	if err != nil {
		return nil, err
	}
	onLines := map[int64]int64{}
	for _, line := range comments {
		var id *int64
		if json.Unmarshal(line.Review, &id) != nil {
			return nil, fmt.Errorf("read review comments: %w", forge.ErrInvalid)
		}
		if id != nil {
			onLines[*id]++
		}
	}
	var rows []forge.Review
	for _, r := range reviews {
		state, known := reviewStates[r.State]
		var commit *string
		if !known || r.Body == nil || json.Unmarshal(r.Commit, &commit) != nil {
			return nil, fmt.Errorf("read reviews: %w", forge.ErrInvalid)
		}
		if state == "" {
			continue
		}
		row := forge.Review{ID: r.ID, State: state, Dismissed: r.State == "DISMISSED", Body: *r.Body, LineComments: onLines[r.ID]}
		if commit != nil { // Without a commit, it is of no head.
			row.Commit = *commit
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// readPages reads all pages of a list that GitHub sends without a total. A row
// that goes away moves the rows after it, so one of them can be lost between two
// pages. A list of several pages therefore counts only if two reads in turn give
// the same rows.
func readPages[T any](ctx context.Context, c *Client, what string, target *url.URL, id func(T) int64) ([]T, error) {
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	var before []int64
next:
	for range maxReads {
		var all []T
		var ids []int64
		seen := map[int64]bool{}
		for n := 1; ; n++ {
			query := url.Values{"per_page": {strconv.Itoa(pageSize)}, "page": {strconv.Itoa(n)}}
			var rows *[]T
			header, err := c.get(ctx, what, target, query.Encode(), &rows)
			if err != nil {
				return nil, err
			}
			// The link is not followed: the token goes only to our address.
			more := strings.Contains(header.Get("Link"), `rel="next"`)
			if rows == nil || more && len(*rows) == 0 || len(all)+len(*rows) > maxRows {
				return nil, invalid
			}
			for _, row := range *rows {
				i := id(row)
				if i <= 0 {
					return nil, invalid
				}
				if seen[i] {
					before = nil
					continue next
				}
				seen[i] = true
				ids, all = append(ids, i), append(all, row)
			}
			if more {
				continue
			}
			if n == 1 || before != nil && slices.Equal(before, ids) {
				return all, nil
			}
			before = ids
			continue next
		}
	}
	return nil, fmt.Errorf("read %s: the list kept changing: %w", what, forge.ErrUnavailable)
}
