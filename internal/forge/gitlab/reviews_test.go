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
	mrOK := fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":%d,"detailed_merge_status":"requested_changes"}`, head, pid)

	reviewerPages := []pageReply{
		{
			body: `[
				{"state":"requested_changes","created_at":"2026-12-03T11:00:00Z","user":{"id":20}},
				{"state":"unreviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":30}},
				{"state":"review_started","created_at":"2026-12-01T10:00:00Z","user":{"id":31}},
				{"state":"unapproved","created_at":"2026-12-01T10:00:00Z","user":{"id":32}}
			]`,
			header: map[string]string{"X-Total": "8", "X-Next-Page": "2"},
		},
		{
			body: `[
				{"state":"approved","created_at":"2026-12-02T10:00:00Z","updated_at":"2026-12-02T11:00:00Z","user":{"id":10}},
				{"state":"reviewed","created_at":"2026-12-01T09:00:00Z","user":{"id":15}},
				{"state":"approved","created_at":"2026-12-02T09:00:00Z","updated_at":"2026-12-03T10:00:00Z","user":{"id":25}},
				{"state":"review_failed","created_at":"2026-12-01T08:00:00Z","user":{"id":99}}
			]`,
			header: map[string]string{"X-Total": "8"},
		},
	}
	notePages := []pageReply{
		{
			body: `[
				{"id":5,"body":"assigned","system":true,"author":{"id":1}},
				{"id":10,"body":"general","system":false,"created_at":"2026-12-01T10:00:00Z","author":{"id":15},"position":null}
			]`,
			header: map[string]string{"X-Total": "5", "X-Next-Page": "2"},
		},
		{
			body: fmt.Sprintf(`[
				{"id":20,"body":"inline","system":false,"created_at":"2026-12-02T12:00:00Z","author":null,"position":{"head_sha":"%s"}},
				{"id":22,"body":"null-sha","system":false,"created_at":"2026-12-03T10:00:00Z","author":null,"position":{"head_sha":null}},
				{"id":25,"body":"bare","system":false,"created_at":"2026-12-03T12:00:00Z"}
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
		// Ordered by (timestamp, isReviewer, rawID) with sequential IDs 1..7.
		// unapproved (32), reviewed (15), and review_failed (99) are skipped.
		{ID: 1, State: forge.ReviewComment, Author: 15, Body: "general"},
		{ID: 2, State: forge.ReviewApproved, Commit: head, Author: 10}, // updated_at between note 10 and note 20
		{ID: 3, State: forge.ReviewComment, Commit: diffHead, Body: "inline"},
		{ID: 4, State: forge.ReviewComment, Body: "null-sha"},          // tie at 10:00: note before reviewer
		{ID: 5, State: forge.ReviewApproved, Commit: head, Author: 25}, // earlier created_at than 10, later updated_at
		{ID: 6, State: forge.ReviewChangesRequested, Commit: head, Author: 20},
		{ID: 7, State: forge.ReviewComment, Body: "bare"},
		{State: forge.ReviewRequested, Author: 30},
		{State: forge.ReviewRequested, Author: 31},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got = %+v, want %+v", got, want)
	}
}

func TestReviewsDetailedMergeStatus(t *testing.T) {
	const projOK = `{"id":42,"path_with_namespace":"group/subgroup/project"}`
	head := strings.Repeat("d", 40)
	for _, tc := range []struct {
		name      string
		reviewers string
		status    string
		want      []forge.Review
		wantErr   error
	}{
		{
			name:      "consistent requested_changes",
			reviewers: `[{"state":"requested_changes","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "requested_changes",
			want:      []forge.Review{{ID: 1, State: forge.ReviewChangesRequested, Commit: head, Author: 20}},
		},
		{
			name:      "disagrees while reviewer cleared",
			reviewers: `[{"state":"reviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "requested_changes",
			wantErr:   forge.ErrUnavailable,
		},
		{
			name:      "consistent cleared reviewed",
			reviewers: `[{"state":"reviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			want:      []forge.Review{},
		},
		{
			name:      "consistent cleared approved",
			reviewers: `[{"state":"approved","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			want:      []forge.Review{{ID: 1, State: forge.ReviewApproved, Commit: head, Author: 20}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.EscapedPath(), "/reviewers"):
					fmt.Fprint(w, tc.reviewers)
				case strings.HasSuffix(r.URL.EscapedPath(), "/notes"):
					fmt.Fprint(w, `[]`)
				case strings.Contains(r.URL.EscapedPath(), "/merge_requests/"):
					fmt.Fprintf(w, `{"iid":7,"sha":"%s","target_project_id":42,"detailed_merge_status":%q}`, head, tc.status)
				default:
					fmt.Fprint(w, projOK)
				}
			})
			got, err := c.Reviews(t.Context(), repo, 7)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || got != nil {
					t.Fatalf("got (%+v, %v), want (nil, %v)", got, err, tc.wantErr)
				}
				assertNoLeak(t, err, secret, "group", "127.0.0.1", head)
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got (%+v, %v), want (%+v, nil)", got, err, tc.want)
			}
		})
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
		{"reviewers unknown state", ok(projOK), ok(`[{"state":"mystery","created_at":"2026-12-01T00:00:00Z","user":{"id":1}}]`), ok(fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":42,"detailed_merge_status":"requested_changes"}`, head)), empty, forge.ErrInvalid},
		{"reviewers missing timestamps", ok(projOK), ok(`[{"state":"approved","user":{"id":1}}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers zero timestamps", ok(projOK), ok(`[{"state":"requested_changes","created_at":"0001-01-01T00:00:00Z","updated_at":"0001-01-01T00:00:00Z","user":{"id":1}}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers 403", ok(projOK), pageReply{code: 403, body: leak}, ok(mrOK), empty, forge.ErrNotPermitted},
		{"mr iid mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":8,"sha":"%s","target_project_id":42}`, head)), empty, forge.ErrInvalid},
		{"mr project mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":99}`, head)), empty, forge.ErrInvalid},
		{"mr project missing", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s"}`, head)), empty, forge.ErrInvalid},
		{"mr bad sha", ok(projOK), empty, ok(`{"iid":7,"sha":"main","target_project_id":42}`), empty, forge.ErrInvalid},
		{"mr null", ok(projOK), empty, ok(`null`), empty, forge.ErrInvalid},
		{"mr 500", ok(projOK), empty, pageReply{code: 500, body: leak}, empty, forge.ErrUnavailable},
		{"notes null", ok(projOK), empty, ok(mrOK), ok(`null`), forge.ErrInvalid},
		{"notes nil body", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"system":false,"created_at":"2026-12-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes nil system", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","created_at":"2026-12-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes missing created_at", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false}]`), forge.ErrInvalid},
		{"notes zero created_at", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"0001-01-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes bad author json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","author":"x"}]`), forge.ErrInvalid},
		{"notes bad author id", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","author":{"id":0}}]`), forge.ErrInvalid},
		{"notes bad position json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","position":"x"}]`), forge.ErrInvalid},
		{"notes bad position sha", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","position":{"head_sha":"bad"}}]`), forge.ErrInvalid},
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
