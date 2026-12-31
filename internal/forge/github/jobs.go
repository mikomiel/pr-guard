package github

import (
	"cmp"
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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

var _ forge.JobReader = (*Client)(nil)
var jobLink = regexp.MustCompile(`^actions/runs/([1-9][0-9]{0,17})/attempts/([1-9][0-9]{0,8})/jobs/([1-9][0-9]{0,17})$`)

type runKey struct{ run, attempt int64 }
type actionsJob struct {
	ID         int64          `json:"id"`
	RunID      int64          `json:"run_id"`
	RunAttempt int64          `json:"run_attempt"`
	Name       string         `json:"name"`
	HeadSHA    string         `json:"head_sha"`
	Status     string         `json:"status"`
	Conclusion string         `json:"conclusion"`
	Started    jsontext.Value `json:"started_at"`
	started    *time.Time
}

// Jobs looks up the GitHub Actions job behind an entry, reading each
// (run, attempt) once. Client omits EventReader (Status.ID is unordered).
func (c *Client) Jobs(ctx context.Context, repo string, number int64, commit string) func(forge.Status) (forge.Job, bool, error) {
	badRepo, cache, errs := CheckRepository(repo) != nil, map[runKey]map[int64]actionsJob{}, map[runKey]error{}
	n := func(s string) int64 { v, _ := strconv.ParseInt(s, 10, 64); return v }
	return func(entry forge.Status) (forge.Job, bool, error) {
		var none forge.Job
		m := jobLink.FindStringSubmatch(entry.Link)
		if badRepo || number <= 0 || !contract.IsCommit(commit) || m == nil {
			return none, false, nil
		}
		key, jobID := runKey{n(m[1]), n(m[2])}, n(m[3])
		if _, read := cache[key]; !read {
			jobs, err := c.readRunAttempt(ctx, repo, key.run, key.attempt, number, commit)
			if errors.Is(err, forge.ErrNotFound) {
				err = nil
			}
			cache[key], errs[key] = jobs, err
		}
		if err := errs[key]; err != nil {
			return none, false, err
		}
		j, found := cache[key][jobID]
		if !found || j.Name != entry.Name {
			return none, false, nil
		}
		conc, known := conclude(j.Status, j.Conclusion)
		if !known {
			conc = ""
		}
		queued := slices.Contains([]string{"queued", "requested", "pending", "waiting"}, j.Status)
		return forge.Job{ID: j.ID, Run: key.run, Attempt: key.attempt, Conclusion: conc, Ran: j.started != nil && !j.started.IsZero(), Queued: queued}, true, nil
	}
}

func (c *Client) readRunAttempt(ctx context.Context, repo string, runID, attempt, number int64, commit string) (map[int64]actionsJob, error) {
	invalid := fmt.Errorf("read run: %w", forge.ErrInvalid)
	var row struct {
		ID         int64  `json:"id"`
		Attempt    int64  `json:"run_attempt"`
		HeadSHA    string `json:"head_sha"`
		Event      string `json:"event"`
		Repository struct {
			FullName string `json:"full_name"`
		} `json:"repository"`
		PullRequests []struct {
			Number int64 `json:"number"`
		} `json:"pull_requests"`
	}
	if _, err := c.get(ctx, "run", c.path(repo, "actions", "runs", strconv.FormatInt(runID, 10)), "", &row); err != nil {
		return nil, err
	}
	if row.ID != runID || row.Attempt < attempt || !strings.EqualFold(row.Repository.FullName, repo) {
		return nil, invalid
	}
	if row.HeadSHA != commit || !counted[row.Event] || len(row.PullRequests) > 0 && !slices.ContainsFunc(row.PullRequests, func(p struct {
		Number int64 `json:"number"`
	}) bool {
		return p.Number == number
	}) {
		return nil, nil
	}
	target := c.path(repo, "actions", "runs", strconv.FormatInt(runID, 10), "attempts", strconv.FormatInt(attempt, 10), "jobs")
	list, err := readList(ctx, c, "run jobs", target, url.Values{}, "jobs", "", func(j actionsJob) int64 { return j.ID })
	if err != nil {
		if errors.Is(err, forge.ErrNotFound) {
			err = invalid
		}
		return nil, err
	}
	byID := make(map[int64]actionsJob, len(list))
	for _, j := range list {
		if j.ID <= 0 || j.RunID != runID || j.RunAttempt != attempt || j.Name == "" || j.HeadSHA != "" && j.HeadSHA != commit || len(j.Started) > 0 && json.Unmarshal(j.Started, &j.started) != nil {
			return nil, invalid
		}
		byID[j.ID] = j
	}
	return byID, nil
}

// Log downloads one job log, following at most one validated 302 redirect
// without forwarding API authentication headers.
func (c *Client) Log(ctx context.Context, repo string, job forge.Job, limit int) (string, error) {
	if CheckRepository(repo) != nil || job.ID <= 0 || job.Attempt <= 0 || limit < 0 {
		return "", errors.New("read log: bad repository name or job")
	}
	do := func(target string, auth bool) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err == nil {
			req.Header.Set("User-Agent", "pr-guard")
			if auth {
				req.Header.Set("Authorization", "Bearer "+c.token)
				req.Header.Set("Accept", "application/vnd.github+json")
				req.Header.Set("X-GitHub-Api-Version", apiVersion)
			}
			var resp *http.Response
			if resp, err = c.http.Do(req); err == nil {
				return resp, nil
			}
		}
		return nil, fmt.Errorf("read log: %w", cmp.Or(ctx.Err(), forge.ErrUnavailable))
	}
	resp, err := do(c.path(repo, "actions", "jobs", strconv.FormatInt(job.ID, 10), "logs").String(), true)
	if err != nil {
		return "", err
	}
	if resp.StatusCode == http.StatusFound {
		locs, u := resp.Header.Values("Location"), (*url.URL)(nil)
		resp.Body.Close()
		if len(locs) == 1 {
			u, err = url.Parse(locs[0])
		}
		if len(locs) != 1 || err != nil || !allowedLogURL(c.base, u) {
			return "", fmt.Errorf("read log: %w", forge.ErrInvalid)
		}
		if resp, err = do(u.String(), false); err != nil {
			return "", err
		}
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", statusError("log", resp)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(limit)+1))
	if err != nil {
		return "", fmt.Errorf("read log: %w", cmp.Or(ctx.Err(), forge.ErrUnavailable))
	}
	if len(body) > limit {
		return "", fmt.Errorf("read log: %w", forge.ErrTooLarge)
	}
	return string(body), nil
}

func allowedLogURL(base, target *url.URL) bool {
	if target == nil || !target.IsAbs() || target.Opaque != "" || target.User != nil || target.Hostname() == "" {
		return false
	}
	host := strings.ToLower(target.Hostname())
	if _, err := netip.ParseAddr(host); err == nil {
		return base.Scheme == "http" && target.Scheme == "http" && (host == "127.0.0.1" || host == "::1")
	}
	if target.Scheme == "http" {
		return base.Scheme == "http" && host == "localhost"
	}
	suffixes := []string{".blob.core.windows.net", ".actions.githubusercontent.com", ".githubusercontent.com", ".github.com"}
	return target.Scheme == "https" && !strings.HasSuffix(host, ".") && slices.ContainsFunc(suffixes, func(s string) bool { return len(host) > len(s) && strings.HasSuffix(host, s) })
}

func statusError(what string, resp *http.Response) error {
	code, class := resp.StatusCode, map[int]error{404: forge.ErrNotFound, 401: forge.ErrUnauthorized, 429: forge.ErrRateLimited}[resp.StatusCode]
	if code == 403 && (resp.Header.Get("X-RateLimit-Remaining") == "0" || resp.Header.Get("Retry-After") != "") {
		class = forge.ErrRateLimited
	} else if code == 403 {
		class = forge.ErrNotPermitted
	} else if class == nil && (code >= 500 || code >= 300 && code < 400) {
		class = forge.ErrUnavailable
	} else if class == nil {
		class = forge.ErrInvalid
	}
	return fmt.Errorf("read %s: HTTP %d: %w", what, code, class)
}
