// Package gitlab reads a GitLab server. A Client sends only GET requests.
// Errors never hold a token, the address or a text of the server.
package gitlab

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	requestLimit = 20 * time.Second
	maxBody      = 4 << 20
	maxRows      = 10000
	pageSize     = 100
	maxReads     = 3
)

var token = regexp.MustCompile(`^[!-~]+$`)

// Client is a read-only GitLab REST API v4 client.
type Client struct {
	base  *url.URL
	token string
	http  *http.Client
}

var _ forge.Prober = (*Client)(nil)

// New validates the server address and token. It sends no request.
func New(base, secret string) (*Client, error) {
	u, err := forge.ParseAddress(base)
	if err != nil {
		return nil, err
	}
	if !token.MatchString(secret) {
		return nil, errors.New("the forge token is empty or has a character that is not permitted")
	}
	transport := &http.Transport{}
	if def, ok := http.DefaultTransport.(*http.Transport); ok {
		transport = def.Clone()
	}
	transport.Proxy = nil // The token goes only to this server.
	return &Client{base: u, token: secret, http: &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		Timeout:       requestLimit,
	}}, nil
}

// CheckRepository returns nil if name has two or more valid path segments.
// Its error completes a sentence and does not repeat name.
func CheckRepository(name string) error {
	parts := strings.Split(name, "/")
	if len(parts) < 2 || slices.ContainsFunc(parts, func(p string) bool { return !forge.IsNamePart(p) }) {
		return errors.New("not group/project")
	}
	return nil
}

// apiURL builds /api/v4/<segments...> while preserving any base path prefix.
// Both Path and RawPath are set so encoded slashes stay single path segments
// instead of being unescaped to 404s or double-escaped to %252F.
func (c *Client) apiURL(segments ...string) *url.URL {
	u := *c.base
	basePath := strings.TrimSuffix(u.Path, "/")
	baseRaw := strings.TrimSuffix(u.EscapedPath(), "/")
	escaped := make([]string, len(segments))
	for i, seg := range segments {
		escaped[i] = url.PathEscape(seg)
	}
	u.Path = basePath + "/api/v4/" + strings.Join(segments, "/")
	u.RawPath = baseRaw + "/api/v4/" + strings.Join(escaped, "/")
	return &u
}

// Probe verifies read-only access to repo without requiring any merge request.
func (c *Client) Probe(ctx context.Context, repo string) error {
	const what = "repository"
	if CheckRepository(repo) != nil {
		return errors.New("read repository: bad repository name")
	}
	var reply struct {
		PathWithNamespace string `json:"path_with_namespace"`
	}
	if _, err := c.get(ctx, what, c.apiURL("projects", repo), "", &reply); err != nil {
		return err
	}
	if !strings.EqualFold(reply.PathWithNamespace, repo) {
		return fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return nil
}

// get decodes the JSON body of a 200 answer into out without mutating target.
func (c *Client) get(ctx context.Context, what string, target *url.URL, query string, out any) (http.Header, error) {
	address := *target
	address.RawQuery = query
	header, body, err := c.read(ctx, what, &address, maxBody)
	if err != nil {
		return nil, err
	}
	// The text of a decode error can quote the body.
	if json.Unmarshal(body, out) != nil {
		return nil, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	return header, nil
}

// read returns the body of a 200 answer of at most limit bytes.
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
	req.Header.Set("PRIVATE-TOKEN", c.token)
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

// readPages reads all pages of a GitLab list endpoint. When X-Total is omitted
// (such as above 10,000 rows), multi-page reads must match across two
// consecutive passes.
func readPages[T any](ctx context.Context, c *Client, what string, target *url.URL, query url.Values, id func(T) int64) ([]T, error) {
	invalid := fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	tooLarge := fmt.Errorf("read %s: %w", what, forge.ErrTooLarge)
	q := maps.Clone(query)
	if q == nil {
		q = url.Values{}
	}
	var before []int64
next:
	for range maxReads {
		var all []T
		var ids []int64
		seen := map[int64]bool{}
		var hasTotal bool
		var total int64
		for n := 1; ; n++ {
			q.Set("per_page", strconv.Itoa(pageSize))
			q.Set("page", strconv.Itoa(n))
			var rows *[]T
			header, err := c.get(ctx, what, target, q.Encode(), &rows)
			if err != nil {
				return nil, err
			}
			if rows == nil {
				return nil, invalid
			}
			var pageHasTotal bool
			var pageTotal int64
			if h := header.Get("X-Total"); h != "" {
				count, err := strconv.ParseUint(h, 10, 63)
				if err != nil {
					return nil, invalid
				}
				if count > maxRows {
					return nil, tooLarge
				}
				pageHasTotal, pageTotal = true, int64(count)
			}
			nextHdr := header.Get("X-Next-Page")
			more := nextHdr != ""
			if more && nextHdr != strconv.Itoa(n+1) {
				return nil, invalid
			}
			if n == 1 {
				hasTotal, total = pageHasTotal, pageTotal
			} else if pageHasTotal != hasTotal || hasTotal && pageTotal != total {
				before = nil
				continue next
			}
			if len(all)+len(*rows) > maxRows {
				return nil, tooLarge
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
			if len(*rows) == 0 && (more || hasTotal && int64(len(all)) < total) {
				return nil, invalid
			}
			if hasTotal {
				switch {
				case int64(len(all)) > total:
					before = nil
					continue next
				case int64(len(all)) == total && more, int64(len(all)) < total && !more:
					return nil, invalid
				case int64(len(all)) == total:
					return all, nil
				}
				continue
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
