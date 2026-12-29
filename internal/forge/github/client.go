// Package github reads github.com. A Client sends only GET requests. Errors never
// hold a token, the address or a text of the server.
package github

import (
	"context"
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
	apiAddress   = "https://api.github.com"
	apiVersion   = "2026-03-10"
	requestLimit = 20 * time.Second
	maxBody      = 16 << 20 // a check run holds up to 64 KiB of text of its app
	maxRows      = 10000
	pageSize     = 100
	maxReads     = 3
	// GitHub cuts the check runs of a commit after this many check suites, and a
	// search of workflow runs after this many runs. Each run has its own suite.
	searchLimit = 1000
)

var token = regexp.MustCompile(`^[!-~]+$`)

// Client is a forge.Reader for github.com.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

var (
	_ forge.Reader = (*Client)(nil)
	_ forge.Prober = (*Client)(nil)
)

// New checks the web address and the token. It sends no request.
func New(address, secret string) (*Client, error) {
	if err := forge.CheckAddress(forge.GitHub, address); err != nil {
		return nil, fmt.Errorf("the forge address %w", err)
	}
	if !token.MatchString(secret) {
		return nil, errors.New("the forge token is empty or has a character that is not permitted")
	}
	base, err := url.Parse(apiAddress)
	if err != nil {
		return nil, err
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // The token goes only to this server.
	return &Client{base: base, token: secret, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       requestLimit,
	}}, nil
}

var ownerName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)

// CheckRepository returns nil if name has the form owner/name of GitHub. Its
// error completes a sentence, and does not repeat name.
func CheckRepository(name string) error {
	owner, repo, _ := strings.Cut(name, "/")
	if !ownerName.MatchString(owner) || !forge.IsNamePart(repo) {
		return errors.New("not owner/name")
	}
	return nil
}

// Probe verifies read-only access to repo without requiring any pull request.
func (c *Client) Probe(ctx context.Context, repo string) error {
	const what = "repository"
	if CheckRepository(repo) != nil {
		return errors.New("read repository: bad repository name")
	}
	var reply struct {
		FullName string `json:"full_name"`
	}
	if _, err := c.get(ctx, what, c.path(repo), "", &reply); err != nil {
		return err
	}
	if !strings.EqualFold(reply.FullName, repo) {
		return fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return nil
}

// Pulls is not implemented for GitHub.
func (c *Client) Pulls(context.Context, string, string, string) ([]forge.Pull, error) {
	return nil, fmt.Errorf("read pull requests: not implemented for GitHub: %w", forge.ErrUnavailable)
}

// Pull reads one pull request. It does not read the head repository, which is
// another one for a fork and null after its deletion.
func (c *Client) Pull(ctx context.Context, repo string, number int64) (forge.Pull, error) {
	const what = "pull request"
	if CheckRepository(repo) != nil || number <= 0 {
		return forge.Pull{}, errors.New("read pull request: bad repository name or number")
	}
	var reply struct {
		Number *int64  `json:"number"`
		State  *string `json:"state"`
		Merged *bool   `json:"merged"`
		Draft  *bool   `json:"draft"`
		// Null while GitHub computes it. Absent or null is accepted: only the
		// next step needs these two.
		Mergeable *bool     `json:"mergeable"`
		Updated   time.Time `json:"updated_at"`
		Head      struct {
			SHA string `json:"sha"`
		} `json:"head"`
		Base struct {
			Ref  string `json:"ref"`
			Repo struct {
				FullName string `json:"full_name"`
			} `json:"repo"`
		} `json:"base"`
	}
	if _, err := c.get(ctx, what, c.path(repo, "pulls", strconv.FormatInt(number, 10)), "", &reply); err != nil {
		return forge.Pull{}, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply.Number == nil || *reply.Number != number || reply.State == nil || reply.Merged == nil || reply.Draft == nil ||
		!contract.IsCommit(reply.Head.SHA) || reply.Base.Ref == "" || !strings.EqualFold(reply.Base.Repo.FullName, repo) {
		return forge.Pull{}, invalid
	}
	state := *reply.State
	switch {
	case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && *reply.Merged:
		return forge.Pull{}, invalid
	case *reply.Merged:
		state = contract.StateMerged
	}
	// false means a conflict with the base branch.
	conflict := forge.ConflictUnknown
	if reply.Mergeable != nil {
		conflict = forge.ConflictFound
		if *reply.Mergeable {
			conflict = forge.ConflictNone
		}
	}
	return forge.Pull{Number: number, Head: reply.Head.SHA, Base: reply.Base.Ref, State: state, Draft: *reply.Draft,
		Conflict: conflict, Changed: reply.Updated}, nil
}

func (c *Client) path(repo string, more ...string) *url.URL {
	return c.base.JoinPath(append([]string{"repos", repo}, more...)...)
}

// get decodes the body of a 200 answer into out and returns its header. It reads
// no other body.
func (c *Client) get(ctx context.Context, what string, target *url.URL, query string, out any) (http.Header, error) {
	fail := func(class error) (http.Header, error) {
		if ctx.Err() != nil {
			class = ctx.Err()
		}
		return nil, fmt.Errorf("read %s: %w", what, class)
	}
	address := *target
	address.RawQuery = query
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address.String(), nil)
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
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
			if resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "" {
				class = forge.ErrRateLimited
			} else {
				class = forge.ErrNotPermitted
			}
		case code == http.StatusTooManyRequests:
			class = forge.ErrRateLimited
		// A redirect, for example of a renamed repository, is not followed.
		case code >= 500 || code >= 300 && code < 400:
			class = forge.ErrUnavailable
		}
		return nil, fmt.Errorf("read %s: HTTP %d: %w", what, code, class)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	if len(body) > maxBody {
		return nil, fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
	}
	// The text of a decode error can quote the body.
	if json.Unmarshal(body, out) != nil {
		return fail(forge.ErrInvalid)
	}
	return resp.Header, nil
}
