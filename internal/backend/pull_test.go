//go:build unix

package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/hold"
	"github.com/mikomiel/pr-guard/internal/secret"
)

const (
	marker = "synthetic-marker"
	head   = "0123456789abcdef0123456789abcdef01234567"
	pull   = `{"number":7,"state":"open","merged":false,"draft":true,"head":{"sha":"` + head + `"},"base":{"ref":"main"}}`
	rows   = `[{"id":1,"context":"test","status":"success","description":"","target_url":"","creator":null},` +
		`{"id":2,"context":"other","status":"failure","description":"","target_url":"","creator":null}]`

	refused  = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}`
	revision = `{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"` + head + `",`
)

var pullOperations = []string{"workflow_status", "publish_requirements", "status", "ci_status"}

type reply struct {
	code int
	body string
}

// fakeForge answers the reads of one pull request, with the token.
func fakeForge(t *testing.T, pulls, statuses reply) (address string, requests *int) {
	t.Helper()
	requests = new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		var answer reply
		switch {
		case r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+marker:
			answer = reply{http.StatusUnauthorized, marker}
		case r.URL.Path == "/api/v1/repos/owner/name/git/refs/pull/7/head":
			answer = reply{http.StatusOK, `[{"ref":"refs/pull/7/head","object":{"sha":"` + head + `"}}]`}
		case r.URL.Path == "/api/v1/repos/owner/name/pulls/7":
			answer = pulls
		case r.URL.Path == "/api/v1/repos/owner/name/statuses/"+head:
			w.Header().Set("X-Total-Count", "2")
			answer = statuses
		default:
			answer = reply{http.StatusTeapot, marker}
		}
		if answer.code == 0 { // No answer until the client gives up.
			<-r.Context().Done()
			return
		}
		w.WriteHeader(answer.code)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

// load writes a configuration file and loads it. %TOKEN% stands for a private
// file with the token.
func load(t *testing.T, content string) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	path := filepath.Join(dir, "config.toml")
	content = strings.ReplaceAll(content, "%TOKEN%", `{ file = "`+token+`" }`)
	if err := os.WriteFile(token, []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, token
}

func forgeFile(address, token string) string {
	return "version = 1\n[forge]\nkind = \"forgejo\"\nurl = \"" + address + "\"\ntoken = " + token + "\n" +
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\nrequired_checks = [\"test\", \"build\"]\n"
}

// ask also makes sure that the reply shows no token, address or server text.
func ask(t *testing.T, cfg *config.Config, operation, arguments string) string {
	t.Helper()
	return askCtx(t, t.Context(), cfg, operation, arguments)
}

func askCtx(t *testing.T, ctx context.Context, cfg *config.Config, operation, arguments string) string {
	t.Helper()
	var out bytes.Buffer
	request := `{"version":1,"operation":"` + operation + `","arguments":` + arguments + `}`
	if err := Serve(cfg, strings.NewReader(request), &out, func() (context.Context, context.CancelFunc) { return context.WithCancel(ctx) }); err != nil {
		t.Fatalf("%s %s: %v", operation, arguments, err)
	}
	if strings.Contains(out.String(), marker) || strings.Contains(out.String(), "127.0.0.1") {
		t.Errorf("%s: the reply shows too much: %s", operation, out.String())
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func TestPullReads(t *testing.T) {
	t.Parallel()
	address, _ := fakeForge(t, reply{200, pull}, reply{200, rows})
	cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
	for operation, want := range map[string]string{
		"workflow_status":      `"state":"open","draft":true,"next_step_reason":"conflict_unknown"}}`,
		"publish_requirements": `"required_checks":[{"name":"test"},{"name":"build"}]}}`,
		"status":               `"conclusion":"pending"}}`,
		"ci_status":            `"checks":[{"name":"build","conclusion":"pending"},{"name":"other","conclusion":"failure"},{"name":"test","conclusion":"success"}]}}`,
	} {
		for _, arguments := range []string{`{"pull_request":7}`, `{"repository":"sample","pull_request":7}`} {
			if got := ask(t, cfg, operation, arguments); got != revision+want {
				t.Errorf("%s %s: %s", operation, arguments, got)
			}
		}
	}
	for want, required := range map[string][]string{"success": {"test"}, "failure": {"test", "other"}} {
		cfg.Repositories[0].RequiredChecks = required
		if got := ask(t, cfg, "status", `{"pull_request":7}`); got != revision+`"conclusion":"`+want+`"}}` {
			t.Errorf("%v: %s", required, got)
		}
	}
	// Without a required check, nothing passes, and the list of them is empty.
	cfg.Repositories[0].RequiredChecks = nil
	for operation, want := range map[string]string{"status": `"conclusion":"pending"}}`, "publish_requirements": `"required_checks":[]}}`} {
		if got := ask(t, cfg, operation, `{"pull_request":7}`); got != revision+want {
			t.Errorf("%s: %s", operation, got)
		}
	}
	for _, arguments := range []string{`{}`, `{"pull_request":0}`, `{"pull_request":"7"}`} {
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"status","arguments":`+arguments+`}`), &out, watch)
		if err != errRequest || out.Len() != 0 {
			t.Errorf("%s: %q, %v", arguments, out.String(), err)
		}
	}
}

func TestMerged(t *testing.T) {
	t.Parallel()
	merged := strings.NewReplacer(`"open"`, `"closed"`, `"merged":false`, `"merged":true`).Replace(pull)
	address, _ := fakeForge(t, reply{200, merged}, reply{})
	cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != revision+`"state":"merged","draft":true}}` {
		t.Error(got)
	}
	t.Run("missing pull ref is unavailable not not_found", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+marker:
				w.WriteHeader(http.StatusUnauthorized)
			case r.URL.Path == "/api/v1/repos/owner/name/pulls/7":
				io.WriteString(w, merged)
			case r.URL.Path == "/api/v1/repos/owner/name/git/refs/pull/7/head":
				w.WriteHeader(http.StatusNotFound)
				io.WriteString(w, `{}`)
			default:
				w.WriteHeader(http.StatusTeapot)
			}
		}))
		t.Cleanup(server.Close)
		missingRefCfg, _ := load(t, forgeFile(server.URL, "%TOKEN%"))
		if got := ask(t, missingRefCfg, "workflow_status", `{"pull_request":7}`); got != refused {
			t.Errorf("got %s, want %s", got, refused)
		}
	})
}

