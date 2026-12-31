package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

func apiClient(t *testing.T, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, _ := New("https://github.com", secret)
	c.base, _ = url.Parse(srv.URL)
	return c
}

func TestStatusLinks(t *testing.T) {
	wf := func(id int, st, conc string) string {
		return strings.Replace(run(id, st, conc), `"workflow_id":1`, fmt.Sprintf(`"workflow_id":%d`, id), 1)
	}
	entries, err := serve(t, commit([]string{job(11, "build", "completed", "success", 1), job(12, "tie", "completed", "failure", 2), job(13, "tie", "completed", "failure", 3), job(14, "rerun-old", "completed", "success", 4), job(15, "untracked", "completed", "success", 99)}, []string{commitState(1, "ext", "success")}, []string{wf(1, "completed", "success"), wf(2, "completed", "failure"), wf(3, "completed", "failure"), strings.Replace(wf(4, "in_progress", ""), `"run_attempt":1`, `"run_attempt":2`, 1)})).Statuses(t.Context(), repo, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if want := map[string]string{"build": "actions/runs/1/attempts/1/jobs/11", "tie": "", "rerun-old": "", "untracked": "", "ext": ""}[e.Name]; e.Link != want {
			t.Errorf("%s: link %q, want %q", e.Name, e.Link, want)
		}
	}
}

func TestJobsLookupCacheAndProof(t *testing.T) {
	var runReads, jobReads atomic.Int32
	c := apiClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == root+"/actions/runs/1" {
			runReads.Add(1)
			fmt.Fprintf(w, `{"id":1,"run_attempt":2,"head_sha":%q,"event":"pull_request","repository":{"full_name":%q},"pull_requests":[{"number":7}]}`, head, repo)
		} else if r.URL.Path == root+"/actions/runs/1/attempts/2/jobs" {
			jobReads.Add(1)
			fmt.Fprintf(w, `{"total_count":3,"jobs":[{"id":11,"run_id":1,"run_attempt":2,"name":"build","head_sha":%q,"status":"completed","conclusion":"failure","started_at":"2026-01-01T00:00:00Z"},{"id":12,"run_id":1,"run_attempt":2,"name":"unstarted","head_sha":%q,"status":"waiting","conclusion":null,"started_at":null},{"id":13,"run_id":1,"run_attempt":2,"name":"queued","status":"queued","conclusion":null}]}`, head, head)
		} else {
			w.WriteHeader(http.StatusNotFound)
		}
	})
	_, isJob := any(c).(forge.JobReader)
	if _, isEvt := any(c).(forge.EventReader); !isJob || isEvt {
		t.Fatal("Client must implement JobReader only")
	}
	jobOf := c.Jobs(t.Context(), repo, 7, head)
	for _, tc := range []struct {
		s    forge.Status
		want forge.Job
		ok   bool
	}{
		{forge.Status{Name: "build", Link: "actions/runs/1/attempts/2/jobs/11"}, forge.Job{ID: 11, Run: 1, Attempt: 2, Conclusion: contract.ConclusionFailure, Ran: true}, true},
		{forge.Status{Name: "unstarted", Link: "actions/runs/1/attempts/2/jobs/12"}, forge.Job{ID: 12, Run: 1, Attempt: 2, Queued: true}, true},
		{forge.Status{Name: "queued", Link: "actions/runs/1/attempts/2/jobs/13"}, forge.Job{ID: 13, Run: 1, Attempt: 2, Conclusion: contract.ConclusionPending, Queued: true}, true},
		{forge.Status{Name: "other", Link: "actions/runs/1/attempts/2/jobs/11"}, forge.Job{}, false}, {forge.Status{Name: "bad", Link: "https://evil.example/jobs/1"}, forge.Job{}, false},
	} {
		if j, ok, err := jobOf(tc.s); err != nil || ok != tc.ok || j != tc.want {
			t.Errorf("%s: %+v ok=%v err=%v", tc.s.Name, j, ok, err)
		}
	}
	if runReads.Load() != 1 || jobReads.Load() != 1 {
		t.Fatalf("cache miss: runs=%d jobs=%d", runReads.Load(), jobReads.Load())
	}
	rj := func(sha, ev, prs string, att int) answer {
		return answer{body: fmt.Sprintf(`{"id":1,"run_attempt":%d,"head_sha":%q,"event":%q,"repository":{"full_name":%q},"pull_requests":[%s]}`, att, sha, ev, repo, prs)}
	}
	jj := fmt.Sprintf(`{"total_count":1,"jobs":[{"id":11,"run_id":1,"run_attempt":1,"name":"a","head_sha":%q,"status":"completed","conclusion":"success","started_at":null}]}`, head)
	for _, tc := range []struct {
		r, j answer
		want error
	}{
		{rj(head, "pull_request", `{"number":8}`, 1), answer{body: jj}, nil}, {rj(strings.Repeat("b", 40), "pull_request", `{"number":7}`, 1), answer{body: jj}, nil},
		{rj(head, "workflow_dispatch", `{"number":7}`, 1), answer{body: jj}, nil}, {answer{code: 404}, answer{}, nil},
		{rj(head, "pull_request", `{"number":7}`, 1), answer{code: 404}, forge.ErrInvalid}, {rj(head, "pull_request", `{"number":7}`, 1), answer{body: strings.Replace(jj, `"run_id":1`, `"run_id":9`, 1)}, forge.ErrInvalid},
		{rj(head, "pull_request", `{"number":7}`, 0), answer{body: jj}, forge.ErrInvalid}, {rj(head, "pull_request", `{"number":7}`, 1), answer{body: strings.Replace(jj, `"started_at":null`, `"started_at":"nope"`, 1)}, forge.ErrInvalid},
	} {
		cl := apiClient(t, func(w http.ResponseWriter, r *http.Request) {
			a := tc.j
			if r.URL.Path == root+"/actions/runs/1" {
				a = tc.r
			}
			if a.code != 0 {
				w.WriteHeader(a.code)
			}
			fmt.Fprint(w, a.body)
		})
		if _, ok, err := cl.Jobs(t.Context(), repo, 7, head)(forge.Status{Name: "a", Link: "actions/runs/1/attempts/1/jobs/11"}); (tc.want != nil && (!errors.Is(err, tc.want) || ok)) || (tc.want == nil && (err != nil || ok)) {
			t.Errorf("want %v: ok=%v err=%v", tc.want, ok, err)
		}
	}
}

