// Package github reads github.com. A Client sends only GET requests. Errors never
// hold a token, the address or a text of the server.
package github

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/netip"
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
	cache *etagCache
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
	return newClient(base, secret), nil
}

// NewLoopback creates a client targeting an http loopback IP literal for local
// tests. It rejects hostnames such as localhost and sends no request.
func NewLoopback(address, secret string) (*Client, error) {
	u, err := url.Parse(address)
	if err != nil || u.Scheme != "http" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, errors.New("the forge loopback address is not permitted")
	}
	if addr, err := netip.ParseAddr(u.Hostname()); err != nil || !addr.IsLoopback() {
		return nil, errors.New("the forge loopback address is not a loopback IP")
	}
	if !token.MatchString(secret) {
		return nil, errors.New("the forge token is empty or has a character that is not permitted")
	}
	return newClient(u, secret), nil
}

// rateLimited tells a rate limit from a missing permission. Both are HTTP 403.
func rateLimited(h http.Header) bool {
	return h.Get("X-RateLimit-Remaining") == "0" || h.Get("Retry-After") != ""
}

func newClient(base *url.URL, secret string) *Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // The token goes only to this server.
	return &Client{base: base, token: secret, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       requestLimit,
	}, cache: newETagCache(maxCacheEntries, maxCacheBytes)}
}

// ownerName permits "_": GitHub puts it into the names of Enterprise Managed Users.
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

// Pulls reads all pages of the pull requests of the branch head. A server can
// ignore the filters, so each row is compared again. A pull request from another
// repository does not count, also if its branch has the same name. The oldest
// come first, so that a new one does not move the others to another page.
func (c *Client) Pulls(ctx context.Context, repo, head, base string) ([]forge.Pull, error) {
	const what = "pull requests"
	if CheckRepository(repo) != nil || head == "" {
		return nil, errors.New("read pull requests: bad repository name or branch")
	}
	type repository struct {
		FullName string `json:"full_name"`
	}
	type row struct {
		Number int64          `json:"number"`
		State  string         `json:"state"`
		Merged jsontext.Value `json:"merged_at"` // null if it is not merged
		Draft  *bool          `json:"draft"`
		Title  *string        `json:"title"`
		Body   jsontext.Value `json:"body"` // can be null
		// A list does not say if there is a conflict.
		Updated time.Time `json:"updated_at"`
		Head    struct {
			Ref  string         `json:"ref"`
			SHA  string         `json:"sha"`
			Repo jsontext.Value `json:"repo"` // null if the repository is gone
		} `json:"head"`
		Base struct {
			Ref  string     `json:"ref"`
			Repo repository `json:"repo"`
		} `json:"base"`
	}
	owner, _, _ := strings.Cut(repo, "/")
	query := url.Values{"state": {"all"}, "head": {owner + ":" + head}, "sort": {"created"}, "direction": {"asc"}}
	if base != "" {
		query.Set("base", base)
	}
	all, err := readPages(ctx, c, what, c.path(repo, "pulls"), query, func(r row) int64 { return r.Number })
	if err != nil {
		return nil, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	var found []forge.Pull
	for _, r := range all {
		// An absent repository is not a deleted one: the row could be a match.
		var from *repository
		if r.Head.Ref == "" || r.Base.Ref == "" || !strings.EqualFold(r.Base.Repo.FullName, repo) ||
			json.Unmarshal(r.Head.Repo, &from) != nil || from != nil && from.FullName == "" {
			return nil, invalid
		}
		if from == nil || !strings.EqualFold(from.FullName, repo) || r.Head.Ref != head || base != "" && r.Base.Ref != base {
			continue
		}
		var merged *time.Time
		var body *string
		if r.Draft == nil || r.Title == nil || !contract.IsCommit(r.Head.SHA) ||
			json.Unmarshal(r.Merged, &merged) != nil || json.Unmarshal(r.Body, &body) != nil {
			return nil, invalid
		}
		state := r.State
		switch {
		case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && merged != nil:
			return nil, invalid
		case merged != nil:
			state = contract.StateMerged
		}
		pull := forge.Pull{Number: r.Number, Head: r.Head.SHA, Base: r.Base.Ref, State: state, Draft: *r.Draft,
			Changed: r.Updated, Title: *r.Title}
		if body != nil {
			pull.Body = *body
		}
		found = append(found, pull)
	}
	return found, nil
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
	target := c.path(repo, "pulls", strconv.FormatInt(number, 10))
	if _, err := c.getWith(ctx, what, target, "", &reply, func(http.Header) bool { return reply.Mergeable != nil }); err != nil {
		return forge.Pull{}, err
	}
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	if reply.Number == nil || *reply.Number != number || reply.State == nil || reply.Merged == nil || reply.Draft == nil ||
		!contract.IsCommit(reply.Head.SHA) || reply.Base.Ref == "" || !strings.EqualFold(reply.Base.Repo.FullName, repo) {
		c.cache.delete(target.String())
		return forge.Pull{}, invalid
	}
	state := *reply.State
	switch {
	case state != contract.StateOpen && state != contract.StateClosed, state == contract.StateOpen && *reply.Merged:
		c.cache.delete(target.String())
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

// get decodes the body of a 200 (or cached 304) answer into out and returns
// its header. It reads no other body.
func (c *Client) get(ctx context.Context, what string, target *url.URL, query string, out any) (http.Header, error) {
	return c.getWith(ctx, what, target, query, out, nil)
}

func (c *Client) getWith(ctx context.Context, what string, target *url.URL, query string, out any, shouldCache func(http.Header) bool) (http.Header, error) {
	fail := func(class error) (http.Header, error) {
		if ctx.Err() != nil {
			class = ctx.Err()
		}
		return nil, fmt.Errorf("read %s: %w", what, class)
	}
	address := *target
	address.RawQuery = query
	key := address.String()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, key, nil)
	if err != nil {
		return fail(forge.ErrUnavailable)
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("X-GitHub-Api-Version", apiVersion)
	req.Header.Set("User-Agent", "pr-guard")
	cached, hasCached := c.cache.get(key)
	if hasCached {
		req.Header.Set("If-None-Match", cached.etag)
	}
	resp, err := c.http.Do(req)
	if err != nil { // The text of err has the address.
		return fail(forge.ErrUnavailable)
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified && hasCached {
		if json.Unmarshal(cached.body, out) != nil {
			return fail(forge.ErrInvalid)
		}
		c.cache.touch(key, cached.etag)
		hdr := resp.Header.Clone()
		if cached.link == "" {
			hdr.Del("Link")
		} else {
			hdr.Set("Link", cached.link)
		}
		return hdr, nil
	}
	if code := resp.StatusCode; code != http.StatusOK {
		class := forge.ErrInvalid
		switch {
		case code == http.StatusNotFound:
			c.cache.delete(key)
			class = forge.ErrNotFound
		case code == http.StatusUnauthorized:
			c.cache.delete(key)
			class = forge.ErrUnauthorized
		case code == http.StatusForbidden:
			c.cache.delete(key)
			if rateLimited(resp.Header) {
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
	etag := resp.Header.Get("ETag")
	if (shouldCache == nil || shouldCache(resp.Header)) && validETag(etag) && len(body) <= c.cache.maxBytes {
		c.cache.put(key, cachedReply{etag: etag, link: resp.Header.Get("Link"), body: body})
	} else {
		c.cache.delete(key)
	}
	return resp.Header, nil
}