func TestForgeFailures(t *testing.T) {
	t.Parallel()
	const noPull = `{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}`
	ok, checks := reply{200, pull}, reply{200, rows}
	lists := []string{"status", "ci_status"}
	for name, tc := range map[string]struct {
		pulls, statuses reply
		operations      []string
		want            string
	}{
		"no pull request": {reply{404, marker}, checks, pullOperations, noPull},
		"rejected token":  {reply{401, marker}, checks, pullOperations, refused},
		"forbidden":       {reply{403, marker}, checks, pullOperations, refused},
		"server error":    {reply{500, marker}, checks, pullOperations, refused},
		"invalid answer":  {reply{200, marker}, checks, pullOperations, refused},
		"unknown state":   {reply{200, strings.Replace(pull, `"open"`, `"`+marker+`"`, 1)}, checks, pullOperations, refused},
		"no statuses":     {ok, reply{404, marker}, lists, refused},
		"bad statuses":    {ok, reply{200, marker}, lists, refused},
		"part of a list":  {ok, reply{200, "[]"}, lists, refused},
	} {
		address, _ := fakeForge(t, tc.pulls, tc.statuses)
		cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
		for _, operation := range tc.operations {
			if got := ask(t, cfg, operation, `{"pull_request":7}`); got != tc.want {
				t.Errorf("%s: %s: %s", name, operation, got)
			}
		}
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	cfg, _ := load(t, forgeFile(closed.URL, "%TOKEN%"))
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != refused {
		t.Errorf("unreachable: %s", got)
	}
}

func TestRepositoryEntry(t *testing.T) {
	t.Parallel()
	const (
		missing = `{"version":1,"outcome":"invalid_request","reason":"missing_field","field":"repository"}`
		unknown = `{"version":1,"outcome":"refused","reason":"not_found","field":"repository"}`
	)
	address, requests := fakeForge(t, reply{200, pull}, reply{200, rows})
	// The command leaves a file behind when it runs.
	ran := filepath.Join(t.TempDir(), "ran")
	command := `{ command = ["/bin/sh", "-c", "touch ` + ran + `; echo ` + marker + `"] }`
	cfg, _ := load(t, forgeFile(address, command)+"[[repositories]]\nalias = \"second\"\nrepository = \"owner/second\"\n")
	none, _ := load(t, strings.Split(forgeFile(address, command), "[[repositories]]")[0])
	for _, operation := range pullOperations {
		for _, tc := range []struct {
			cfg             *config.Config
			arguments, want string
		}{
			{cfg, `{"pull_request":7}`, missing},
			{none, `{"pull_request":7}`, missing},
			{cfg, `{"repository":"other","pull_request":7}`, unknown},
		} {
			if got := ask(t, tc.cfg, operation, tc.arguments); got != tc.want {
				t.Errorf("%s %s: %s", operation, tc.arguments, got)
			}
		}
	}
	ask(t, cfg, "lanes", `{}`)
	if _, err := os.Stat(ran); err == nil || *requests != 0 {
		t.Errorf("the token was read or the forge was asked without need: %d requests", *requests)
	}
	if got := ask(t, cfg, "workflow_status", `{"repository":"sample","pull_request":7}`); !strings.HasPrefix(got, revision) {
		t.Error(got)
	}
}

func TestNoTokenNoForge(t *testing.T) {
	t.Parallel()
	address, requests := fakeForge(t, reply{200, pull}, reply{200, rows})
	cfg, token := load(t, forgeFile(address, "%TOKEN%"))
	if err := os.Chmod(token, 0o644); err != nil {
		t.Fatal(err)
	}
	plain, _ := load(t, "version = 1\n[[repositories]]\nalias = \"sample\"\n")
	for _, operation := range pullOperations {
		for _, c := range []*config.Config{cfg, plain} {
			if got := ask(t, c, operation, `{"pull_request":7}`); got != refused {
				t.Errorf("%s: %s", operation, got)
			}
		}
	}
	if *requests != 0 {
		t.Errorf("%d requests", *requests)
	}
}

// One limit covers the token and all requests.
func TestReadLimit(t *testing.T) {
	t.Parallel()
	if readLimit >= 5*time.Minute {
		t.Errorf("the limit %v is not below the limit of the adapter", readLimit)
	}
	ctx := withHooks(t.Context(), hooks{readLimit: 200 * time.Millisecond})
	for name, tc := range map[string]struct {
		token    string
		statuses reply
	}{
		"slow token":    {`{ command = ["/bin/sh", "-c", "sleep 5; echo ` + marker + `"] }`, reply{200, rows}},
		"slow statuses": {"%TOKEN%", reply{}},
	} {
		address, _ := fakeForge(t, reply{200, pull}, tc.statuses)
		cfg, _ := load(t, forgeFile(address, tc.token))
		start := time.Now()
		if got := askCtx(t, ctx, cfg, "status", `{"pull_request":7}`); got != refused || time.Since(start) > 4*time.Second {
			t.Errorf("%s: after %v: %s", name, time.Since(start), got)
		}
	}
}

// reviewForge answers the pull request and its reviews.
func reviewForge(t *testing.T, count int, reviews ...map[string]any) *config.Config {
	t.Helper()
	body, err := json.Marshal(append([]map[string]any{}, reviews...))
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/repos/owner/name/pulls/7":
			io.WriteString(w, pull)
		case "/api/v1/repos/owner/name/pulls/7/reviews":
			w.Header().Set("X-Total-Count", strconv.Itoa(count))
			w.Write(body)
		default:
			w.WriteHeader(http.StatusTeapot)
		}
	}))
	t.Cleanup(server.Close)
	cfg, _ := load(t, forgeFile(server.URL, "%TOKEN%"))
	return cfg
}

