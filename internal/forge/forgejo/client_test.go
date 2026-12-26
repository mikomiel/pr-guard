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
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	marker = "synthetic-marker"
	sha    = "0123456789abcdef0123456789abcdef01234567"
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
	if err != nil && (strings.Contains(err.Error(), marker) || strings.Contains(err.Error(), "127.0.0.1")) {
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
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/sub/api/v1/repos/o/r.x/pulls/7" || r.Header.Get("Authorization") != "token "+marker ||
			r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
			w.WriteHeader(http.StatusTeapot)
		}
		io.WriteString(w, body)
	})
	for _, test := range []struct{ old, new, state string }{
		{"", "", "open"},
		{`"open"`, `"closed"`, "closed"},
		{`"open","merged":false`, `"closed","merged":true`, "merged"},
		{`"merged":false`, `"merged":true`, ""},
		{`"open"`, `"other"`, ""},
		{`"number":7`, `"number":8`, ""},
		{`"merged":false,`, ``, ""},
		{`"merged":false`, `"merged":null`, ""},
		{`"draft":true,`, ``, ""},
		{`"draft":true`, `"draft":null`, ""},
		{`"merged":false`, `"merged":"false"`, ""},
		{`"number":7`, `"number":7,"number":7`, ""},
		{sha, sha[:39], ""},
		{`"main"`, `""`, ""},
		{good, `null`, ""},
		{`"more":1}`, `"more":1}x`, ""},
	} {
		body = strings.Replace(good, test.old, test.new, 1)
		got, err := c.Pull(t.Context(), "o/r.x", 7)
		if test.state == "" {
			check(t, err, forge.ErrInvalid)
		} else if want := (forge.Pull{Number: 7, Head: sha, Base: "main", State: test.state, Draft: true}); err != nil || got != want {
			t.Errorf("%s: %+v, %v", body, got, err)
		}
	}
	for _, repo := range []string{"o", "o/r/x", "o/..", "./r", "o/r?x", "o/%2e", "/r"} {
		if _, err := c.Pull(t.Context(), repo, 7); err == nil || errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: %v", repo, err)
		}
	}
	for _, commit := range []string{"main", sha[:39], strings.ToUpper(sha)} {
		if _, err := c.Statuses(t.Context(), "o/r", commit); err == nil || errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: %v", commit, err)
		}
	}
}

func TestErrorClasses(t *testing.T) {
	var code int
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Location", "/"+marker)
		w.WriteHeader(code)
		io.WriteString(w, marker)
	})
	for status, want := range map[int]error{
		404: forge.ErrNotFound, 401: forge.ErrNotPermitted, 403: forge.ErrNotPermitted,
		429: forge.ErrUnavailable, 500: forge.ErrUnavailable, 503: forge.ErrUnavailable, 302: forge.ErrUnavailable,
		201: forge.ErrInvalid, 400: forge.ErrInvalid, 200: forge.ErrInvalid,
	} {
		code = status
		_, err := c.Pull(t.Context(), "o/r", 1)
		check(t, err, want)
		_, err = c.Statuses(t.Context(), "o/r", sha)
		check(t, err, want)
	}
}

func TestRedirect(t *testing.T) {
	second := serve(t, func(http.ResponseWriter, *http.Request) { t.Error("the second server got a request") })
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, second.base.String(), http.StatusTemporaryRedirect)
	})
	_, err := c.Pull(t.Context(), "o/r", 1)
	check(t, err, forge.ErrUnavailable)
}

