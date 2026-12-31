package gitlab

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	headSHA  = "0123456789abcdef0123456789abcdef01234567"
	tipSHA   = "fedcba9876543210fedcba9876543210fedcba98"
	repoSeg  = "group%2Fsubgroup%2Fproject"
	projURI  = "/api/v4/projects/" + repoSeg
	projJSON = `{"id":10,"path_with_namespace":"group/subgroup/project"}`
	brURI    = projURI + "/repository/branches/feat%2Ftopic"
)

func mrJSON(iid int, replace ...string) string {
	row := fmt.Sprintf(`{"iid":%d,"state":"opened","draft":false,"sha":"%s","source_branch":"feat/topic",`+
		`"target_branch":"main","source_project_id":10,"target_project_id":10,"has_conflicts":false,`+
		`"detailed_merge_status":"mergeable","updated_at":"2030-01-02T03:04:05Z","title":"T","description":"D"}`, iid, headSHA)
	for i := 0; i < len(replace); i += 2 {
		if !strings.Contains(row, replace[i]) {
			panic("mrJSON missing " + replace[i])
		}
		row = strings.Replace(row, replace[i], replace[i+1], 1)
	}
	return row
}

func branchJSON(name, sha string) string {
	return fmt.Sprintf(`{"name":%q,"commit":{"id":%q}}`, name, sha)
}

func serveJSON(t *testing.T, body string, hdr map[string]string) (*Client, *int, *bool) {
	t.Helper()
	calls := 0
	sawProj := false
	return newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == projURI {
			sawProj = true
			fmt.Fprint(w, projJSON)
			return
		}
		calls++
		for k, v := range hdr {
			w.Header().Set(k, v)
		}
		fmt.Fprint(w, body)
	}), &calls, &sawProj
}

func TestProjectID(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
		want       error
	}{
		{"zero id", `{"id":0,"path_with_namespace":"group/subgroup/project"}`, 200, forge.ErrInvalid},
		{"negative id", `{"id":-1,"path_with_namespace":"group/subgroup/project"}`, 200, forge.ErrInvalid},
		{"path mismatch", `{"id":10,"path_with_namespace":"group/other/project"}`, 200, forge.ErrInvalid},
		{"not found", `missing`, 404, forge.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotURI string
			c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.RequestURI
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			if _, err := c.projectID(t.Context(), repo); !errors.Is(err, tc.want) || gotURI != projURI {
				t.Fatalf("got err=%v uri=%q, want %v %q", err, gotURI, tc.want, projURI)
			}
		})
	}
}

func TestMapStateAndConflict(t *testing.T) {
	tr, fa := true, false
	for _, tc := range []struct {
		in, want string
		err      error
	}{
		{"opened", contract.StateOpen, nil}, {"closed", contract.StateClosed, nil},
		{"merged", contract.StateMerged, nil}, {"locked", "", forge.ErrUnavailable}, {"unknown", "", forge.ErrInvalid},
	} {
		if got, err := mapState(tc.in); got != tc.want || !errors.Is(err, tc.err) {
			t.Errorf("mapState(%q) = (%q, %v), want (%q, %v)", tc.in, got, err, tc.want, tc.err)
		}
	}
	for _, d := range []string{
		"mergeable", "ci_must_pass", "ci_still_running", "discussions_not_resolved",
		"draft_status", "not_approved", "requested_changes", "need_rebase",
		"external_status_checks", "status_checks_must_pass", "blocked_status",
		"commits_status", "jira_association_missing", "merge_time", "not_open",
	} {
		if mapConflict(d, &fa) != forge.ConflictNone || mapConflict(d, nil) != forge.ConflictUnknown || mapConflict(d, &tr) != forge.ConflictFound {
			t.Errorf("mapConflict(%q) mismatch", d)
		}
	}
	for _, tc := range []struct {
		d    string
		c    *bool
		want string
	}{
		{"", &fa, forge.ConflictUnknown}, {"unchecked", &tr, forge.ConflictUnknown},
		{"checking", &fa, forge.ConflictUnknown}, {"approvals_syncing", &fa, forge.ConflictUnknown},
		{"broken_status", &fa, forge.ConflictUnknown}, {"preparing", &fa, forge.ConflictUnknown},
		{"conflict", &fa, forge.ConflictFound}, {"conflict", nil, forge.ConflictFound},
		{"future_status", &fa, forge.ConflictUnknown}, {"future_status", &tr, forge.ConflictFound},
	} {
		if got := mapConflict(tc.d, tc.c); got != tc.want {
			t.Errorf("mapConflict(%q, %v) = %q, want %q", tc.d, tc.c, got, tc.want)
		}
	}
}

