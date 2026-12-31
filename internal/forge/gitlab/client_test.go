package gitlab

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const (
	repo   = "group/subgroup/project"
	secret = "synthetic-token"
)

type pageReply struct {
	code   int
	body   string
	header map[string]string
}

func newTestClient(t *testing.T, prefix string, h http.HandlerFunc) *Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := New(srv.URL+prefix, secret)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func assertNoLeak(t *testing.T, err error, hidden ...string) {
	t.Helper()
	for _, s := range hidden {
		if strings.Contains(err.Error(), s) {
			t.Errorf("error leaked %q: %v", s, err)
		}
	}
}

func TestNew(t *testing.T) {
	for _, addr := range []string{"https://gitlab.example", "https://gitlab.example/gitlab", "http://127.0.0.1:8080", "http://[::1]:8080", "http://localhost:8080"} {
		c, err := New(addr, secret)
		if err != nil {
			t.Fatalf("%s: %v", addr, err)
		}
		if c.http.CheckRedirect(nil, nil) != http.ErrUseLastResponse || c.http.Timeout != requestLimit {
			t.Errorf("%s: bad redirect or timeout policy", addr)
		}
		if tr, ok := c.http.Transport.(*http.Transport); !ok || tr.Proxy != nil {
			t.Errorf("%s: client must disable proxy", addr)
		}
	}
	for _, addr := range []string{"http://gitlab.example", "https://user@gitlab.example", "https://gitlab.example?x=1", "https://gitlab.example#frag"} {
		if c, err := New(addr, secret); err == nil || c != nil {
			t.Errorf("%s: expected error, got %v, %v", addr, c, err)
		} else {
			assertNoLeak(t, err, "gitlab.example", secret)
		}
	}
	for _, tok := range []string{"", "a b", "a\n", "tok\x7f"} {
		if _, err := New("https://gitlab.example", tok); err == nil {
			t.Errorf("token %q accepted", tok)
		}
	}
}

func TestCheckRepository(t *testing.T) {
	for _, ok := range []string{"group/project", "group/subgroup/project", "a/b/c/d", "g-1/s.2/p_3"} {
		if err := CheckRepository(ok); err != nil {
			t.Errorf("%q rejected: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "bad-single", "/project", "group/", "a//b", "a/./b", "a/../b", "a/b c"} {
		if err := CheckRepository(bad); err == nil || err.Error() != "not group/project" {
			t.Errorf("%q: got %v, want %q", bad, err, "not group/project")
		}
	}
}

func TestAPIURLAndHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, prefix, wantURI string
		segs                  []string
	}{
		{"nested", "", "/api/v4/projects/group%2Fsubgroup%2Fproject", []string{"projects", repo}},
		{"slashed branch", "", "/api/v4/projects/group%2Fsubgroup%2Fproject/repository/branches/feat%2Ftopic", []string{"projects", repo, "repository", "branches", "feat/topic"}},
		{"prefix", "/gitlab", "/gitlab/api/v4/projects/group%2Fsubgroup%2Fproject", []string{"projects", repo}},
		{"prefix slash", "/gitlab/", "/gitlab/api/v4/projects/group%2Fsubgroup%2Fproject", []string{"projects", repo}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var gotURI string
			c := newTestClient(t, tc.prefix, func(w http.ResponseWriter, r *http.Request) {
				gotURI = r.RequestURI
				if r.Method != http.MethodGet || r.Header.Get("PRIVATE-TOKEN") != secret ||
					r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
					t.Errorf("bad request %s %v", r.Method, r.Header)
				}
				fmt.Fprint(w, `{}`)
			})
			var out map[string]any
			if _, err := c.get(t.Context(), "test", c.apiURL(tc.segs...), "", &out); err != nil {
				t.Fatal(err)
			}
			if gotURI != tc.wantURI {
				t.Fatalf("RequestURI = %q, want %q", gotURI, tc.wantURI)
			}
		})
	}
}

