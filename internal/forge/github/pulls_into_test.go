package github

import (
	"errors"
	"net/url"
	"reflect"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
)

func TestPullsInto(t *testing.T) {
	const headRepo = `"repo":{"full_name":"Owner/name"}`
	changed := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	wantQuery := url.Values{"state": {"open"}, "base": {"main"}, "per_page": {"100"}, "page": {"1"}}

	// Same-repo, fork, and deleted-fork PRs are kept; wrong base and non-open rows are skipped.
	body := rowsOf(
		listed(1, `"owner/name"`, `"Owner/Name"`),
		listed(2, headRepo, `"repo":{"full_name":"fork/name"}`, `"draft":false`, `"draft":true`, `"body":"B"`, `"body":null`),
		listed(3, headRepo, `"repo":null`, `"body":"B"`, `"body":"text"`),
		listed(4, `"ref":"main"`, `"ref":"dev"`, `"title":"T",`, ``),
		listed(5, `"open"`, `"closed"`),
		listed(6, `"open","merged_at":null`, `"closed","merged_at":"2030-01-01T00:00:00Z"`),
	)
	want := []forge.Pull{
		{Number: 1, Head: head, Base: "main", State: "open", Changed: changed, Title: "T", Body: "B"},
		{Number: 2, Head: head, Base: "main", State: "open", Draft: true, Changed: changed, Title: "T"},
		{Number: 3, Head: head, Base: "main", State: "open", Changed: changed, Title: "T", Body: "text"},
	}
	client, queries := pullServer(t, root+"/pulls", sheet{body: body})
	got, err := client.PullsInto(t.Context(), repo, "main")
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, %v; want %+v", got, err, want)
	}
	if len(*queries) != 1 || !reflect.DeepEqual((*queries)[0], wantQuery) {
		t.Fatalf("queries %v, want single %v", *queries, wantQuery)
	}

	client, queries = pullServer(t, root+"/pulls", sheet{body: "[]"})
	if got, err := client.PullsInto(t.Context(), repo, "main"); err != nil || got != nil || len(*queries) != 1 {
		t.Fatalf("empty: got %+v, %v, %d requests", got, err, len(*queries))
	}
}

func TestPullsIntoErrors(t *testing.T) {
	// More than one page fails closed without issuing a second request.
	client, queries := pullServer(t, root+"/pulls", sheet{more: true, body: rowsOf(listed(1))})
	if got, err := client.PullsInto(t.Context(), repo, "main"); !errors.Is(err, forge.ErrInvalid) || got != nil || len(*queries) != 1 {
		t.Errorf("next page: %+v, %v, %d requests", got, err, len(*queries))
	}
	for name, body := range map[string]string{
		"no list":         "null",
		"null row":        "[null]",
		"no number":       rowsOf(listed(0)),
		"no base branch":  rowsOf(listed(1, `"ref":"main"`, `"ref":""`)),
		"wrong base repo": rowsOf(listed(1, `"full_name":"owner/name"`, `"full_name":"owner/other"`)),
		"no draft":        rowsOf(listed(1, `"draft":false,`, ``)),
		"no title":        rowsOf(listed(1, `"title":"T",`, ``)),
		"no body":         rowsOf(listed(1, `"body":"B",`, ``)),
		"no merge time":   rowsOf(listed(1, `"merged_at":null,`, ``)),
		"bad merge time":  rowsOf(listed(1, `"merged_at":null`, `"merged_at":"later"`)),
		"open and merged": rowsOf(listed(1, `"merged_at":null`, `"merged_at":"2030-01-01T00:00:00Z"`)),
		"bad commit":      rowsOf(listed(1, head, "abc")),
		"unknown state":   rowsOf(listed(1, `"open"`, `"locked"`)),
	} {
		client, _ := pullServer(t, root+"/pulls", sheet{body: body})
		if got, err := client.PullsInto(t.Context(), repo, "main"); !errors.Is(err, forge.ErrInvalid) || got != nil {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
	client, queries = pullServer(t, "", sheet{})
	for _, bad := range [][2]string{{"owner", "main"}, {"owner/..", "main"}, {repo, ""}} {
		if got, err := client.PullsInto(t.Context(), bad[0], bad[1]); err == nil || got != nil || len(*queries) != 0 {
			t.Errorf("%q was sent: %v", bad, err)
		}
	}
}