func TestPull(t *testing.T) {
	changed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, tc := range []struct {
		name, mr, branch, wantBranch string
		mrCode, brCode               int
		want                         forge.Pull
		wantErr, notErr              error
	}{
		{"open current", mrJSON(7), branchJSON("feat/topic", headSHA), brURI, 0, 0, forge.Pull{Number: 7, Head: headSHA, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictNone, Changed: changed}, nil, nil},
		{"open stale head", mrJSON(7, `"detailed_merge_status":"mergeable"`, `"detailed_merge_status":"conflict"`), branchJSON("feat/topic", tipSHA), brURI, 0, 0, forge.Pull{Number: 7, Head: tipSHA, Base: "main", State: contract.StateOpen, Conflict: forge.ConflictUnknown}, nil, nil},
		{"open fork", mrJSON(7, `"source_project_id":10`, `"source_project_id":42`, `"draft":false`, `"draft":true`), branchJSON("feat/topic", headSHA), "/api/v4/projects/42/repository/branches/feat%2Ftopic", 0, 0, forge.Pull{Number: 7, Head: headSHA, Base: "main", State: contract.StateOpen, Draft: true, Conflict: forge.ConflictNone, Changed: changed}, nil, nil},
		{"mr 404 stays notfound", `missing`, "", "", 404, 0, forge.Pull{}, forge.ErrNotFound, forge.ErrUnavailable},
		{"branch 404 unavailable", mrJSON(7), `missing`, brURI, 0, 404, forge.Pull{}, forge.ErrUnavailable, forge.ErrNotFound},
		{"branch name mismatch", mrJSON(7), branchJSON("other", headSHA), brURI, 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"branch bad sha", mrJSON(7), branchJSON("feat/topic", "bad"), brURI, 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"deleted fork null", mrJSON(7, `"source_project_id":10`, `"source_project_id":null`), "", "", 0, 0, forge.Pull{}, forge.ErrUnavailable, nil},
		{"deleted fork zero", mrJSON(7, `"source_project_id":10`, `"source_project_id":0`), "", "", 0, 0, forge.Pull{}, forge.ErrUnavailable, nil},
		{"bad source_project_id", mrJSON(7, `"source_project_id":10`, `"source_project_id":"42"`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"missing target_project_id", mrJSON(7, `"target_project_id":10,`, ``), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"open wrong target_project_id", mrJSON(7, `"source_project_id":10`, `"source_project_id":99`, `"target_project_id":10`, `"target_project_id":99`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"closed wrong target_project_id", mrJSON(7, `"opened"`, `"closed"`, `"source_project_id":10`, `"source_project_id":99`, `"target_project_id":10`, `"target_project_id":99`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"merged wrong target_project_id", mrJSON(7, `"opened"`, `"merged"`, `"source_project_id":10`, `"source_project_id":99`, `"target_project_id":10`, `"target_project_id":99`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"closed missing target_project_id", mrJSON(7, `"opened"`, `"closed"`, `"target_project_id":10,`, ``), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"merged missing target_project_id", mrJSON(7, `"opened"`, `"merged"`, `"target_project_id":10,`, ``), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"empty source_branch", mrJSON(7, `"source_branch":"feat/topic"`, `"source_branch":""`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"closed skips branch", mrJSON(7, `"opened"`, `"closed"`, `"source_project_id":10`, `"source_project_id":null`), "", "", 0, 0, forge.Pull{Number: 7, Head: headSHA, Base: "main", State: contract.StateClosed}, nil, nil},
		{"merged skips branch", mrJSON(7, `"opened"`, `"merged"`, `"source_branch":"feat/topic"`, `"source_branch":""`), "", "", 0, 0, forge.Pull{Number: 7, Head: headSHA, Base: "main", State: contract.StateMerged}, nil, nil},
		{"locked", mrJSON(7, `"opened"`, `"locked"`), "", "", 0, 0, forge.Pull{}, forge.ErrUnavailable, nil},
		{"unknown state", mrJSON(7, `"opened"`, `"draft"`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"iid mismatch", mrJSON(8), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"missing draft", mrJSON(7, `"draft":false,`, ``), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"empty target_branch", mrJSON(7, `"target_branch":"main"`, `"target_branch":""`), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
		{"invalid sha", mrJSON(7, headSHA, "abc"), "", "", 0, 0, forge.Pull{}, forge.ErrInvalid, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var uris []string
			c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				uris = append(uris, r.RequestURI)
				if len(uris) == 1 {
					fmt.Fprint(w, projJSON)
					return
				}
				code, body := tc.mrCode, tc.mr
				if len(uris) > 2 {
					code, body = tc.brCode, tc.branch
				}
				if code != 0 {
					w.WriteHeader(code)
				}
				fmt.Fprint(w, body)
			})
			got, err := c.Pull(t.Context(), repo, 7)
			if tc.wantErr != nil && (!errors.Is(err, tc.wantErr) || tc.notErr != nil && errors.Is(err, tc.notErr)) {
				t.Fatalf("got err=%v, want %v (not %v)", err, tc.wantErr, tc.notErr)
			}
			if tc.wantErr == nil && (err != nil || got != tc.want) {
				t.Fatalf("got (%+v, %v), want (%+v, nil)", got, err, tc.want)
			}
			wantURIs := []string{projURI, projURI + "/merge_requests/7"}
			if tc.wantBranch != "" {
				wantURIs = append(wantURIs, tc.wantBranch)
			}
			if !reflect.DeepEqual(uris, wantURIs) {
				t.Fatalf("URIs = %v, want %v", uris, wantURIs)
			}
		})
	}
	c, calls, sawProj := serveJSON(t, `{}`, nil)
	if _, err := c.Pull(t.Context(), "single", 1); err == nil || *calls != 0 || *sawProj {
		t.Fatalf("bad repo: err=%v calls=%d sawProj=%v", err, *calls, *sawProj)
	}
	if _, err := c.Pull(t.Context(), repo, 0); err == nil || *calls != 0 || *sawProj {
		t.Fatalf("zero number: err=%v calls=%d sawProj=%v", err, *calls, *sawProj)
	}
	if _, err := c.Pulls(t.Context(), repo, "", "main"); err == nil || *calls != 0 || *sawProj {
		t.Fatalf("empty head: err=%v calls=%d sawProj=%v", err, *calls, *sawProj)
	}
	if _, err := c.PullsInto(t.Context(), repo, ""); err == nil || *calls != 0 || *sawProj {
		t.Fatalf("empty base: err=%v calls=%d sawProj=%v", err, *calls, *sawProj)
	}
}

func TestPulls(t *testing.T) {
	changed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	rows := []string{
		mrJSON(1, `"description":"D"`, `"description":null`),
		mrJSON(2, `"source_project_id":10`, `"source_project_id":42`),
		mrJSON(3, `"source_project_id":10`, `"source_project_id":null`),
		mrJSON(4, `"source_branch":"feat/topic"`, `"source_branch":"other"`),
		mrJSON(5, `"target_branch":"main"`, `"target_branch":"dev"`),
		mrJSON(6, `"opened"`, `"merged"`),
	}
	var branchCalls []string
	var queries []url.Values
	projCalls := 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == projURI {
			projCalls++
			fmt.Fprint(w, projJSON)
			return
		}
		if strings.Contains(r.RequestURI, "/repository/branches/") {
			branchCalls = append(branchCalls, r.RequestURI)
			fmt.Fprint(w, branchJSON("feat/topic", tipSHA))
			return
		}
		queries = append(queries, r.URL.Query())
		w.Header().Set("X-Total", "6")
		fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	})
	got, err := c.Pulls(t.Context(), repo, "feat/topic", "main")
	want := []forge.Pull{
		{Number: 1, Head: tipSHA, Base: "main", State: contract.StateOpen, Title: "T"},
		{Number: 6, Head: headSHA, Base: "main", State: contract.StateMerged, Changed: changed, Title: "T", Body: "D"},
	}
	wantQuery := url.Values{"state": {"all"}, "source_branch": {"feat/topic"}, "target_branch": {"main"}, "order_by": {"created_at"}, "sort": {"asc"}, "per_page": {"100"}, "page": {"1"}}
	if err != nil || projCalls != 1 || !reflect.DeepEqual(got, want) || len(queries) != 1 || !reflect.DeepEqual(queries[0], wantQuery) || !reflect.DeepEqual(branchCalls, []string{brURI}) {
		t.Fatalf("got=%+v err=%v projCalls=%d queries=%v branchCalls=%v", got, err, projCalls, queries, branchCalls)
	}
	branchCalls, queries, projCalls = nil, nil, 0
	c2 := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == projURI {
			projCalls++
			fmt.Fprint(w, projJSON)
			return
		}
		if strings.Contains(r.RequestURI, "/repository/branches/") {
			branchCalls = append(branchCalls, r.RequestURI)
		}
		queries = append(queries, r.URL.Query())
		fmt.Fprintf(w, "[%s]", mrJSON(9, `"opened"`, `"closed"`))
	})
	if got, err := c2.Pulls(t.Context(), repo, "feat/topic", ""); err != nil || projCalls != 1 || len(got) != 1 || len(branchCalls) != 0 || queries[0].Has("target_branch") {
		t.Fatalf("closed-only: got=%+v err=%v projCalls=%d branchCalls=%v queries=%v", got, err, projCalls, branchCalls, queries)
	}
	for _, tc := range []struct {
		name, body string
		want       error
	}{
		{"bad source_project_id", "[" + mrJSON(1, `"source_project_id":10`, `"source_project_id":"x"`) + "]", forge.ErrInvalid},
		{"missing target_project_id", "[" + mrJSON(1, `"target_project_id":10,`, ``) + "]", forge.ErrInvalid},
		{"wrong target_project_id", "[" + mrJSON(1, `"source_project_id":10`, `"source_project_id":99`, `"target_project_id":10`, `"target_project_id":99`) + "]", forge.ErrInvalid},
		{"wrong target other branch", "[" + mrJSON(1, `"source_branch":"feat/topic"`, `"source_branch":"other"`, `"target_project_id":10`, `"target_project_id":99`) + "]", forge.ErrInvalid},
		{"empty source_branch", "[" + mrJSON(1, `"source_branch":"feat/topic"`, `"source_branch":""`) + "]", forge.ErrInvalid},
		{"empty target_branch", "[" + mrJSON(1, `"target_branch":"main"`, `"target_branch":""`) + "]", forge.ErrInvalid},
		{"missing draft", "[" + mrJSON(1, `"draft":false,`, ``) + "]", forge.ErrInvalid},
		{"missing title", "[" + mrJSON(1, `"title":"T",`, ``) + "]", forge.ErrInvalid},
		{"missing description", "[" + mrJSON(1, `,"description":"D"`, ``) + "]", forge.ErrInvalid},
		{"bad sha", "[" + mrJSON(1, headSHA, "bad") + "]", forge.ErrInvalid},
		{"locked", "[" + mrJSON(1, `"opened"`, `"locked"`) + "]", forge.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _, sawProj := serveJSON(t, tc.body, nil)
			if _, err := srv.Pulls(t.Context(), repo, "feat/topic", "main"); !errors.Is(err, tc.want) || !*sawProj {
				t.Fatalf("got %v sawProj=%v, want %v", err, *sawProj, tc.want)
			}
		})
	}
}

