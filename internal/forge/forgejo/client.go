// Package forgejo reads and changes a Forgejo server. A Client sends only GET
// requests. Errors never hold a token, the address or a text of the server.
package forgejo

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	requestLimit = 20 * time.Second
	maxBody      = 4 << 20
	maxRows      = 10000
	pageSize     = 50
	maxReads     = 3
)

var token = regexp.MustCompile(`^[!-~]+$`)

// reviewStates has every review state of Forgejo. An empty value is a review
// that is not submitted.
var reviewStates = map[string]string{
	"APPROVED":        forge.ReviewApproved,
	"COMMENT":         forge.ReviewComment,
	"REQUEST_CHANGES": forge.ReviewChangesRequested,
	"PENDING":         "",
	"REQUEST_REVIEW":  forge.ReviewRequested,
}

// Client is a forge.Reader for one server.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

var _ forge.Reader = (*Client)(nil)

// New checks the address and the token. It sends no request.
func New(base, secret string) (*Client, error) {
	u, err := forge.ParseAddress(base)
	if err != nil {
		return nil, err
	}
	if !token.MatchString(secret) {
		return nil, errors.New("the forge token is empty or has a character that is not permitted")
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // The token goes only to this server.
	return &Client{base: u, token: secret, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       requestLimit,
	}}, nil
}

