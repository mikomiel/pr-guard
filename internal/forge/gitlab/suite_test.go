package gitlab

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func TestSuite(t *testing.T) {
	forgetest.TestReader(t, suiteReader)
	forgetest.TestWriter(t, suiteWriter)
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

func suiteWriter(t *testing.T, c forgetest.Case) (forge.Writer, forgetest.Server) {
	const root = "/api/v4/projects/o%2Fr"
	names := []string{forgetest.KeepLabel, forgetest.OldLabel, forgetest.NewLabel, forgetest.LateLabel}
	var mu sync.Mutex
	on, writes, title, body, bad := []int{1, 2}, 0, "old", "", false
	var comments []string
	pullJSON := func(ti, b string, lblIDs []int) string {
		raw, _ := json.Marshal(b)
		lbls := make([]string, len(lblIDs))
		for i, id := range lblIDs {
			lbls[i] = names[id-1]
		}
		lblJSON, _ := json.Marshal(lbls)
		return fmt.Sprintf(`{"iid":7,"draft":false,"source_branch":%q,"target_branch":%q,"source_project_id":42,"target_project_id":42,"title":%q,"description":%s,"labels":%s}`,
			forgetest.Head, forgetest.Base, ti, raw, lblJSON)
	}
	page := func(rw http.ResponseWriter, r *http.Request, ids []int) {
		n, _ := strconv.Atoi(r.URL.Query().Get("page"))
		rows := make([]string, len(ids))
		for i, id := range ids {
			rows[i] = fmt.Sprintf(`{"id":%d,"name":%q}`, id, names[id-1])
		}
		rw.Header().Set("X-Total", strconv.Itoa(len(rows)))
		if 2*n < len(rows) {
			rw.Header().Set("X-Next-Page", strconv.Itoa(n+1))
		}
		io.WriteString(rw, "["+strings.Join(rows[min(2*(n-1), len(rows)):min(2*n, len(rows))], ",")+"]")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		want := map[bool]string{true: forgetest.ReadToken, false: forgetest.WriteToken}[r.Method == http.MethodGet]
		if r.Header.Get("PRIVATE-TOKEN") != want || r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
			t.Errorf("%s %s: unexpected headers", r.Method, r.URL.EscapedPath())
		}
		path := r.URL.EscapedPath()
		if r.Method == http.MethodGet {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case bad:
				io.WriteString(rw, "{")
			case path == root:
				io.WriteString(rw, `{"id":42,"path_with_namespace":"o/r"}`)
			case path == root+"/merge_requests/7":
				io.WriteString(rw, pullJSON(title, body, on))
			case path == root+"/labels":
				page(rw, r, []int{1, 2, 3, 4})
			case path == root+"/merge_requests/7/notes/9" && len(comments) > 0:
				raw, _ := json.Marshal(comments[len(comments)-1])
				fmt.Fprintf(rw, `{"id":9,"body":%s,"system":false}`, raw)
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
		code, reply := http.StatusOK, pullJSON(forgetest.Title, forgetest.Body, on)
		switch {
		case r.Method == http.MethodPost && path == root+"/merge_requests":
			code = http.StatusCreated
		case r.Method == http.MethodPost && path == root+"/merge_requests/7/notes":
			code, reply = http.StatusCreated, `{"id":9}`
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
			case path == root+"/merge_requests/7/notes":
				var in struct {
					Body string `json:"body"`
				}
				_ = json.Unmarshal(raw, &in)
				comments = append(comments, in.Body)
			case r.Method == http.MethodPut && path == root+"/merge_requests/7":
				var in struct {
					Title        *string `json:"title"`
					Description  *string `json:"description"`
					AddLabels    string  `json:"add_labels"`
					RemoveLabels string  `json:"remove_labels"`
				}
				_ = json.Unmarshal(raw, &in)
				if in.AddLabels != "" || in.RemoveLabels != "" {
					if !slices.Contains(on, 4) {
						on = append(on, 4)
					}
					if i := slices.Index(names, in.AddLabels); i >= 0 && !slices.Contains(on, i+1) {
						on = append(on, i+1)
					}
					if in.RemoveLabels != "" {
						on = slices.DeleteFunc(on, func(id int) bool { return names[id-1] == in.RemoveLabels })
					}
				} else {
					if in.Title != nil {
						title = *in.Title
					}
					if in.Description != nil {
						body = *in.Description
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
	client, err := New(srv.URL, forgetest.ReadToken)
	if err != nil {
		t.Fatal(err)
	}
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
