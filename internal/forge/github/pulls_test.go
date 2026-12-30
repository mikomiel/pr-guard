package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
)

// listed is one row of the list of pull requests, by default a match.
func listed(n int, replace ...string) string {
	row := fmt.Sprintf(`{"number":%d,"state":"open","merged_at":null,"draft":false,"title":"T","body":"B",`+
		`"updated_at":"2030-01-02T03:04:05Z","head":{"ref":"topic","sha":"%s","repo":{"full_name":"Owner/name"}},`+
		`"base":{"ref":"main","repo":{"full_name":"owner/name"}}}`, n, head)
	for i := 0; i < len(replace); i += 2 {
		if !strings.Contains(row, replace[i]) {
			panic("the row has no " + replace[i])
		}
		row = strings.Replace(row, replace[i], replace[i+1], 1)
	}
	return row
}

// pullServer serves the sheets in turn, and the last one stays. It gives the
// client and the queries that arrived.
func pullServer(t *testing.T, path string, pages ...sheet) (*Client, *[]url.Values) {
	t.Helper()
	var queries []url.Values
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != path {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		page := pages[min(len(queries), len(pages)-1)]
		queries = append(queries, r.URL.Query())
		if page.more {
			w.Header().Set("Link", `<https://elsewhere.invalid/?page=9>; rel="next"`)
		}
		fmt.Fprint(w, page.body)
	}))
	t.Cleanup(server.Close)
	client, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	return client, &queries
}

func TestPulls(t *testing.T) {
	const sameName, main = `"repo":{"full_name":"Owner/name"}`, `"ref":"main"`
	// The server ignores the filters.
	first := sheet{more: true, body: rowsOf(
		listed(1, `"owner/name"`, `"Owner/Name"`),
		listed(2, `"ref":"topic"`, `"ref":"Topic"`),
		listed(3, sameName, `"repo":{"full_name":"fork/name"}`),
		listed(4, sameName, `"repo":{"full_name":"owner/name-2"}`), // a fork of the same owner
		listed(5, sameName, `"repo":null`))}
	second := sheet{body: rowsOf(
		listed(6, main, `"ref":"dev"`, `"body":"B"`, `"body":null`),
		listed(7, `"open","merged_at":null`, `"closed","merged_at":"2030-01-01T00:00:00Z"`),
		listed(8, `"open"`, `"closed"`, `"draft":false`, `"draft":true`))}
	changed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	want := []forge.Pull{
		{Number: 1, Head: head, Base: "main", State: "open", Changed: changed, Title: "T", Body: "B"},
		{Number: 6, Head: head, Base: "dev", State: "open", Changed: changed, Title: "T"},
		{Number: 7, Head: head, Base: "main", State: "merged", Changed: changed, Title: "T", Body: "B"},
		{Number: 8, Head: head, Base: "main", State: "closed", Draft: true, Changed: changed, Title: "T", Body: "B"},
	}
	for base, want := range map[string][]forge.Pull{"": want, "main": {want[0], want[2], want[3]}, "none": nil} {
		client, queries := pullServer(t, root+"/pulls", first, second, first, second)
		got, err := client.Pulls(t.Context(), repo, "topic", base)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("into %q: %+v, %v", base, got, err)
		}
		if len(*queries) != 4 { // Two reads must agree.
			t.Errorf("into %q: %d requests", base, len(*queries))
		}
		for i, query := range *queries {
			expected := url.Values{"state": {"all"}, "head": {"owner:topic"}, "sort": {"created"}, "direction": {"asc"},
				"per_page": {"100"}, "page": {fmt.Sprint(i%2 + 1)}}
			if base != "" {
				expected.Set("base", base)
			}
			if !reflect.DeepEqual(query, expected) {
				t.Errorf("into %q: query %v, want %v", base, query, expected)
			}
		}
	}
}

// The name of an Enterprise Managed User ends with "_" and the code of the enterprise.
func TestManagedUser(t *testing.T) {
	const managed = "mona-cat_octo/name"
	row := listed(1, "Owner/name", managed, "owner/name", managed)
	client, queries := pullServer(t, "/repos/"+managed+"/pulls", sheet{body: rowsOf(row)})
	got, err := client.Pulls(t.Context(), managed, "a/topic&page=9", "")
	if err != nil || got != nil || len(*queries) != 1 || (*queries)[0].Get("head") != "mona-cat_octo:a/topic&page=9" {
		t.Errorf("another branch: %+v, %v, %v", got, err, *queries)
	}
	if got, err := client.Pulls(t.Context(), managed, "topic", ""); err != nil || len(got) != 1 {
		t.Errorf("%+v, %v", got, err)
	}
}

// A row that cannot be judged is never a pull request that is not there.
func TestPullsErrors(t *testing.T) {
	for name, body := range map[string]string{
		"no list":                "null",
		"no number":              rowsOf(listed(0)),
		"no head branch":         rowsOf(listed(1, `"ref":"topic"`, `"ref":""`)),
		"no base branch":         rowsOf(listed(1, `"ref":"main"`, `"ref":""`)),
		"no head repository":     rowsOf(listed(1, `,"repo":{"full_name":"Owner/name"}`, ``)),
		"head repository noname": rowsOf(listed(1, `"full_name":"Owner/name"`, `"id":1`)),
		"another repository":     rowsOf(listed(1, `"full_name":"owner/name"`, `"full_name":"owner/other"`)),
		"no commit":              rowsOf(listed(1, head, "abc")),
		"no draft":               rowsOf(listed(1, `"draft":false,`, ``)),
		"no title":               rowsOf(listed(1, `"title":"T",`, ``)),
		"no body":                rowsOf(listed(1, `"body":"B",`, ``)),
		"no merge time":          rowsOf(listed(1, `"merged_at":null,`, ``)),
		"a bad merge time":       rowsOf(listed(1, `"merged_at":null`, `"merged_at":"later"`)),
		"open and merged":        rowsOf(listed(1, `"merged_at":null`, `"merged_at":"2030-01-01T00:00:00Z"`)),
		"an unknown state":       rowsOf(listed(1, `"open"`, `"locked"`)),
		"a bad row after a good": rowsOf(listed(1), listed(2, `"title":"T",`, ``)),
	} {
		client, _ := pullServer(t, root+"/pulls", sheet{body: body})
		if got, err := client.Pulls(t.Context(), repo, "topic", "main"); !errors.Is(err, forge.ErrInvalid) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	client, queries := pullServer(t, "", sheet{})
	for _, bad := range [][2]string{{"owner", "topic"}, {"owner/..", "topic"}, {repo, ""}} {
		if got, err := client.Pulls(t.Context(), bad[0], bad[1], ""); err == nil || got != nil || len(*queries) != 0 {
			t.Errorf("%q was sent: %v", bad, err)
		}
	}
}

// A list that never ends is too large, not only invalid.
func TestTooManyRows(t *testing.T) {
	n := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rows := make([]string, pageSize)
		for i := range rows {
			n++
			rows[i] = listed(n)
		}
		w.Header().Set("Link", `<https://elsewhere.invalid/?page=9>; rel="next"`)
		fmt.Fprint(w, rowsOf(rows...))
	}))
	t.Cleanup(server.Close)
	client, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	got, err := client.Pulls(t.Context(), repo, "topic", "")
	if !errors.Is(err, forge.ErrTooLarge) || got != nil || n != maxRows+pageSize {
		t.Errorf("%d pull requests of %d rows, %v", len(got), n, err)
	}
}
