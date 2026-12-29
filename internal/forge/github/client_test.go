package github

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

const (
	head   = forgetest.Commit
	repo   = "owner/name"
	secret = "synthetic-token"
	root   = "/repos/" + repo
	suites = root + "/commits/" + head + "/check-suites"
	jobs   = root + "/commits/" + head + "/check-runs"
	status = root + "/commits/" + head + "/status"
	runs   = root + "/actions/runs"
)

// answer is one reply of the fake server.
type answer struct {
	code   int
	body   string
	header map[string]string
	page   string // the page that the client must ask for, if set
}

// serve returns a client of a fake server. The answers of a path are used in
// turn, and the last one stays.
func serve(t *testing.T, answers map[string][]answer) *Client {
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
		// The parameters decide which rows arrive.
		query := r.URL.Query()
		if a.page != "" && query.Get("page") != a.page {
			t.Errorf("%s: page %s, want %s", r.URL.Path, query.Get("page"), a.page)
		}
		query.Del("page")
		want := map[string]string{suites: "per_page=1", jobs: "filter=latest&per_page=100",
			status: "per_page=100", runs: "head_sha=" + head + "&per_page=100"}[r.URL.Path]
		if query.Encode() != want {
			t.Errorf("%s: query %s, want %s", r.URL.Path, query.Encode(), want)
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
	client, err := New("https://github.com", secret)
	if err != nil {
		t.Fatal(err)
	}
	if client.base, err = url.Parse(server.URL); err != nil {
		t.Fatal(err)
	}
	return client
}

func file(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func one(body string) []answer { return []answer{{body: body}} }

func TestNew(t *testing.T) {
	client, err := New("https://GitHub.com/", secret)
	if err != nil || client.base.String() != "https://api.github.com" {
		t.Fatalf("%v, %v", client, err)
	}
	if err := client.http.CheckRedirect(nil, nil); err != http.ErrUseLastResponse {
		t.Errorf("redirect: %v", err)
	}
	if client.http.Transport.(*http.Transport).Proxy != nil {
		t.Error("the client uses a proxy")
	}
	for _, address := range []string{"https://forge.example", "http://github.com", "http://localhost:1", "https://github.com:8443",
		"https://github.com/owner", "https://api.github.com", "https://user@github.com"} {
		if client, err := New(address, secret); err == nil || client != nil || strings.Contains(err.Error(), "example") {
			t.Errorf("%s: %v", address, err)
		}
	}
	for _, token := range []string{"", "a b", "a\n"} {
		if _, err := New("https://github.com", token); err == nil {
			t.Errorf("token %q", token)
		}
	}
}

func TestPull(t *testing.T) {
	// The head repository of the fixture is null: a deleted fork.
	body := strings.Replace(file(t, "pull.json"), `"number": 192`, `"number": 7`, 1)
	read := func(body string) (forge.Pull, error) {
		return serve(t, map[string][]answer{root + "/pulls/7": one(body)}).Pull(t.Context(), repo, 7)
	}
	want := forge.Pull{Number: 7, Head: head, Base: "main", State: "open"}
	if pull, err := read(body); err != nil || pull != want {
		t.Fatalf("%+v, %v", pull, err)
	}
	// null and an absent value say nothing: GitHub still computes it.
	for value, conflict := range map[string]string{"true": forge.ConflictNone, "false": forge.ConflictFound, "null": forge.ConflictUnknown} {
		changed := strings.Replace(body, `"locked": false`, `"mergeable": `+value+`, "updated_at": "2030-01-02T04:04:05+01:00"`, 1)
		pull, err := read(changed)
		if err != nil || pull.Conflict != conflict || !pull.Changed.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) {
			t.Errorf("%s: %+v, %v", value, pull, err)
		}
	}
	sha256 := strings.Repeat("a", 64)
	if pull, err := read(strings.Replace(body, head, sha256, 1)); err != nil || pull.Head != sha256 {
		t.Errorf("SHA-256: %+v, %v", pull, err)
	}
	for name, change := range map[string][2]string{
		"number":     {`"number": 7`, `"number": 8`},
		"state":      {`"state": "open"`, `"state": "locked"`},
		"open merge": {`"merged": false`, `"merged": true`},
		"no merged":  {`"merged": false`, `"other": false`},
		"no draft":   {`"draft": false`, `"other": false`},
		"head":       {head, "abc"},
		"base":       {`"ref": "main"`, `"ref": ""`},
		"renamed":    {`"owner/name"`, `"owner/other"`},
	} {
		changed := strings.Replace(body, change[0], change[1], 1)
		if _, err := read(changed); changed == body || !errors.Is(err, forge.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if _, err := read(body + strings.Repeat(" ", maxBody)); !errors.Is(err, forge.ErrInvalid) || !strings.Contains(err.Error(), "too large") {
		t.Errorf("too large: %v", err)
	}
	client := serve(t, nil)
	for _, bad := range []string{"owner", "owner/..", "-o/name", "o.o/name", "a/b/c"} {
		if _, err := client.Pull(t.Context(), bad, 7); err == nil || errors.Is(err, forge.ErrNotFound) {
			t.Errorf("%s was sent: %v", bad, err)
		}
	}
}

func TestReplies(t *testing.T) {
	const text = "text-of-the-server"
	for name, test := range map[string]struct {
		answer answer
		want   error
		not    []error
	}{
		"bad token":       {answer{code: 401}, forge.ErrUnauthorized, nil},
		"forbidden":       {answer{code: 403, header: map[string]string{"X-RateLimit-Remaining": "4999"}}, forge.ErrNotPermitted, []error{forge.ErrUnauthorized, forge.ErrRateLimited}},
		"rate limit 403":  {answer{code: 403, header: map[string]string{"X-RateLimit-Remaining": "0"}}, forge.ErrRateLimited, []error{forge.ErrNotPermitted}},
		"retry-after 403": {answer{code: 403, header: map[string]string{"Retry-After": "60"}}, forge.ErrRateLimited, []error{forge.ErrNotPermitted}},
		"too many":        {answer{code: 429}, forge.ErrRateLimited, nil},
		"old version":     {answer{code: 410}, forge.ErrInvalid, nil},
		"not JSON":        {answer{body: "<" + text}, forge.ErrInvalid, nil},
		"accepted":        {answer{code: 202, body: "{}"}, forge.ErrInvalid, nil},
		"duplicate name":  {answer{body: `{"number":7,"number":7}`}, forge.ErrInvalid, nil},
	} {
		if test.answer.code != 0 {
			test.answer.body = text
		}
		client := serve(t, map[string][]answer{root + "/pulls/7": {test.answer}})
		_, err := client.Pull(t.Context(), repo, 7)
		if !errors.Is(err, test.want) {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if name == "bad token" && !errors.Is(err, forge.ErrNotPermitted) {
			t.Errorf("%s: does not match ErrNotPermitted: %v", name, err)
		}
		for _, wrong := range test.not {
			if errors.Is(err, wrong) {
				t.Errorf("%s: unexpectedly matched %v: %v", name, wrong, err)
			}
		}
		for _, hidden := range []string{text, secret, "owner", "127.0.0.1"} {
			if strings.Contains(err.Error(), hidden) {
				t.Errorf("%s: the error holds %q: %v", name, hidden, err)
			}
		}
	}
}

func TestProbe(t *testing.T) {
	for name, tc := range map[string]struct {
		answer answer
		want   error
	}{
		"ok":         {answer{code: 200, body: `{"full_name":"Owner/Name"}`}, nil},
		"mismatch":   {answer{code: 200, body: `{"full_name":"owner/other"}`}, forge.ErrInvalid},
		"bad token":  {answer{code: 401, body: "denied"}, forge.ErrUnauthorized},
		"forbidden":  {answer{code: 403, body: "denied"}, forge.ErrNotPermitted},
		"not found":  {answer{code: 404, body: "missing"}, forge.ErrNotFound},
		"rate limit": {answer{code: 429, body: "slow"}, forge.ErrRateLimited},
	} {
		client := serve(t, map[string][]answer{root: {tc.answer}})
		err := client.Probe(t.Context(), repo)
		if !errors.Is(err, tc.want) {
			t.Errorf("%s: got %v, want %v", name, err, tc.want)
		}
	}
}
