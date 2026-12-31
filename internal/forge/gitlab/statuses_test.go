package gitlab

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/checks"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

func TestConclude(t *testing.T) {
	for _, tc := range []struct {
		state      string
		conclusion string
		known      bool
		queued     bool
	}{
		{"success", contract.ConclusionSuccess, true, false},
		{"running", contract.ConclusionPending, true, false},
		{"canceling", contract.ConclusionPending, true, false},
		{"pending", contract.ConclusionPending, true, true},
		{"created", contract.ConclusionPending, true, true},
		{"waiting_for_resource", contract.ConclusionPending, true, true},
		{"preparing", contract.ConclusionPending, true, true},
		{"manual", contract.ConclusionPending, false, true},
		{"scheduled", contract.ConclusionPending, false, true},
		{"failed", contract.ConclusionFailure, true, false},
		{"canceled", contract.ConclusionCanceled, true, false},
		{"skipped", contract.ConclusionSkipped, true, false},
		{"", contract.ConclusionFailure, false, false},
		{"unknown", contract.ConclusionFailure, false, false},
		{"cancelled", contract.ConclusionFailure, false, false},
		{"SUCCESS", contract.ConclusionFailure, false, false},
	} {
		conclusion, known, queued := conclude(tc.state)
		if conclusion != tc.conclusion || known != tc.known || queued != tc.queued {
			t.Errorf("conclude(%q) = (%q, %t, %t), want (%q, %t, %t)",
				tc.state, conclusion, known, queued, tc.conclusion, tc.known, tc.queued)
		}
	}
}

func TestStatusesAllowFailure(t *testing.T) {
	commit := strings.Repeat("a", 40)
	body := fmt.Sprintf(`[
		{"id":1,"name":"unit","status":"success","sha":"%s","allow_failure":false},
		{"id":2,"name":"lint","status":"failed","sha":"%s","allow_failure":true}
	]`, commit, commit)
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total", "2")
		fmt.Fprint(w, body)
	})
	entries, err := c.Statuses(t.Context(), repo, commit)
	if err != nil {
		t.Fatal(err)
	}
	wantEntries := []forge.Status{
		{ID: 1, Name: "unit", Conclusion: contract.ConclusionSuccess},
		{ID: 2, Name: "lint", Conclusion: contract.ConclusionFailure},
	}
	if !reflect.DeepEqual(entries, wantEntries) {
		t.Fatalf("entries = %+v, want %+v", entries, wantEntries)
	}
	for _, tc := range []struct {
		name     string
		required []string
		want     string
		wantList []contract.Check
	}{
		{
			name:     "required allow_failure fails",
			required: []string{"unit", "lint"},
			want:     contract.ConclusionFailure,
			wantList: []contract.Check{
				{Name: "lint", Conclusion: contract.ConclusionFailure},
				{Name: "unit", Conclusion: contract.ConclusionSuccess},
			},
		},
		{
			name:     "non-required allow_failure passes overall",
			required: []string{"unit"},
			want:     contract.ConclusionSuccess,
			wantList: []contract.Check{
				{Name: "lint", Conclusion: contract.ConclusionFailure},
				{Name: "unit", Conclusion: contract.ConclusionSuccess},
			},
		},
		{
			name:     "missing required is pending",
			required: []string{"unit", "build"},
			want:     contract.ConclusionPending,
			wantList: []contract.Check{
				{Name: "build", Conclusion: contract.ConclusionPending},
				{Name: "lint", Conclusion: contract.ConclusionFailure},
				{Name: "unit", Conclusion: contract.ConclusionSuccess},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			list, overall := checks.Decide(entries, tc.required)
			if overall != tc.want || !reflect.DeepEqual(list, tc.wantList) {
				t.Fatalf("Decide = (%+v, %q), want (%+v, %q)", list, overall, tc.wantList, tc.want)
			}
		})
	}
}

