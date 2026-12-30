package forgejo

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

const (
	marker = forgetest.ReadToken
	sha    = forgetest.Commit
)

func serve(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	c, err := New(server.URL+"/sub", marker)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// check also makes sure that the error shows no secret, address or server text.
func check(t *testing.T, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Errorf("error %v, want %v", err, want)
	}
	if err != nil && slices.ContainsFunc([]string{marker, writeMarker, forgetest.Text, "127.0.0.1"},
		func(secret string) bool { return strings.Contains(err.Error(), secret) }) {
		t.Errorf("error shows too much: %v", err)
	}
}

const row = `{"id":1,"context":"a","status":"success","description":"","target_url":"","creator":null}`

func rows(ids ...int) string {
	var list []string
	for _, id := range ids {
		list = append(list, strings.Replace(row, `"id":1`, fmt.Sprintf(`"id":%d`, id), 1))
	}
	return "[" + strings.Join(list, ",") + "]"
}

func TestNew(t *testing.T) {
	for _, base := range []string{"https://forge.example", "https://forge.example/git/", "http://127.0.0.2:3000", "http://[::1]:3000", "http://localhost"} {
		if _, err := New(base, "t"); err != nil {
			t.Errorf("%s: %v", base, err)
		}
	}
	for _, base := range []string{"http://forge.example", "http://192.0.2.1", "ftp://localhost", "forge.example", "https://",
		"https://u:synthetic-marker@forge.example", "https://forge.example?synthetic-marker", "https://forge.example?",
		"https://forge.example#", "https://forge.example/%synthetic-marker"} {
		if _, err := New(base, "t"); err == nil || strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "forge.example") {
			t.Errorf("%s: %v", base, err)
		}
	}
	for _, secret := range []string{"", "a b", "a\n"} {
		if _, err := New("https://forge.example", secret); err == nil {
			t.Errorf("token %q accepted", secret)
		}
	}
}

