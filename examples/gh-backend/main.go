// Command gh-backend is an example of a backend program for pr-guard that reads
// one GitHub repository through the installed gh program. It changes nothing.
// See README.md for its use and docs/contract.md for the rules.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"
)

const maxAnswer = 8 << 20 // Bytes of one answer of gh.

var (
	limit = time.Minute // For all calls of gh together. The adapter allows a read 5 minutes.

	repoName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*/[A-Za-z0-9._-]+$`)
	alias    = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)
	control  = regexp.MustCompile(`\p{Cc}`)
	commitID = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// messages has the only texts about a failure. Stderr gets the code.
var messages = map[string]string{
	"bad_argument":     "The backend needs one argument OWNER/NAME that names a GitHub repository.",
	"gh_missing":       "The backend cannot find the gh program in its PATH.",
	"gh_not_logged_in": "The gh program is not logged in for the backend.",
	"gh_too_slow":      "GitHub did not answer in time.",
	"gh_failed":        "The gh program could not read the data from GitHub.",
	"bad_answer":       "The data from GitHub is incomplete, too large or unknown.",
}

type object map[string]any

type reply struct {
	Version  int      `json:"version"`
	Outcome  string   `json:"outcome"`
	Reason   string   `json:"reason,omitempty"`
	Field    string   `json:"field,omitempty"`
	Problems []object `json:"problems,omitempty"`
	Data     object   `json:"data,omitempty"`
}

func main() { os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr)) }

func run(args []string, in io.Reader, out, diagnostics io.Writer) int {
	var r struct {
		Version   int
		Operation string
		Arguments json.RawMessage
	}
	if json.NewDecoder(in).Decode(&r) != nil {
		fmt.Fprintln(diagnostics, "gh-backend: bad_request")
		return 1
	}
	res := reply{Outcome: "refused", Reason: "backend_unavailable"}
	if r.Version == 1 && slices.Contains([]string{"status", "ci_status", "workflow_status"}, r.Operation) {
		answered, code := answer(args, r.Operation, r.Arguments)
		if code == "" {
			res = answered
		} else {
			fmt.Fprintln(diagnostics, "gh-backend:", code)
			res.Problems = []object{{"message": messages[code]}}
		}
	}
	res.Version = r.Version
	if json.NewEncoder(out).Encode(res) != nil {
		return 1
	}
	return 0
}

// answer returns a reply or a code of messages.
func answer(args []string, operation string, raw json.RawMessage) (reply, string) {
	repo := strings.Join(args, " ")
	// An alias of the contract has no uppercase letters or dots and starts with a letter or digit.
	name := strings.TrimLeft(strings.ReplaceAll(strings.ToLower(repo[strings.Index(repo, "/")+1:]), ".", "-"), "-_")
	if !repoName.MatchString(repo) || !alias.MatchString(name) {
		return reply{}, "bad_argument"
	}
	var a struct {
		Repository  *string
		PullRequest int64 `json:"pull_request"`
	}
	switch {
	case json.Unmarshal(raw, &a) != nil:
		return reply{Outcome: "invalid_request", Reason: "malformed_arguments"}, ""
	case a.Repository != nil && *a.Repository != name:
		return reply{Outcome: "refused", Reason: "not_found", Field: "repository"}, ""
	case a.PullRequest < 1:
		return reply{Outcome: "invalid_request", Reason: "invalid_value", Field: "pull_request"}, ""
	}

	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	var pr struct {
		Number        int64
		State         string
		Merged, Draft *bool
		Head          struct{ SHA string }
		Base          struct {
			Repo struct {
				FullName string `json:"full_name"`
			}
		}
	}
	body, code := get(ctx, fmt.Sprintf("repos/%s/pulls/%d", repo, a.PullRequest))
	switch {
	case code == "not_found":
		return reply{Outcome: "refused", Reason: "not_found", Field: "pull_request"}, ""
	case code != "":
		return reply{}, code
	// GitHub redirects the old name of a repository, so compare the name too.
	case json.Unmarshal(body, &pr) != nil || pr.Number != a.PullRequest || !strings.EqualFold(pr.Base.Repo.FullName, repo) ||
		!commitID.MatchString(pr.Head.SHA) || pr.Merged == nil || pr.Draft == nil || pr.State != "open" && pr.State != "closed":
		return reply{}, "bad_answer"
	}
	data := object{"synthetic": false, "repository": name, "pull_request": a.PullRequest, "head": pr.Head.SHA}
	if operation == "workflow_status" {
		if data["state"], data["draft"] = pr.State, *pr.Draft; *pr.Merged {
			data["state"] = "merged"
		}
		return reply{Outcome: "ok", Data: data}, ""
	}
	checks, code := readChecks(ctx, "repos/"+repo, pr.Head.SHA)
	if operation == "ci_status" {
		data["checks"] = checks
	} else {
		data["conclusion"] = combine(checks)
	}
	return reply{Outcome: "ok", Data: data}, code
}

type check struct {
	Name       string `json:"name"`
	Run        int64  `json:"run,omitempty"`
	Attempt    int64  `json:"attempt,omitempty"`
	Conclusion string `json:"conclusion"`
}

// row is a check run, a commit status or a workflow run.
type row struct {
	ID                                       int64
	Attempt                                  int64              `json:"run_attempt"`
	SuiteID                                  int64              `json:"check_suite_id"`
	WorkflowID                               int64              `json:"workflow_id"`
	Suite                                    struct{ ID int64 } `json:"check_suite"`
	Name, Context, Status, State, Conclusion string
	Event                                    string
}

// readChecks reads the workflow runs last: a run that has started or failed since
// then is seen. A run whose result no job shows, for example because its next job
// does not exist yet, is an entry of its own. A later run of the same workflow for
// the same event replaces a run and its jobs, but a skipped run replaces nothing.
func readChecks(ctx context.Context, repo, head string) ([]check, string) {
	var lists [3][]row
	for i, l := range [][2]string{
		{"/commits/" + head + "/check-runs?filter=latest&per_page=100", "check_runs"},
		{"/commits/" + head + "/status?per_page=100", "statuses"},
		{"/actions/runs?head_sha=" + head + "&per_page=100", "workflow_runs"},
	} {
		var code string
		if lists[i], code = list(ctx, repo+l[0], l[1]); code != "" {
			return nil, code
		}
	}
	jobs, statuses, runs := lists[0], lists[1], lists[2]
	checks, bySuite, shown := []check{}, map[int64]row{}, map[int64][]string{}
	replaced := func(suite int64) bool {
		r, found := bySuite[suite]
		return found && slices.ContainsFunc(runs, func(n row) bool {
			return n.ID > r.ID && n.WorkflowID == r.WorkflowID && n.Event == r.Event && n.Conclusion != "skipped"
		})
	}
	for _, r := range runs {
		bySuite[r.SuiteID] = r
	}
	for _, j := range jobs {
		if replaced(j.Suite.ID) {
			continue
		}
		r, result := bySuite[j.Suite.ID], conclusion(j.Status, j.Conclusion)
		checks = append(checks, check{j.Name, r.ID, r.Attempt, result})
		shown[j.Suite.ID] = append(shown[j.Suite.ID], result)
	}
	for _, r := range runs {
		if replaced(r.SuiteID) {
			continue
		}
		result, seen := conclusion(r.Status, r.Conclusion), shown[r.SuiteID]
		if len(seen) == 0 || result != "success" && !slices.Contains(seen, result) {
			checks = append(checks, check{r.Name, r.ID, r.Attempt, result})
		}
	}
	for _, s := range statuses {
		checks = append(checks, check{Name: s.Context, Conclusion: conclusion("completed", s.State)})
	}
	for i := range checks {
		checks[i].Name = control.ReplaceAllString(checks[i].Name, "")
	}
	if slices.ContainsFunc(checks, func(c check) bool { return c.Name == "" || c.Conclusion == "" }) {
		return nil, "bad_answer"
	}
	return checks, ""
}

// conclusion maps the values of GitHub. An unknown one is empty.
func conclusion(status, result string) string {
	if status != "" && status != "completed" {
		return "pending"
	}
	return map[string]string{
		"success": "success", "failure": "failure", "error": "failure", "timed_out": "failure", "startup_failure": "failure",
		"pending": "pending", "action_required": "pending", "cancelled": "canceled", "stale": "canceled",
		"skipped": "skipped", "neutral": "skipped",
	}[result]
}

// combine is a success only if a check passed and all others passed or are skipped.
func combine(checks []check) string {
	for _, result := range []string{"failure", "canceled", "pending", "success", "skipped"} {
		if slices.ContainsFunc(checks, func(c check) bool { return c.Conclusion == result }) {
			return result
		}
	}
	return "pending"
}

// list reads all pages. Their entries must match the total that GitHub reports.
func list(ctx context.Context, path, key string) ([]row, string) {
	body, code := get(ctx, path, "--paginate")
	if code == "not_found" { // The pull request was there.
		return nil, "gh_failed"
	} else if code != "" {
		return nil, code
	}
	var all []row
	total := -1
	for pages := json.NewDecoder(bytes.NewReader(body)); ; {
		var page map[string]json.RawMessage
		var rows []row
		if err := pages.Decode(&page); err == io.EOF && len(all) == total {
			return all, ""
		} else if err != nil || json.Unmarshal(page["total_count"], &total) != nil || json.Unmarshal(page[key], &rows) != nil {
			return nil, "bad_answer"
		}
		all = append(all, rows...)
	}
}

// get starts gh for GET requests only, so also without its telemetry, which is a
// POST. It drops the stderr of gh.
func get(ctx context.Context, path string, options ...string) ([]byte, string) {
	gh, err := exec.LookPath("gh")
	if err != nil {
		return nil, "gh_missing"
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, gh, append([]string{"api", "--method", "GET", "--hostname", "github.com", path}, options...)...)
	cmd.Env = append(os.Environ(), "GH_TELEMETRY=0")
	out, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, "gh_failed"
	}
	// A child of gh can keep the pipe open after gh is killed.
	defer context.AfterFunc(ctx, func() { out.Close() })()
	body, _ := io.ReadAll(io.LimitReader(out, maxAnswer+1))
	if len(body) > maxAnswer {
		cancel()
	}
	err = cmd.Wait()
	var refusal struct{ Status string }
	switch {
	case len(body) > maxAnswer:
		return nil, "bad_answer"
	case ctx.Err() != nil:
		return nil, "gh_too_slow"
	case err == nil:
		return body, ""
	case cmd.ProcessState.ExitCode() == 4:
		return nil, "gh_not_logged_in"
	}
	_ = json.Unmarshal(body, &refusal) // Without a status, gh_failed.
	if code := map[string]string{"401": "gh_not_logged_in", "404": "not_found"}[refusal.Status]; code != "" {
		return nil, code
	}
	return nil, "gh_failed"
}
