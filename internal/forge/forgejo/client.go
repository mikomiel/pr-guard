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
	"slices"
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

var (
	_ forge.Reader     = (*Client)(nil)
	_ forge.BaseReader = (*Client)(nil)
	_ forge.Prober     = (*Client)(nil)
)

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

// Probe verifies read-only access to repo without requiring any pull request.
func (c *Client) Probe(ctx context.Context, repo string) error {
	const what = "repository"
	parts, err := split(repo)
	if err != nil {
		return errors.New("read repository: bad repository name")
	}
	var reply struct {
		FullName string `json:"full_name"`
	}
	if _, err := c.get(ctx, what, c.base.JoinPath("api/v1/repos", parts[0], parts[1]), &reply); err != nil {
		return err
	}
	if !strings.EqualFold(reply.FullName, repo) {
		return fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return nil
}

// Pull reads one pull request.
func (c *Client) Pull(ctx context.Context, repo string, number int64) (forge.Pull, error) {
	const what = "pull request"
	parts, err := split(repo)
	if err != nil || number <= 0 {
		return forge.Pull{}, errors.New("read pull request: bad repository name or number")
	}
	// The head of a reply is the branch, but mergeable and updated_at are older
	// until Forgejo has handled the push. It moves the ref of the pull request
	// first, so the ref is read before the pull request. That makes the gap
	// small and does not close it: a read can come between those two steps.
	// For an open pull request without the ref, only the next step is missing;
	// for one that is not open, the ref is required.
	ref, refErr := c.pullRef(ctx, parts, number)
	if stopRead(refErr) {
		return forge.Pull{}, refErr
	}
	var reply pullEntry
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10))
	if _, err := c.get(ctx, what, path, &reply); err != nil {
		return forge.Pull{}, err
	}
	pull, ok := reply.pull()
	if !ok || pull.Number != number {
		return forge.Pull{}, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	// While the branch exists, Forgejo sets head.sha to the branch tip, also
	// for a pull request that is not open. Compare before replacing Head so
	// Changed and Conflict are never copied from a moved branch.
	sameHead := ref == pull.Head
	if pull.State != contract.StateOpen {
		if refErr != nil {
			// GET /pulls/<n> proved the pull request exists, so a 404 on its
			// ref must not be reported as ErrNotFound.
			if errors.Is(refErr, forge.ErrNotFound) {
				return forge.Pull{}, fmt.Errorf("read pull request ref: %w", forge.ErrInvalid)
			}
			return forge.Pull{}, refErr
		}
		pull.Head = ref
	}
	if sameHead {
		pull.Changed = reply.Updated
		// false can mean a conflict, a draft or a check that still runs.
		if reply.Mergeable != nil && *reply.Mergeable {
			pull.Conflict = forge.ConflictNone
		}
	}
	return pull, nil
}

type pullEntry struct {
	Number *int64  `json:"number"`
	Title  *string `json:"title"`
	Body   *string `json:"body"`
	State  *string `json:"state"`
	Merged *bool   `json:"merged"`
	Draft  *bool   `json:"draft"`
	// Absent or null is accepted: only the next step needs them. Another
	// malformed value rejects the reply.
	Mergeable *bool     `json:"mergeable"`
	Updated   time.Time `json:"updated_at"`
	Flow      int64     `json:"flow"` // 0 for one that merges a branch
	Head      pullSide  `json:"head"`
	Base      pullSide  `json:"base"`
}

type pullSide struct {
	Label string `json:"label"` // the branch name
	Ref   string `json:"ref"`
	SHA   string `json:"sha"`
	Repo  *struct {
		FullName string `json:"full_name"`
	} `json:"repo"` // null if the repository is gone
}

func (s pullSide) in(repo string) bool {
	return s.Repo != nil && strings.EqualFold(s.Repo.FullName, repo)
}