func TestPull(t *testing.T) {
	good := `{"number":7,"state":"open","merged":false,"draft":true,"head":{"sha":"` + sha + `"},"base":{"ref":"main"},"more":1}`
	var body string
	at := func(commit string) string {
		return `[{"ref":"refs/pull/7/head","object":{"sha":"` + commit + `"}}]`
	}
	refs := at(sha)
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sub/api/v1/repos/o/r.x/git/refs/pull/7/head" {
			io.WriteString(w, refs)
			return
		}
		if r.URL.Path != "/sub/api/v1/repos/o/r.x/pulls/7" || r.Header.Get("Authorization") != "token "+marker ||
			r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
			w.WriteHeader(http.StatusTeapot)
		}
		io.WriteString(w, body)
	})
	for _, change := range [][2]string{
		{`"merged":false`, `"merged":true`},
		{`"open"`, `"other"`},
		{`"number":7`, `"number":8`},
		{`"merged":false,`, ``},
		{`"merged":false`, `"merged":null`},
		{`"draft":true,`, ``},
		{`"draft":true`, `"draft":null`},
		{`"merged":false`, `"merged":"false"`},
		{`"number":7`, `"number":7,"number":7`},
		{sha, sha[:39]},
		{`"main"`, `""`},
		{good, `null`},
		{`"more":1}`, `"more":1}x`},
	} {
		body = strings.Replace(good, change[0], change[1], 1)
		_, err := c.Pull(t.Context(), "o/r.x", 7)
		check(t, err, forge.ErrInvalid)
	}
	// Only true says that there is no conflict.
	for value, want := range map[string]string{"true": forge.ConflictNone, "false": forge.ConflictUnknown, "null": forge.ConflictUnknown} {
		body = strings.Replace(good, `"more":1`, `"mergeable":`+value+`,"updated_at":"2030-01-02T04:04:05+01:00"`, 1)
		got, err := c.Pull(t.Context(), "o/r.x", 7)
		if err != nil || got.Conflict != want || !got.Changed.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
			t.Errorf("%s: %+v, %v", value, got, err)
		}
	}
	// Without the ref at the head, the facts can be those of an older head.
	body = strings.Replace(good, `"more":1`, `"mergeable":true,"updated_at":"2030-01-02T03:04:05Z"`, 1)
	for _, refs = range []string{at(strings.Repeat("b", 40)), strings.Replace(at(sha), "head", "header", 1), `[]`, `{}`, `x`} {
		got, err := c.Pull(t.Context(), "o/r.x", 7)
		if err != nil || got.Conflict != forge.ConflictUnknown || !got.Changed.IsZero() {
			t.Errorf("ref %s: %+v, %v", refs, got, err)
		}
	}
	// The ref is read first: a push that Forgejo handles between the two reads
	// does not prove the facts of the pull request.
	moving := at(strings.Repeat("b", 40))
	moved := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/head") {
			io.WriteString(w, moving)
			return
		}
		moving = at(sha)
		io.WriteString(w, body)
	})
	if got, err := moved.Pull(t.Context(), "o/r.x", 7); err != nil || got.Conflict != forge.ConflictUnknown {
		t.Errorf("late ref: %+v, %v", got, err)
	}
	refs = at(sha)
	sha256 := strings.Repeat("a", 64)
	body = strings.Replace(good, sha, sha256, 1)
	if got, err := c.Pull(t.Context(), "o/r.x", 7); err != nil || got.Head != sha256 {
		t.Errorf("SHA-256: %+v, %v", got, err)
	}
	for _, repo := range []string{"o", "o/r/x", "o/..", "./r", "o/r?x", "o/%2e", "/r"} {
		if _, err := c.Pull(t.Context(), repo, 7); err == nil || errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: %v", repo, err)
		}
	}
	for _, commit := range []string{"main", sha[:39], sha + "a", strings.ToUpper(sha)} {
		if _, err := c.Statuses(t.Context(), "o/r", commit); err == nil || errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: %v", commit, err)
		}
	}
	t.Run("ended pull request uses pull ref", func(t *testing.T) {
		end := strings.Repeat("e", 40)
		updated := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
		pullJSON := func(state string, merged bool, headRef, headSHA string) string {
			return fmt.Sprintf(`{"number":7,"state":%q,"merged":%t,"draft":false,"mergeable":true,"updated_at":"2030-01-02T03:04:05Z","head":{"ref":%q,"sha":%q},"base":{"ref":"main"}}`,
				state, merged, headRef, headSHA)
		}
		var prBody, refBody string
		prStatus, refStatus := http.StatusOK, http.StatusOK
		srv := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/sub/api/v1/repos/o/r.x/git/refs/pull/7/head" {
				w.WriteHeader(refStatus)
				io.WriteString(w, refBody)
				return
			}
			if r.URL.Path != "/sub/api/v1/repos/o/r.x/pulls/7" {
				w.WriteHeader(http.StatusTeapot)
				return
			}
			w.WriteHeader(prStatus)
			io.WriteString(w, prBody)
		})
		for _, tc := range []struct {
			name      string
			state     string
			merged    bool
			headRef   string
			headSHA   string
			prStatus  int
			refStatus int
			refBody   string
			want      forge.Pull
			wantErr   error
			notErr    error
		}{
			{
				name: "closed branch moved", state: "closed", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: at(end),
				want: forge.Pull{Number: 7, Head: end, Base: "main", State: contract.StateClosed},
			},
			{
				name: "merged branch moved", state: "closed", merged: true,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: at(end),
				want: forge.Pull{Number: 7, Head: end, Base: "main", State: contract.StateMerged},
			},
			{
				name: "closed branch deleted", state: "closed", merged: false,
				headRef: "refs/pull/7/head", headSHA: end, refStatus: http.StatusOK, refBody: at(end),
				want: forge.Pull{Number: 7, Head: end, Base: "main", State: contract.StateClosed, Conflict: forge.ConflictNone, Changed: updated},
			},
			{
				name: "merged branch deleted", state: "closed", merged: true,
				headRef: "refs/pull/7/head", headSHA: end, refStatus: http.StatusOK, refBody: at(end),
				want: forge.Pull{Number: 7, Head: end, Base: "main", State: contract.StateMerged, Conflict: forge.ConflictNone, Changed: updated},
			},
			{
				name: "closed missing ref", state: "closed", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusNotFound, refBody: `{}`,
				wantErr: forge.ErrInvalid, notErr: forge.ErrNotFound,
			},
			{
				name: "merged unavailable ref", state: "closed", merged: true,
				headRef: "topic", headSHA: sha, refStatus: http.StatusInternalServerError, refBody: ``,
				wantErr: forge.ErrUnavailable,
			},
			{
				name: "closed deleted branch missing ref", state: "closed", merged: false,
				headRef: "refs/pull/7/head", headSHA: end, refStatus: http.StatusNotFound, refBody: `{}`,
				wantErr: forge.ErrInvalid, notErr: forge.ErrNotFound,
			},
			{
				name: "missing pull request and ref", state: "closed", merged: false,
				headRef: "topic", headSHA: sha, prStatus: http.StatusNotFound, refStatus: http.StatusNotFound, refBody: `{}`,
				wantErr: forge.ErrNotFound,
			},
			{
				name: "closed empty ref list", state: "closed", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: `[]`,
				wantErr: forge.ErrInvalid,
			},
			{
				name: "merged malformed ref object", state: "closed", merged: true,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: `{}`,
				wantErr: forge.ErrInvalid,
			},
			{
				name: "closed wrong ref name", state: "closed", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: strings.Replace(at(end), "head", "header", 1),
				wantErr: forge.ErrInvalid,
			},
			{
				name: "merged invalid ref json", state: "closed", merged: true,
				headRef: "topic", headSHA: sha, refStatus: http.StatusOK, refBody: `x`,
				wantErr: forge.ErrInvalid,
			},
			{
				name: "open missing ref", state: "open", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusNotFound, refBody: `{}`,
				want: forge.Pull{Number: 7, Head: sha, Base: "main", State: contract.StateOpen},
			},
			{
				name: "open unavailable ref", state: "open", merged: false,
				headRef: "topic", headSHA: sha, refStatus: http.StatusInternalServerError, refBody: ``,
				want: forge.Pull{Number: 7, Head: sha, Base: "main", State: contract.StateOpen},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				prBody = pullJSON(tc.state, tc.merged, tc.headRef, tc.headSHA)
				prStatus = tc.prStatus
				if prStatus == 0 {
					prStatus = http.StatusOK
				}
				refStatus = tc.refStatus
				refBody = tc.refBody
				got, err := srv.Pull(t.Context(), "o/r.x", 7)
				if tc.wantErr != nil {
					check(t, err, tc.wantErr)
					if tc.notErr != nil && errors.Is(err, tc.notErr) {
						t.Errorf("error %v must not match %v", err, tc.notErr)
					}
					if got != (forge.Pull{}) {
						t.Errorf("got %+v on error, want zero Pull", got)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if got != tc.want {
					t.Errorf("got %+v, want %+v", got, tc.want)
				}
			})
		}
	})
}

