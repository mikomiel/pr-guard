package gitlab_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/gitlab"
	"github.com/mikomiel/pr-guard/internal/nextstep"
)

const (
	reviewRepo   = "group/subgroup/project"
	reviewSecret = "synthetic-token"
)

type reviewPageReply struct {
	code   int
	body   string
	header map[string]string
}

func newReviewTestClient(t *testing.T, prefix string, h http.HandlerFunc) *gitlab.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := gitlab.New(srv.URL+prefix, reviewSecret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func assertReviewNoLeak(t *testing.T, err error, hidden ...string) {
	t.Helper()
	for _, s := range hidden {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error leaked %q: %v", s, err)
		}
	}
}

func TestReviewsOrderStatesAndNotes(t *testing.T) {
	const (
		pid    = 42
		mrBase = "/api/v4/projects/group%2Fsubgroup%2Fproject/merge_requests/7"
		projOK = `{"id":42,"path_with_namespace":"Group/Subgroup/Project"}`
	)
	head := strings.Repeat("a", 40)
	diffHead := strings.Repeat("b", 40)
	mrOK := fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":%d,"detailed_merge_status":"requested_changes"}`, head, pid)

	// Match GitLab /reviewers payload shape: only state, created_at (assignment
	// time, earlier than every note below), and user.id — no updated_at field.
	reviewerPages := []reviewPageReply{
		{
			body: `[
				{"state":"requested_changes","created_at":"2026-12-01T08:00:00Z","user":{"id":20}},
				{"state":"review_started","created_at":"2026-12-01T08:01:00Z","user":{"id":31}},
				{"state":"unapproved","created_at":"2026-12-01T08:02:00Z","user":{"id":32}},
				{"state":"unreviewed","created_at":"2026-12-01T08:03:00Z","user":{"id":30}}
			]`,
			header: map[string]string{"X-Total": "8", "X-Next-Page": "2"},
		},
		{
			body: `[
				{"state":"approved","created_at":"2026-12-01T08:04:00Z","user":{"id":25}},
				{"state":"reviewed","created_at":"2026-12-01T08:05:00Z","user":{"id":15}},
				{"state":"approved","created_at":"2026-12-01T08:06:00Z","user":{"id":10}},
				{"state":"review_failed","created_at":"2026-12-01T08:07:00Z","user":{"id":99}}
			]`,
			header: map[string]string{"X-Total": "8"},
		},
	}
	notePages := []reviewPageReply{
		{
			body: `[
				{"id":5,"body":"assigned","system":true,"author":{"id":1}},
				{"id":10,"body":"general","system":false,"created_at":"2026-12-02T10:00:00Z","author":{"id":15},"position":null}
			]`,
			header: map[string]string{"X-Total": "5", "X-Next-Page": "2"},
		},
		{
			body: fmt.Sprintf(`[
				{"id":20,"body":"inline","system":false,"created_at":"2026-12-02T12:00:00Z","author":null,"position":{"head_sha":"%s"}},
				{"id":22,"body":"null-sha","system":false,"created_at":"2026-12-03T10:00:00Z","author":null,"position":{"head_sha":null}},
				{"id":25,"body":"bare","system":false,"created_at":"2026-12-02T10:00:00Z"}
			]`, diffHead),
			header: map[string]string{"X-Total": "5"},
		},
	}

	var order []string
	revIdx, noteIdx := 0, 0
	c := newReviewTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		order = append(order, r.RequestURI)
		send := func(rep reviewPageReply) {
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
			if q.Get("order_by") != "created_at" || q.Get("sort") != "asc" || q.Get("per_page") != "100" {
				t.Errorf("notes query = %q", r.URL.RawQuery)
			}
			send(notePages[noteIdx])
			noteIdx++
		default:
			t.Errorf("unexpected RequestURI %q", r.RequestURI)
			w.WriteHeader(http.StatusNotFound)
		}
	})

	got, err := c.Reviews(t.Context(), reviewRepo, 7)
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
		// Notes ordered by (created_at, rawID) with IDs 1..4.
		{ID: 1, State: forge.ReviewComment, Author: 15, Body: "general"},
		{ID: 2, State: forge.ReviewComment, Body: "bare"}, // ties note 10 on created_at; higher rawID sorts second
		{ID: 3, State: forge.ReviewComment, Commit: diffHead, Body: "inline"},
		{ID: 4, State: forge.ReviewComment, Body: "null-sha"},
		// Active verdicts and dismissed unapproved ordered by author with IDs 5..8,
		// strictly newer than every note even though created_at is earlier.
		// reviewed (15) and review_failed (99) are skipped.
		{ID: 5, State: forge.ReviewApproved, Commit: head, Author: 10},
		{ID: 6, State: forge.ReviewChangesRequested, Commit: head, Author: 20},
		{ID: 7, State: forge.ReviewApproved, Commit: head, Author: 25},
		{ID: 8, State: forge.ReviewApproved, Commit: head, Author: 32, Dismissed: true},
		// Pending requests ordered by author with ID 0.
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
			name:      "requested_changes while mergeable",
			reviewers: `[{"state":"requested_changes","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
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
		{
			name:      "unapproved while mergeable",
			reviewers: `[{"state":"unapproved","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			want:      []forge.Review{{ID: 1, State: forge.ReviewApproved, Commit: head, Author: 20, Dismissed: true}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newReviewTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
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
			got, err := c.Reviews(t.Context(), reviewRepo, 7)
			if tc.wantErr != nil {
				if !errors.Is(err, tc.wantErr) || got != nil {
					t.Fatalf("got (%+v, %v), want (nil, %v)", got, err, tc.wantErr)
				}
				assertReviewNoLeak(t, err, reviewSecret, "group", "127.0.0.1", head)
				return
			}
			if err != nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got (%+v, %v), want (%+v, nil)", got, err, tc.want)
			}
		})
	}
}

