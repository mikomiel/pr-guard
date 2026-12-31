package github

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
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

// Reviews reads the review requests of a pull request, its reviews and then its
// comments on lines, which GitHub does not count for a review. The requests are
// read first: a user who answers between the reads is then in both, not in none.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	if CheckRepository(repo) != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	type review struct {
		ID     int64          `json:"id"`
		State  string         `json:"state"`
		Commit jsontext.Value `json:"commit_id"` // can be null
		Body   *string        `json:"body"`
		User   *account       `json:"user"` // null for a deleted user
	}
	type comment struct {
		ID     int64          `json:"id"`
		Review jsontext.Value `json:"pull_request_review_id"` // can be null
	}
	pull := strconv.FormatInt(number, 10)
	requests, err := c.requests(ctx, c.path(repo, "pulls", pull, "requested_reviewers"))
	if err != nil {
		return nil, err
	}
	reviews, err := readPages(ctx, c, "reviews", c.path(repo, "pulls", pull, "reviews"), url.Values{}, func(r review) int64 { return r.ID })
	if err != nil {
		return nil, err
	}
	comments, err := readPages(ctx, c, "review comments", c.path(repo, "pulls", pull, "comments"), url.Values{}, func(l comment) int64 { return l.ID })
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
		if r.User != nil && r.User.ID > 0 {
			row.Author = r.User.ID
		}
		if commit != nil { // Without a commit, it is of no head.
			row.Commit = *commit
		}
		rows = append(rows, row)
	}
	return append(rows, requests...), nil
}

type account struct {
	ID int64 `json:"id"`
}

// requests returns the reviews that are asked for and not answered. GitHub sends
// them in one reply without pages, and they are no reviews, so they have no ID.
func (c *Client) requests(ctx context.Context, target *url.URL) ([]forge.Review, error) {
	const what = "review requests"
	var reply struct {
		Users *[]account `json:"users"`
		Teams *[]account `json:"teams"`
	}
	header, err := c.get(ctx, what, target, "", &reply)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply.Users == nil || reply.Teams == nil || hasNext(header) {
		return nil, invalid
	}
	var rows []forge.Review
	for _, user := range *reply.Users {
		if user.ID <= 0 {
			return nil, invalid
		}
		rows = append(rows, forge.Review{State: forge.ReviewRequested, Author: user.ID})
	}
	for range *reply.Teams { // A team is not the author of a review.
		rows = append(rows, forge.Review{State: forge.ReviewRequested})
	}
	return rows, nil
}

func hasNext(h http.Header) bool { return strings.Contains(h.Get("Link"), `rel="next"`) }

// readPages reads all pages of a list that GitHub sends without a total. A row
// that goes away moves the rows after it, so one of them can be lost between two
// pages. A list of several pages therefore counts only if two reads in turn give
// the same rows.
func readPages[T any](ctx context.Context, c *Client, what string, target *url.URL, query url.Values, id func(T) int64) ([]T, error) {
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	var before []int64
next:
	for range maxReads {
		var all []T
		var ids []int64
		seen := map[int64]bool{}
		for n := 1; ; n++ {
			query.Set("per_page", strconv.Itoa(pageSize))
			query.Set("page", strconv.Itoa(n))
			var rows *[]T
			// The ETag of GitHub does not cover the Link header, and a 304 has none.
			// A full last page can therefore not say that a page came after it.
			header, err := c.getWith(ctx, what, target, query.Encode(), &rows, func(h http.Header) bool {
				return rows != nil && (len(*rows) < pageSize || hasNext(h))
			})
			if err != nil {
				return nil, err
			}
			// The link is not followed: the token goes only to our address.
			more := hasNext(header)
			if rows == nil || more && len(*rows) == 0 {
				return nil, invalid
			}
			if len(all)+len(*rows) > maxRows {
				return nil, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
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
