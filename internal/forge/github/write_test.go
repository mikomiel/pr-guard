package github

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgetest"
)

func TestNewWriterAndTransport(t *testing.T) {
	c := testClient(t, "http://example.invalid")
	for _, bad := range []struct {
		c *Client
		s string
	}{{nil, forgetest.WriteToken}, {c, "a b"}, {c, c.token}} {
		if w, err := NewWriter(bad.c, bad.s); err == nil || w != nil {
			t.Fatalf("NewWriter accepted invalid input: %v %v", w, err)
		}
	}
	var proto int
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		proto = r.ProtoMajor
		rw.WriteHeader(http.StatusForbidden)
	}))
	srv.EnableHTTP2 = true
	srv.StartTLS()
	defer srv.Close()
	w, err := NewWriter(testClient(t, srv.URL), forgetest.WriteToken)
	if err != nil {
		t.Fatal(err)
	}
	tr := w.http.Transport.(*http.Transport)
	if !tr.DisableKeepAlives || tr.Proxy != nil || tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() ||
		w.http.Timeout != requestLimit || w.http.CheckRedirect(nil, nil) != http.ErrUseLastResponse {
		t.Fatalf("unexpected client/transport config")
	}
	tr.ForceAttemptHTTP2 = true
	tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	if err := w.EditPull(t.Context(), repo, 7, "T", "B"); !errors.Is(err, forge.ErrNotPermitted) || errors.Is(err, forge.ErrUnavailable) || proto != 1 {
		t.Fatalf("HTTP/%d err=%v", proto, err)
	}
}

// Nothing was changed in each of these cases, so none is ErrUnknown.
func TestWriteForbidden(t *testing.T) {
	for name, test := range map[string]struct {
		header, value string
		want, not     error
	}{
		"no permission":        {"X-RateLimit-Remaining", "4999", forge.ErrNotPermitted, forge.ErrRateLimited},
		"rate limit":           {"X-RateLimit-Remaining", "0", forge.ErrRateLimited, forge.ErrNotPermitted},
		"secondary rate limit": {"Retry-After", "60", forge.ErrRateLimited, forge.ErrNotPermitted},
	} {
		t.Run(name, func(t *testing.T) {
			sent := 0
			srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, _ *http.Request) {
				sent++
				rw.Header().Set(test.header, test.value)
				rw.WriteHeader(http.StatusForbidden)
			}))
			defer srv.Close()
			w, err := NewWriter(testClient(t, srv.URL), forgetest.WriteToken)
			if err != nil {
				t.Fatal(err)
			}
			err = w.EditPull(t.Context(), repo, 7, "T", "B")
			if !errors.Is(err, test.want) || errors.Is(err, test.not) || errors.Is(err, forge.ErrUnknown) || sent != 1 {
				t.Errorf("%d requests: %v", sent, err)
			}
		})
	}
}

func TestWriterGitHubSpecifics(t *testing.T) {
	var mu sync.Mutex
	var inm []string
	var delPath string
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == root+"/pulls":
			rw.WriteHeader(http.StatusCreated)
			io.WriteString(rw, `{"number":7}`)
		case r.Method == http.MethodGet && r.URL.Path == root+"/pulls/7":
			inm = append(inm, r.Header.Get("If-None-Match"))
			rw.Header().Set("ETag", fmt.Sprintf(`"e%d"`, len(inm)))
			if len(inm) == 1 || len(inm) == 3 || len(inm) == 8 || len(inm) == 10 {
				io.WriteString(rw, pullBody(7, false, "true"))
				return
			}
			fmt.Fprintf(rw, `{"number":7,"title":"T","body":null,"head":{"ref":"topic"},"base":{"ref":"main","repo":{"full_name":%q}}}`, repo)
		case r.Method == http.MethodPatch && r.URL.Path == root+"/pulls/7":
			if raw, _ := io.ReadAll(r.Body); strings.Contains(string(raw), `"title"`) || r.Header.Get("Content-Type") != "application/json" {
				t.Errorf("bad PATCH: ct=%q body=%s", r.Header.Get("Content-Type"), raw)
			}
		case r.Method == http.MethodGet && r.URL.Path == root+"/labels":
			io.WriteString(rw, `[{"id":1,"name":"good first issue"},{"id":2,"name":"a/b"},{"id":3,"name":"a%2Fb"}]`)
		case r.Method == http.MethodDelete:
			deletes++
			delPath = r.URL.EscapedPath()
			rw.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodGet && r.URL.Path == root+"/issues/7/labels":
			io.WriteString(rw, "[]")
		default:
			rw.WriteHeader(http.StatusUnprocessableEntity)
		}
	}))
	defer srv.Close()
	c := testClient(t, srv.URL)
	w, err := NewWriter(c, forgetest.WriteToken)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Pull(t.Context(), repo, 7); err != nil {
		t.Fatal(err)
	}
	if err := w.EditPull(t.Context(), repo, 7, "", ""); err != nil {
		t.Fatalf("EditPull empty title/null body: %v", err)
	}
	if _, err := c.Pull(t.Context(), repo, 7); err != nil {
		t.Fatal(err)
	}
	if n, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T"}); err != nil || n != 7 {
		t.Fatalf("CreatePull null body: %d %v", n, err)
	}
	if err := w.RemoveLabel(t.Context(), repo, 7, "good first issue"); err != nil || !strings.HasSuffix(delPath, "/issues/7/labels/good%20first%20issue") {
		t.Fatalf("RemoveLabel 204/escape: %v %q", err, delPath)
	}
	for _, bad := range []string{"a/b", "a%2Fb"} {
		if err := w.RemoveLabel(t.Context(), repo, 7, bad); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("RemoveLabel(%q): %v", bad, err)
		}
	}
	if _, err := c.Pull(t.Context(), repo, 7); err != nil {
		t.Fatal(err)
	}
	if err := w.Comment(t.Context(), repo, 7, "hi"); !errors.Is(err, forge.ErrRefused) || deletes != 1 {
		t.Errorf("422/deletes=%d: %v", deletes, err)
	}
	if _, err := c.Pull(t.Context(), repo, 7); err != nil {
		t.Fatal(err)
	}
	if want := []string{"", "", "", "", "", "", "", "", `"e8"`, ""}; !slices.Equal(inm, want) {
		t.Fatalf("inm=%q, want %q", inm, want)
	}
}
