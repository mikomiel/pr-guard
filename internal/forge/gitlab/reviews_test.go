package gitlab

import (
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

func TestReviewsOrderStatesAndNotes(t *testing.T) {
	const (
		pid    = 42
		mrBase = "/api/v4/projects/group%2Fsubgroup%2Fproject/merge_requests/7"
		projOK = `{"id":42,"path_with_namespace":"Group/Subgroup/Project"}`
	)
	head := strings.Repeat("a", 40)
	diffHead := strings.Repeat("b", 40)
	mrOK := fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":%d}`, head, pid)

	reviewerPages := []pageReply{
		{
			body: `[
				{"state":"requested_changes","created_at":"2026-12-02T10:00:00Z","user":{"id":20}},
				{"state":"unreviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":30}},
				{"state":"review_started","created_at":"2026-12-01T10:00:00Z","user":{"id":31}},
				{"state":"unapproved","created_at":"2026-12-01T10:00:00Z","user":{"id":32}}
			]`,
			header: map[string]string{"X-Total": "8", "X-Next-Page": "2"},
		},
		{
			body: `[
				{"state":"approved","created_at":"2026-12-02T10:00:00Z","user":{"id":10}},
				{"state":"reviewed","created_at":"2026-12-01T09:00:00Z","user":{"id":15}},
				{"state":"approved","created_at":"2026-12-03T10:00:00Z","user":{"id":25}},
				{"state":"review_failed","created_at":"2026-12-01T08:00:00Z","user":{"id":99}}
			]`,
			header: map[string]string{"X-Total": "8"},
		},
	}
	notePages := []pageReply{
		{
			body: `[
				{"id":5,"body":"assigned","system":true,"author":{"id":1}},
				{"id":10,"body":"general","system":false,"author":{"id":15},"position":null}
			]`,
			header: map[string]string{"X-Total": "5", "X-Next-Page": "2"},
		},
		{
			body: fmt.Sprintf(`[
				{"id":20,"body":"inline","system":false,"author":null,"position":{"head_sha":"%s"}},
				{"id":22,"body":"null-sha","system":false,"author":null,"position":{"head_sha":null}},
				{"id":25,"body":"bare","system":false}
			]`, diffHead),
			header: map[string]string{"X-Total": "5"},
		},
	}

	var order []string
	revIdx, noteIdx := 0, 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		order = append(order, r.RequestURI)
		send := func(rep pageReply) {
			for k, v := range rep.header {
				w.Header().Set(k, v)
			}
			fmt.Fprint(w, rep.body)
		}
		switch {
		case r.RequestURI == "/api/v4/projects/group%2Fsubgroup%2Fproject":
			fmt.Fprint(w, projOK)
		case strings.HasPrefix(r.RequestURI, mrBase+"/reviewers?"):
			send(reviewerPages[revIdx])
			revIdx++
		case r.RequestURI == mrBase:
			fmt.Fprint(w, mrOK)
		case strings.HasPrefix(r.RequestURI, mrBase+"/notes?"):
			q := r.URL.Query()
			if q.Get("order_by") != "created_at" || q.Get("sort") != "asc" || q.Get("per_page") != strconv.Itoa(pageSize) {
				t.Errorf("notes query = %q", r.URL.RawQuery)
			}
			send(notePages[noteIdx])
			noteIdx++
		default:
			t.Errorf("unexpected RequestURI %q", r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	got, err := c.Reviews(t.Context(), repo, 7)
	if err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{
		"/api/v4/projects/group%2Fsubgroup%2Fproject",
		mrBase + "/reviewers?page=1&per_page=100",
		mrBase + "/reviewers?page=2&per_page=100",
		mrBase,
		mrBase + "/notes?order_by=created_at&page=1&per_page=100&sort=asc",
		mrBase + "/notes?order_by=created_at&page=2&per_page=100&sort=asc",
	}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order = %q, want %q", order, wantOrder)
	}
	want := []forge.Review{
		{ID: 10, State: forge.ReviewComment, Author: 15, Body: "general"},
		{ID: 20, State: forge.ReviewComment, Commit: diffHead, Body: "inline"},
		{ID: 22, State: forge.ReviewComment, Body: "null-sha"},
		{ID: 25, State: forge.ReviewComment, Body: "bare"},
		// Sorted by created_at ascending, then user.id ascending; IDs start at maxNoteID+1 (26).
		{ID: 26, State: forge.ReviewComment, Commit: head, Author: 15},
		{ID: 27, State: forge.ReviewApproved, Commit: head, Author: 10},
		{ID: 28, State: forge.ReviewChangesRequested, Commit: head, Author: 20},
		{ID: 29, State: forge.ReviewApproved, Commit: head, Author: 25},
		{State: forge.ReviewRequested, Author: 30},
		{State: forge.ReviewRequested, Author: 31},
		{State: forge.ReviewRequested, Author: 32},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
}

func TestReviewsErrors(t *testing.T) {
	const (
		leak   = "server-secret-body"
		projOK = `{"id":42,"path_with_namespace":"group/subgroup/project"}`
	)
	head := strings.Repeat("c", 40)
	mrOK := fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":42}`, head)
	empty := pageReply{body: `[]`}

	called := false
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) { called = true })
	for _, tc := range []struct {
		name, repo string
		num        int64
	}{
		{"single repo", "single", 7},
		{"zero number", repo, 0},
		{"negative number", repo, -1},
	} {
		if _, err := c.Reviews(t.Context(), tc.repo, tc.num); err == nil {
			t.Errorf("%s: expected error", tc.name)
		} else {
			assertNoLeak(t, err, secret, "group", "single")
		}
	}
	if called {
		t.Fatal("invalid input sent a request")
	}

	ok := func(body string) pageReply { return pageReply{body: body} }
	for _, tc := range []struct {
		name                       string
		proj, reviewers, mr, notes pageReply
		want                       error
	}{
		{"proj zero id", ok(`{"id":0,"path_with_namespace":"group/subgroup/project"}`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj mismatch", ok(`{"id":42,"path_with_namespace":"group/other/project"}`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj null", ok(`null`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj 404", pageReply{code: 404, body: leak}, empty, ok(mrOK), empty, forge.ErrNotFound},
		{"reviewers null", ok(projOK), ok(`null`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers missing user", ok(projOK), ok(`[{"state":"approved","created_at":"2026-12-01T00:00:00Z"}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers bad user id", ok(projOK), ok(`[{"state":"approved","created_at":"2026-12-01T00:00:00Z","user":{"id":0}}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers unknown state", ok(projOK), ok(`[{"state":"mystery","created_at":"2026-12-01T00:00:00Z","user":{"id":1}}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers 403", ok(projOK), pageReply{code: 403, body: leak}, ok(mrOK), empty, forge.ErrNotPermitted},
		{"mr iid mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":8,"sha":"%s","target_project_id":42}`, head)), empty, forge.ErrInvalid},
		{"mr project mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":99}`, head)), empty, forge.ErrInvalid},
		{"mr project missing", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s"}`, head)), empty, forge.ErrInvalid},
		{"mr bad sha", ok(projOK), empty, ok(`{"iid":7,"sha":"main","target_project_id":42}`), empty, forge.ErrInvalid},
		{"mr null", ok(projOK), empty, ok(`null`), empty, forge.ErrInvalid},
		{"mr 500", ok(projOK), empty, pageReply{code: 500, body: leak}, empty, forge.ErrUnavailable},
		{"notes null", ok(projOK), empty, ok(mrOK), ok(`null`), forge.ErrInvalid},
		{"notes nil body", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"system":false}]`), forge.ErrInvalid},
		{"notes nil system", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi"}]`), forge.ErrInvalid},
		{"notes bad author json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"author":"x"}]`), forge.ErrInvalid},
		{"notes bad author id", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"author":{"id":0}}]`), forge.ErrInvalid},
		{"notes bad position json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"position":"x"}]`), forge.ErrInvalid},
		{"notes bad position sha", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"position":{"head_sha":"bad"}}]`), forge.ErrInvalid},
		{"notes 403", ok(projOK), empty, ok(mrOK), pageReply{code: 403, body: leak}, forge.ErrNotPermitted},
		{"notes 404", ok(projOK), empty, ok(mrOK), pageReply{code: 404, body: leak}, forge.ErrNotFound},
		{"notes 500", ok(projOK), empty, ok(mrOK), pageReply{code: 500, body: leak}, forge.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				var rep pageReply
				switch {
				case strings.HasSuffix(r.URL.EscapedPath(), "/reviewers"):
					rep = tc.reviewers
				case strings.HasSuffix(r.URL.EscapedPath(), "/notes"):
					rep = tc.notes
				case strings.Contains(r.URL.EscapedPath(), "/merge_requests/"):
					rep = tc.mr
				default:
					rep = tc.proj
				}
				if rep.code != 0 {
					w.WriteHeader(rep.code)
				}
				fmt.Fprint(w, rep.body)
			})
			got, err := srv.Reviews(t.Context(), repo, 7)
			if !errors.Is(err, tc.want) || got != nil {
				t.Fatalf("got (%+v, %v), want (nil, %v)", got, err, tc.want)
			}
			assertNoLeak(t, err, leak, secret, "group", "127.0.0.1", head)
		})
	}
}
