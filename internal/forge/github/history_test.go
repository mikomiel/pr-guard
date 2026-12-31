package github

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func ghLabelRow(id int, name string) string {
	return fmt.Sprintf(`{"id":%d,"name":%q}`, id, name)
}

func ghEventRow(id int, event, label string, actor string) string {
	row := fmt.Sprintf(`{"id":%d,"event":%q`, id, event)
	if label != "" {
		row += fmt.Sprintf(`,"label":{"name":%q}`, label)
	}
	if actor != "" {
		row += `,"actor":` + actor
	}
	return row + "}"
}

func ghCommentRow(id int, body, user string) string {
	return fmt.Sprintf(`{"id":%d,"body":%q,"user":%s}`, id, body, user)
}

func serveHistory(t *testing.T, answers map[string][]answer) *Client {
	t.Helper()
	used := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "Bearer "+secret ||
			r.Header.Get("X-GitHub-Api-Version") != apiVersion || r.Header.Get("User-Agent") != "pr-guard" {
			t.Errorf("request %s %s %v", r.Method, r.URL.Path, r.Header)
		}
		list := answers[r.URL.Path]
		if len(list) == 0 {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		a := list[min(used[r.URL.Path], len(list)-1)]
		used[r.URL.Path]++
		query := r.URL.Query()
		if a.page != "" && query.Get("page") != a.page {
			t.Errorf("%s: page %s, want %s", r.URL.Path, query.Get("page"), a.page)
		}
		query.Del("page")
		if query.Encode() != "per_page=100" {
			t.Errorf("%s: query %s, want per_page=100", r.URL.Path, query.Encode())
		}
		for key, value := range a.header {
			w.Header().Set(key, value)
		}
		if a.code != 0 {
			w.WriteHeader(a.code)
		}
		fmt.Fprint(w, a.body)
	}))
	t.Cleanup(server.Close)
	return testClient(t, server.URL)
}

func TestHistory(t *testing.T) {
	read := func(repoLabels, on, events, comments string) (forge.History, error) {
		c := serveHistory(t, map[string][]answer{
			root + "/labels":            one(repoLabels),
			root + "/issues/7/labels":   one(on),
			root + "/issues/7/events":   one(events),
			root + "/issues/7/comments": one(comments),
		})
		return c.History(t.Context(), repo, 7, "hold")
	}
	labels := "[" + ghLabelRow(5, "hold") + "," + ghLabelRow(6, "other") + "]"
	events := "[" + strings.Join([]string{
		ghEventRow(12, "unlabeled", "hold", `{"id":9}`),
		ghEventRow(10, "labeled", "hold", `{"id":4}`),
		ghEventRow(13, "labeled", "other", `null`),
		ghEventRow(14, "closed", "", `{"id":1}`),
		ghEventRow(11, "labeled", "hold", `null`),
	}, ",") + "]"
	comments := "[" + strings.Join([]string{
		ghCommentRow(22, "second", `null`),
		ghCommentRow(20, "first", `{"id":7}`),
	}, ",") + "]"
	want := forge.History{
		Present: true,
		Events: []forge.LabelEvent{
			{ID: 10, User: 4, Added: true},
			{ID: 11, User: 0, Added: true},
			{ID: 12, User: 9, Added: false},
		},
		Comments: []forge.Comment{
			{ID: 20, User: 7, Body: "first"},
			{ID: 22, User: 0, Body: "second"},
		},
	}
	got, err := read(labels, "["+ghLabelRow(5, "hold")+"]", events, comments)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("present=true: %+v, %v", got, err)
	}
	want.Present = false
	got, err = read(labels, "["+ghLabelRow(6, "other")+"]", events, comments)
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("present=false: %+v, %v", got, err)
	}
	if got, err := read(labels, "[]", "[]", "[]"); err != nil || !reflect.DeepEqual(got, forge.History{}) {
		t.Fatalf("empty: %+v, %v", got, err)
	}
	for name, unusable := range map[string]bool{
		"hold":        false,
		"status/hold": true,
		"50%":         true,
		".":           true,
		"..":          true,
	} {
		c := serveHistory(t, map[string][]answer{
			root + "/labels":            one("[" + ghLabelRow(5, name) + "]"),
			root + "/issues/7/labels":   one("[]"),
			root + "/issues/7/events":   one("[]"),
			root + "/issues/7/comments": one("[]"),
		})
		got, err := c.History(t.Context(), repo, 7, name)
		if err != nil || got.Unusable != unusable {
			t.Errorf("unusable %q: %+v, %v", name, got, err)
		}
	}
}

