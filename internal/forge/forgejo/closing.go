package forgejo

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

// dropClosing leaves out the skipped entries that are newer than a finished
// result of their name, if the run of each proves that only the closing of a
// pull request wrote it. The pending entries of such a run go with them: a job
// that needs another one is blocked before Forgejo skips it. It reads no run if
// no finished result is below, and keeps every entry without the proof. It
// stops and returns ErrRateLimited or ErrNotPermitted if a read meets either.
// entries are in ascending order of ID.
func (c *Client) dropClosing(ctx context.Context, repo []string, commit string, entries []forge.Status) ([]forge.Status, error) {
	byName := map[string][]int{} // indexes, the oldest first
	for i, entry := range entries {
		byName[entry.Name] = append(byName[entry.Name], i)
	}
	type proof struct {
		closing bool
		err     error
	}
	runs := map[int64]proof{} // by number
	closing := func(link string) (bool, error) {
		m := jobLink.FindStringSubmatch(link)
		if m == nil || !strings.EqualFold(m[1], repo[0]) || !strings.EqualFold(m[2], repo[1]) {
			return false, nil
		}
		index, _ := strconv.ParseInt(m[3], 10, 64) // The pattern has only digits.
		p, read := runs[index]
		if !read {
			p.closing, p.err = c.onlyClosing(ctx, repo, commit, index)
			if errors.Is(p.err, forge.ErrNotFound) {
				p.err = nil
			}
			runs[index] = p
		}
		return p.closing, p.err
	}
	drop := map[int]bool{}
	for _, list := range byName {
		top := len(list) - 1
		if entries[list[top]].Conclusion != contract.ConclusionSkipped {
			continue
		}
		below := top
		for below >= 0 && (entries[list[below]].Conclusion == contract.ConclusionSkipped ||
			entries[list[below]].Conclusion == contract.ConclusionPending) {
			below--
		}
		if below < 0 || entries[list[below]].Unknown {
			continue
		}
		for i := top; i > below; i-- {
			ok, err := closing(entries[list[i]].Link)
			if stopRead(err) {
				return nil, err
			}
			if !ok {
				entries[list[i]].Unread = err
				break
			}
			drop[list[i]] = true
		}
	}
	i := -1
	return slices.DeleteFunc(entries, func(forge.Status) bool { i++; return drop[i] }), nil
}

// onlyClosing reports whether the run with that number is of a closing, and no
// later run of its workflow can stand behind its entries. Forgejo writes no new
// entry for a job that a later run skips again, for example after a reopen.
func (c *Client) onlyClosing(ctx context.Context, repo []string, commit string, index int64) (bool, error) {
	run, err := c.runByNumber(ctx, repo, index)
	if err != nil || !run.closedPull(commit) || run.Workflow == "" {
		return false, err
	}
	// A later run can be of the same pull request with another commit_sha, or of
	// another pull request with the same head.
	ref := url.Values{"ref": {"refs/pull/" + run.Ref[1:] + "/head"}}
	if last, err := c.lastRun(ctx, repo, commit, run, ref, true); !last {
		return false, err
	}
	return c.lastRun(ctx, repo, commit, run, url.Values{"head_sha": {commit}}, run.Commit == commit)
}

// lastRun reports whether the runs of filter prove that none after run has a
// result of commit, other than that of a closing. listed says that filter
// matches run, so a list without it proves nothing.
func (c *Client) lastRun(ctx context.Context, repo []string, commit string, run runRow, filter url.Values, listed bool) (bool, error) {
	const what = "runs"
	path := c.base.JoinPath("api/v1/repos", repo[0], repo[1], "actions/runs")
	filter.Set("workflow_id", run.Workflow)
	filter.Set("page", "1")
	filter.Set("limit", strconv.Itoa(pageSize))
	path.RawQuery = filter.Encode()
	var list struct {
		Runs  []runRow `json:"workflow_runs"`
		Total *int     `json:"total_count"`
	}
	if _, err := c.get(ctx, what, path, &list); err != nil {
		return false, err
	}
	if list.Total == nil {
		return false, fmt.Errorf("read %s: %w", what, forge.ErrInvalid)
	}
	found := false
	for _, later := range list.Runs {
		found = found || later.ID == run.ID
		// The filters are not enough: a server can ignore them.
		if later.Index > run.Index && later.Workflow == run.Workflow && later.ofPull() &&
			later.event().Action != "closed" && later.canWrite(commit) {
			return false, nil
		}
	}
	if listed {
		return found, nil // The newest runs come first, so all later ones were there.
	}
	n := len(list.Runs)
	return n >= *list.Total || n > 0 && list.Runs[n-1].Index <= run.Index, nil
}

func (r runRow) ofPull() bool {
	return r.Trigger == "pull_request" || r.Trigger == "pull_request_target"
}

// pullEvent is the part of the event of a run that says what it is for.
type pullEvent struct {
	Action string `json:"action"`
	Pull   struct {
		Head struct {
			Commit string `json:"sha"`
		} `json:"head"`
	} `json:"pull_request"`
}

// event is empty if the run does not say it.
func (r runRow) event() pullEvent {
	var event pullEvent
	if json.Unmarshal([]byte(r.Payload), &event) != nil {
		return pullEvent{}
	}
	return event
}

// canWrite reports whether the results of the run can be of commit. Forgejo
// writes them to the head in the event, which need not be the commit of the run.
func (r runRow) canWrite(commit string) bool {
	head := r.event().Pull.Head.Commit
	return head == "" || head == commit || r.Commit == commit
}

// closedPull reports whether the run is one that the closing of a pull request
// started. A pull_request_target run of a closing can have another commit.
func (r runRow) closedPull(commit string) bool {
	return r.ID > 0 && strings.HasPrefix(r.Ref, "#") &&
		(r.Commit == commit || r.Trigger == "pull_request_target") &&
		r.ofPull() && r.event().Action == "closed"
}
