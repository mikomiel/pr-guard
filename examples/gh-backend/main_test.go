package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"
)

// TestMain also serves as the fake gh, which the tests start under that name. It
// notes its arguments and prints the file for the requested part of GitHub.
func TestMain(m *testing.M) {
	dir := os.Getenv("FAKE_GH")
	if dir == "" {
		os.Exit(m.Run())
	}
	log, _ := os.OpenFile(filepath.Join(dir, "calls"), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	fmt.Fprintf(log, "%s %q\n", os.Getenv("GH_TELEMETRY"), os.Args[1:])
	part := regexp.MustCompile(`pulls|check-runs|status|actions`).FindString(os.Args[6])
	answer, _ := os.ReadFile(filepath.Join(dir, part))
	os.Stdout.Write(answer)
	fmt.Fprintln(os.Stderr, "private text of gh")
	switch {
	case string(answer) == "slow":
		child := exec.Command("/bin/sleep", "20") // It keeps stdout open when gh is killed.
		child.Stdout = os.Stdout
		_ = child.Run()
	case string(answer) == "no login":
		os.Exit(4)
	case bytes.HasPrefix(answer, []byte(`{"status"`)):
		os.Exit(1)
	}
	os.Exit(0)
}

const (
	head   = "0123456789abcdef0123456789abcdef01234567"
	pull   = `{"number":7,"state":"open","merged":false,"draft":true,"head":{"sha":"` + head + `"},"base":{"repo":{"full_name":"octo/hello.world"}}}`
	job    = `{"name":"test","status":"completed","conclusion":"success","check_suite":{"id":5}}`
	ciRun  = `{"id":9,"run_attempt":2,"check_suite_id":5,"name":"CI","status":"completed","conclusion":"success"}`
	common = `"head":"` + head + `","pull_request":7,"repository":"hello-world",`
	pr7    = `{"repository":"hello-world","pull_request":7}`
)

// A call of gh has no telemetry, these arguments and, for a list, --paginate.
var onlyGET = regexp.MustCompile(`^(0 \["api" "--method" "GET" "--hostname" "github\.com" "repos/Octo/Hello\.World/[^ "]+"( "--paginate")?\]\n)*$`)

func rows(key string, total int, items ...string) string {
	return fmt.Sprintf(`{"total_count":%d,%q:[%s]}`, total, key, strings.Join(items, ","))
}

// ask runs the backend with a fake gh that has one passed job and one passed
// status, except for the changed part. It returns the reply and the calls of gh.
func ask(t *testing.T, repo, operation, args, part, answer string) (string, int) {
	t.Helper()
	dir := t.TempDir()
	files := map[string]string{"pulls": pull, "check-runs": rows("check_runs", 1, job), "actions": rows("workflow_runs", 1, ciRun),
		"status": rows("statuses", 1, `{"context":"lint","state":"success"}`)}
	if answer != "" {
		files[part] = answer
	}
	for name, text := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if self, err := os.Executable(); part != "no gh" && (err != nil || os.Symlink(self, filepath.Join(dir, "gh")) != nil) {
		t.Fatal("cannot make the fake gh")
	}
	t.Setenv("PATH", dir)
	t.Setenv("FAKE_GH", dir)
	var out, diagnostics bytes.Buffer
	request := fmt.Sprintf(`{"version":1,"operation":%q,"arguments":%s}`, operation, args)
	code := run([]string{repo}, strings.NewReader(request), &out, &diagnostics)
	if code != 0 || !json.Valid(out.Bytes()) || strings.Contains(out.String()+diagnostics.String(), "private") {
		t.Errorf("exit status %d, stdout %q, stderr %q", code, &out, &diagnostics)
	}
	calls, _ := os.ReadFile(filepath.Join(dir, "calls"))
	if !onlyGET.Match(calls) {
		t.Errorf("gh got %s, want only GET calls", calls)
	}
	return out.String(), bytes.Count(calls, []byte("\n"))
}

func TestAnswers(t *testing.T) {
	defer func(d time.Duration) { limit = d }(limit)
	failed := strings.Replace(job, "success", "timed_out", 1)
	pages := func(total int, last string) string {
		return rows("check_runs", total, slices.Repeat([]string{job}, 100)...) + rows("check_runs", total, last)
	}
	for name, tc := range map[string]struct{ operation, part, answer, want string }{
		"status":          {"status", "", "", `"ok","data":{"conclusion":"success",` + common + `"synthetic":false}}`},
		"ci_status":       {"ci_status", "", "", `"ok","data":{"checks":[{"name":"test","run":9,"attempt":2,"conclusion":"success"},{"name":"lint","conclusion":"success"}],` + common},
		"workflow_status": {"workflow_status", "", "", `"ok","data":{"draft":true,` + common + `"state":"open","synthetic":false}}`},
		"merged":          {"workflow_status", "pulls", strings.Replace(pull, `open","merged":false`, `closed","merged":true`, 1), `"state":"merged"`},
		"pending":         {"status", "check-runs", rows("check_runs", 1, `{"name":"test","status":"queued"}`), `"conclusion":"pending"`},
		"failed":          {"status", "check-runs", rows("check_runs", 2, job, failed), `"conclusion":"failure"`},
		"job to come":     {"status", "actions", rows("workflow_runs", 1, strings.Replace(ciRun, "completed", "in_progress", 1)), `"conclusion":"pending"`},
		"control codes":   {"ci_status", "check-runs", rows("check_runs", 1, strings.Replace(job, "test", `\u001b[31mte\nst\u009b`, 1)), `[{"name":"[31mtest",`},
		"unknown result":  {"status", "check-runs", rows("check_runs", 1, strings.Replace(job, "success", "new", 1)), messages["bad_answer"]},
		"two pages":       {"status", "check-runs", pages(101, failed), `"conclusion":"failure"`},
		"missing entry":   {"status", "check-runs", pages(102, job), messages["bad_answer"]},
		"cut off":         {"status", "check-runs", `{"total_count":1,"check_runs":[{"na`, messages["bad_answer"]},
		"too large":       {"status", "check-runs", strings.Repeat(" ", maxAnswer+1), messages["bad_answer"]},
		"moved":           {"status", "pulls", strings.Replace(pull, "octo/", "other/", 1), messages["bad_answer"]},
		"no pull request": {"status", "pulls", `{"status":"404"}`, `"refused","reason":"not_found","field":"pull_request"}`},
		"no login":        {"status", "pulls", "no login", messages["gh_not_logged_in"]},
		"no gh":           {"status", "no gh", "", messages["gh_missing"]},
		"slow":            {"status", "pulls", "slow", messages["gh_too_slow"]},
	} {
		if limit = time.Minute; name == "slow" {
			limit = time.Second / 2
		}
		start := time.Now()
		if got, calls := ask(t, "Octo/Hello.World", tc.operation, pr7, tc.part, tc.answer); !strings.Contains(got, tc.want) || (calls == 0) != (name == "no gh") {
			t.Errorf("%s: got %s after %d calls, want %s", name, got, calls, tc.want)
		}
		if time.Since(start) > 10*time.Second {
			t.Errorf("%s: the time limit did not hold", name)
		}
	}
}

// A later run of a workflow replaces the result of an earlier one for the same event.
func TestRepeatedRuns(t *testing.T) {
	run := func(id int, event, conclusion string) string {
		return fmt.Sprintf(`{"id":%d,"run_attempt":1,"check_suite_id":%d,"workflow_id":3,"event":%q,"name":"CI","status":"completed","conclusion":%q}`, id, id, event, conclusion)
	}
	for name, tc := range map[string]struct {
		runs []string
		want string
	}{
		"passed after a failure":   {[]string{run(12, "push", "success"), run(11, "push", "failure")}, `"conclusion":"success"`},
		"failed after a success":   {[]string{run(11, "push", "success"), run(12, "push", "failure")}, `"conclusion":"failure"`},
		"failed for another event": {[]string{run(12, "push", "success"), run(11, "pull_request", "failure")}, `"conclusion":"failure"`},
		"skipped after a failure":  {[]string{run(12, "push", "skipped"), run(11, "push", "failure")}, `"conclusion":"failure"`},
	} {
		if got, _ := ask(t, "Octo/Hello.World", "status", pr7, "actions", rows("workflow_runs", 2, tc.runs...)); !strings.Contains(got, tc.want) {
			t.Errorf("%s: got %s, want %s", name, got, tc.want)
		}
	}
	// The job of the replaced run goes with it.
	first := strings.Replace(ciRun, `"id":9`, `"id":8,"workflow_id":3`, 1)
	if got, _ := ask(t, "Octo/Hello.World", "ci_status", pr7, "actions", rows("workflow_runs", 2, first, run(12, "", "success"))); strings.Contains(got, `"test"`) || !strings.Contains(got, `"run":12`) {
		t.Errorf("the replaced job is still there: %s", got)
	}
}

// None of these requests may start gh.
func TestRefusals(t *testing.T) {
	const good, other = "Octo/Hello.World", `"refused","reason":"not_found","field":"repository"}`
	for _, tc := range []struct{ repo, operation, args, want string }{
		{good, "status", `{"repository":"other","pull_request":7}`, other},
		{good, "status", `{"repository":"--hostname=x","pull_request":7}`, other},
		{good, "status", `{"repository":"../..","pull_request":7}`, other},
		{good, "status", `{"pull_request":"7/merge"}`, `"invalid_request","reason":"malformed_arguments"}`},
		{good, "lanes", `{}`, `"refused","reason":"backend_unavailable"}`},
		{good, "publish", `{"handle":"x"}`, `"refused","reason":"backend_unavailable"}`},
		{"o/.github", "status", `{"repository":"github"}`, `"invalid_value","field":"pull_request"}`},
		{"o/..", "status", pr7, messages["bad_argument"]},
		{"--hostname=x/y", "status", pr7, messages["bad_argument"]},
		{"../..", "status", pr7, messages["bad_argument"]},
	} {
		if got, calls := ask(t, tc.repo, tc.operation, tc.args, "", ""); !strings.Contains(got, tc.want) || calls != 0 {
			t.Errorf("%+v: got %s after %d calls", tc, got, calls)
		}
	}
}