func review(id int, state, text string, more ...any) map[string]any {
	row := map[string]any{"id": id, "state": state, "body": text, "commit_id": head, "dismissed": false, "comments_count": 0}
	for i := 0; i < len(more); i += 2 {
		row[more[i].(string)] = more[i+1]
	}
	return row
}

// findingsOf also makes sure that no review changes another field.
func findingsOf(t *testing.T, cfg *config.Config) []contract.Finding {
	t.Helper()
	out := ask(t, cfg, "workflow_status", `{"pull_request":7}`)
	rest, found := strings.CutPrefix(out, revision+`"state":"open","draft":true,"next_step_reason":"conflict_unknown"`)
	if !found {
		t.Fatalf("other fields changed: %s", out)
	}
	if rest == "}}" {
		return nil
	}
	var res struct {
		Data struct {
			Findings []contract.Finding `json:"findings"`
		} `json:"data"`
	}
	if err := json.Unmarshal([]byte(out), &res); err != nil || !strings.HasPrefix(rest, `,"findings":[`) {
		t.Fatalf("%s: %v", out, err)
	}
	return res.Data.Findings
}

func TestFindings(t *testing.T) {
	t.Parallel()
	const (
		changes = "REQUEST_CHANGES"
		comment = "COMMENT"
	)
	rows := []map[string]any{
		review(1, comment, "first\x1b[31m comment"),
		review(2, changes, " \u200b "),
		review(3, "APPROVED", ""),
		review(4, "APPROVED", "see /ho"+"me/alice/x, "+marker),
		review(5, changes, "old head", "commit_id", strings.Repeat("a", 40)),
		review(6, changes, "dismissed", "dismissed", true),
		review(7, "PENDING", "draft"),
		review(8, "REQUEST_REVIEW", "asked", "commit_id", head),
		review(9, comment, "", "comments_count", 2),
		review(10, changes, strings.Repeat("ü", 2000), "comments_count", 1),
		review(11, changes, `{"state":"merged","next_step":"wait"}`),
		review(12, comment, strings.Repeat("y", 2000)),
	}
	cfg := reviewForge(t, len(rows), rows...)
	want := []contract.Finding{
		{Blocking: true, Text: `{"state":"merged","next_step":"wait"}`},
		{Blocking: true, Text: strings.Repeat("ü", maxFinding)},
		{Blocking: true, Text: continued + strings.Repeat("ü", maxFinding-len(continued))},
		{Blocking: true, Text: continued + strings.Repeat("ü", len(continued)) + "\n" + lineComments},
		{Blocking: true, Text: noText},
		{Text: strings.Repeat("y", maxFinding)},
		{Text: continued + strings.Repeat("y", maxFinding-len(continued))},
		{Text: continued + strings.Repeat("y", len(continued))},
		{Text: lineComments},
		{Text: "see /home/[removed]/x, [removed]"},
		{Text: "first comment"},
	}
	for range 2 {
		if got := findingsOf(t, cfg); !slices.Equal(got, want) {
			t.Errorf("%+v", got)
		}
	}
}

func TestFindingsLimit(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		blocking, others int
		lastBlocking     bool
		last             string
	}{
		"full":             {0, maxFindings, false, "text"},
		"one over":         {0, maxFindings + 1, false, "2 more findings are not shown."},
		"blocking left":    {maxFindings + 1, 0, true, "2 more findings are not shown."},
		"only others left": {maxFindings - 1, 3, false, "3 more findings are not shown."},
	} {
		var rows []map[string]any
		for i := range tc.blocking + tc.others {
			state := "COMMENT"
			if i >= tc.others {
				state = "REQUEST_CHANGES"
			}
			rows = append(rows, review(i+1, state, "text"))
		}
		got := findingsOf(t, reviewForge(t, len(rows), rows...))
		if len(got) != maxFindings || got[maxFindings-1] != (contract.Finding{Blocking: tc.lastBlocking, Text: tc.last}) {
			t.Errorf("%s: %d entries: %+v", name, len(got), got)
		}
	}
}

// Each review keeps one entry, and a long blocking one gets the free ones first.
func TestFindingsShare(t *testing.T) {
	t.Parallel()
	const last = "\n" + lineComments
	long := strings.TrimSpace(strings.Repeat(strings.Repeat("word ", 119)+"word\n", 40)) // 40 lines of 599 characters
	rows := []forge.Review{
		{ID: 1, Author: 1, State: forge.ReviewComment, Commit: head, Body: long},
		{ID: 2, Author: 2, State: forge.ReviewChangesRequested, Commit: head, Body: long, LineComments: 1},
		{ID: 3, Author: 3, State: forge.ReviewComment, Commit: head, Body: "short"},
	}
	got := findings(rows, head, "")
	if len(got) != maxFindings {
		t.Fatalf("%d entries", len(got))
	}
	for i, finding := range got {
		if finding.Blocking != (i < maxFindings-2) || utf8.RuneCountInString(finding.Text) > maxFinding {
			t.Errorf("entry %d: %+v", i, finding)
		}
		// A cut inside a line is only in a part that is the last one of its review.
		if whole := strings.TrimPrefix(finding.Text, continued); i < maxFindings-3 && len(whole) != 599 {
			t.Errorf("entry %d is not one line: %q", i, whole)
		}
	}
	if text := got[maxFindings-3].Text; !strings.HasPrefix(text, continued) || !strings.HasSuffix(text, " [cut]"+last) {
		t.Errorf("the last part of the change request: %q", text)
	}
	if got[maxFindings-2].Text != "short" || !strings.HasSuffix(got[maxFindings-1].Text, " [cut]") {
		t.Errorf("the comments: %+v", got[maxFindings-2:])
	}
}

