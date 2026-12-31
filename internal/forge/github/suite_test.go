package github

import (
	"cmp"
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func TestSuite(t *testing.T) {
	forgetest.TestReader(t, suiteReader)
	forgetest.TestWriter(t, suiteWriter)
}

// checkWords is how GitHub says each conclusion: status and conclusion.
var checkWords = map[string][2]string{
	contract.ConclusionPending:  {"queued", ""},
	contract.ConclusionSuccess:  {"completed", "success"},
	contract.ConclusionFailure:  {"completed", "failure"},
	contract.ConclusionCanceled: {"completed", "cancelled"},
	contract.ConclusionSkipped:  {"completed", "skipped"},
}

// reviewWords is how GitHub says each state of a review.
var reviewWords = map[string]string{
	forge.ReviewApproved:         "APPROVED",
	forge.ReviewComment:          "COMMENTED",
	forge.ReviewChangesRequested: "CHANGES_REQUESTED",
	forgetest.NotSubmitted:       "PENDING",
	forgetest.UnknownState:       "LATER",
}

// checkRows has a check run and its workflow run for each entry. The entries of
// one name are runs of one workflow, so a later one replaces the earlier ones.
func checkRows(entries []forge.Status) (checkRuns, workflows []string) {
	var names []string
	for i, entry := range entries {
		if !slices.Contains(names, entry.Name) {
			names = append(names, entry.Name)
		}
		id, state := i+1, checkWords[entry.Conclusion]
		checkRuns = append(checkRuns, job(id, entry.Name, state[0], state[1], id))
		row := strings.Replace(run(id, state[0], state[1]), `"workflow_id":1`,
			fmt.Sprintf(`"workflow_id":%d`, slices.Index(names, entry.Name)+1), 1)
		workflows = append(workflows, row)
	}
	return checkRuns, workflows
}

func reviewRows(reviews []forge.Review) (rows, lines []string) {
	lines = []string{`{"id":1,"pull_request_review_id":null}`}
	for i, review := range reviews {
		if review.State == forge.ReviewRequested {
			continue
		}
		state, commit := reviewWords[review.State], "null"
		if review.Dismissed {
			state = "DISMISSED"
		}
		if review.Commit != "" {
			commit = `"` + review.Commit + `"`
		}
		body, _ := json.Marshal(review.Body)
		rows = append(rows, fmt.Sprintf(`{"id":%d,"state":"%s","commit_id":%s,"body":%s}`, i+1, state, commit, body))
		for range review.LineComments {
			lines = append(lines, lineRow(len(lines)+1, i+1))
		}
	}
	return rows, lines
}

// requestRows is the answer with the review requests. One without an author is
// of a team.
func requestRows(reviews []forge.Review) string {
	var users, teams []string
	for _, review := range reviews {
		switch {
		case review.State != forge.ReviewRequested:
		case review.Author == 0:
			teams = append(teams, `{"id":1}`)
		default:
			users = append(users, fmt.Sprintf(`{"id":%d}`, review.Author))
		}
	}
	return fmt.Sprintf(`{"users":[%s],"teams":[%s]}`, strings.Join(users, ","), strings.Join(teams, ","))
}

func pullRows(pulls []forge.Pull) (rows []string) {
	for _, pull := range pulls {
		state, merged := pull.State, "null"
		if state == contract.StateMerged {
			state, merged = contract.StateClosed, `"2030-01-02T03:04:05Z"`
		}
		body, _ := json.Marshal(pull.Body)
		if pull.Body == "" {
			body = []byte("null")
		}
		rows = append(rows, fmt.Sprintf(`{"number":%d,"state":"%s","merged_at":%s,"draft":%t,"title":"%s","body":%s,`+
			`"head":{"ref":"%s","sha":"%s","repo":{"full_name":"%s"}},"base":{"ref":"%s","repo":{"full_name":"%s"}}}`,
			pull.Number, state, merged, pull.Draft, pull.Title, body, forgetest.Head, forgetest.Commit, forgetest.Repo, forgetest.Base, forgetest.Repo))
	}
	return rows
}

func suiteReader(t *testing.T, c forgetest.Case) (forge.Reader, forgetest.Server) {
	const path = "/repos/" + forgetest.Repo
	checkRuns, workflows := checkRows(c.Entries)
	reviews, comments := reviewRows(c.Reviews)
	pulls := pullRows(c.Pulls)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if c.Stall != nil {
			c.Stall()
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		fault := c.Fault
		if page > 1 && fault == forgetest.FailedPage {
			fault = forgetest.ServerError
		}
		// rows is the page of a list, and more says that another one follows.
		rows := func(all []string) (string, int, bool) {
			total, from, more := len(all), 2*(page-1), 2*page < len(all)
			switch {
			case page > 1 && fault == forgetest.MissingPage:
				from, more = total, true
			case page > 1 && fault == forgetest.RepeatedPage:
				from = 0
			case page > 1 && fault == forgetest.MovingTotal:
				total = min(2*page, total)
			}
			return "[" + strings.Join(all[min(from, len(all)):min(from+2, len(all))], ",") + "]", total, more
		}
		counted := func(key string, all []string) {
			list, total, _ := rows(all)
			fmt.Fprintf(w, `{"sha":"%s","total_count":%d,"%s":%s}`, forgetest.Commit, total, key, list)
		}
		linked := func(all []string) {
			list, _, more := rows(all)
			if more {
				w.Header().Set("Link", `<https://elsewhere.invalid/?page=9>; rel="next"`)
			}
			io.WriteString(w, list)
		}
		code := map[forgetest.Fault]int{forgetest.Missing: 404, forgetest.Denied: 403, forgetest.ServerError: 500}[fault]
		switch {
		case code != 0:
			w.WriteHeader(code)
			io.WriteString(w, forgetest.Text)
		case fault == forgetest.LostRequest:
			panic(http.ErrAbortHandler)
		case fault == forgetest.Redirect:
			http.Redirect(w, r, c.Redirect, http.StatusTemporaryRedirect)
		case fault == forgetest.NoData:
			io.WriteString(w, "null")
		case r.URL.Path == path+"/pulls":
			linked(pulls)
		case r.URL.Path == path+"/pulls/7":
			state := cmp.Or(c.State, contract.StateOpen)
			if state == contract.StateMerged {
				state = contract.StateClosed
			}
			fmt.Fprintf(w, `{"number":7,"state":"%s","merged":%t,"draft":%t,"head":{"sha":"%s"},"base":{"ref":"main","repo":{"full_name":"%s"}}}`,
				state, c.State == contract.StateMerged, !c.Ready, forgetest.Commit, forgetest.Repo)
		case r.URL.Path == path+"/pulls/7/reviews":
			linked(reviews)
		case r.URL.Path == path+"/pulls/7/comments":
			linked(comments)
		case r.URL.Path == path+"/pulls/7/requested_reviewers":
			io.WriteString(w, requestRows(c.Reviews))
		case r.URL.Path == path+"/commits/"+forgetest.Commit+"/check-suites":
			fmt.Fprintf(w, `{"total_count":%d}`, len(checkRuns))
		case r.URL.Path == path+"/commits/"+forgetest.Commit+"/check-runs":
			counted("check_runs", checkRuns)
		case r.URL.Path == path+"/commits/"+forgetest.Commit+"/status":
			counted("statuses", nil)
		case r.URL.Path == path+"/actions/runs":
			counted("workflow_runs", workflows)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := New("https://github.com", forgetest.ReadToken)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	// The lists of pull requests, reviews and line comments have no total.
	return client, forgetest.Server{Address: server.URL, Whole: c.Fault == forgetest.MovingTotal}
}

func suiteWriter(t *testing.T, c forgetest.Case) (forge.Writer, forgetest.Server) {
	const root = "/repos/" + forgetest.Repo
	names := []string{forgetest.KeepLabel, forgetest.OldLabel, forgetest.NewLabel, forgetest.LateLabel}
	var mu sync.Mutex
	on, writes, title, body, bad := []int{1, 2}, 0, "old", "", false
	var comments []string
	pullJSON := func(t, b string) string {
		raw, _ := json.Marshal(b)
		return fmt.Sprintf(`{"number":7,"title":%q,"body":%s,"head":{"ref":%q},"base":{"ref":%q,"repo":{"full_name":%q}}}`, t, raw, forgetest.Head, forgetest.Base, forgetest.Repo)
	}
	page := func(rw http.ResponseWriter, r *http.Request, ids []int) {
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		rows := make([]string, len(ids))
		for i, id := range ids {
			rows[i] = fmt.Sprintf(`{"id":%d,"name":%q}`, id, names[id-1])
		}
		if 2*n < len(rows) {
			rw.Header().Set("Link", `<https://elsewhere.invalid/?page=9>; rel="next"`)
		}
		io.WriteString(rw, "["+strings.Join(rows[min(2*(n-1), len(rows)):min(2*n, len(rows))], ",")+"]")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		want := map[bool]string{true: forgetest.ReadToken, false: forgetest.WriteToken}[r.Method == http.MethodGet]
		if r.Header.Get("Authorization") != "Bearer "+want || r.Header.Get("X-GitHub-Api-Version") != apiVersion || r.Header.Get("User-Agent") != "pr-guard" {
			t.Errorf("%s %s: unexpected headers", r.Method, r.URL.Path)
		}
		if r.Method == http.MethodGet {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case bad:
				io.WriteString(rw, "{")
			case r.URL.Path == root+"/pulls/7":
				io.WriteString(rw, pullJSON(title, body))
			case r.URL.Path == root+"/labels":
				page(rw, r, []int{1, 2, 3, 4})
			case r.URL.Path == root+"/issues/7/labels":
				page(rw, r, on)
			case r.URL.Path == root+"/issues/comments/9" && len(comments) > 0:
				raw, _ := json.Marshal(comments[len(comments)-1])
				fmt.Fprintf(rw, `{"id":9,"body":%s}`, raw)
			default:
				rw.WriteHeader(http.StatusNotFound)
			}
			return
		}
		raw, _ := io.ReadAll(r.Body)
		mu.Lock()
		writes++
		mu.Unlock()
		if c.Stall != nil {
			c.Stall()
		}
		if c.Fault == forgetest.LostRequest {
			panic(http.ErrAbortHandler)
		}
		code, reply := http.StatusOK, pullJSON(forgetest.Title, forgetest.Body)
		switch {
		case r.Method == http.MethodPost && r.URL.Path == root+"/pulls":
			code = http.StatusCreated
		case r.Method == http.MethodPost && r.URL.Path == root+"/issues/7/comments":
			code, reply = http.StatusCreated, `{"id":9}`
		case r.Method == http.MethodPost:
			reply = "[]"
		case r.Method == http.MethodDelete:
			code, reply = http.StatusNoContent, ""
		}
		mu.Lock()
		if c.Fault != forgetest.Ignored {
			switch {
			case c.Fault == forgetest.Unreadable:
				bad = true
			case c.Fault == forgetest.TitleOnly:
				title, body = forgetest.Title, "old"
			case c.Fault == forgetest.BodyOnly:
				title, body = "old", forgetest.Body
			case r.URL.Path == root+"/issues/7/comments":
				var in struct {
					Body string `json:"body"`
				}
				_ = json.Unmarshal(raw, &in)
				comments = append(comments, in.Body)
			case strings.HasPrefix(r.URL.Path, root+"/issues/7/labels"):
				on = append(on, 4)
				if r.Method == http.MethodDelete {
					on = slices.DeleteFunc(on, func(id int) bool { return names[id-1] == strings.TrimPrefix(r.URL.Path, root+"/issues/7/labels/") })
				} else {
					var in struct {
						Labels []string `json:"labels"`
					}
					_ = json.Unmarshal(raw, &in)
					for _, name := range in.Labels {
						if i := slices.Index(names, name); i >= 0 {
							on = append(on, i+1)
						}
					}
				}
			default:
				title, body = forgetest.Title, forgetest.Body
			}
		}
		mu.Unlock()
		if c.Fault == forgetest.LostReply {
			panic(http.ErrAbortHandler)
		}
		if s := map[forgetest.Fault]int{forgetest.Missing: 404, forgetest.Denied: 403, forgetest.Refused: 422, forgetest.ServerError: 500, forgetest.Redirect: 307}[c.Fault]; s != 0 {
			code, reply = s, forgetest.Text
			if c.Fault == forgetest.Redirect {
				rw.Header().Set("Location", c.Redirect)
			}
		}
		rw.WriteHeader(code)
		io.WriteString(rw, reply)
	}))
	t.Cleanup(srv.Close)
	client := testClient(t, srv.URL)
	client.token = forgetest.ReadToken
	w, err := NewWriter(client, forgetest.WriteToken)
	if err != nil {
		t.Fatal(err)
	}
	return w, forgetest.Server{
		Address:  srv.URL,
		Writes:   func() int { mu.Lock(); defer mu.Unlock(); return writes },
		Comments: func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(comments) },
		Labels: func() []string {
			mu.Lock()
			defer mu.Unlock()
			out := make([]string, len(on))
			for i, id := range on {
				out[i] = names[id-1]
			}
			return out
		},
	}
}