func TestHistoryRequestOrderAndValidation(t *testing.T) {
	var order []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := strings.TrimPrefix(r.URL.Path, root+"/")
		order = append(order, p)
		if p == "labels" {
			fmt.Fprint(w, "["+ghLabelRow(5, "hold")+"]")
			return
		}
		fmt.Fprint(w, "[]")
	}))
	t.Cleanup(srv.Close)
	c := testClient(t, srv.URL)
	if _, err := c.History(t.Context(), repo, 7, "hold"); err != nil {
		t.Fatal(err)
	}
	wantOrder := []string{"labels", "issues/7/labels", "issues/7/events", "issues/7/comments"}
	if !slices.Equal(order, wantOrder) {
		t.Fatalf("order=%v, want %v", order, wantOrder)
	}

	calls := 0
	noCallSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(noCallSrv.Close)
	nc := testClient(t, noCallSrv.URL)
	for _, tc := range []struct {
		repo   string
		number int64
		name   string
	}{
		{"bad", 7, "hold"},
		{"o.o/name", 7, "hold"},
		{repo, 0, "hold"},
		{repo, -1, "hold"},
		{repo, 7, ""},
	} {
		if _, err := nc.History(t.Context(), tc.repo, tc.number, tc.name); err == nil {
			t.Errorf("bad args %+v succeeded", tc)
		}
	}
	if calls != 0 {
		t.Fatalf("bad args sent %d HTTP requests", calls)
	}

	var missing forge.MissingLabel
	cMissing := serveHistory(t, map[string][]answer{root + "/labels": one("[" + ghLabelRow(6, "other") + "]")})
	if _, err := cMissing.History(t.Context(), repo, 7, "hold"); !errors.As(err, &missing) || missing.Name != "hold" {
		t.Fatalf("missing label: %v", err)
	}
	cDup := serveHistory(t, map[string][]answer{root + "/labels": one("[" + ghLabelRow(5, "hold") + "," + ghLabelRow(6, "hold") + "]")})
	if _, err := cDup.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrRefused) {
		t.Fatalf("duplicate label: %v", err)
	}
	c404 := serveHistory(t, map[string][]answer{
		root + "/labels":          one("[" + ghLabelRow(5, "hold") + "]"),
		root + "/issues/7/labels": {{code: http.StatusNotFound}},
	})
	if _, err := c404.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrNotFound) {
		t.Fatalf("404: %v", err)
	}
}

func TestHistoryMalformed(t *testing.T) {
	validLabels := "[" + ghLabelRow(5, "hold") + "]"
	for name, tc := range map[string]struct {
		on, events, comments string
	}{
		"null issue label":           {"[null]", "[]", "[]"},
		"issue label missing name":   {`[{"id":1}]`, "[]", "[]"},
		"null event":                 {"[]", "[null]", "[]"},
		"empty event":                {"[]", `[{"id":1,"event":""}]`, "[]"},
		"labeled without label":      {"[]", `[{"id":1,"event":"labeled","actor":{"id":4}}]`, "[]"},
		"labeled without label name": {"[]", `[{"id":1,"event":"labeled","label":{},"actor":{"id":4}}]`, "[]"},
		"labeled missing actor key":  {"[]", `[{"id":1,"event":"labeled","label":{"name":"hold"}}]`, "[]"},
		"labeled actor zero id":      {"[]", `[{"id":1,"event":"labeled","label":{"name":"hold"},"actor":{"id":0}}]`, "[]"},
		"labeled actor bad json":     {"[]", `[{"id":1,"event":"labeled","label":{"name":"hold"},"actor":"x"}]`, "[]"},
		"null comment":               {"[]", "[]", "[null]"},
		"comment missing body":       {"[]", "[]", `[{"id":1,"user":{"id":4}}]`},
		"comment missing user key":   {"[]", "[]", `[{"id":1,"body":"hi"}]`},
		"comment user zero id":       {"[]", "[]", `[{"id":1,"body":"hi","user":{"id":0}}]`},
		"comment user bad json":      {"[]", "[]", `[{"id":1,"body":"hi","user":"x"}]`},
	} {
		t.Run(name, func(t *testing.T) {
			c := serveHistory(t, map[string][]answer{
				root + "/labels":            one(validLabels),
				root + "/issues/7/labels":   one(tc.on),
				root + "/issues/7/events":   one(tc.events),
				root + "/issues/7/comments": one(tc.comments),
			})
			if _, err := c.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrInvalid) {
				t.Fatalf("got %v, want ErrInvalid", err)
			}
		})
	}
}

