// Package forgejo reads a Forgejo server. It sends only GET requests. Its errors
// never hold the token, the address or a text of the server.
package forgejo

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net"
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

var (
	segment  = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
	commitID = regexp.MustCompile(`^[0-9a-f]{40}$`)
	token    = regexp.MustCompile(`^[!-~]+$`)
)

// Client is a forge.Reader for one server.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

var _ forge.Reader = (*Client)(nil)

// New checks the address and the token. It sends no request.
func New(base, secret string) (*Client, error) {
	u, err := url.Parse(base)
	// The text of err has the address.
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(base, "#") {
		return nil, errors.New("the forge address must be a URL without user, query or fragment")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || ip != nil && ip.IsLoopback()
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return nil, errors.New("the forge address must use https; http is only for this computer")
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
		Head   struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref string `json:"ref"`
		} `json:"base"`
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "pulls", strconv.FormatInt(number, 10))
	if _, err := c.get(ctx, what, path, &reply); err != nil {
		return forge.Pull{}, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply.Number == nil || *reply.Number != number || reply.State == nil || reply.Merged == nil || reply.Draft == nil ||
		!commitID.MatchString(reply.Head.SHA) || reply.Base.Ref == "" {
		return forge.Pull{}, invalid
	}
	state := *reply.State
	switch {
	case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && *reply.Merged:
		return forge.Pull{}, invalid
	case *reply.Merged:
		state = contract.StateMerged
	}
	return forge.Pull{Number: number, Head: reply.Head.SHA, Base: reply.Base.Ref, State: state, Draft: *reply.Draft}, nil
}

// Statuses reads all pages of the entries of a commit.
func (c *Client) Statuses(ctx context.Context, repo, commit string) ([]forge.Status, error) {
	const what = "statuses"
	parts, err := split(repo)
	if err != nil || !commitID.MatchString(commit) {
		return nil, errors.New("read statuses: bad repository name or commit ID")
	}
	path := c.base.JoinPath("api/v1/repos", parts[0], parts[1], "statuses", commit)
	return readAll(what, func(s forge.Status) int64 { return s.ID }, func(page int) ([]forge.Status, string, error) {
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
			rows = append(rows, forge.Status{ID: row.ID, Name: *row.Context, State: *row.Status,
				Description: *row.Description, URL: *row.TargetURL, FromUser: row.Creator.Kind() != 'n'})
		}
		return rows, header.Get("X-Total-Count"), nil
	})
}

// readAll reads the pages of a list that is in ascending id order. The server
// can give smaller pages than asked, so only the total count marks the end. A
// list that moved during the read is read again from the start.
func readAll[T any](what string, id func(T) int64, page func(int) (rows []T, count string, err error)) ([]T, error) {
next:
	for range maxReads {
		var all []T
		var total, last int64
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
				if id(row) <= last {
					continue next
				}
				last = id(row)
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
	parts := strings.Split(repo, "/")
	if len(parts) != 2 {
		return nil, errors.New("not owner/name")
	}
	for _, part := range parts {
		if !segment.MatchString(part) || part == "." || part == ".." {
			return nil, errors.New("not owner/name")
		}
	}
	return parts, nil
}

// get decodes the body of a 200 answer into out. It reads no other body.
func (c *Client) get(ctx context.Context, what string, target *url.URL, out any) (http.Header, error) {
	fail := func(class error) (http.Header, error) {
		if ctx.Err() != nil {
			class = ctx.Err()
		}
		return nil, fmt.Errorf("read %s: %w", what, class)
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
		return nil, fmt.Errorf("read %s: HTTP %d: %w", what, code, class)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	// The text of a decode error can quote the body.
	if len(body) > maxBody || json.Unmarshal(body, out) != nil {
		return fail(forge.ErrInvalid)
	}
	return resp.Header, nil
}
