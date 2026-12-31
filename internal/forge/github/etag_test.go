package github

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

func pullBody(n int, draft bool, m string) string {
	return fmt.Sprintf(`{"number":%d,"state":"open","merged":false,"draft":%t,"mergeable":%s,"head":{"sha":%q},"base":{"ref":"main","repo":{"full_name":%q}}}`, n, draft, m, head, repo)
}

func testClient(t *testing.T, raw string) *Client {
	t.Helper()
	c, err := New("https://github.com", secret)
	if err == nil {
		c.base, err = url.Parse(raw)
	}
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func scripted(t *testing.T, fn func(http.ResponseWriter, *http.Request, int)) (string, func() []string) {
	t.Helper()
	var mu sync.Mutex
	var inm []string
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		inm = append(inm, r.Header.Get("If-None-Match"))
		step := len(inm)
		mu.Unlock()
		fn(w, r, step)
	}))
	t.Cleanup(s.Close)
	return s.URL, func() []string { mu.Lock(); defer mu.Unlock(); return slices.Clone(inm) }
}

func reply(w http.ResponseWriter, etag, body string) {
	if etag != "" {
		w.Header().Set("ETag", etag)
	}
	fmt.Fprint(w, body)
}

func TestETagPullAndIsolation(t *testing.T) {
	u1, inm1 := scripted(t, func(w http.ResponseWriter, _ *http.Request, s int) {
		b := [][2]string{{`"e1"`, pullBody(7, false, "true")}, {"304", ""}, {`"e2"`, pullBody(7, true, "false")}, {"", pullBody(7, false, "true")}, {`W/"w3"`, pullBody(7, false, "true")}}[min(s-1, 4)]
		if b[0] == "304" {
			w.WriteHeader(http.StatusNotModified)
		} else {
			reply(w, b[0], b[1])
		}
	})
	c := testClient(t, u1)
	for i, w := range [][2]any{{forge.ConflictNone, false}, {forge.ConflictNone, false}, {forge.ConflictFound, true}, {forge.ConflictNone, false}, {forge.ConflictNone, false}, {forge.ConflictNone, false}} {
		if p, err := c.Pull(t.Context(), repo, 7); err != nil || p.Conflict != w[0] || p.Draft != w[1] {
			t.Fatalf("step %d: %+v %v", i+1, p, err)
		}
	}
	if !slices.Equal(inm1(), []string{"", `"e1"`, `"e1"`, `"e2"`, "", `W/"w3"`}) {
		t.Fatalf("inm=%q", inm1())
	}
	u2, inm2 := scripted(t, func(w http.ResponseWriter, _ *http.Request, s int) {
		if s == 3 {
			w.WriteHeader(http.StatusNotModified)
		} else {
			reply(w, fmt.Sprintf(`"e%d"`, s), pullBody(7, false, map[bool]string{true: "null", false: "true"}[s == 1 || s == 4]))
		}
	})
	c1, c2 := testClient(t, u2), testClient(t, u2)
	for i := range 5 {
		if p, err := c1.Pull(t.Context(), repo, 7); err != nil || ((i == 0 || i == 3) && p.Conflict != forge.ConflictUnknown) {
			t.Fatalf("poll %d: %+v %v", i+1, p, err)
		}
	}
	if _, err := c2.Pull(t.Context(), repo, 7); err != nil || !slices.Equal(inm2(), []string{"", "", `"e2"`, `"e2"`, "", ""}) {
		t.Fatalf("isolation: %v %q", err, inm2())
	}
}

func TestETagLinkPreservation(t *testing.T) {
	var mu sync.Mutex
	counts := map[string]int{}
	const next = `<https://elsewhere.invalid/?page=2>; rel="next"`
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		k := r.URL.Path + "?" + r.URL.RawQuery
		counts[k]++
		n := counts[k]
		mu.Unlock()
		p, isReq := r.URL.Query().Get("page"), r.URL.Path == requestList
		if r.URL.Path == commentList {
			fmt.Fprint(w, "[]")
			return
		}
		if (isReq && n%2 == 0) || (!isReq && n > 1) {
			if want := map[bool]string{true: fmt.Sprintf(`"r%d"`, n-1), false: `"p` + p + `"`}[isReq]; r.Header.Get("If-None-Match") != want {
				t.Errorf("%s inm=%q want %q", k, r.Header.Get("If-None-Match"), want)
			}
			if isReq && n == 4 {
				w.Header().Set("Link", next)
			}
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if (isReq && n == 1) || (!isReq && p == "1") {
			w.Header().Set("Link", next)
		}
		if isReq {
			reply(w, fmt.Sprintf(`"r%d"`, n), noRequests)
		} else {
			reply(w, `"p`+p+`"`, rowsOf(reviewRow(int(p[0]-'0'), "COMMENTED", "")))
		}
	}))
	t.Cleanup(s.Close)
	c := testClient(t, s.URL)
	for _, wantErr := range []bool{true, true, false, false} {
		if got, err := c.Reviews(t.Context(), repo, 7); wantErr != errors.Is(err, forge.ErrInvalid) || !wantErr && (err != nil || len(got) != 2) {
			t.Fatalf("wantErr=%t: %+v %v", wantErr, got, err)
		}
	}
	if counts[reviewList+"?page=1&per_page=100"] < 2 || counts[reviewList+"?page=2&per_page=100"] < 2 {
		t.Fatalf("counts=%v", counts)
	}
}