func TestProbe(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		code       int
		want       error
	}{
		{"ok", `{"path_with_namespace":"Group/Subgroup/Project"}`, 200, nil},
		{"mismatch", `{"path_with_namespace":"group/other/project"}`, 200, forge.ErrInvalid},
		{"not found", `missing`, 404, forge.ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				if r.RequestURI != "/api/v4/projects/group%2Fsubgroup%2Fproject" {
					t.Errorf("RequestURI = %q", r.RequestURI)
				}
				w.WriteHeader(tc.code)
				fmt.Fprint(w, tc.body)
			})
			if err := c.Probe(t.Context(), repo); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	called := false
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) { called = true })
	if err := c.Probe(t.Context(), "single"); err == nil || errors.Is(err, forge.ErrNotFound) || called {
		t.Fatalf("bad repo: err=%v called=%v", err, called)
	}
}

func TestReplies(t *testing.T) {
	const leak = "server-secret-body"
	for _, tc := range []struct {
		name   string
		reply  pageReply
		want   error
		notErr error
	}{
		{"404", pageReply{code: 404, body: leak}, forge.ErrNotFound, nil},
		{"401", pageReply{code: 401, body: leak}, forge.ErrUnauthorized, nil},
		{"403 denied", pageReply{code: 403, body: leak}, forge.ErrNotPermitted, forge.ErrRateLimited},
		{"403 retry-after", pageReply{code: 403, body: leak, header: map[string]string{"Retry-After": "60"}}, forge.ErrRateLimited, forge.ErrNotPermitted},
		{"429", pageReply{code: 429, body: leak}, forge.ErrRateLimited, nil},
		{"302", pageReply{code: 302, body: leak, header: map[string]string{"Location": "https://other.invalid"}}, forge.ErrUnavailable, nil},
		{"503", pageReply{code: 503, body: leak}, forge.ErrUnavailable, nil},
		{"410", pageReply{code: 410, body: leak}, forge.ErrInvalid, nil},
		{"202", pageReply{code: 202, body: `{}`}, forge.ErrInvalid, nil},
		{"bad json", pageReply{code: 200, body: "<" + leak}, forge.ErrInvalid, nil},
		{"dup key", pageReply{code: 200, body: `{"path_with_namespace":"` + repo + `","path_with_namespace":"` + repo + `"}`}, forge.ErrInvalid, nil},
		{"too large", pageReply{code: 200, body: strings.Repeat(" ", maxBody+1)}, forge.ErrTooLarge, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
				for k, v := range tc.reply.header {
					w.Header().Set(k, v)
				}
				w.WriteHeader(tc.reply.code)
				fmt.Fprint(w, tc.reply.body)
			})
			err := c.Probe(t.Context(), repo)
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.name == "401" && !errors.Is(err, forge.ErrNotPermitted) {
				t.Errorf("401 must match ErrNotPermitted: %v", err)
			}
			if tc.notErr != nil && errors.Is(err, tc.notErr) {
				t.Errorf("unexpectedly matched %v: %v", tc.notErr, err)
			}
			assertNoLeak(t, err, leak, secret, "group", "127.0.0.1")
		})
	}
}