func TestHistoryPaginationAndLimits(t *testing.T) {
	const nextLink = `<https://elsewhere.invalid/?page=2>; rel="next"`
	next := map[string]string{"Link": nextLink}
	c := serveHistory(t, map[string][]answer{
		root + "/labels": one("[" + ghLabelRow(5, "hold") + "]"),
		root + "/issues/7/labels": {
			{page: "1", header: next, body: "[" + ghLabelRow(1, "a") + "]"},
			{page: "2", body: "[" + ghLabelRow(5, "hold") + "]"},
			{page: "1", header: next, body: "[" + ghLabelRow(1, "a") + "]"},
			{page: "2", body: "[" + ghLabelRow(5, "hold") + "]"},
		},
		root + "/issues/7/events": {
			{page: "1", header: next, body: "[" + ghEventRow(10, "labeled", "hold", `{"id":1}`) + "]"},
			{page: "2", body: "[" + ghEventRow(11, "unlabeled", "hold", `{"id":2}`) + "]"},
			{page: "1", header: next, body: "[" + ghEventRow(10, "labeled", "hold", `{"id":1}`) + "]"},
			{page: "2", body: "[" + ghEventRow(11, "unlabeled", "hold", `{"id":2}`) + "]"},
		},
		root + "/issues/7/comments": {
			{page: "1", header: next, body: "[" + ghCommentRow(20, "one", `{"id":3}`) + "]"},
			{page: "2", body: "[" + ghCommentRow(21, "two", `{"id":4}`) + "]"},
			{page: "1", header: next, body: "[" + ghCommentRow(20, "one", `{"id":3}`) + "]"},
			{page: "2", body: "[" + ghCommentRow(21, "two", `{"id":4}`) + "]"},
		},
	})
	got, err := c.History(t.Context(), repo, 7, "hold")
	want := forge.History{
		Present: true,
		Events: []forge.LabelEvent{
			{ID: 10, User: 1, Added: true},
			{ID: 11, User: 2, Added: false},
		},
		Comments: []forge.Comment{
			{ID: 20, User: 3, Body: "one"},
			{ID: 21, User: 4, Body: "two"},
		},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("paginated: %+v, %v", got, err)
	}

	cChanging := serveHistory(t, map[string][]answer{
		root + "/labels": one("[" + ghLabelRow(5, "hold") + "]"),
		root + "/issues/7/labels": {
			{page: "1", header: next, body: "[" + ghLabelRow(1, "a") + "]"},
			{page: "2", body: "[" + ghLabelRow(2, "b") + "]"},
			{page: "1", header: next, body: "[" + ghLabelRow(1, "a") + "]"},
			{page: "2", body: "[" + ghLabelRow(3, "c") + "]"},
			{page: "1", header: next, body: "[" + ghLabelRow(1, "a") + "]"},
			{page: "2", body: "[" + ghLabelRow(4, "d") + "]"},
		},
	})
	if _, err := cChanging.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrUnavailable) {
		t.Fatalf("changing list: %v", err)
	}

	cBigBody := serveHistory(t, map[string][]answer{
		root + "/labels":          one("[" + ghLabelRow(5, "hold") + "]"),
		root + "/issues/7/labels": one("[]" + strings.Repeat(" ", maxBody)),
	})
	if _, err := cBigBody.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("oversized body: %v", err)
	}

	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case root + "/labels":
			fmt.Fprint(w, "["+ghLabelRow(5, "hold")+"]")
		case root + "/issues/7/labels":
			page, _ := strconv.Atoi(r.URL.Query().Get("page"))
			var rows []string
			start := (page - 1) * pageSize
			count := pageSize
			if start+count > maxRows+1 {
				count = maxRows + 1 - start
			} else {
				w.Header().Set("Link", nextLink)
			}
			for i := range count {
				rows = append(rows, ghLabelRow(start+i+1, "x"))
			}
			fmt.Fprint(w, "["+strings.Join(rows, ",")+"]")
		default:
			fmt.Fprint(w, "[]")
		}
	}))
	t.Cleanup(srv.Close)
	cBigRows := testClient(t, srv.URL)
	if _, err := cBigRows.History(t.Context(), repo, 7, "hold"); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("too many rows: %v", err)
	}
}