func TestPullStopsOnRateLimitAndForbidden(t *testing.T) {
	for _, tc := range []struct {
		code int
		want error
	}{
		{http.StatusTooManyRequests, forge.ErrRateLimited},
		{http.StatusForbidden, forge.ErrNotPermitted},
	} {
		var paths []string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			paths = append(paths, r.URL.Path)
			w.WriteHeader(tc.code)
		})
		_, err := c.Pull(t.Context(), "o/r", 7)
		check(t, err, tc.want)
		if !slices.Equal(paths, []string{"/sub/api/v1/repos/o/r/git/refs/pull/7/head"}) {
			t.Errorf("HTTP %d: paths %v", tc.code, paths)
		}
	}
}

func TestErrorClasses(t *testing.T) {
	var code int
	var retryAfter string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/"+marker)
		if retryAfter != "" {
			w.Header().Set("Retry-After", retryAfter)
		}
		w.WriteHeader(code)
		io.WriteString(w, marker)
	})
	for status, want := range map[int]error{
		401: forge.ErrUnauthorized, 429: forge.ErrRateLimited, 503: forge.ErrUnavailable, 302: forge.ErrUnavailable,
		201: forge.ErrInvalid, 400: forge.ErrInvalid, 200: forge.ErrInvalid,
	} {
		code, retryAfter = status, ""
		_, err := c.Pull(t.Context(), "o/r", 1)
		check(t, err, want)
		if status == 401 {
			check(t, err, forge.ErrNotPermitted)
		}
		_, err = c.Statuses(t.Context(), "o/r", sha)
		check(t, err, want)
		if status == 401 {
			check(t, err, forge.ErrNotPermitted)
		}
	}
	code, retryAfter = http.StatusForbidden, ""
	_, err := c.Pull(t.Context(), "o/r", 1)
	check(t, err, forge.ErrNotPermitted)
	if errors.Is(err, forge.ErrUnauthorized) || errors.Is(err, forge.ErrRateLimited) {
		t.Errorf("plain 403 misclassified: %v", err)
	}
	code, retryAfter = http.StatusForbidden, "60"
	_, err = c.Pull(t.Context(), "o/r", 1)
	check(t, err, forge.ErrRateLimited)
	if errors.Is(err, forge.ErrNotPermitted) {
		t.Errorf("Retry-After 403 misclassified as ErrNotPermitted: %v", err)
	}
}