func TestReviewsNextStep(t *testing.T) {
	const projOK = `{"id":42,"path_with_namespace":"group/subgroup/project"}`
	head := strings.Repeat("e", 40)
	pull := forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone}
	statuses := []forge.Status{{ID: 1, Name: "ci", Conclusion: contract.ConclusionSuccess}}
	cfg := config.Repository{RequiredChecks: []string{"ci"}}

	for _, tc := range []struct {
		name      string
		reviewers string
		status    string
		notes     string
		want      []forge.Review
		wantStep  string
	}{
		{
			name:      "requested_changes while mergeable",
			reviewers: `[{"state":"requested_changes","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			notes:     `[]`,
			want:      []forge.Review{{ID: 1, State: forge.ReviewChangesRequested, Commit: head, Author: 20}},
			wantStep:  contract.NextAddressReview,
		},
		{
			name:      "unapproved",
			reviewers: `[{"state":"unapproved","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			notes:     `[]`,
			want:      []forge.Review{{ID: 1, State: forge.ReviewApproved, Commit: head, Author: 20, Dismissed: true}},
			wantStep:  contract.NextAskMaintainer,
		},
		{
			name:      "review_started",
			reviewers: `[{"state":"review_started","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			notes:     `[]`,
			want:      []forge.Review{{State: forge.ReviewRequested, Author: 20}},
			wantStep:  contract.NextWait,
		},
		{
			name:      "unreviewed",
			reviewers: `[{"state":"unreviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			notes:     `[]`,
			want:      []forge.Review{{State: forge.ReviewRequested, Author: 20}},
			wantStep:  contract.NextWait,
		},
		{
			name:      "reviewed after notes",
			reviewers: `[{"state":"reviewed","created_at":"2026-12-01T10:00:00Z","user":{"id":20}}]`,
			status:    "mergeable",
			notes:     `[{"id":11,"body":"note","system":false,"created_at":"2026-12-02T10:00:00Z","author":{"id":20}}]`,
			want:      []forge.Review{{ID: 1, State: forge.ReviewComment, Author: 20, Body: "note"}},
			wantStep:  contract.NextAskMaintainer,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newReviewTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				switch {
				case strings.HasSuffix(r.URL.EscapedPath(), "/reviewers"):
					fmt.Fprint(w, tc.reviewers)
				case strings.HasSuffix(r.URL.EscapedPath(), "/notes"):
					fmt.Fprint(w, tc.notes)
				case strings.Contains(r.URL.EscapedPath(), "/merge_requests/"):
					fmt.Fprintf(w, `{"iid":7,"sha":"%s","target_project_id":42,"detailed_merge_status":%q}`, head, tc.status)
				default:
					fmt.Fprint(w, projOK)
				}
			})
			got, err := c.Reviews(t.Context(), reviewRepo, 7)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("reviews = %+v, want %+v", got, tc.want)
			}
			if step := nextstep.Decide(pull, statuses, got, false, cfg, time.Time{}); step != tc.wantStep {
				t.Fatalf("nextstep.Decide = %q, want %q", step, tc.wantStep)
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
	empty := reviewPageReply{body: `[]`}

	called := false
	c := newReviewTestClient(t, "", func(w http.ResponseWriter, r *http.Request) { called = true })
	for _, tc := range []struct {
		name, repo string
		num        int64
	}{
		{"single repo", "single", 7},
		{"zero number", reviewRepo, 0},
		{"negative number", reviewRepo, -1},
	} {
		if _, err := c.Reviews(t.Context(), tc.repo, tc.num); err == nil {
			t.Errorf("%s: expected error", tc.name)
		} else {
			assertReviewNoLeak(t, err, reviewSecret, "group", "single")
		}
	}
	if called {
		t.Fatal("invalid input sent a request")
	}

	ok := func(body string) reviewPageReply { return reviewPageReply{body: body} }
	for _, tc := range []struct {
		name                       string
		proj, reviewers, mr, notes reviewPageReply
		want                       error
	}{
		{"proj zero id", ok(`{"id":0,"path_with_namespace":"group/subgroup/project"}`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj mismatch", ok(`{"id":42,"path_with_namespace":"group/other/project"}`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj null", ok(`null`), empty, ok(mrOK), empty, forge.ErrInvalid},
		{"proj 404", reviewPageReply{code: 404, body: leak}, empty, ok(mrOK), empty, forge.ErrNotFound},
		{"reviewers null", ok(projOK), ok(`null`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers missing user", ok(projOK), ok(`[{"state":"approved","created_at":"2026-12-01T00:00:00Z"}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers bad user id", ok(projOK), ok(`[{"state":"approved","created_at":"2026-12-01T00:00:00Z","user":{"id":0}}]`), ok(mrOK), empty, forge.ErrInvalid},
		{"reviewers unknown state", ok(projOK), ok(`[{"state":"mystery","created_at":"2026-12-01T00:00:00Z","user":{"id":1}}]`), ok(fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":42,"detailed_merge_status":"requested_changes"}`, head)), empty, forge.ErrInvalid},
		{"reviewers 403", ok(projOK), reviewPageReply{code: 403, body: leak}, ok(mrOK), empty, forge.ErrNotPermitted},
		{"mr iid mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":8,"sha":"%s","target_project_id":42}`, head)), empty, forge.ErrInvalid},
		{"mr project mismatch", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s","target_project_id":99}`, head)), empty, forge.ErrInvalid},
		{"mr project missing", ok(projOK), empty, ok(fmt.Sprintf(`{"iid":7,"sha":"%s"}`, head)), empty, forge.ErrInvalid},
		{"mr bad sha", ok(projOK), empty, ok(`{"iid":7,"sha":"main","target_project_id":42}`), empty, forge.ErrInvalid},
		{"mr null", ok(projOK), empty, ok(`null`), empty, forge.ErrInvalid},
		{"mr 500", ok(projOK), empty, reviewPageReply{code: 500, body: leak}, empty, forge.ErrUnavailable},
		{"notes null", ok(projOK), empty, ok(mrOK), ok(`null`), forge.ErrInvalid},
		{"notes nil body", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"system":false,"created_at":"2026-12-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes nil system", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","created_at":"2026-12-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes missing created_at", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false}]`), forge.ErrInvalid},
		{"notes zero created_at", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"0001-01-01T00:00:00Z"}]`), forge.ErrInvalid},
		{"notes bad author json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","author":"x"}]`), forge.ErrInvalid},
		{"notes bad author id", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","author":{"id":0}}]`), forge.ErrInvalid},
		{"notes bad position json", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","position":"x"}]`), forge.ErrInvalid},
		{"notes bad position sha", ok(projOK), empty, ok(mrOK), ok(`[{"id":1,"body":"hi","system":false,"created_at":"2026-12-01T00:00:00Z","position":{"head_sha":"bad"}}]`), forge.ErrInvalid},
		{"notes 403", ok(projOK), empty, ok(mrOK), reviewPageReply{code: 403, body: leak}, forge.ErrNotPermitted},
		{"notes 404", ok(projOK), empty, ok(mrOK), reviewPageReply{code: 404, body: leak}, forge.ErrNotFound},
		{"notes 500", ok(projOK), empty, ok(mrOK), reviewPageReply{code: 500, body: leak}, forge.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := newReviewTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				var rep reviewPageReply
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
			got, err := srv.Reviews(t.Context(), reviewRepo, 7)
			if !errors.Is(err, tc.want) || got != nil {
				t.Fatalf("got (%+v, %v), want (nil, %v)", got, err, tc.want)
			}
			assertReviewNoLeak(t, err, leak, reviewSecret, "group", "127.0.0.1", head)
		})
	}
}