// Pull reads one pull request.
func (c *Client) Pull(ctx context.Context, repo string, number int64) (forge.Pull, error) {
	const what = "pull request"
	parts, err := split(repo)
	if err != nil || number <= 0 {
		return forge.Pull{}, errors.New("read pull request: bad repository name or number")
	}
	var reply struct {
		Number *int64  `json:"number"`
		State  *string `json:"state"`
		Merged *bool   `json:"merged"`
		Draft  *bool   `json:"draft"`
		// Absent or null is accepted: only the next step needs them. Another
		// malformed value rejects the reply.
		Mergeable *bool     `json:"mergeable"`
		Updated   time.Time `json:"updated_at"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	// The head of a reply is the branch, but mergeable and updated_at are older
	// until Forgejo has handled the push. It moves the ref of the pull request
	// first, so the ref is read before the pull request. That makes the gap
	// small and does not close it: a read can come between those two steps.
	ref := c.headRef(ctx, parts, number)
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10))
	if _, err := c.get(ctx, what, path, &reply); err != nil {
		return forge.Pull{}, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply.Number == nil || *reply.Number != number || reply.State == nil || reply.Merged == nil || reply.Draft == nil ||
		!contract.IsCommit(reply.Head.SHA) || reply.Base.Ref == "" {
		return forge.Pull{}, invalid
	}
	state := *reply.State
	switch {
	case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && *reply.Merged:
		return forge.Pull{}, invalid
	case *reply.Merged:
		state = contract.StateMerged
	}
	// false can mean a conflict, a draft or a check that still runs.
	pull := forge.Pull{Number: number, Head: reply.Head.SHA, Base: reply.Base.Ref, State: state, Draft: *reply.Draft}
	if ref == pull.Head {
		pull.Changed = reply.Updated
		if reply.Mergeable != nil && *reply.Mergeable {
			pull.Conflict = forge.ConflictNone
		}
	}
	return pull, nil
}

// headRef returns the commit of refs/pull/<number>/head, or "" if it cannot.
func (c *Client) headRef(ctx context.Context, parts []string, number int64) string {
	name := "pull/" + strconv.FormatInt(number, 10) + "/head"
	// Forgejo answers a list of the refs that start with the name.
	var reply []struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if _, err := c.get(ctx, "pull request ref", c.base.JoinPath("api/v1/repos", parts[0], parts[1], "git/refs", name), &reply); err != nil {
		return ""
	}
	for _, row := range reply {
		if row.Ref == "refs/"+name {
			return row.Object.SHA
		}
	}
	return ""
}

// Statuses reads all pages of the entries of a commit.
func (c *Client) Statuses(ctx context.Context, repo, commit string) ([]forge.Status, error) {
	const what = "statuses"
	parts, err := split(repo)
	if err != nil || !contract.IsCommit(commit) {
		return nil, errors.New("read statuses: bad repository name or commit ID")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "statuses", commit)
	return readAll(what, ascending, func(page int) ([]forge.Status, string, error) {
		// Without page, Forgejo ignores limit. highestindex is ascending id.
		path.RawQuery = fmt.Sprintf("sort=highestindex&page=%d&limit=%d", page, pageSize)
		var reply *[]struct {
			ID          int64          `json:"id"`
			Context     *string        `json:"context"`
			Status      *string        `json:"status"`
			Description *string        `json:"description"`
			TargetURL   *string        `json:"target_url"`
			Creator     jsontext.Value `json:"creator"` // null for Actions
		}
		header, err := c.get(ctx, what, path, &reply)
		if err != nil {
			return nil, "", err
		}
		invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
		if reply == nil {
			return nil, "", invalid
		}
		var rows []forge.Status
		for _, row := range *reply {
			if row.ID <= 0 || row.Context == nil || row.Status == nil ||
				row.Description == nil || row.TargetURL == nil || row.Creator == nil {
				return nil, "", invalid
			}
			conclusion, known := conclude(*row.Status, *row.Description)
			entry := forge.Status{ID: row.ID, Name: *row.Context, Conclusion: conclusion, Unknown: !known}
			// The link of another program proves nothing.
			if string(row.Creator) == "null" {
				entry.Link = *row.TargetURL
			}
			rows = append(rows, entry)
		}
		return rows, header.Get("X-Total-Count"), nil
	})
}

// Reviews reads the reviews of a pull request with one request. A read in pages
// can lose a row without a change of the count: a review request goes away when
// its user answers. Without page, Forgejo sends every row. It counts the drafts
// of other users but does not send them, so such a draft makes this fail. The
// draft of the token goes only after the list proved to be whole.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	const what = "reviews"
	parts, err := split(repo)
	if err != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10), "reviews")
	var reply *[]struct {
		ID        int64   `json:"id"`
		State     string  `json:"state"`
		Commit    *string `json:"commit_id"`
		Dismissed *bool   `json:"dismissed"`
		Body      *string `json:"body"`
		Comments  *int64  `json:"comments_count"`
		User      *struct {
			ID int64 `json:"id"`
		} `json:"user"` // null for a team
	}
	header, err := c.get(ctx, what, path, &reply)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply == nil || header.Get("X-Total-Count") != strconv.Itoa(len(*reply)) {
		return nil, invalid
	}
	var rows []forge.Review
	for _, row := range *reply {
		state, known := reviewStates[row.State]
		if row.ID <= 0 || !known || row.Commit == nil || row.Dismissed == nil || row.Body == nil ||
			row.Comments == nil || *row.Comments < 0 {
			return nil, invalid
		}
		if state == "" {
			continue
		}
		var author int64
		if row.User != nil && row.User.ID > 0 { // A deleted user has -1.
			author = row.User.ID
		}
		rows = append(rows, forge.Review{ID: row.ID, State: state, Commit: *row.Commit, Author: author,
			Dismissed: *row.Dismissed, Body: *row.Body, LineComments: *row.Comments})
	}
	return rows, nil
}

func ascending() func(forge.Status) bool {
	var last int64
	return func(s forge.Status) bool {
		ok := s.ID > last
		last = s.ID
		return ok
	}
}

// readAll reads the pages of a list. The server can give smaller pages than
// asked, so only the total count marks the end. A list that moved during the
// read is read again from the start: order makes the check of one read, which
// rejects a row that cannot come next.
func readAll[T any](what string, order func() func(T) bool, page func(int) (rows []T, count string, err error)) ([]T, error) {
next:
	for range maxReads {
		all := []T{} // Never nil without an error.
		var total int64
		fits := order()
		for n := 1; ; n++ {
			rows, header, err := page(n)
			if err != nil {
				return nil, err
			}
			count, err := strconv.ParseUint(header, 10, 63)
			if err != nil || count > maxRows {
				return nil, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
			}
			if n > 1 && int64(count) != total {
				continue next
			}
			total = int64(count)
			for _, row := range rows {
				if !fits(row) {
					continue next
				}
				all = append(all, row)
			}
			switch {
			case int64(len(all)) == total:
				return all, nil
			case len(rows) == 0 || int64(len(all)) > total:
				continue next
			}
		}
	}
	return nil, fmt.Errorf("read %s: the list kept changing: %w", what, forge.ErrUnavailable)
}

func split(repo string) ([]string, error) {
	if err := forge.CheckRepository(forge.Forgejo, repo); err != nil {
		return nil, err
	}
	return strings.Split(repo, "/"), nil
}

// get decodes the body of a 200 answer into out. It reads no other body.
func (c *Client) get(ctx context.Context, what string, target *url.URL, out any) (http.Header, error) {
	header, body, err := c.read(ctx, what, target, maxBody)
	if err != nil {
		return nil, err
	}
	// The text of a decode error can quote the body.
	if json.Unmarshal(body, out) != nil {
		return nil, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return header, nil
}

// read returns the body of a 200 answer of at most limit bytes. It reads no
// other body.
func (c *Client) read(ctx context.Context, what string, target *url.URL, limit int) (http.Header, []byte, error) {
	fail := func(class error) (http.Header, []byte, error) {
		if ctx.Err() != nil {
			class = ctx.Err()
		}
		return nil, nil, fmt.Errorf("read %s: %w", what, class)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	req.Header.Set("Authorization", "token "+c.token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "pr-guard")
	resp, err := c.http.Do(req)
	if err != nil { // The text of err has the address.
		return fail(forge.ErrUnavailable)
	}
	defer resp.Body.Close()
	if code := resp.StatusCode; code != http.StatusOK {
		class := forge.ErrInvalid
		switch {
		case code == http.StatusNotFound:
			class = forge.ErrNotFound
		case code == http.StatusUnauthorized || code == http.StatusForbidden:
			class = forge.ErrNotPermitted
		case code == http.StatusTooManyRequests || code >= 500 || code >= 300 && code < 400:
			class = forge.ErrUnavailable
		}
		return nil, nil, fmt.Errorf("read %s: HTTP %d: %w", what, code, class)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	if len(body) > limit {
		return fail(forge.ErrInvalid)
	}
	return resp.Header, body, nil
}