func TestLimits(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "0")
		io.WriteString(w, "[]"+strings.Repeat(" ", maxBody-1))
	})
	_, err := c.Statuses(t.Context(), "o/r", sha)
	check(t, err, forge.ErrTooLarge)
	check(t, err, forge.ErrInvalid)

	release := make(chan struct{})
	c = serve(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	c.http.Timeout = 20 * time.Millisecond
	_, err = c.Pull(t.Context(), "o/r", 1)
	check(t, err, forge.ErrUnavailable)
	if errors.Is(err, context.DeadlineExceeded) {
		t.Error("the request limit looks like the deadline of the caller")
	}
}

func TestPaging(t *testing.T) {
	type page struct{ count, body string }
	moved := page{"3", rows(2, 3)} // An id that was already read.
	first := page{"3", rows(1, 2)}
	last := page{"3", rows(3)}
	for name, test := range map[string]struct {
		pages []page // one for each request; the last one repeats
		ids   int
		calls int
		want  error
	}{
		"then settles":  {[]page{first, moved, first, last}, 3, 4, nil},
		"keeps moving":  {[]page{first, moved, first, moved, first, moved}, 0, 6, forge.ErrUnavailable},
		"count shrinks": {[]page{{"4", rows(1, 2)}, {"3", rows(3)}, first, last}, 3, 4, nil},
		"count grows":   {[]page{first, {"4", rows(3)}, {"4", rows(4)}}, 4, 3, nil},
		"grows to over": {[]page{first, {strconv.Itoa(maxRows + 1), rows(3)}}, 0, 2, forge.ErrInvalid},
		"descending":    {[]page{{"2", rows(2, 1)}}, 0, 3, forge.ErrUnavailable},
		"too many rows": {[]page{{"1", rows(1, 2)}}, 0, 3, forge.ErrUnavailable},
		"no count":      {[]page{{"", "[]"}}, 0, 1, forge.ErrInvalid},
		"bad count":     {[]page{{"-1", "[]"}}, 0, 1, forge.ErrInvalid},
		"over bound":    {[]page{{strconv.Itoa(maxRows + 1), "[]"}}, 0, 1, forge.ErrInvalid},
	} {
		t.Run(name, func(t *testing.T) {
			calls, next := 0, 1
			c := serve(t, func(w http.ResponseWriter, r *http.Request) {
				p := test.pages[min(calls, len(test.pages)-1)]
				calls++
				// A read starts again at page 1.
				if n := r.URL.Query().Get("page"); n == "1" {
					next = 1
				} else if n != strconv.Itoa(next) {
					w.WriteHeader(http.StatusTeapot)
				}
				next++
				if r.URL.Query().Get("sort") != "highestindex" || r.URL.Query().Get("limit") != "50" {
					w.WriteHeader(http.StatusTeapot)
				}
				w.Header().Set("X-Total-Count", p.count)
				io.WriteString(w, p.body)
			})
			got, err := c.Statuses(t.Context(), "o/r", sha)
			check(t, err, test.want)
			if len(got) != test.ids || calls != test.calls {
				t.Errorf("%d rows after %d requests", len(got), calls)
			}
		})
	}
}

// A row without one of its members is an error, not a guess.
func TestRow(t *testing.T) {
	var body string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "1")
		io.WriteString(w, "["+body+"]")
	})
	for _, member := range []string{`"id":1,`, `"context":"a",`, `"status":"success",`, `"description":"",`, `"target_url":"",`, `,"creator":null`} {
		body = strings.Replace(row, member, "", 1)
		_, err := c.Statuses(t.Context(), "o/r", sha)
		check(t, err, forge.ErrInvalid)
	}
}

// Every captured list of statuses must decode.
func TestCaptured(t *testing.T) {
	const file = "v17-cases.json"
	raw, err := os.ReadFile("testdata/" + file)
	if err != nil {
		t.Fatal(err)
	}
	var replies []struct {
		Request string         `json:"request"`
		Body    jsontext.Value `json:"body"`
	}
	if err := json.Unmarshal(raw, &replies); err != nil {
		t.Fatal(err)
	}
	var skip, posted bool
	for _, reply := range replies {
		if !strings.Contains(reply.Request, "/statuses/") {
			continue
		}
		var sent []map[string]any
		if err := json.Unmarshal(reply.Body, &sent); err != nil {
			t.Fatal(err)
		}
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(sent)))
			w.Write(reply.Body)
		})
		got, err := c.Statuses(t.Context(), "o/r", sha)
		if err != nil || len(got) != len(sent) {
			t.Fatalf("%s: %s: %d rows, %v", file, reply.Request, len(got), err)
		}
		for i, s := range got {
			conclusion, _ := conclude(sent[i]["status"].(string), sent[i]["description"].(string))
			want := forge.Status{ID: int64(sent[i]["id"].(float64)), Name: sent[i]["context"].(string), Conclusion: conclusion}
			// Only an entry of Actions has a link.
			if sent[i]["creator"] == nil {
				want.Link = sent[i]["target_url"].(string)
			}
			if !reflect.DeepEqual(s, want) {
				t.Errorf("%s: %+v, want %+v", file, s, want)
			}
			skip = skip || s.Conclusion == contract.ConclusionSkipped && sent[i]["creator"] == nil
			posted = posted || sent[i]["creator"] != nil
		}
	}
	if !skip || !posted {
		t.Errorf("%s: a skipped job or an entry of a program is missing", file)
	}
}

