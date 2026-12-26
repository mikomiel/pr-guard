package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	reviewList  = root + "/pulls/7/reviews"
	commentList = root + "/pulls/7/comments"
	requestList = root + "/pulls/7/requested_reviewers"
	noRequests  = `{"users":[],"teams":[]}`
)

// sheet is one page of a list that has no total.
type sheet struct {
	code int
	body string
	more bool // a page follows
}

// sheets serves the pages of each path in turn, and the last one stays. It
// checks that each request asks for the page after the one before, or page 1.
// The review requests have no pages, and none without an answer of their own.
func sheets(t *testing.T, answers map[string][]sheet) *Client {
	t.Helper()
	used, page := map[string]int{}, map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		list := answers[r.URL.Path]
		if r.URL.Path == requestList && list == nil {
			list = []sheet{{body: noRequests}}
		}
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+secret || len(list) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a := list[min(used[r.URL.Path], len(list)-1)]
		used[r.URL.Path]++
		page[r.URL.Path]++
		want := fmt.Sprintf("page=%d&per_page=100", page[r.URL.Path])
		if r.URL.Path == requestList {
			want = ""
		}
		if r.URL.RawQuery != want {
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

func TestReviews(t *testing.T) {
	client := sheets(t, map[string][]sheet{
		reviewList: {{body: rowsOf(reviewRow(1, "APPROVED", ""), reviewRow(2, "CHANGES_REQUESTED", "no"),
			reviewRow(3, "COMMENTED", ""), reviewRow(4, "DISMISSED", "old"), reviewRow(5, "PENDING", "draft"),
			strings.Replace(reviewRow(7, "APPROVED", ""), "{", `{"user":{"id":8,"login":"x"},`, 1),
			strings.Replace(reviewRow(8, "APPROVED", ""), "{", `{"user":null,`, 1),
			`{"id":6,"state":"COMMENTED","commit_id":null,"body":"gone"}`)}},
		commentList: {{body: rowsOf(lineRow(10, 3), lineRow(11, 3), lineRow(12, 5), lineRow(13, 2),
			`{"id":14,"pull_request_review_id":null}`)}},
		requestList: {{body: `{"users":[{"id":8,"login":"x"}],"teams":[{"id":3}]}`}},
	})
	got, err := client.Reviews(t.Context(), repo, 7)
	want := []forge.Review{
		{ID: 1, State: forge.ReviewApproved, Commit: head},
		{ID: 2, State: forge.ReviewChangesRequested, Commit: head, Body: "no", LineComments: 1},
		{ID: 3, State: forge.ReviewComment, Commit: head, LineComments: 2},
		{ID: 4, State: forge.ReviewComment, Commit: head, Dismissed: true, Body: "old"},
		{ID: 7, State: forge.ReviewApproved, Commit: head, Author: 8},
		{ID: 8, State: forge.ReviewApproved, Commit: head},
		{ID: 6, State: forge.ReviewComment, Body: "gone"},
		// A user and a team. A team has no ID of a user.
		{State: forge.ReviewRequested, Author: 8},
		{State: forge.ReviewRequested},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("%+v, %v", got, err)
	}
}

// A request that cannot be read whole is never no request.
func TestRequestErrors(t *testing.T) {
	for name, test := range map[string]struct {
		answer sheet
		want   error
	}{
		"forbidden":   {sheet{code: 403}, forge.ErrNotPermitted},
		"server":      {sheet{code: 502}, forge.ErrUnavailable},
		"no users":    {sheet{body: `{"teams":[]}`}, forge.ErrInvalid},
		"no teams":    {sheet{body: `{"users":[],"teams":null}`}, forge.ErrInvalid},
		"no user ID":  {sheet{body: `{"users":[{}],"teams":[]}`}, forge.ErrInvalid},
		"a next page": {sheet{body: noRequests, more: true}, forge.ErrInvalid},
	} {
		client := sheets(t, map[string][]sheet{reviewList: {{body: "[]"}}, commentList: {{body: "[]"}}, requestList: {test.answer}})
		if got, err := client.Reviews(t.Context(), repo, 7); !errors.Is(err, test.want) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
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

// A user who answers between two reads must not be in neither.
func TestRequestsFirst(t *testing.T) {
	var order []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		order = append(order, r.URL.Path)
		if r.URL.Path == requestList {
			fmt.Fprint(w, noRequests)
			return
		}
		fmt.Fprint(w, "[]")
	}))
	t.Cleanup(server.Close)
	client, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	if _, err := client.Reviews(t.Context(), repo, 7); err != nil || !slices.Equal(order, []string{requestList, reviewList, commentList}) {
		t.Errorf("%q, %v", order, err)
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