func TestLogRedirectAndSafety(t *testing.T) {
	const signed = "sig=super-secret-sas"
	var sawAuth, sawVer, sawAccept string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth, sawVer, sawAccept = r.Header.Get("Authorization"), r.Header.Get("X-GitHub-Api-Version"), r.Header.Get("Accept")
		if r.URL.Path == "/second" {
			w.Header().Set("Location", "http://127.0.0.1/final")
			w.WriteHeader(http.StatusFound)
		} else if r.URL.Path == "/big" {
			fmt.Fprint(w, "123456")
		} else {
			fmt.Fprint(w, "log line")
		}
	}))
	t.Cleanup(srv.Close)
	redir := func(loc string) *Client {
		return serve(t, map[string][]answer{root + "/actions/jobs/11/logs": {{code: 302, header: map[string]string{"Location": loc}}}})
	}
	if got, err := redir(srv.URL+"/ok?"+signed).Log(t.Context(), repo, forge.Job{ID: 11, Attempt: 1}, 100); err != nil || got != "log line" || sawAuth != "" || sawVer != "" || sawAccept != "" {
		t.Fatalf("got=%q err=%v auth=%q ver=%q accept=%q", got, err, sawAuth, sawVer, sawAccept)
	}
	if _, err := redir(srv.URL+"/big?"+signed).Log(t.Context(), repo, forge.Job{ID: 11, Attempt: 1}, 5); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("too large: %v", err)
	}
	for loc, want := range map[string]error{
		"http://foo.blob.core.windows.net/log?" + signed: forge.ErrInvalid, "https://evil.example/log?" + signed: forge.ErrInvalid,
		"https://127.0.0.1/log?" + signed: forge.ErrInvalid, "https://user:pass@foo.blob.core.windows.net/log?" + signed: forge.ErrInvalid,
		srv.URL + "/second?" + signed: forge.ErrUnavailable,
	} {
		if _, err := redir(loc).Log(t.Context(), repo, forge.Job{ID: 11, Attempt: 1}, 100); !errors.Is(err, want) || strings.Contains(err.Error(), signed) || strings.Contains(err.Error(), "evil.example") {
			t.Errorf("%s: err=%v, want %v without URL/sig", loc, err, want)
		}
	}
	for raw, want := range map[string]bool{
		"https://acct.blob.core.windows.net/x": true, "https://run.actions.githubusercontent.com/x": true, "https://raw.githubusercontent.com/x": true, "https://codeload.github.com/x": true,
		"http://127.0.0.1/x": false, "http://localhost/x": false, "https://github.com/x": false, "https://acct.blob.core.windows.net./x": false, "https://192.0.2.1/x": false,
	} {
		if b, _ := url.Parse(apiAddress); func() bool { u, _ := url.Parse(raw); return allowedLogURL(b, u) }() != want {
			t.Errorf("allowedLogURL(%s)!=%v", raw, want)
		}
	}
}