const reviewRow = `{"id":1,"state":"COMMENT","commit_id":"","dismissed":false,"body":"","comments_count":0}`

func TestReviews(t *testing.T) {
	var allRows []string
	var count string
	var pageHook func(page int, w http.ResponseWriter) bool
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/sub/api/v1/repos/o/r/pulls/7/reviews" || q.Get("limit") != "50" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		page, err := strconv.Atoi(q.Get("page"))
		if err != nil || page < 1 {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		if pageHook != nil && pageHook(page, w) {
			return
		}
		w.Header().Set("X-Total-Count", count)
		from := (page - 1) * pageSize
		if from >= len(allRows) {
			io.WriteString(w, "[]")
			return
		}
		end := min(from+pageSize, len(allRows))
		io.WriteString(w, "["+strings.Join(allRows[from:end], ",")+"]")
	})
	// More rows than a page has.
	var rows []string
	var want []forge.Review
	for id := 1; id <= 60; id++ {
		rows = append(rows, strings.Replace(reviewRow, `"id":1`, `"id":`+strconv.Itoa(id), 1))
		want = append(want, forge.Review{ID: int64(id), State: forge.ReviewComment})
	}
	// Every state. A draft counts for the whole list and then stays in the
	// driver.
	for i, state := range []string{"APPROVED", "PENDING", "REQUEST_CHANGES", "REQUEST_REVIEW"} {
		row := strings.Replace(reviewRow, `"id":1`, `"id":`+strconv.Itoa(61+i), 1)
		rows = append(rows, strings.Replace(row, "COMMENT", state, 1))
	}
	// A user, a deleted user and a team.
	rows[60] = strings.Replace(rows[60], `{`, `{"user":{"id":5},`, 1)
	rows[62] = strings.Replace(rows[62], `{`, `{"user":{"id":-1},`, 1)
	rows[63] = strings.Replace(rows[63], `{`, `{"user":null,`, 1)
	want = append(want, forge.Review{ID: 61, State: forge.ReviewApproved, Author: 5},
		forge.Review{ID: 63, State: forge.ReviewChangesRequested},
		forge.Review{ID: 64, State: forge.ReviewRequested})
	allRows, count = rows, "64"
	got, err := c.Reviews(t.Context(), "o/r", 7)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
	for name, test := range map[string]struct {
		rows    []string
		count   string
		wantErr error
	}{
		"a row too many":     {[]string{reviewRow}, "0", forge.ErrUnavailable},
		"no count":           {nil, "", forge.ErrInvalid},
		"hidden draft":       {[]string{reviewRow}, "2", forge.ErrUnavailable},
		"duplicate on page":  {[]string{reviewRow, reviewRow}, "2", forge.ErrInvalid},
		"count over maxRows": {nil, strconv.Itoa(maxRows + 1), forge.ErrTooLarge},
	} {
		allRows, count = test.rows, test.count
		got, err := c.Reviews(t.Context(), "o/r", 7)
		check(t, err, test.wantErr)
		if got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	// Shifting count across pages restarts and succeeds once stable.
	attempts := 0
	allRows, count = rows, "64"
	pageHook = func(page int, w http.ResponseWriter) bool {
		if page == 2 && attempts == 0 {
			attempts++
			w.Header().Set("X-Total-Count", "65")
			io.WriteString(w, "["+strings.Join(rows[50:], ",")+"]")
			return true
		}
		return false
	}
	if got, err := c.Reviews(t.Context(), "o/r", 7); err != nil || !reflect.DeepEqual(got, want) || attempts != 1 {
		t.Errorf("restart: attempts=%d err=%v len=%d", attempts, err, len(got))
	}
	// Same-count replacement (REQUEST_REVIEW id=5 deleted, COMMENT id=61 added
	// between page 1 and page 2 so id=51 shifts onto page 1 while total stays 60)
	// is detected by the page-1 consistency re-read and retried cleanly.
	makeReview := func(id int, state string) string {
		r := strings.Replace(reviewRow, `"id":1`, `"id":`+strconv.Itoa(id), 1)
		return strings.Replace(r, "COMMENT", state, 1)
	}
	var beforeRepl, afterRepl []string
	var wantAfter []forge.Review
	for id := 1; id <= 60; id++ {
		st, fst := "COMMENT", forge.ReviewComment
		if id == 5 {
			st = "REQUEST_REVIEW"
		}
		beforeRepl = append(beforeRepl, makeReview(id, st))
		if id != 5 {
			afterRepl = append(afterRepl, makeReview(id, st))
			wantAfter = append(wantAfter, forge.Review{ID: int64(id), State: fst})
		}
	}
	afterRepl = append(afterRepl, makeReview(61, "COMMENT"))
	wantAfter = append(wantAfter, forge.Review{ID: 61, State: forge.ReviewComment})
	var step int
	count = "60"
	pageHook = func(page int, w http.ResponseWriter) bool {
		step++
		w.Header().Set("X-Total-Count", "60")
		src := afterRepl
		if step == 1 {
			src = beforeRepl // initial page 1 includes id=5 and omits id=51 on page 2 later
		}
		from := (page - 1) * pageSize
		if from >= len(src) {
			io.WriteString(w, "[]")
			return true
		}
		io.WriteString(w, "["+strings.Join(src[from:min(from+pageSize, len(src))], ",")+"]")
		return true
	}
	if got, err := c.Reviews(t.Context(), "o/r", 7); err != nil || !reflect.DeepEqual(got, wantAfter) || step != 6 {
		t.Errorf("same_count_replacement: step=%d len=%d err=%v", step, len(got), err)
	}
	// Persistent same-count replacement fails closed with ErrUnavailable.
	toggle := 0
	pageHook = func(page int, w http.ResponseWriter) bool {
		w.Header().Set("X-Total-Count", "60")
		src := beforeRepl
		if toggle%2 == 1 {
			src = afterRepl
		}
		if page == 1 {
			toggle++
		}
		from := (page - 1) * pageSize
		if from >= len(src) {
			io.WriteString(w, "[]")
			return true
		}
		io.WriteString(w, "["+strings.Join(src[from:min(from+pageSize, len(src))], ",")+"]")
		return true
	}
	_, err = c.Reviews(t.Context(), "o/r", 7)
	check(t, err, forge.ErrUnavailable)
	// In-place dismissal on page 1 between page reads is caught by the full
	// snapshot comparison and retried.
	var beforeDismiss, afterDismiss []string
	for id := 1; id <= 55; id++ {
		r := makeReview(id, "REQUEST_CHANGES")
		beforeDismiss = append(beforeDismiss, r)
		if id == 1 {
			r = strings.Replace(r, `"dismissed":false`, `"dismissed":true`, 1)
		}
		afterDismiss = append(afterDismiss, r)
	}
	dCalls := 0
	pageHook = func(page int, w http.ResponseWriter) bool {
		dCalls++
		w.Header().Set("X-Total-Count", "55")
		src := afterDismiss
		if dCalls == 1 {
			src = beforeDismiss
		}
		from := (page - 1) * pageSize
		io.WriteString(w, "["+strings.Join(src[from:min(from+pageSize, len(src))], ",")+"]")
		return true
	}
	got, err = c.Reviews(t.Context(), "o/r", 7)
	if err != nil || len(got) != 55 || !got[0].Dismissed || dCalls != 6 {
		t.Errorf("dismissal_during_pagination: dCalls=%d len=%d dismissed=%v err=%v", dCalls, len(got), got[0].Dismissed, err)
	}
	// Oversized single page returns ErrTooLarge.
	pageHook = func(_ int, w http.ResponseWriter) bool {
		w.Header().Set("X-Total-Count", "1")
		io.WriteString(w, "[]"+strings.Repeat(" ", maxBody-1))
		return true
	}
	_, err = c.Reviews(t.Context(), "o/r", 7)
	check(t, err, forge.ErrTooLarge)
	check(t, err, forge.ErrInvalid)
	pageHook = nil
	for _, change := range [][2]string{
		{`"id":1,`, ``}, {`"state":"COMMENT",`, ``}, {`"commit_id":"",`, ``},
		{`"dismissed":false,`, ``}, {`"body":"",`, ``}, {`,"comments_count":0`, ``}, {`:0}`, `:-1}`},
	} {
		allRows, count = []string{strings.Replace(reviewRow, change[0], change[1], 1)}, "1"
		_, err := c.Reviews(t.Context(), "o/r", 7)
		check(t, err, forge.ErrInvalid)
	}
	if _, err := c.Reviews(t.Context(), "o/r", 0); err == nil {
		t.Error("number 0 accepted")
	}
}