func TestHistoryETagAndWriteInvalidation(t *testing.T) {
	var mu sync.Mutex
	version := 1
	inm := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		p := strings.TrimPrefix(r.URL.Path, root+"/")
		if r.Method == http.MethodGet {
			inm[p] = append(inm[p], r.Header.Get("If-None-Match"))
			etag := fmt.Sprintf(`"%s-v%d"`, p, version)
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			switch p {
			case "labels":
				fmt.Fprint(w, "["+ghLabelRow(5, "hold")+"]")
			case "pulls/7":
				fmt.Fprint(w, pullBody(7, false, "true"))
			case "issues/7/labels":
				if version >= 2 {
					fmt.Fprint(w, "["+ghLabelRow(5, "hold")+"]")
				} else {
					fmt.Fprint(w, "[]")
				}
			case "issues/7/events":
				if version >= 2 {
					fmt.Fprint(w, "["+ghEventRow(10, "labeled", "hold", `{"id":4}`)+"]")
				} else {
					fmt.Fprint(w, "[]")
				}
			case "issues/7/comments":
				if version >= 3 {
					fmt.Fprint(w, "["+ghCommentRow(20, "note", `{"id":4}`)+"]")
				} else {
					fmt.Fprint(w, "[]")
				}
			case "issues/comments/20":
				fmt.Fprint(w, ghCommentRow(20, "note", `{"id":4}`))
			default:
				w.WriteHeader(http.StatusNotFound)
			}
			return
		}
		switch {
		case r.Method == http.MethodPost && p == "issues/7/labels":
			version = 2
			io.WriteString(w, "["+ghLabelRow(5, "hold")+"]")
		case r.Method == http.MethodPost && p == "issues/7/comments":
			version = 3
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":20,"body":"note"}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if c.base, err = url.Parse(srv.URL); err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(c, forgetest.WriteToken)
	if err != nil {
		t.Fatal(err)
	}

	h1, err := c.History(t.Context(), repo, 7, "hold")
	if err != nil || h1.Present || len(h1.Events) != 0 || len(h1.Comments) != 0 {
		t.Fatalf("first read: %+v, %v", h1, err)
	}
	h2, err := c.History(t.Context(), repo, 7, "hold")
	if err != nil || !reflect.DeepEqual(h2, h1) {
		t.Fatalf("cached read: %+v, %v", h2, err)
	}
	if err := w.AddLabel(t.Context(), repo, 7, "hold"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	h3, err := c.History(t.Context(), repo, 7, "hold")
	if err != nil || !h3.Present || len(h3.Events) != 1 || h3.Events[0].ID != 10 {
		t.Fatalf("after AddLabel: %+v, %v", h3, err)
	}
	if err := w.Comment(t.Context(), repo, 7, "note"); err != nil {
		t.Fatalf("Comment: %v", err)
	}
	h4, err := c.History(t.Context(), repo, 7, "hold")
	if err != nil || len(h4.Comments) != 1 || h4.Comments[0].Body != "note" {
		t.Fatalf("after Comment: %+v, %v", h4, err)
	}

	mu.Lock()
	defer mu.Unlock()
	if got := inm["issues/7/events"]; !slices.Equal(got, []string{"", `"issues/7/events-v1"`, "", ""}) {
		t.Errorf("events If-None-Match=%q", got)
	}
	if got := inm["issues/7/comments"]; !slices.Equal(got, []string{"", `"issues/7/comments-v1"`, "", ""}) {
		t.Errorf("comments If-None-Match=%q", got)
	}
}