func TestPullsInto(t *testing.T) {
	changed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	body := "[" + strings.Join([]string{
		mrJSON(1),
		mrJSON(2, `"source_project_id":10`, `"source_project_id":42`, `"description":"D"`, `"description":null`),
		mrJSON(3, `"source_project_id":10`, `"source_project_id":null`),
		mrJSON(4, `"target_branch":"main"`, `"target_branch":"dev"`, `"title":"T",`, ``),
		mrJSON(5, `"opened"`, `"closed"`),
	}, ",") + "]"
	var gotQuery url.Values
	projCalls := 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		if r.RequestURI == projURI {
			projCalls++
			fmt.Fprint(w, projJSON)
			return
		}
		gotQuery = r.URL.Query()
		w.Header().Set("X-Total", "5")
		fmt.Fprint(w, body)
	})
	got, err := c.PullsInto(t.Context(), repo, "main")
	want := []forge.Pull{
		{Number: 1, Head: headSHA, Base: "main", State: contract.StateOpen, Changed: changed, Title: "T", Body: "D"},
		{Number: 2, Head: headSHA, Base: "main", State: contract.StateOpen, Changed: changed, Title: "T"},
		{Number: 3, Head: headSHA, Base: "main", State: contract.StateOpen, Changed: changed, Title: "T", Body: "D"},
	}
	wantQuery := url.Values{"state": {"opened"}, "target_branch": {"main"}, "per_page": {"100"}, "page": {"1"}}
	if err != nil || projCalls != 1 || !reflect.DeepEqual(got, want) || !reflect.DeepEqual(gotQuery, wantQuery) {
		t.Fatalf("got=%+v err=%v projCalls=%d query=%v", got, err, projCalls, gotQuery)
	}
	for _, tc := range []struct {
		name, body string
		hdr        map[string]string
		want       error
	}{
		{"null body", `null`, nil, forge.ErrInvalid}, {"null row", `[null]`, nil, forge.ErrInvalid},
		{"next page", "[" + mrJSON(1) + "]", map[string]string{"X-Next-Page": "2"}, forge.ErrInvalid},
		{"bad total", "[" + mrJSON(1) + "]", map[string]string{"X-Total": "nope"}, forge.ErrInvalid},
		{"mismatch total", "[" + mrJSON(1) + "]", map[string]string{"X-Total": "2"}, forge.ErrInvalid},
		{"zero iid", "[" + mrJSON(0) + "]", nil, forge.ErrInvalid},
		{"empty target_branch", "[" + mrJSON(1, `"target_branch":"main"`, `"target_branch":""`) + "]", nil, forge.ErrInvalid},
		{"missing target_project_id", "[" + mrJSON(1, `"target_project_id":10,`, ``) + "]", nil, forge.ErrInvalid},
		{"wrong target_project_id", "[" + mrJSON(1, `"target_project_id":10`, `"target_project_id":99`) + "]", nil, forge.ErrInvalid},
		{"wrong target other base", "[" + mrJSON(1, `"target_branch":"main"`, `"target_branch":"dev"`, `"target_project_id":10`, `"target_project_id":99`) + "]", nil, forge.ErrInvalid},
		{"locked", "[" + mrJSON(1, `"opened"`, `"locked"`) + "]", nil, forge.ErrUnavailable},
		{"missing title", "[" + mrJSON(1, `"title":"T",`, ``) + "]", nil, forge.ErrInvalid},
		{"missing description", "[" + mrJSON(1, `,"description":"D"`, ``) + "]", nil, forge.ErrInvalid},
		{"bad sha", "[" + mrJSON(1, headSHA, "short") + "]", nil, forge.ErrInvalid},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, calls, sawProj := serveJSON(t, tc.body, tc.hdr)
			if _, err := srv.PullsInto(t.Context(), repo, "main"); !errors.Is(err, tc.want) || *calls != 1 || !*sawProj {
				t.Fatalf("got err=%v calls=%d sawProj=%v, want %v (1 call)", err, *calls, *sawProj, tc.want)
			}
		})
	}
	srv, calls, sawProj := serveJSON(t, `[]`, map[string]string{"X-Total": "0"})
	if got, err := srv.PullsInto(t.Context(), repo, "main"); err != nil || got != nil || *calls != 1 || !*sawProj {
		t.Fatalf("empty: got=%+v err=%v calls=%d sawProj=%v", got, err, *calls, *sawProj)
	}
}