// Every captured list of reviews must decode. The capture left out the members
// body and comments_count, so this test adds them.
func TestCapturedReviews(t *testing.T) {
	raw, err := os.ReadFile("testdata/v15-reviews.json")
	if err != nil {
		t.Fatal(err)
	}
	var replies []struct {
		Request string         `json:"request"`
		Body    jsontext.Value `json:"body"`
	}
	if err := json.Unmarshal(raw, &replies); err != nil {
		t.Fatal(err)
	}
	lists := 0
	for _, reply := range replies {
		if !strings.Contains(reply.Request, "/reviews") {
			continue
		}
		var sent []map[string]any
		if err := json.Unmarshal(reply.Body, &sent); err != nil {
			t.Fatal(err)
		}
		kept := 0
		for _, row := range sent {
			row["body"], row["comments_count"] = "", 0
			if row["state"] != "PENDING" {
				kept++
			}
		}
		body, err := json.Marshal(sent)
		if err != nil {
			t.Fatal(err)
		}
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("X-Total-Count", strconv.Itoa(len(sent)))
			w.Write(body)
		})
		got, err := c.Reviews(t.Context(), "o/r", 11)
		if err != nil || len(got) != kept {
			t.Fatalf("%s: %d rows, %v", reply.Request, len(got), err)
		}
		lists++
	}
	if lists == 0 {
		t.Error("no list")
	}
}