func TestReadPages(t *testing.T) {
	type item struct {
		ID int64 `json:"id"`
	}
	run := func(t *testing.T, replies ...pageReply) ([]item, int, error) {
		t.Helper()
		calls := 0
		c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
			rep := replies[calls%len(replies)]
			calls++
			for k, v := range rep.header {
				w.Header().Set(k, v)
			}
			if rep.code != 0 {
				w.WriteHeader(rep.code)
			}
			fmt.Fprint(w, rep.body)
		})
		got, err := readPages(t.Context(), c, "items", c.apiURL("items"), nil, func(it item) int64 { return it.ID })
		return got, calls, err
	}
	hdr := func(total, next string) map[string]string {
		m := map[string]string{}
		if total != "" {
			m["X-Total"] = total
		}
		if next != "" {
			m["X-Next-Page"] = next
		}
		return m
	}
	if got, calls, err := run(t,
		pageReply{body: `[{"id":1}]`, header: hdr("2", "2")},
		pageReply{body: `[{"id":2}]`, header: hdr("2", "")},
	); err != nil || calls != 2 || !reflect.DeepEqual(got, []item{{1}, {2}}) {
		t.Fatalf("with total: got=%v calls=%d err=%v", got, calls, err)
	}
	if got, calls, err := run(t, pageReply{body: `[]`, header: hdr("0", "")}); err != nil || calls != 1 || got != nil {
		t.Fatalf("empty: got=%v calls=%d err=%v", got, calls, err)
	}
	if got, calls, err := run(t, pageReply{body: `[{"id":1}]`}); err != nil || calls != 1 || !reflect.DeepEqual(got, []item{{1}}) {
		t.Fatalf("no total single: got=%v calls=%d err=%v", got, calls, err)
	}
	p1, p2 := pageReply{body: `[{"id":1}]`, header: hdr("", "2")}, pageReply{body: `[{"id":2}]`}
	if got, calls, err := run(t, p1, p2, p1, p2); err != nil || calls != 4 || !reflect.DeepEqual(got, []item{{1}, {2}}) {
		t.Fatalf("no total stable: got=%v calls=%d err=%v", got, calls, err)
	}
	if _, calls, err := run(t, p1, p2, p1, pageReply{body: `[{"id":3}]`}, p1, pageReply{body: `[{"id":4}]`}); !errors.Is(err, forge.ErrUnavailable) || calls != 6 {
		t.Fatalf("no total unstable: calls=%d err=%v", calls, err)
	}
	if got, calls, err := run(t,
		pageReply{body: `[{"id":1}]`, header: hdr("2", "2")},
		pageReply{body: `[{"id":2}]`, header: hdr("", "")},
		pageReply{body: `[{"id":1}]`, header: hdr("2", "2")},
		pageReply{body: `[{"id":2}]`, header: hdr("2", "")},
	); err != nil || calls != 4 || !reflect.DeepEqual(got, []item{{1}, {2}}) {
		t.Fatalf("total disappeared then recovered: got=%v calls=%d err=%v", got, calls, err)
	}
	for _, tc := range []struct {
		name    string
		replies []pageReply
		want    error
	}{
		{"null body", []pageReply{{body: `null`}}, forge.ErrInvalid},
		{"bad id", []pageReply{{body: `[{"id":0}]`}}, forge.ErrInvalid},
		{"dup id retry", []pageReply{{body: `[{"id":1},{"id":1}]`}}, forge.ErrUnavailable},
		{"bad total", []pageReply{{body: `[]`, header: hdr("abc", "")}}, forge.ErrInvalid},
		{"total too large", []pageReply{{body: `[]`, header: hdr("10001", "")}}, forge.ErrTooLarge},
		{"bad next", []pageReply{{body: `[{"id":1}]`, header: hdr("", "3")}}, forge.ErrInvalid},
		{"empty with next", []pageReply{{body: `[]`, header: hdr("", "2")}}, forge.ErrInvalid},
		{"empty below total", []pageReply{{body: `[]`, header: hdr("2", "")}}, forge.ErrInvalid},
		{"truncated", []pageReply{{body: `[{"id":1}]`, header: hdr("2", "")}}, forge.ErrInvalid},
		{"extra next", []pageReply{{body: `[{"id":1}]`, header: hdr("1", "2")}}, forge.ErrInvalid},
		{"total changed", []pageReply{{body: `[{"id":1}]`, header: hdr("2", "2")}, {body: `[{"id":2}]`, header: hdr("3", "")}}, forge.ErrUnavailable},
		{"total appeared", []pageReply{{body: `[{"id":1}]`, header: hdr("", "2")}, {body: `[{"id":2}]`, header: hdr("2", "")}}, forge.ErrUnavailable},
		{"more than total", []pageReply{{body: `[{"id":1},{"id":2}]`, header: hdr("1", "")}}, forge.ErrUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := run(t, tc.replies...); !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
		})
	}
	n := 0
	c := newTestClient(t, "", func(w http.ResponseWriter, r *http.Request) {
		rows := make([]string, pageSize)
		for i := range rows {
			n++
			rows[i] = fmt.Sprintf(`{"id":%d}`, n)
		}
		w.Header().Set("X-Next-Page", strconv.Itoa(n/pageSize+1))
		fmt.Fprintf(w, "[%s]", strings.Join(rows, ","))
	})
	if _, err := readPages(t.Context(), c, "items", c.apiURL("items"), nil, func(it item) int64 { return it.ID }); !errors.Is(err, forge.ErrTooLarge) {
		t.Fatalf("unbounded rows: got %v, want ErrTooLarge", err)
	}
}