func TestStatusesMultiPage(t *testing.T) {
	commit := strings.Repeat("b", 40)
	wantPrefix := "/api/v4/projects/group%2Fsubgroup%2Fproject/repository/commits/" + commit + "/statuses?"
	pages := []pageReply{
		{
			body: fmt.Sprintf(`[
				{"id":10,"name":"build","status":"failed","sha":"%s"},
				{"id":11,"name":"gate","status":"manual"}
			]`, commit),
			header: map[string]string{"X-Total": "4", "X-Next-Page": "2"},
		},
		{
			body: fmt.Sprintf(`[
				{"id":25,"name":"build","status":"success","sha":"%s"},
				{"id":30,"name":"deploy","status":"pending","sha":"%s"}
			]`, commit, commit),
			header: map[string]string{"X-Total": "4"},
		},
	}
	calls := 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.RequestURI, wantPrefix) {
			t.Errorf("RequestURI = %q, want prefix %q", r.RequestURI, wantPrefix)
		}
		q := r.URL.Query()
		if q.Get("all") != "true" || q.Get("order_by") != "id" || q.Get("sort") != "asc" ||
			q.Get("per_page") != strconv.Itoa(pageSize) || q.Get("page") != strconv.Itoa(calls+1) {
			t.Errorf("page %d query = %q", calls+1, r.URL.RawQuery)
		}
		rep := pages[calls]
		calls++
		for k, v := range rep.header {
			w.Header().Set(k, v)
		}
		fmt.Fprint(w, rep.body)
	})
	got, err := c.Statuses(t.Context(), repo, commit)
	if err != nil {
		t.Fatal(err)
	}
	if calls != 2 {
		t.Fatalf("calls = %d, want 2", calls)
	}
	want := []forge.Status{
		{ID: 10, Name: "build", Conclusion: contract.ConclusionFailure},
		{ID: 11, Name: "gate", Conclusion: contract.ConclusionPending, Unknown: true, Queued: true},
		{ID: 25, Name: "build", Conclusion: contract.ConclusionSuccess},
		{ID: 30, Name: "deploy", Conclusion: contract.ConclusionPending, Queued: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
	if newest := checks.Newest(got)["build"]; newest != want[2] {
		t.Fatalf("newest build = %+v, want %+v", newest, want[2])
	}
}

func TestStatusesErrors(t *testing.T) {
	commit := strings.Repeat("c", 40)
	other := strings.Repeat("d", 40)
	called := false
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) { called = true })
	for _, tc := range []struct {
		name, repo, commit string
	}{
		{"single repo", "single", commit},
		{"empty segment", "group//project", commit},
		{"empty commit", repo, ""},
		{"branch name", repo, "main"},
		{"short commit", repo, strings.Repeat("c", 39)},
		{"uppercase commit", repo, strings.Repeat("C", 40)},
		{"non-hex commit", repo, strings.Repeat("g", 40)},
	} {
		if _, err := c.Statuses(t.Context(), tc.repo, tc.commit); err == nil {
			t.Errorf("%s: expected error", tc.name)
		} else {
			assertNoLeak(t, err, secret, "group", "single", commit)
		}
	}
	if called {
		t.Fatal("invalid input sent a request")
	}

	const leak = "server-secret-body"
	for _, tc := range []struct {
		name  string
		reply pageReply
		want  error
	}{
		{"null body", pageReply{code: 200, body: `null`}, forge.ErrInvalid},
		{"zero id", pageReply{code: 200, body: `[{"id":0,"name":"unit","status":"success"}]`}, forge.ErrInvalid},
		{"negative id", pageReply{code: 200, body: `[{"id":-1,"name":"unit","status":"success"}]`}, forge.ErrInvalid},
		{"missing name", pageReply{code: 200, body: `[{"id":1,"status":"success"}]`}, forge.ErrInvalid},
		{"null name", pageReply{code: 200, body: `[{"id":1,"name":null,"status":"success"}]`}, forge.ErrInvalid},
		{"missing status", pageReply{code: 200, body: `[{"id":1,"name":"unit"}]`}, forge.ErrInvalid},
		{"null status", pageReply{code: 200, body: `[{"id":1,"name":"unit","status":null}]`}, forge.ErrInvalid},
		{"wrong sha", pageReply{code: 200, body: fmt.Sprintf(`[{"id":1,"name":"unit","status":"success","sha":"%s"}]`, other)}, forge.ErrInvalid},
		{"bad allow_failure", pageReply{code: 200, body: `[{"id":1,"name":"unit","status":"success","allow_failure":"yes"}]`}, forge.ErrInvalid},
		{"404", pageReply{code: 404, body: leak}, forge.ErrNotFound},
		{"401", pageReply{code: 401, body: leak}, forge.ErrUnauthorized},
		{"503", pageReply{code: 503, body: leak}, forge.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tc.reply.code)
				fmt.Fprint(w, tc.reply.body)
			})
			_, err := srv.Statuses(t.Context(), repo, commit)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			assertNoLeak(t, err, leak, secret, "group", "127.0.0.1", commit, other)
		})
	}
}