// listed is one entry of the list of pull requests, by default a match.
func listed(n int, replace ...string) string {
	entry := fmt.Sprintf(`{"number":%d,"title":"T","body":"","state":"open","merged":false,"draft":false,`+
		`"head":{"label":"topic","ref":"topic","sha":"%s","repo":{"full_name":"O/r"}},`+
		`"base":{"label":"main","ref":"main","repo":{"full_name":"o/r"}}}`, n, sha)
	return strings.NewReplacer(replace...).Replace(entry)
}

func TestPulls(t *testing.T) {
	end := strings.Repeat("e", 40)
	var pages, counts []string
	var ref string
	var queries, refs int
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/sub/api/v1/repos/o/r/git/refs/pull/3/head" {
			refs++
			io.WriteString(w, ref)
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/sub/api/v1/repos/o/r/pulls" || q.Get("state") != "all" || q.Get("head") != "topic" || q.Get("limit") != "50" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		n, _ := strconv.Atoi(q.Get("page"))
		w.Header().Set("X-Total-Count", counts[min(queries, len(counts)-1)])
		queries++
		if n > len(pages) {
			io.WriteString(w, "[]")
			return
		}
		io.WriteString(w, "["+pages[n-1]+"]")
	})
	read := func(want error, numbers ...int64) []forge.Pull {
		t.Helper()
		queries, refs = 0, 0
		got, err := c.Pulls(t.Context(), "o/r", "topic", "main")
		check(t, err, want)
		var all []int64
		for _, p := range got {
			all = append(all, p.Number)
		}
		if !reflect.DeepEqual(all, numbers) {
			t.Errorf("numbers %v, want %v", all, numbers)
		}
		return got
	}

	// Two pages, and a server that ignores the filter.
	pages = []string{
		listed(1) + "," + listed(2, `"label":"topic","ref":"topic"`, `"label":"other","ref":"other"`),
		strings.Join([]string{
			listed(4, `"O/r"`, `"fork/r"`),
			// Opened through refs/for: the label is a topic.
			listed(8, `"draft":false`, `"draft":false,"flow":1`, `"ref":"topic"`, `"ref":"refs/pull/8/head"`),
			listed(5, `{"full_name":"O/r"}`, `null`),
			listed(6, `"label":"main","ref":"main"`, `"label":"dev","ref":"dev"`),
			// The branch is deleted.
			listed(7, `"ref":"topic"`, `"ref":"refs/pull/7/head"`, `"open","merged":false`, `"closed","merged":true`),
		}, ","),
	}
	counts = []string{"7"}
	got := read(nil, 1, 7)
	// Without a base, the pull request into another branch counts too.
	all, err := c.Pulls(t.Context(), "o/r", "topic", "")
	if err != nil || len(all) != 3 || all[1].Number != 6 || all[1].Base != "dev" {
		t.Errorf("every base: %+v, %v", all, err)
	}
	if want := (forge.Pull{Number: 7, Head: sha, Base: "main", State: "merged", Title: "T"}); len(got) == 2 && got[1] != want || refs != 0 {
		t.Errorf("%+v, %d ref reads", got, refs)
	}

	// A closed one whose branch still exists shows the tip of the branch.
	pages, counts = []string{listed(3, `"open"`, `"closed"`)}, []string{"1"}
	// Forgejo answers every ref that starts with the name.
	ref = `[{"ref":"refs/pull/3/head2","object":{"sha":"` + sha + `"}},{"ref":"refs/pull/3/head","object":{"sha":"` + end + `"}}]`
	if got := read(nil, 3); len(got) == 1 && got[0].Head != end {
		t.Errorf("%+v", got)
	}
	for _, bad := range []string{`{"ref":"refs/pull/3/head"}`, `[]`, `null`, strings.Replace(ref, "/3/head\"", "/30/head\"", 1), strings.Replace(ref, end, "e", 1)} {
		ref = bad
		read(forge.ErrInvalid)
	}

	// The count moves once.
	pages, counts = []string{listed(1), listed(2)}, []string{"3", "2"}
	read(nil, 1, 2)
	// Pulls stays strict when the count grows between pages.
	pages, counts = []string{listed(1), listed(2)}, []string{"2", "3", "2", "2"}
	read(nil, 1, 2)
	if queries != 4 {
		t.Errorf("growing pulls count: %d queries, want 4", queries)
	}

	// No count, or one that is too large.
	for _, count := range []string{"", "10001"} {
		counts = []string{count}
		read(forge.ErrInvalid)
	}
	counts = []string{"1"}
	for _, bad := range []string{
		"null",
		listed(1, `"number":1,`, ``),
		listed(1, `"label":"topic","ref":"topic",`, ``),
		listed(1, `"label":"main","ref":"main"`, `"label":"main"`),
		listed(1, `,"repo":{"full_name":"o/r"}`, ``),
		listed(1, `"title":"T",`, ``),
		listed(1, `"body":""`, `"body":null`),
		listed(1, `"state":"open"`, `"state":"other"`),
		listed(1, sha, "e"),
	} {
		pages = []string{bad}
		read(forge.ErrInvalid)
	}
}

