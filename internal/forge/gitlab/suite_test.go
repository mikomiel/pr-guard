package gitlab

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func TestSuite(t *testing.T) {
	forgetest.TestReader(t, suiteReader)
}

var mrStates = map[string]string{
	"":                   "opened",
	contract.StateOpen:   "opened",
	contract.StateClosed: "closed",
	contract.StateMerged: "merged",
}

var statusWords = map[string]string{
	contract.ConclusionPending:  "pending",
	contract.ConclusionSuccess:  "success",
	contract.ConclusionFailure:  "failed",
	contract.ConclusionCanceled: "canceled",
	contract.ConclusionSkipped:  "skipped",
}

func suiteReviewerState(r forge.Review) string {
	switch r.State {
	case forge.ReviewChangesRequested:
		return "requested_changes"
	case forge.ReviewApproved:
		if r.Dismissed {
			return "unapproved"
		}
		return "approved"
	case forge.ReviewRequested:
		return "unreviewed"
	case forgetest.UnknownState:
		return "mystery"
	default:
		return r.State
	}
}

func suiteReader(t *testing.T, c forgetest.Case) (forge.Reader, forgetest.Server) {
	const root = "/api/v4/projects/o%2Fr"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("PRIVATE-TOKEN") != forgetest.ReadToken {
			t.Errorf("%s %s: missing or unexpected PRIVATE-TOKEN", r.Method, r.URL.EscapedPath())
		}
		if c.Stall != nil {
			c.Stall()
		}
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		fault := c.Fault
		if page > 1 && fault == forgetest.FailedPage {
			fault = forgetest.ServerError
		}
		code := map[forgetest.Fault]int{forgetest.Missing: 404, forgetest.Denied: 403, forgetest.ServerError: 500}[fault]
		// paged writes a page of two rows with X-Total and X-Next-Page headers.
		paged := func(all []string) {
			total, from := len(all), 2*(page-1)
			more := 2*page < total
			switch {
			case page > 1 && fault == forgetest.MissingPage:
				from, more = total, true
			case page > 1 && fault == forgetest.RepeatedPage:
				from = 0
			case page > 1 && fault == forgetest.MovingTotal:
				total = min(2*page, total)
			}
			w.Header().Set("X-Total", strconv.Itoa(total))
			if more {
				w.Header().Set("X-Next-Page", strconv.Itoa(page+1))
			}
			io.WriteString(w, "["+strings.Join(all[min(from, len(all)):min(from+2, len(all))], ",")+"]")
		}
		path := r.URL.EscapedPath()
		switch {
		case code != 0:
			w.WriteHeader(code)
			io.WriteString(w, forgetest.Text)
		case fault == forgetest.LostRequest:
			panic(http.ErrAbortHandler)
		case fault == forgetest.Redirect:
			http.Redirect(w, r, c.Redirect, http.StatusTemporaryRedirect)
		case fault == forgetest.NoData:
			w.Header().Set("X-Total", "0")
			io.WriteString(w, "null")
		case path == root:
			io.WriteString(w, `{"id":42,"path_with_namespace":"o/r"}`)
		case path == root+"/repository/branches/"+forgetest.Head:
			fmt.Fprintf(w, `{"name":%q,"commit":{"id":%q}}`, forgetest.Head, forgetest.Commit)
		case path == root+"/merge_requests/7":
			fmt.Fprintf(w, `{"iid":7,"state":%q,"draft":%t,"sha":%q,"source_branch":%q,"target_branch":%q,"source_project_id":42,"target_project_id":42,"detailed_merge_status":"unchecked"}`,
				mrStates[c.State], !c.Ready, forgetest.Commit, forgetest.Head, forgetest.Base)
		case path == root+"/merge_requests":
			var list []string
			for _, p := range c.Pulls {
				title, _ := json.Marshal(p.Title)
				body, _ := json.Marshal(p.Body)
				list = append(list, fmt.Sprintf(`{"iid":%d,"state":%q,"draft":%t,"sha":%q,"source_branch":%q,"target_branch":%q,"source_project_id":42,"target_project_id":42,"title":%s,"description":%s}`,
					p.Number, mrStates[p.State], p.Draft, forgetest.Commit, forgetest.Head, forgetest.Base, title, body))
			}
			paged(list)
		case path == root+"/merge_requests/7/reviewers":
			var list []string
			for _, rev := range c.Reviews {
				if rev.State == forge.ReviewComment {
					continue
				}
				list = append(list, fmt.Sprintf(`{"state":%q,"created_at":"2026-01-01T00:00:00Z","user":{"id":%d}}`,
					suiteReviewerState(rev), rev.Author))
			}
			paged(list)
		case path == root+"/merge_requests/7/notes":
			var list []string
			for i, rev := range c.Reviews {
				if rev.State != forge.ReviewComment {
					continue
				}
				body, _ := json.Marshal(rev.Body)
				position := "null"
				if rev.Commit != "" {
					position = fmt.Sprintf(`{"head_sha":%q}`, rev.Commit)
				}
				created := time.Date(2026, 1, 1, 0, 0, i+1, 0, time.UTC).Format(time.RFC3339)
				list = append(list, fmt.Sprintf(`{"id":%d,"body":%s,"system":false,"created_at":%q,"author":{"id":%d},"position":%s}`,
					i+1, body, created, rev.Author, position))
			}
			paged(list)
		case path == root+"/repository/commits/"+forgetest.Commit+"/statuses":
			var list []string
			for i, entry := range c.Entries {
				name, _ := json.Marshal(entry.Name)
				list = append(list, fmt.Sprintf(`{"id":%d,"name":%s,"status":%q,"sha":%q,"allow_failure":false}`,
					i+1, name, statusWords[entry.Conclusion], forgetest.Commit))
			}
			paged(list)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	client, err := New(server.URL, forgetest.ReadToken)
	if err != nil {
		t.Fatal(err)
	}
	return client, forgetest.Server{Address: server.URL, FlatReviews: true}
}
