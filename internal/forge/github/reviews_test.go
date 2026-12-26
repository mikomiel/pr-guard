package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	reviewList  = root + "/pulls/7/reviews"
	commentList = root + "/pulls/7/comments"
)

// sheet is one page of a list that has no total.
type sheet struct {
	code int
	body string
	more bool // a page follows
}

// sheets serves the pages of each path in turn, and the last one stays. It
// checks that each request asks for the page after the one before, or page 1.
func sheets(t *testing.T, answers map[string][]sheet) *Client {
	t.Helper()
	used, page := map[string]int{}, map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := answers[r.URL.Path]
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+secret || len(list) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a := list[min(used[r.URL.Path], len(list)-1)]
		used[r.URL.Path]++
		page[r.URL.Path]++
		if want := fmt.Sprintf("page=%d&per_page=100", page[r.URL.Path]); r.URL.RawQuery != want {
			t.Errorf("%s: query %s, want %s", r.URL.Path, r.URL.RawQuery, want)
		}
		if a.more {
			// The client must not follow the address of the link.
			w.Header().Set("Link", `<https://elsewhere.invalid/?page=9>; rel="next"`)
		} else {
			page[r.URL.Path] = 0
		}
		if a.code != 0 {
			w.WriteHeader(a.code)
		}
		fmt.Fprint(w, a.body)
	}))
	t.Cleanup(server.Close)
	client, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	return client
}

func reviewRow(id int, state, text string) string {
	return fmt.Sprintf(`{"id":%d,"state":%q,"commit_id":"%s","body":%q}`, id, state, head, text)
}

func rowsOf(rows ...string) string { return "[" + strings.Join(rows, ",") + "]" }

func lineRow(id, review int) string {
	return fmt.Sprintf(`{"id":%d,"pull_request_review_id":%d}`, id, review)
}

// Every list is read whole, or the answer is an error: never a shorter list.
func TestReviewsErrors(t *testing.T) {
	good := rowsOf(reviewRow(1, "COMMENTED", ""))
	for name, test := range map[string]struct {
		reviews, comments sheet
		want              error
	}{
		"comments forbidden":  {sheet{body: good}, sheet{code: 403}, forge.ErrNotPermitted},
		"no comment list":     {sheet{body: good}, sheet{body: "null"}, forge.ErrInvalid},
		"no ID":               {sheet{body: rowsOf(reviewRow(0, "COMMENTED", ""))}, sheet{body: "[]"}, forge.ErrInvalid},
		"no commit":           {sheet{body: `[{"id":1,"state":"COMMENTED","body":""}]`}, sheet{body: "[]"}, forge.ErrInvalid},
		"no body":             {sheet{body: `[{"id":1,"state":"COMMENTED","commit_id":null}]`}, sheet{body: "[]"}, forge.ErrInvalid},
		"a comment of no key": {sheet{body: good}, sheet{body: `[{"id":1}]`}, forge.ErrInvalid},
	} {
		client := sheets(t, map[string][]sheet{reviewList: {test.reviews}, commentList: {test.comments}})
		if got, err := client.Reviews(t.Context(), repo, 7); !errors.Is(err, test.want) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	if _, err := sheets(t, nil).Reviews(t.Context(), repo, 0); err == nil || errors.Is(err, forge.ErrNotFound) {
		t.Errorf("number 0 was sent: %v", err)
	}
}

func TestReviewPages(t *testing.T) {
	part := func(id int, more bool) sheet {
		return sheet{body: rowsOf(reviewRow(id, "COMMENTED", "")), more: more}
	}
	one, two, three := part(1, true), part(2, false), part(3, false)
	for name, test := range map[string]struct {
		pages []sheet
		want  string
	}{
		"two reads agree": {[]sheet{one, two, one, two}, "[1 2]"},
		// A pending review went away, so row 2 moved to page 1 unseen.
		"a row moved":              {[]sheet{one, three, part(2, true), three, part(2, true), three}, "[2 3]"},
		"a row twice":              {[]sheet{one, part(1, false), one, two, one, two}, "[1 2]"},
		"always a row twice":       {[]sheet{one, part(1, false), one, part(1, false), one, part(1, false)}, ""},
		"a list that keeps moving": {[]sheet{one, two, one, three, one, two}, ""},
	} {
		client := sheets(t, map[string][]sheet{reviewList: test.pages, commentList: {{body: "[]"}}})
		rows, err := client.Reviews(t.Context(), repo, 7)
		var ids []int64
		for _, row := range rows {
			ids = append(ids, row.ID)
		}
		if got := fmt.Sprint(ids); test.want != "" && (err != nil || got != test.want) ||
			test.want == "" && (!errors.Is(err, forge.ErrUnavailable) || rows != nil) {
			t.Errorf("%s: %s, %v", name, got, err)
		}
	}
}