func TestSplitFinding(t *testing.T) {
	t.Parallel()
	a, b := strings.Repeat("a", maxFinding-1), strings.Repeat("b", 600)
	for name, tc := range map[string]struct {
		text  string
		limit int
		want  []string
	}{
		"fits":           {a + "b", 2, []string{a + "b"}},
		"at a line":      {b + "\n\n  - next " + b, 2, []string{b, continued + "- next " + b}},
		"at a word":      {"x\n" + b + " " + b, 2, []string{"x\n" + b, continued + b}},
		"no near end":    {"x " + a + "yz", 2, []string{"x " + a[:maxFinding-2], continued + "ayz"}},
		"only spaces":    {"x" + strings.Repeat(" ", 3000) + "y", 9, []string{"x", continued + "y"}},
		"one part":       {a + "bc", 1, []string{a[:maxFinding-len(" [cut]")] + " [cut]"}},
		"note goes over": {a + "\n" + lineComments, 2, []string{a, continued + lineComments}},
		"note stays":     {a + "\n" + lineComments, 1, []string{a[:maxFinding-len(lineComments)-1-len(" [cut]")] + " [cut]\n" + lineComments}},
	} {
		if got := splitFinding(tc.text, tc.limit); !slices.Equal(got, tc.want) {
			t.Errorf("%s: %q", name, got)
		}
	}
}