// GitHub gives equal bodies equal ETags, also if only one of them has a next page,
// and its 304 has no Link header.
func TestETagFullPageGrows(t *testing.T) {
	var total, unchanged atomic.Int64
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := "[]"
		page, _ := strconv.Atoi(r.URL.Query().Get("page"))
		last := int(total.Load())
		switch r.URL.Path {
		case requestList:
			body = noRequests
		case reviewList:
			var rows []string
			for id := (page-1)*pageSize + 1; id <= min(page*pageSize, last); id++ {
				rows = append(rows, reviewRow(id, "COMMENTED", ""))
			}
			body = rowsOf(rows...)
		}
		etag := fmt.Sprintf(`"%x"`, sha256.Sum256([]byte(body)))
		if r.Header.Get("If-None-Match") == etag {
			unchanged.Add(1)
			w.WriteHeader(http.StatusNotModified)
			return
		}
		if r.URL.Path == reviewList && page*pageSize < last {
			w.Header().Set("Link", `<https://elsewhere.invalid/>; rel="next"`)
		}
		reply(w, etag, body)
	}))
	t.Cleanup(s.Close)
	c := testClient(t, s.URL)
	for _, n := range []int{pageSize - 1, pageSize, pageSize + 1, 2 * pageSize, 2*pageSize + 1, pageSize, pageSize - 1} {
		total.Store(int64(n))
		if got, err := c.Reviews(t.Context(), repo, 7); err != nil || len(got) != n {
			t.Fatalf("%d reviews: got %d, %v", n, len(got), err)
		}
	}
	// The first of two pages still comes from the cache.
	total.Store(pageSize + 1)
	for range 2 {
		unchanged.Store(0)
		if _, err := c.Reviews(t.Context(), repo, 7); err != nil {
			t.Fatal(err)
		}
	}
	if got := unchanged.Load(); got != 6 { // two lists without rows or requests, and two reads of two pages
		t.Errorf("%d replies came from the cache, want 6", got)
	}
}

func TestETagCacheBoundsAndEdgeCases(t *testing.T) {
	c := newETagCache(2, 10)
	c.put("a", cachedReply{etag: `"a"`, body: []byte("12345")})
	c.put("b", cachedReply{etag: `"b"`, body: []byte("12345")})
	c.touch("a", `"wrong"`)
	c.touch("a", `"a"`)
	has := func(k string) bool { _, ok := c.get(k); return ok }
	c.put("c", cachedReply{etag: `"c"`, body: []byte("12345")})
	keptA, evictedB := has("a"), !has("b")
	c.put("a", cachedReply{etag: `"a2"`, body: []byte("12345678901")})
	c.put("d", cachedReply{etag: `"d"`, body: []byte("123456")})
	evictedAC := !has("a") && !has("c")
	c.put("d", cachedReply{etag: "\"bad\r\n\"", body: []byte("1")})
	if !keptA || !evictedB || !evictedAC || has("d") {
		t.Fatalf("eviction: keptA=%t evictedB=%t evictedAC=%t hasD=%t", keptA, evictedB, evictedAC, has("d"))
	}
	for s, want := range map[string]bool{`"e1"`: true, `W/"e1"`: true, "": false, "   ": false, "\"a\r\n\"": false, "\"a\x7f\"": false, strings.Repeat("a", maxETagBytes): true, strings.Repeat("a", maxETagBytes+1): false} {
		if validETag(s) != want {
			t.Errorf("validETag(%q)!=%t", s, want)
		}
	}
	uEdge, inmEdge := scripted(t, func(w http.ResponseWriter, _ *http.Request, s int) {
		if code := map[int]int{1: 304, 6: 404, 8: 401, 10: 403}[s]; code != 0 {
			w.WriteHeader(code)
			return
		}
		a := map[int][2]string{2: {`"bad"`, "{"}, 3: {`"sem"`, pullBody(8, false, "true")}, 4: {"   ", pullBody(7, false, "true")}, 5: {`"e1"`, pullBody(7, false, "true")}, 7: {`"e2"`, pullBody(7, false, "true")}, 9: {`"e3"`, pullBody(7, false, "true")}, 11: {"", pullBody(7, false, "true")}}[s]
		reply(w, a[0], a[1])
	})
	ce := testClient(t, uEdge)
	for i, want := range []error{forge.ErrUnavailable, forge.ErrInvalid, forge.ErrInvalid, nil, nil, forge.ErrNotFound, nil, forge.ErrUnauthorized, nil, forge.ErrNotPermitted, nil} {
		if _, err := ce.Pull(t.Context(), repo, 7); !errors.Is(err, want) {
			t.Fatalf("edge %d: %v want %v", i+1, err, want)
		}
	}
	if !slices.Equal(inmEdge(), []string{"", "", "", "", "", `"e1"`, "", `"e2"`, "", `"e3"`, ""}) {
		t.Fatalf("edge inm=%q", inmEdge())
	}
	uRace, _ := scripted(t, func(w http.ResponseWriter, r *http.Request, s int) {
		if s%3 == 2 && r.Header.Get("If-None-Match") != "" {
			w.WriteHeader(http.StatusNotModified)
		} else {
			reply(w, `"r"`, pullBody(7, false, map[bool]string{true: "null", false: "true"}[s%3 == 0]))
		}
	})
	cr := testClient(t, uRace)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for range 5 {
				if _, err := cr.Pull(t.Context(), repo, 7); err != nil {
					t.Errorf("race: %v", err)
				}
			}
		})
	}
	wg.Wait()
}