func (e pullEntry) pull() (forge.Pull, bool) {
	if e.Number == nil || *e.Number <= 0 || e.State == nil || e.Merged == nil || e.Draft == nil ||
		!contract.IsCommit(e.Head.SHA) || e.Base.Ref == "" {
		return forge.Pull{}, false
	}
	state := *e.State
	switch {
	case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && *e.Merged:
		return forge.Pull{}, false
	case *e.Merged:
		state = contract.StateMerged
	}
	p := forge.Pull{Number: *e.Number, Head: e.Head.SHA, Base: e.Base.Ref, State: state, Draft: *e.Draft}
	if e.Title != nil {
		p.Title = *e.Title
	}
	if e.Body != nil {
		p.Body = *e.Body
	}
	return p, true
}

// Pulls reads all pages of the pull requests of the branch head. A server can
// ignore that filter, so each entry is compared again.
func (c *Client) Pulls(ctx context.Context, repo, head, base string) ([]forge.Pull, error) {
	const what = "pull requests"
	parts, err := split(repo)
	if err != nil || head == "" {
		return nil, errors.New("read pull requests: bad repository name or branch")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls")
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	// 0 for an entry that is null or has no number.
	number := func(e *pullEntry) int64 {
		if e == nil || e.Number == nil {
			return 0
		}
		return *e.Number
	}
	all, err := readAll(what, unique(number), func(page int) ([]*pullEntry, string, error) {
		path.RawQuery = url.Values{"state": {"all"}, "head": {head},
			"page": {strconv.Itoa(page)}, "limit": {strconv.Itoa(pageSize)}}.Encode()
		var reply *[]*pullEntry
		header, err := c.get(ctx, what, path, &reply)
		if err != nil {
			return nil, "", err
		}
		if reply == nil || slices.ContainsFunc(*reply, func(e *pullEntry) bool { return number(e) <= 0 }) {
			return nil, "", invalid
		}
		return *reply, header.Get("X-Total-Count"), nil
	})
	if err != nil {
		return nil, err
	}
	var found []forge.Pull
	for _, e := range all {
		if e.Head.Label == "" && e.Head.Ref == "" || e.Base.Ref == "" || e.Base.Repo == nil {
			return nil, invalid
		}
		// One that "git push" opened through refs/for has a topic, not a branch.
		if e.Flow != 0 {
			continue
		}
		// Ref is "refs/pull/<n>/head" once the branch is deleted.
		if e.Head.Label != head && e.Head.Ref != head || base != "" && e.Base.Ref != base || !e.Head.in(repo) || !e.Base.in(repo) {
			continue
		}
		pull, ok := e.pull()
		if !ok || e.Title == nil || e.Body == nil {
			return nil, invalid
		}
		// While the branch exists, Forgejo gives its tip as the head, also for
		// a closed pull request. The ref of the pull request stays at the end.
		if pull.State != contract.StateOpen && e.Head.Ref == head {
			if pull.Head, err = c.pullRef(ctx, parts, pull.Number); err != nil {
				return nil, err
			}
		}
		found = append(found, pull)
	}
	return found, nil
}

// PullsInto reads the open pull requests into base with one request: a read in
// pages can lose a row without a change of the count. More than one page of them
// is an error. A server can ignore the base filter, so each entry is compared
// again.
func (c *Client) PullsInto(ctx context.Context, repo, base string) ([]forge.Pull, error) {
	const what = "pull requests into a branch"
	parts, err := split(repo)
	if err != nil || base == "" {
		return nil, errors.New("read " + what + ": bad repository name or branch")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls")
	path.RawQuery = url.Values{"state": {"open"}, "base": {base},
		"page": {"1"}, "limit": {strconv.Itoa(pageSize)}}.Encode()
	var reply *[]*pullEntry
	header, err := c.get(ctx, what, path, &reply)
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	// The server can give smaller pages than asked: only the count shows that
	// this is the whole list.
	if reply == nil || header.Get("X-Total-Count") != strconv.Itoa(len(*reply)) {
		return nil, invalid
	}
	var found []forge.Pull
	for _, e := range *reply {
		if e == nil || e.Base.Ref == "" {
			return nil, invalid
		}
		if e.Base.Ref != base {
			continue
		}
		pull, ok := e.pull()
		if !ok {
			return nil, invalid
		}
		if pull.State == contract.StateOpen {
			found = append(found, pull)
		}
	}
	return found, nil
}

// pullRef returns the commit of refs/pull/<number>/head.
func (c *Client) pullRef(ctx context.Context, parts []string, number int64) (string, error) {
	const what = "pull request ref"
	name := "pull/" + strconv.FormatInt(number, 10) + "/head"
	// Forgejo answers a list of the refs that start with the name.
	var reply []struct {
		Ref    string `json:"ref"`
		Object struct {
			SHA string `json:"sha"`
		} `json:"object"`
	}
	if _, err := c.get(ctx, what, c.base.JoinPath("api/v1/repos", parts[0], parts[1], "git/refs", name), &reply); err != nil {
		return "", err
	}
	for _, row := range reply {
		if row.Ref == "refs/"+name && contract.IsCommit(row.Object.SHA) {
			return row.Object.SHA, nil
		}
	}
	return "", fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
}

// Statuses reads all pages of the entries of a commit, and leaves out the
// skipped ones that only the closing of a pull request wrote over a result.
func (c *Client) Statuses(ctx context.Context, repo, commit string) ([]forge.Status, error) {
	const what = "statuses"
	parts, err := split(repo)
	if err != nil || !contract.IsCommit(commit) {
		return nil, errors.New("read statuses: bad repository name or commit ID")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "statuses", commit)
	entries, err := readPages(what, true, ascending, func(page int) ([]forge.Status, string, error) {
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
	if err != nil {
		return nil, err
	}
	return c.dropClosing(ctx, parts, commit, entries)
}

// Reviews reads all pages of the reviews of a pull request and re-reads earlier
// pages when there are multiple pages so same-count replacements (such as a
// removed REQUEST_REVIEW followed by a new COMMENT) are detected and retried.
// It fails closed if pages keep shifting across retries or if X-Total-Count
// disagrees with the rows returned (for example because of another user's
// unsubmitted draft). The draft of the token goes only after the list proved
// to be whole.
func (c *Client) Reviews(ctx context.Context, repo string, number int64) ([]forge.Review, error) {
	const what = "reviews"
	parts, err := split(repo)
	if err != nil || number <= 0 {
		return nil, errors.New("read reviews: bad repository name or number")
	}
	type rawReview struct {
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
	type reviewSnap struct {
		id           int64
		state        string
		commit       string
		author       int64
		dismissed    bool
		body         string
		lineComments int64
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10), "reviews")
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	readReviewPage := func(page int) ([]reviewSnap, int64, error) {
		path.RawQuery = fmt.Sprintf("page=%d&limit=%d", page, pageSize)
		var reply *[]rawReview
		header, err := c.get(ctx, what, path, &reply)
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
		if reply == nil {
			return nil, 0, invalid
		}
		seen := map[int64]bool{}
		snaps := make([]reviewSnap, len(*reply))
		for i, row := range *reply {
			state, known := reviewStates[row.State]
			if row.ID <= 0 || seen[row.ID] || !known || row.Commit == nil || row.Dismissed == nil || row.Body == nil ||
				row.Comments == nil || *row.Comments < 0 {
				return nil, 0, invalid
			}
			seen[row.ID] = true
			var author int64
			if row.User != nil && row.User.ID > 0 { // A deleted user has -1.
				author = row.User.ID
			}
			snaps[i] = reviewSnap{
				id: row.ID, state: state, commit: *row.Commit, author: author,
				dismissed: *row.Dismissed, body: *row.Body, lineComments: *row.Comments,
			}
		}
		return snaps, int64(count), nil
	}
next:
	for range maxReads {
		all := []reviewSnap{}
		var pageSnaps [][]reviewSnap
		seen := map[int64]bool{}
		var total int64
		for n := 1; ; n++ {
			snaps, count, err := readReviewPage(n)
			if err != nil {
				return nil, err
			}
			if n > 1 && count != total {
				continue next
			}
			total = count
			for _, s := range snaps {
				if seen[s.id] {
					continue next
				}
				seen[s.id] = true
			}
			pageSnaps = append(pageSnaps, snaps)
			all = append(all, snaps...)
			if int64(len(all)) == total {
				break
			}
			if len(snaps) == 0 || int64(len(all)) > total {
				continue next
			}
		}
		// Re-read earlier pages comparing full review snapshots so same-count
		// replacements and in-place mutations (such as a dismissal) are retried.
		for p := 1; p < len(pageSnaps); p++ {
			snaps, count, err := readReviewPage(p)
			if err != nil {
				return nil, err
			}
			if count != total || !slices.Equal(snaps, pageSnaps[p-1]) {
				continue next
			}
		}
		var out []forge.Review
		for _, s := range all {
			if s.state == "" {
				continue
			}
			out = append(out, forge.Review{ID: s.id, State: s.state, Commit: s.commit, Author: s.author,
				Dismissed: s.dismissed, Body: s.body, LineComments: s.lineComments})
		}
		return out, nil
	}
	return nil, fmt.Errorf("read %s: the list kept changing: %w", what, forge.ErrUnavailable)
}

func ascending() func(forge.Status) bool {
	var last int64
	return func(s forge.Status) bool {
		ok := s.ID > last
		last = s.ID
		return ok
	}
}

// unique refuses a repeated ID.
func unique[T any](id func(T) int64) func() func(T) bool {
	return func() func(T) bool {
		seen := map[int64]bool{}
		return func(row T) bool {
			n := id(row)
			ok := !seen[n]
			seen[n] = true
			return ok
		}
	}
}

// readAll reads the pages of a list. The server can give smaller pages than
// asked, so only the total count marks the end. A list that moved during the
// read is read again from the start: order makes the check of one read, which
// rejects a row that cannot come next.
func readAll[T any](what string, order func() func(T) bool, page func(int) (rows []T, count string, err error)) ([]T, error) {
	return readPages(what, false, order, page)
}

// readPages implements readAll. When appendOnly is true, a total count that
// grows between pages continues the read instead of restarting.
func readPages[T any](what string, appendOnly bool, order func() func(T) bool, page func(int) (rows []T, count string, err error)) ([]T, error) {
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
			if err != nil {
				return nil, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
			}
			if count > maxRows {
				return nil, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
			}
			if n > 1 && (int64(count) < total || !appendOnly && int64(count) != total) {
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

func stopRead(err error) bool {
	return errors.Is(err, forge.ErrRateLimited) || errors.Is(err, forge.ErrNotPermitted)
}

// CheckRepository returns nil if name has the form owner/name. Its error
// completes a sentence, and does not repeat name.
func CheckRepository(name string) error {
	if owner, repo, _ := strings.Cut(name, "/"); !forge.IsNamePart(owner) || !forge.IsNamePart(repo) {
		return errors.New("not owner/name")
	}
	return nil
}

func split(repo string) ([]string, error) {
	if err := CheckRepository(repo); err != nil {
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
		case code == http.StatusUnauthorized:
			class = forge.ErrUnauthorized
		case code == http.StatusForbidden:
			if resp.Header.Get("Retry-After") != "" {
				class = forge.ErrRateLimited
			} else {
				class = forge.ErrNotPermitted
			}
		case code == http.StatusTooManyRequests:
			class = forge.ErrRateLimited
		case code >= 500 || code >= 300 && code < 400:
			class = forge.ErrUnavailable
		}
		return nil, nil, fmt.Errorf("read %s: HTTP %d: %w", what, code, class)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	if len(body) > limit {
		return fail(forge.ErrTooLarge)
	}
	return resp.Header, body, nil
}