// An empty list means that all reviews were read. Without them there is no field.
func TestFindingsAbsent(t *testing.T) {
	t.Parallel()
	if got := findingsOf(t, reviewForge(t, 0)); got == nil || len(got) != 0 {
		t.Errorf("no reviews: %#v", got)
	}
	for name, cfg := range map[string]*config.Config{
		"a hidden draft": reviewForge(t, 2, review(1, "COMMENT", "text")),
		"unknown state":  reviewForge(t, 1, review(1, "OTHER", "text")),
		"no body":        reviewForge(t, 1, review(1, "COMMENT", "text", "body", nil)),
	} {
		if got := findingsOf(t, cfg); got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

// nextForge answers a pull request, its reviews and the entries of its head.
func nextForge(t *testing.T, pulls string, reviews, statuses reply) *config.Config {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		answer := reply{200, pulls}
		switch r.URL.Path {
		case "/api/v1/repos/owner/name/pulls/7":
		case "/api/v1/repos/owner/name/git/refs/pull/7/head":
			answer = reply{200, `[{"ref":"refs/pull/7/head","object":{"sha":"` + head + `"}}]`}
		case "/api/v1/repos/owner/name/pulls/7/reviews":
			answer = reviews
			w.Header().Set("X-Total-Count", strconv.Itoa(strings.Count(reviews.body, `"commit_id"`)))
		case "/api/v1/repos/owner/name/statuses/" + head:
			if statuses.code == 0 {
				t.Error("the statuses are read")
				statuses.code = http.StatusTeapot
			}
			answer = statuses
			w.Header().Set("X-Total-Count", "2")
		default:
			answer = reply{http.StatusTeapot, marker}
		}
		w.WriteHeader(answer.code)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(server.Close)
	cfg, _ := load(t, forgeFile(server.URL, "%TOKEN%")+"waiting_checks = [\"other\"]\nstart_limit_seconds = 60\n")
	return cfg
}

func TestNextStep(t *testing.T) {
	t.Parallel()
	const state = `"state":"open","draft":false`
	open := strings.Replace(pull, `"draft":true`, `"draft":false,"mergeable":true,"updated_at":"2000-01-02T03:04:05Z"`, 1)
	none, entries := reply{200, "[]"}, reply{200, rows}
	review := func(state string) reply {
		return reply{200, `[{"id":1,"state":"` + state + `","commit_id":"` + head + `","dismissed":false,"body":"","comments_count":0}]`}
	}
	for name, tc := range map[string]struct {
		pull              string
		reviews, statuses reply
		want              string
	}{
		// "build" is required and has no entry since long ago.
		"missing": {open, none, entries, state + `,"next_step":"ask_maintainer","findings":[]}}`},
		"changes": {open, review("REQUEST_CHANGES"), entries,
			state + `,"next_step":"address_review","findings":[{"blocking":true,"text":"A review requests changes without a text."}]}}`},
		"requested":    {open, review("REQUEST_REVIEW"), entries, state + `,"next_step":"wait","findings":[]}}`},
		"failed":       {open, none, reply{200, strings.Replace(rows, "success", "failure", 1)}, state + `,"next_step":"fix_checks","findings":[]}}`},
		"waiting name": {open, none, reply{200, strings.Replace(rows, "failure", "pending", 1)}, state + `,"next_step":"wait","findings":[]}}`},
		"draft":        {pull, none, reply{}, `"state":"open","draft":true,"next_step_reason":"conflict_unknown","findings":[]}}`},
		"no statuses":  {open, none, reply{500, marker}, state + `,"next_step_reason":"checks_unavailable","findings":[]}}`},
		"part of them": {open, none, reply{200, "[]"}, state + `,"next_step_reason":"checks_unavailable","findings":[]}}`},
		"no reviews":   {open, reply{500, marker}, entries, state + `,"next_step_reason":"reviews_unavailable"}}`},
		// The answer is fixed, so the statuses are not read.
		"closed": {strings.Replace(open, `"open"`, `"closed"`, 1), none, reply{}, `"state":"closed","draft":false,"findings":[]}}`},
	} {
		cfg := nextForge(t, tc.pull, tc.reviews, tc.statuses)
		if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != revision+tc.want {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// A required check that has an entry and whose job did not start in time asks
// the maintainer. A wait until settled then ends.
func TestNextStepQueued(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	const state = revision + `"state":"open","draft":false`
	for name, tc := range map[string]struct {
		job  string // the status of the job
		code int    // the answer of the run list
		step string
	}{
		"waiting":  {"waiting", 200, `,"next_step":"ask_maintainer"`},
		"blocked":  {"blocked", 200, `,"next_step":"ask_maintainer"`},
		"running":  {"running", 200, `,"next_step":"wait"`},
		"no run":   {"waiting", 404, `,"next_step":"wait"`},
		"not read": {"waiting", 502, `,"next_step_reason":"required_check_unread"`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch strings.TrimPrefix(r.URL.Path, "/api/v1/repos/owner/name/") {
			case "pulls/7":
				io.WriteString(w, strings.Replace(pull, `"draft":true`, `"draft":false,"mergeable":true,"updated_at":"2000-01-02T03:04:05Z"`, 1))
			case "git/refs/pull/7/head":
				io.WriteString(w, `[{"ref":"refs/pull/7/head","object":{"sha":"`+head+`"}}]`)
			case "pulls/7/reviews":
				w.Header().Set("X-Total-Count", "0")
				io.WriteString(w, "[]")
			case "statuses/" + head:
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, `[{"id":1,"context":"CI / test (pull_request)","status":"pending","description":"",`+
					`"target_url":"/owner/name/actions/runs/3/jobs/0","creator":null}]`)
			case "actions/runs":
				w.WriteHeader(tc.code)
				io.WriteString(w, `{"workflow_runs":[{"id":41,"index_in_repo":3,"commit_sha":"`+head+`","prettyref":"#7"}]}`)
			case "actions/runs/41/jobs":
				io.WriteString(w, `[{"id":1,"run_id":41,"attempt":1,"name":"test","status":"`+tc.job+`"}]`)
			default:
				w.WriteHeader(http.StatusTeapot)
			}
		}))
		t.Cleanup(server.Close)
		cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"CI / test (pull_request)"`, 1)+
			"start_limit_seconds = 60\n")
		if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != state+tc.step+`,"findings":[]}}` {
			t.Errorf("%s: %s", name, got)
		}
		event := "timeout"
		if strings.Contains(tc.step, "ask_maintainer") {
			event = "settled"
		}
		if got := askCtx(t, ctx, cfg, "wait_event", `{"pull_request":7,"after":0,"timeout_ms":20,"until":"settled"}`); got != eventReply(head, event, 0) {
			t.Errorf("%s: %s", name, got)
		}
	}
}

// Only the newest approval or change request of each reviewer on the head can
// block.
func TestFindingsAnswered(t *testing.T) {
	t.Parallel()
	const approved, changes, comment = forge.ReviewApproved, forge.ReviewChangesRequested, forge.ReviewComment
	review := func(id, author int64, state string) forge.Review {
		return forge.Review{ID: id, Author: author, State: state, Commit: head}
	}
	first := review(1, 1, changes)
	dismissed := func(r forge.Review) forge.Review { r.Dismissed = true; return r }
	old := func(r forge.Review) forge.Review { r.Commit = strings.Repeat("b", 40); return r }
	for name, tc := range map[string]struct {
		reviews []forge.Review
		want    int // blocking findings
	}{
		"alone":                 {[]forge.Review{first}, 1},
		"then approved":         {[]forge.Review{first, review(2, 1, approved)}, 0},
		"newest first":          {[]forge.Review{review(2, 1, approved), first}, 0},
		"approved before":       {[]forge.Review{review(1, 1, approved), review(2, 1, changes)}, 1},
		"asked twice":           {[]forge.Review{first, review(2, 1, changes)}, 1},
		"then a comment":        {[]forge.Review{first, review(2, 1, comment)}, 1},
		"another one approved":  {[]forge.Review{first, review(2, 2, approved)}, 1},
		"dismissed approval":    {[]forge.Review{first, dismissed(review(2, 1, approved))}, 0},
		"dismissed on GitHub":   {[]forge.Review{first, dismissed(review(2, 1, comment))}, 0},
		"approved another head": {[]forge.Review{first, old(review(2, 1, approved))}, 1},
		"unknown author":        {[]forge.Review{review(1, 0, changes), review(2, 0, approved)}, 1},
	} {
		got := 0
		for _, finding := range findings(tc.reviews, head, "") {
			if finding.Blocking {
				got++
			}
		}
		if got != tc.want {
			t.Errorf("%s: %d blocking, want %d", name, got, tc.want)
		}
	}
	// Only a change request is replaced: the text of an approval stays.
	approval := review(1, 1, approved)
	approval.Body = "fine"
	if got := findings([]forge.Review{approval, review(2, 1, approved)}, head, ""); len(got) != 1 {
		t.Errorf("approval: %+v", got)
	}
}

type stubPullReader struct {
	reviews     []forge.Review
	reviewsErr  error
	statuses    []forge.Status
	statusesErr error
	jobErr      error
	jobFn       func(forge.Status) (forge.Job, bool, error)
	history     forge.History
	historyErr  error
	calls       []string
}

func (s *stubPullReader) Pull(context.Context, string, int64) (forge.Pull, error) {
	panic("unused")
}

func (s *stubPullReader) Pulls(context.Context, string, string, string) ([]forge.Pull, error) {
	panic("unused")
}

func (s *stubPullReader) Reviews(context.Context, string, int64) ([]forge.Review, error) {
	s.calls = append(s.calls, "reviews")
	return s.reviews, s.reviewsErr
}

func (s *stubPullReader) Statuses(context.Context, string, string) ([]forge.Status, error) {
	s.calls = append(s.calls, "statuses")
	return slices.Clone(s.statuses), s.statusesErr
}

func (s *stubPullReader) Jobs(context.Context, string, int64, string) func(forge.Status) (forge.Job, bool, error) {
	return func(st forge.Status) (forge.Job, bool, error) {
		s.calls = append(s.calls, "jobs")
		if s.jobFn != nil {
			return s.jobFn(st)
		}
		return forge.Job{}, false, s.jobErr
	}
}

func (s *stubPullReader) Log(context.Context, string, forge.Job, int) (string, error) {
	panic("unused")
}

func (s *stubPullReader) History(context.Context, string, int64, string) (forge.History, error) {
	s.calls = append(s.calls, "history")
	return s.history, s.historyErr
}

func TestNextStepQueuedStaleReviewHold(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	setup := &stubHoldSetup{}
	if _, err := (hold.Holds{Reader: setup, Writer: setup, StateDir: stateDir, Repository: "owner/name", Label: "hold"}).Place(t.Context(), hold.Request{Owner: "agent", PullRequest: 7}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Forge: &config.Forge{HoldLabel: "hold"}, StateDir: stateDir, Principal: "agent"}
	rev := contract.Revision{Repository: "sample", PullRequest: 7, Head: head}
	open := forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone, Changed: time.Now().Add(-time.Hour)}
	stale := []forge.Review{{ID: 1, Author: 1, State: forge.ReviewChangesRequested, Commit: strings.Repeat("b", 40)}}
	oneReq := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test"}, StartLimit: time.Minute}
	twoReq := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test", "build"}, StartLimit: time.Minute}
	onePending := []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionPending}}
	twoPending := []forge.Status{
		{ID: 1, Name: "test", Conclusion: contract.ConclusionPending},
		{ID: 2, Name: "build", Conclusion: contract.ConclusionPending},
	}
	jobByName := func(m map[string]struct {
		job    forge.Job
		proven bool
		err    error
	}) func(forge.Status) (forge.Job, bool, error) {
		return func(st forge.Status) (forge.Job, bool, error) {
			r := m[st.Name]
			return r.job, r.proven, r.err
		}
	}
	type jr = struct {
		job    forge.Job
		proven bool
		err    error
	}
	for name, tc := range map[string]struct {
		repo        config.Repository
		reviews     []forge.Review
		statuses    []forge.Status
		jobFn       func(forge.Status) (forge.Job, bool, error)
		wantStep    string
		wantErr     error
		wantSettled bool
	}{
		"stale queued": {
			repo: oneReq, reviews: stale, statuses: onePending,
			jobFn:    jobByName(map[string]jr{"test": {forge.Job{Queued: true}, true, nil}}),
			wantStep: contract.NextAddressReview, wantSettled: true,
		},
		"stale running": {
			repo: oneReq, reviews: stale, statuses: onePending,
			jobFn:    jobByName(map[string]jr{"test": {forge.Job{Queued: false}, true, nil}}),
			wantStep: contract.NextReleaseHold, wantSettled: true,
		},
		"stale unread": {
			repo: oneReq, reviews: stale, statuses: onePending,
			jobFn:    jobByName(map[string]jr{"test": {forge.Job{}, false, forge.ErrUnavailable}}),
			wantStep: "", wantErr: forge.ErrUnavailable, wantSettled: false,
		},
		"no stale unread": {
			repo: oneReq, reviews: nil, statuses: onePending,
			jobFn:    jobByName(map[string]jr{"test": {forge.Job{}, false, forge.ErrUnavailable}}),
			wantStep: contract.NextReleaseHold, wantSettled: true,
		},
		"stale mixed running+unread": {
			repo: twoReq, reviews: stale, statuses: twoPending,
			jobFn: jobByName(map[string]jr{
				"test":  {forge.Job{Queued: false}, true, nil},
				"build": {forge.Job{}, false, forge.ErrUnavailable},
			}),
			wantStep: contract.NextReleaseHold, wantSettled: true,
		},
		"stale mixed unread+running": {
			repo: twoReq, reviews: stale, statuses: twoPending,
			jobFn: jobByName(map[string]jr{
				"test":  {forge.Job{}, false, forge.ErrUnavailable},
				"build": {forge.Job{Queued: false}, true, nil},
			}),
			wantStep: contract.NextReleaseHold, wantSettled: true,
		},
		"stale mixed queued+unread": {
			repo: twoReq, reviews: stale, statuses: twoPending,
			jobFn: jobByName(map[string]jr{
				"test":  {forge.Job{Queued: true}, true, nil},
				"build": {forge.Job{}, false, forge.ErrUnavailable},
			}),
			wantStep: "", wantErr: forge.ErrUnavailable, wantSettled: false,
		},
	} {
		t.Run(name, func(t *testing.T) {
			reader := &stubPullReader{
				reviews: tc.reviews, statuses: tc.statuses,
				jobFn: tc.jobFn, history: setup.history,
			}
			state, err := pullState(t.Context(), cfg, reader, tc.repo, open, rev, secret.Token{})
			if state.NextStep != tc.wantStep || !errors.Is(err, tc.wantErr) || (tc.wantErr == nil && err != nil) {
				t.Errorf("pullState: step=%q err=%v, want step=%q err=%v", state.NextStep, err, tc.wantStep, tc.wantErr)
			}
			settled, serr := isSettled(t.Context(), cfg, reader, tc.repo, open, rev, secret.Token{})
			if settled != tc.wantSettled || !errors.Is(serr, tc.wantErr) || (tc.wantErr == nil && serr != nil) {
				t.Errorf("isSettled: settled=%t err=%v, want settled=%t err=%v", settled, serr, tc.wantSettled, tc.wantErr)
			}
		})
	}
}

type stubHoldSetup struct {
	history forge.History
}

func (s *stubHoldSetup) History(context.Context, string, int64, string) (forge.History, error) {
	return s.history, nil
}

func (s *stubHoldSetup) CreatePull(context.Context, string, forge.NewPull) (int64, error) {
	panic("unused")
}

func (s *stubHoldSetup) EditPull(context.Context, string, int64, string, string) error {
	panic("unused")
}

func (s *stubHoldSetup) AddLabel(context.Context, string, int64, string) error {
	s.history.Present = true
	s.history.Events = append(s.history.Events, forge.LabelEvent{ID: 2, User: 1, Added: true})
	return nil
}

func (s *stubHoldSetup) RemoveLabel(context.Context, string, int64, string) error {
	panic("unused")
}

func (s *stubHoldSetup) Comment(_ context.Context, _ string, _ int64, body string) error {
	s.history.Comments = append(s.history.Comments, forge.Comment{ID: 1, User: 1, Body: body})
	return nil
}

func TestPullStateStopsOnRateLimit(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	setup := &stubHoldSetup{}
	if _, err := (hold.Holds{Reader: setup, Writer: setup, StateDir: stateDir, Repository: "owner/name", Label: "hold"}).Place(t.Context(), hold.Request{Owner: "agent", PullRequest: 7}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Forge: &config.Forge{HoldLabel: "hold"}, StateDir: stateDir, Principal: "agent"}
	repo := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test"}, StartLimit: time.Minute}
	rev := contract.Revision{Repository: "sample", PullRequest: 7, Head: head}
	open := forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone, Changed: time.Now().Add(-time.Hour)}
	for _, stop := range []struct {
		name string
		err  error
	}{
		{"rate_limited", forge.ErrRateLimited},
		{"not_permitted", forge.ErrNotPermitted},
	} {
		for name, tc := range map[string]struct {
			reader *stubPullReader
			calls  []string
			reason string
		}{
			"reviews": {
				reader: &stubPullReader{reviewsErr: stop.err},
				calls:  []string{"reviews"},
				reason: contract.ReasonReviewsUnavailable,
			},
			"statuses": {
				reader: &stubPullReader{statusesErr: stop.err},
				calls:  []string{"reviews", "statuses"},
				reason: contract.ReasonChecksUnavailable,
			},
			"non-required unread": {
				reader: &stubPullReader{
					statuses: []forge.Status{
						{ID: 1, Name: "test", Conclusion: contract.ConclusionFailure},
						{ID: 2, Name: "other", Conclusion: contract.ConclusionSkipped, Unread: stop.err},
					},
				},
				calls:  []string{"reviews", "statuses"},
				reason: contract.ReasonChecksUnavailable,
			},
			"markQueued": {
				reader: &stubPullReader{
					statuses: []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionPending}},
					jobErr:   stop.err,
				},
				calls:  []string{"reviews", "statuses", "jobs"},
				reason: contract.ReasonRequiredCheckUnread,
			},
			"held": {
				reader: &stubPullReader{
					statuses:   []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionFailure}},
					historyErr: stop.err,
				},
				calls:  []string{"reviews", "statuses", "history"},
				reason: contract.ReasonHoldUnavailable,
			},
		} {
			t.Run(stop.name+"/"+name, func(t *testing.T) {
				state, err := pullState(t.Context(), cfg, tc.reader, repo, open, rev, secret.Token{})
				if !errors.Is(err, stop.err) || state.NextStep != "" || state.NextStepReason != tc.reason || !slices.Equal(tc.reader.calls, tc.calls) {
					t.Errorf("state=%+v err=%v calls=%v (want reason=%q calls=%v)", state, err, tc.reader.calls, tc.reason, tc.calls)
				}
			})
		}
	}
}

func TestNextStepReviewsError(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{Forge: &config.Forge{HoldLabel: "hold"}, Principal: "agent"}
	repo := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test", "build"}, StartLimit: time.Minute}
	rev := contract.Revision{Repository: "sample", PullRequest: 7, Head: head}
	open := forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone, Changed: time.Now().Add(-time.Hour)}
	draftErr := errors.Join(forge.ErrInvalid)
	unreadErr := forge.ErrUnavailable
	for name, tc := range map[string]struct {
		pull   forge.Pull
		reader *stubPullReader
		step   string
		err    error
		calls  []string
	}{
		"conflict skips statuses": {
			pull:   forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictFound},
			reader: &stubPullReader{reviewsErr: draftErr},
			step:   contract.NextRefresh,
			calls:  []string{"reviews"},
		},
		"failing required check": {
			pull: open,
			reader: &stubPullReader{
				reviewsErr: draftErr,
				statuses: []forge.Status{
					{ID: 1, Name: "test", Conclusion: contract.ConclusionFailure},
					{ID: 2, Name: "build", Conclusion: contract.ConclusionPending},
				},
			},
			step:  contract.NextFixChecks,
			calls: []string{"reviews", "statuses"},
		},
		"failing required check with unread required": {
			pull: open,
			reader: &stubPullReader{
				reviewsErr: draftErr,
				statuses: []forge.Status{
					{ID: 1, Name: "test", Conclusion: contract.ConclusionFailure},
					{ID: 2, Name: "build", Conclusion: contract.ConclusionSkipped, Unread: unreadErr},
				},
			},
			step:  contract.NextFixChecks,
			err:   unreadErr,
			calls: []string{"reviews", "statuses"},
		},
		"passing required checks keep reviews error": {
			pull: open,
			reader: &stubPullReader{
				reviewsErr: draftErr,
				statuses: []forge.Status{
					{ID: 1, Name: "test", Conclusion: contract.ConclusionSuccess},
					{ID: 2, Name: "build", Conclusion: contract.ConclusionSuccess},
				},
			},
			err:   draftErr,
			calls: []string{"reviews", "statuses"},
		},
		"closed keeps reviews error": {
			pull:   forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateClosed, Conflict: forge.ConflictFound},
			reader: &stubPullReader{reviewsErr: draftErr},
			err:    draftErr,
			calls:  []string{"reviews"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			state, err := pullState(t.Context(), cfg, tc.reader, repo, tc.pull, rev, secret.Token{})
			if state.Findings != nil || state.NextStep != tc.step || !errors.Is(err, tc.err) || (tc.err == nil && err != nil) || !slices.Equal(tc.reader.calls, tc.calls) {
				t.Errorf("state=%+v err=%v (want %v) calls=%v (want %v)", state, err, tc.err, tc.reader.calls, tc.calls)
			}
		})
	}
	t.Run("wait_event settles on failing check with draft review", func(t *testing.T) {
		ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
		f, cfg := newWaitForge(t, func(f *waitForge, _ int) {
			f.required = "failure"
		})
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/repos/owner/name/pulls/7/reviews" {
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "[]")
				return
			}
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		cfg, _ = load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
		if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); !strings.Contains(got, `"next_step":"fix_checks"`) || strings.Contains(got, `"findings"`) {
			t.Errorf("workflow_status: %s", got)
		}
		if got := askCtx(t, ctx, cfg, "wait_event", `{"pull_request":7,`+settle+`}`); got != eventReply(head, "settled", 0) {
			t.Errorf("wait_event: %s", got)
		}
	})
}

func TestCIStatusCompactAndExcerpts(t *testing.T) {
	t.Parallel()
	cfg, read := runForge(t, http.StatusOK, nil,
		fakeJob{name: "ok", entry: "success", status: "success", ran: true},
		fakeJob{name: "skip", entry: "skipped", status: "skipped", ran: true},
		fakeJob{name: "fail", entry: "failure", status: "failure", log: "boom", ran: true},
		fakeJob{name: "cancel", entry: "cancelled", status: "cancelled", log: "stop", ran: true},
		fakeJob{name: "wait", entry: "pending", status: "running"},
	)
	cfg.Repositories[0].RequiredChecks = nil
	decode := func(args string) []contract.Check {
		t.Helper()
		raw := ask(t, cfg, "ci_status", args)
		var res struct {
			Data contract.CheckList `json:"data"`
		}
		if err := json.Unmarshal([]byte(raw), &res); err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		return res.Data.Checks
	}
	all := decode(`{"pull_request":7,"include_excerpts":false}`)
	if len(*read) != 0 || len(all) != 5 {
		t.Fatalf("include_excerpts=false: read=%v checks=%+v", *read, all)
	}
	for _, c := range all {
		if c.Excerpt != "" || c.RunID != 41 || c.Attempt != 2 {
			t.Errorf("include_excerpts=false check=%+v", c)
		}
	}
	compact := decode(`{"pull_request":7,"compact":true}`)
	if len(*read) != 0 || len(compact) != 3 {
		t.Fatalf("compact=true: read=%v checks=%+v", *read, compact)
	}
	for _, c := range compact {
		if c.Conclusion == contract.ConclusionSuccess || c.Conclusion == contract.ConclusionSkipped || c.Excerpt != "" {
			t.Errorf("compact=true check=%+v", c)
		}
	}
	// Compact when all checks pass/skip still returns non-nil [].
	passCfg, _ := runForge(t, http.StatusOK, nil, fakeJob{name: "ok", entry: "success", status: "success", ran: true})
	passCfg.Repositories[0].RequiredChecks = nil
	if got := ask(t, passCfg, "ci_status", `{"pull_request":7,"compact":true}`); !strings.Contains(got, `"checks":[]`) {
		t.Errorf("compact empty: %s", got)
	}
}

func TestPullStateNextStepReasons(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	setup := &stubHoldSetup{}
	if _, err := (hold.Holds{Reader: setup, Writer: setup, StateDir: stateDir, Repository: "owner/name", Label: "hold"}).Place(t.Context(), hold.Request{Owner: "agent", PullRequest: 7}); err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Forge: &config.Forge{HoldLabel: "hold"}, StateDir: stateDir, Principal: "agent"}
	repo := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test"}, StartLimit: time.Minute}
	rev := contract.Revision{Repository: "sample", PullRequest: 7, Head: head}
	open := forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone, Changed: time.Now().Add(-time.Hour)}
	okStatus := []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionSuccess}}
	for name, tc := range map[string]struct {
		pull       forge.Pull
		reader     *stubPullReader
		wantStep   string
		wantReason string
	}{
		"conflict_unknown":      {forge.Pull{Number: 7, Head: head, State: contract.StateOpen, Conflict: forge.ConflictUnknown}, &stubPullReader{}, "", contract.ReasonConflictUnknown},
		"checks_unavailable":    {open, &stubPullReader{statusesErr: forge.ErrUnavailable}, "", contract.ReasonChecksUnavailable},
		"reviews_unavailable":   {open, &stubPullReader{reviewsErr: forge.ErrUnavailable, statuses: okStatus}, "", contract.ReasonReviewsUnavailable},
		"hold_unavailable":      {open, &stubPullReader{statuses: okStatus, historyErr: forge.ErrUnavailable}, "", contract.ReasonHoldUnavailable},
		"required_check_unread": {open, &stubPullReader{statuses: []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionSkipped, Unread: forge.ErrUnavailable}}, history: setup.history}, "", contract.ReasonRequiredCheckUnread},
		"queued_unread": {
			open,
			&stubPullReader{
				reviews:  []forge.Review{{ID: 1, Author: 1, State: forge.ReviewChangesRequested, Commit: strings.Repeat("b", 40)}},
				statuses: []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionPending}},
				jobErr:   forge.ErrUnavailable,
				history:  setup.history,
			},
			"", contract.ReasonRequiredCheckUnread,
		},
		"step_present_clears_reason": {open, &stubPullReader{statuses: okStatus, history: setup.history}, contract.NextReleaseHold, ""},
		"closed_clears_reason":       {forge.Pull{Number: 7, Head: head, State: contract.StateClosed, Conflict: forge.ConflictUnknown}, &stubPullReader{}, "", ""},
		"merged_clears_reason":       {forge.Pull{Number: 7, Head: head, State: contract.StateMerged, Conflict: forge.ConflictUnknown}, &stubPullReader{}, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			state, _ := pullState(t.Context(), cfg, tc.reader, repo, tc.pull, rev, secret.Token{})
			if state.NextStep != tc.wantStep || state.NextStepReason != tc.wantReason {
				t.Errorf("step=%q reason=%q, want step=%q reason=%q", state.NextStep, state.NextStepReason, tc.wantStep, tc.wantReason)
			}
		})
	}
}