func TestLimits(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Total-Count", "0")
		io.WriteString(w, "[]"+strings.Repeat(" ", maxBody-1))
	})
	_, err := c.Statuses(t.Context(), "o/r", sha)
	check(t, err, forge.ErrInvalid)

	release := make(chan struct{})
	c = serve(t, func(http.ResponseWriter, *http.Request) { <-release })
	t.Cleanup(func() { close(release) }) // Runs before the server closes.
	ctx, cancel := context.WithCancel(t.Context())
	time.AfterFunc(20*time.Millisecond, cancel)
	_, err = c.Pull(ctx, "o/r", 1)
	check(t, err, context.Canceled)
	ctx, cancel = context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	_, err = c.Pull(ctx, "o/r", 1)
	check(t, err, context.DeadlineExceeded)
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
		"small pages":   {[]page{first, last}, 3, 2, nil},
		"empty list":    {[]page{{"0", "[]"}}, 0, 1, nil},
		"then settles":  {[]page{first, moved, first, last}, 3, 4, nil},
		"keeps moving":  {[]page{first, moved, first, moved, first, moved}, 0, 6, forge.ErrUnavailable},
		"early empty":   {[]page{{"3", "[]"}}, 0, 3, forge.ErrUnavailable},
		"count changes": {[]page{first, {"4", rows(3)}, first, last}, 3, 4, nil},
		"descending":    {[]page{{"2", rows(2, 1)}}, 0, 3, forge.ErrUnavailable},
		"too many rows": {[]page{{"1", rows(1, 2)}}, 0, 3, forge.ErrUnavailable},
		"no count":      {[]page{{"", "[]"}}, 0, 1, forge.ErrInvalid},
		"bad count":     {[]page{{"-1", "[]"}}, 0, 1, forge.ErrInvalid},
		"over bound":    {[]page{{strconv.Itoa(maxRows + 1), "[]"}}, 0, 1, forge.ErrInvalid},
		"null list":     {[]page{{"0", "null"}}, 0, 1, forge.ErrInvalid},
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
			want := forge.Status{ID: int64(sent[i]["id"].(float64)), Name: sent[i]["context"].(string),
				Conclusion: conclude(sent[i]["status"].(string), sent[i]["description"].(string))}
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
	var body, count string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		// With a page, a row can move to a page that was read before.
		if r.URL.Path != "/sub/api/v1/repos/o/r/pulls/7/reviews" || r.URL.RawQuery != "" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		w.Header().Set("X-Total-Count", count)
		io.WriteString(w, body)
	})
	// More rows than a page has.
	var rows []string
	var want []forge.Review
	for id := 1; id <= 60; id++ {
		rows = append(rows, strings.Replace(reviewRow, `"id":1`, `"id":`+strconv.Itoa(id), 1))
		want = append(want, forge.Review{ID: int64(id), State: forge.ReviewComment})
	}
	// Every state, and two reviews that are not submitted. They count for the
	// whole list and then stay in the driver.
	for i, state := range []string{"APPROVED", "PENDING", "REQUEST_CHANGES", "REQUEST_REVIEW"} {
		row := strings.Replace(reviewRow, `"id":1`, `"id":`+strconv.Itoa(61+i), 1)
		rows = append(rows, strings.Replace(row, "COMMENT", state, 1))
	}
	want = append(want, forge.Review{ID: 61, State: forge.ReviewApproved},
		forge.Review{ID: 63, State: forge.ReviewChangesRequested})
	body, count = "["+strings.Join(rows, ",")+"]", "64"
	got, err := c.Reviews(t.Context(), "o/r", 7)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
	for name, test := range map[string]struct{ body, count string }{
		"a missing row":  {"[" + reviewRow + "]", "2"},
		"a row too many": {"[" + reviewRow + "]", "0"},
		"null":           {"null", "0"},
		"no count":       {"[]", ""},
	} {
		body, count = test.body, test.count
		got, err := c.Reviews(t.Context(), "o/r", 7)
		check(t, err, forge.ErrInvalid)
		if got != nil {
			t.Errorf("%s: %+v", name, got)
		}
	}
	for _, change := range [][2]string{
		{`"id":1,`, ``}, {`"state":"COMMENT",`, ``}, {`"COMMENT"`, `"OTHER"`}, {`"commit_id":"",`, ``},
		{`"dismissed":false,`, ``}, {`"body":"",`, ``}, {`,"comments_count":0`, ``}, {`:0}`, `:-1}`},
	} {
		body, count = "["+strings.Replace(reviewRow, change[0], change[1], 1)+"]", "1"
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
		submitted := 0
		for _, row := range sent {
			row["body"], row["comments_count"] = "", 0
			if row["state"] != "REQUEST_REVIEW" && row["state"] != "PENDING" {
				submitted++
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
		if err != nil || len(got) != submitted {
			t.Fatalf("%s: %d rows, %v", reply.Request, len(got), err)
		}
		lists++
	}
	if lists == 0 {
		t.Error("no list")
	}
}