func TestPullsInto(t *testing.T) {
	var body, count string
	status := http.StatusOK
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/sub/api/v1/repos/o/r/pulls" || q.Get("state") != "open" || q.Get("base") != "main" ||
			q.Get("page") != "1" || q.Get("limit") != "50" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("X-Total-Count", count)
		w.WriteHeader(status)
		io.WriteString(w, body)
	})
	other := listed(2, `"label":"main","ref":"main"`, `"label":"dev","ref":"dev"`)
	// A head from a fork that is gone and one without a branch count too.
	fork := listed(3, `{"full_name":"O/r"}`, `null`)
	agit := listed(4, `"draft":false`, `"draft":false,"flow":1`)
	closed := listed(5, `"open"`, `"closed"`)
	for name, test := range map[string]struct {
		rows    []string
		count   string
		numbers []int64
		want    error
	}{
		"none": {nil, "0", nil, nil},
		// The server can ignore the filters.
		"some and others": {[]string{listed(1), other, fork, agit, closed}, "5", []int64{1, 3, 4}, nil},
		"only others":     {[]string{other}, "1", nil, nil},
		"over one page":   {[]string{listed(1)}, "2", nil, forge.ErrInvalid},
		"no count":        {nil, "", nil, forge.ErrInvalid},
		"null row":        {[]string{"null"}, "1", nil, forge.ErrInvalid},
		"no base":         {[]string{listed(1, `"label":"main","ref":"main"`, `"label":"main"`)}, "1", nil, forge.ErrInvalid},
		"bad entry":       {[]string{listed(1, sha, "e")}, "1", nil, forge.ErrInvalid},
	} {
		body, count = "["+strings.Join(test.rows, ",")+"]", test.count
		got, err := c.PullsInto(t.Context(), "o/r", "main")
		check(t, err, test.want)
		var numbers []int64
		for _, p := range got {
			numbers = append(numbers, p.Number)
		}
		if !slices.Equal(numbers, test.numbers) {
			t.Errorf("%s: numbers %v, want %v", name, numbers, test.numbers)
		}
	}
	body, count = "null", "0"
	_, err := c.PullsInto(t.Context(), "o/r", "main")
	check(t, err, forge.ErrInvalid)
	status = http.StatusInternalServerError
	_, err = c.PullsInto(t.Context(), "o/r", "main")
	check(t, err, forge.ErrUnavailable)
}
