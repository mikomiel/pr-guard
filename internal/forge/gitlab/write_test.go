package gitlab

import (
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const writeSecret = "synthetic-write-token"

type recordedWrite struct {
	method string
	uri    string
	body   map[string]string
}

func testWriter(t *testing.T, prefix string, h http.HandlerFunc) *Writer {
	t.Helper()
	c := newTestClient(t, prefix, h)
	w, err := NewWriter(c, writeSecret)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func mrStateJSON(iid int64, srcPID, targetPID int64, draft bool, title string, descJSON string, labels []string) string {
	lbls, _ := json.Marshal(labels)
	return fmt.Sprintf(`{"iid":%d,"draft":%t,"source_branch":"topic","target_branch":"main","source_project_id":%d,"target_project_id":%d,"title":%q,"description":%s,"labels":%s}`,
		iid, draft, srcPID, targetPID, title, descJSON, lbls)
}

func TestNewWriter(t *testing.T) {
	if w, err := NewWriter(nil, writeSecret); err == nil || w != nil {
		t.Fatalf("nil client: got (%v, %v)", w, err)
	}
	c, err := New("https://gitlab.example", secret)
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"", "a b", "a\n", "tok\x7f"} {
		if w, err := NewWriter(c, bad); err == nil || w != nil {
			t.Errorf("bad token %q accepted: (%v, %v)", bad, w, err)
		} else if bad != "" {
			assertNoLeak(t, err, bad)
		}
	}
	if w, err := NewWriter(c, secret); err == nil || w != nil {
		t.Fatalf("same token accepted: (%v, %v)", w, err)
	} else {
		assertNoLeak(t, err, secret)
	}
	rt := c.http.Transport.(*http.Transport)
	rt.TLSClientConfig = &tls.Config{ServerName: "first.example", MinVersion: tls.VersionTLS12}
	w, err := NewWriter(c, writeSecret)
	if err != nil {
		t.Fatal(err)
	}
	if w.http.CheckRedirect(nil, nil) != http.ErrUseLastResponse || w.http.Timeout != requestLimit {
		t.Fatalf("bad redirect or timeout policy")
	}
	wtr, ok := w.http.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("unexpected transport type %T", w.http.Transport)
	}
	if !wtr.DisableKeepAlives || wtr.Proxy != nil || wtr.ForceAttemptHTTP2 || wtr.TLSNextProto == nil || len(wtr.TLSNextProto) != 0 {
		t.Fatalf("unexpected transport flags: keepalive=%t proxyNil=%t h2=%t nextProtoLen=%d",
			!wtr.DisableKeepAlives, wtr.Proxy == nil, wtr.ForceAttemptHTTP2, len(wtr.TLSNextProto))
	}
	if !wtr.Protocols.HTTP1() || wtr.Protocols.HTTP2() || wtr.Protocols.UnencryptedHTTP2() {
		t.Fatalf("writer transport must allow HTTP/1.1 only: %+v", wtr.Protocols)
	}
	if wtr.TLSClientConfig == nil || wtr.TLSClientConfig.ServerName != "first.example" {
		t.Fatalf("TLSClientConfig not copied: %+v", wtr.TLSClientConfig)
	}
	rt.TLSClientConfig.ServerName = "changed.example"
	if wtr.TLSClientConfig.ServerName != "first.example" {
		t.Fatalf("TLSClientConfig not cloned")
	}
}

func TestWriterBadArgsNoRequest(t *testing.T) {
	calls := 0
	w := testWriter(t, "", func(rw http.ResponseWriter, _ *http.Request) {
		calls++
		rw.WriteHeader(http.StatusInternalServerError)
	})
	tooLong := strings.Repeat("a", forge.MaxTitle+1)
	if _, err := w.CreatePull(t.Context(), "single", forge.NewPull{Head: "topic", Base: "main", Title: "t"}); err == nil {
		t.Error("CreatePull bad repo succeeded")
	}
	if _, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "", Base: "main", Title: "t"}); err == nil {
		t.Error("CreatePull empty head succeeded")
	}
	if _, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "", Title: "t"}); err == nil {
		t.Error("CreatePull empty base succeeded")
	}
	if _, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: ""}); err == nil {
		t.Error("CreatePull empty title succeeded")
	}
	if _, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: tooLong}); err == nil {
		t.Error("CreatePull long title succeeded")
	}
	if err := w.EditPull(t.Context(), "group//project", 7, "t", "b"); err == nil {
		t.Error("EditPull bad repo succeeded")
	}
	if err := w.EditPull(t.Context(), repo, 0, "t", "b"); err == nil {
		t.Error("EditPull bad number succeeded")
	}
	if err := w.EditPull(t.Context(), repo, 7, tooLong, "b"); err == nil {
		t.Error("EditPull long title succeeded")
	}
	if err := w.AddLabel(t.Context(), repo, -1, "ready"); err == nil {
		t.Error("AddLabel bad number succeeded")
	}
	if err := w.AddLabel(t.Context(), repo, 7, ""); err == nil {
		t.Error("AddLabel empty label succeeded")
	}
	if err := w.RemoveLabel(t.Context(), repo, 7, ""); err == nil {
		t.Error("RemoveLabel empty label succeeded")
	}
	if err := w.Comment(t.Context(), repo, 0, "hi"); err == nil {
		t.Error("Comment bad number succeeded")
	}
	if err := w.Comment(t.Context(), repo, 7, ""); err == nil {
		t.Error("Comment empty body succeeded")
	}
	if calls != 0 {
		t.Fatalf("bad args sent %d requests", calls)
	}
}

func TestWriterNestedPayloadsAndPrefix(t *testing.T) {
	var mu sync.Mutex
	var writes []recordedWrite
	var queries []string
	curTitle, curDesc := "old", "initial"
	curLabels := []string{"bug"}
	curNote := ""

	const prefix = "/gitlab"
	const root = prefix + "/api/v4/projects/group%2Fsubgroup%2Fproject"

	w := testWriter(t, prefix, func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if r.Header.Get("PRIVATE-TOKEN") != secret || r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
				t.Errorf("bad read headers %s %s: %v", r.Method, r.RequestURI, r.Header)
			}
			mu.Lock()
			defer mu.Unlock()
			switch r.URL.EscapedPath() {
			case root:
				fmt.Fprintf(rw, `{"id":42,"path_with_namespace":%q}`, repo)
			case root + "/labels":
				queries = append(queries, r.URL.RawQuery)
				fmt.Fprint(rw, `[{"id":1,"name":"bug"},{"id":2,"name":"ready"}]`)
			case root + "/merge_requests/7":
				descRaw, _ := json.Marshal(curDesc)
				fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, curTitle, string(descRaw), curLabels))
			case root + "/merge_requests/7/notes/9":
				noteRaw, _ := json.Marshal(curNote)
				fmt.Fprintf(rw, `{"id":9,"body":%s,"system":false}`, noteRaw)
			default:
				rw.WriteHeader(http.StatusNotFound)
			}
			return
		}
		if r.Header.Get("PRIVATE-TOKEN") != writeSecret || r.Header.Get("Content-Type") != "application/json" ||
			r.Header.Get("Accept") != "application/json" || r.Header.Get("User-Agent") != "pr-guard" {
			t.Errorf("bad write headers %s %s: %v", r.Method, r.RequestURI, r.Header)
		}
		raw, _ := io.ReadAll(r.Body)
		var in map[string]string
		if err := json.Unmarshal(raw, &in); err != nil {
			t.Errorf("bad write JSON: %v", err)
		}
		mu.Lock()
		writes = append(writes, recordedWrite{method: r.Method, uri: r.RequestURI, body: in})
		switch r.URL.EscapedPath() {
		case root + "/merge_requests":
			curTitle, curDesc = in["title"], in["description"]
			mu.Unlock()
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprint(rw, `{"iid":7}`)
		case root + "/merge_requests/7":
			if tval, ok := in["title"]; ok {
				curTitle = tval
			}
			if dval, ok := in["description"]; ok {
				curDesc = dval
			}
			if lbl := in["add_labels"]; lbl != "" {
				curLabels = append(curLabels, lbl)
			}
			if lbl := in["remove_labels"]; lbl != "" {
				curLabels = slices.DeleteFunc(curLabels, func(s string) bool { return s == lbl })
			}
			mu.Unlock()
			fmt.Fprint(rw, `{}`)
		case root + "/merge_requests/7/notes":
			curNote = in["body"]
			mu.Unlock()
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprint(rw, `{"id":9}`)
		default:
			mu.Unlock()
			rw.WriteHeader(http.StatusNotFound)
		}
	})

	id, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "Title", Body: "Line 1\r\nLine 2  \n"})
	if err != nil || id != 7 {
		t.Fatalf("CreatePull = (%d, %v)", id, err)
	}
	if err := w.EditPull(t.Context(), repo, 7, "", "Updated body\r\n"); err != nil {
		t.Fatalf("EditPull empty title: %v", err)
	}
	if err := w.EditPull(t.Context(), repo, 7, "Renamed", "New body"); err != nil {
		t.Fatalf("EditPull rename: %v", err)
	}
	if err := w.AddLabel(t.Context(), repo, 7, "ready"); err != nil {
		t.Fatalf("AddLabel: %v", err)
	}
	if err := w.RemoveLabel(t.Context(), repo, 7, "ready"); err != nil {
		t.Fatalf("RemoveLabel: %v", err)
	}
	if err := w.Comment(t.Context(), repo, 7, "Note\r\n\t "); err != nil {
		t.Fatalf("Comment: %v", err)
	}

	wantWrites := []recordedWrite{
		{method: http.MethodPost, uri: root + "/merge_requests", body: map[string]string{"source_branch": "topic", "target_branch": "main", "title": "Title", "description": "Line 1\r\nLine 2  \n"}},
		{method: http.MethodPut, uri: root + "/merge_requests/7", body: map[string]string{"description": "Updated body\r\n"}},
		{method: http.MethodPut, uri: root + "/merge_requests/7", body: map[string]string{"title": "Renamed", "description": "New body"}},
		{method: http.MethodPut, uri: root + "/merge_requests/7", body: map[string]string{"add_labels": "ready"}},
		{method: http.MethodPut, uri: root + "/merge_requests/7", body: map[string]string{"remove_labels": "ready"}},
		{method: http.MethodPost, uri: root + "/merge_requests/7/notes", body: map[string]string{"body": "Note\r\n\t "}},
	}
	if !reflect.DeepEqual(writes, wantWrites) {
		t.Fatalf("writes:\n got %+v\nwant %+v", writes, wantWrites)
	}
	if len(queries) != 2 || !strings.Contains(queries[0], "include_ancestor_groups=true") || !strings.Contains(queries[1], "include_ancestor_groups=true") {
		t.Fatalf("labels queries missing include_ancestor_groups=true: %v", queries)
	}
}

func TestHasQuickAction(t *testing.T) {
	refused := []string{
		"/close",
		"/close now",
		"/merge\tnow",
		"/label\v~bug",
		"/wip\f",
		"/re_open",
		"/foo-bar",
		"ok\r\n/close",
		"ok\r/close",
		"ok\n/close",
		"\uFEFF/close",
		"\uFEFF\uFEFF/close",
		"ok\n\uFEFF/close",
		"```\n/close\n```",
		"~~~\n/merge\n~~~",
	}
	for _, s := range refused {
		if !hasQuickAction(s) {
			t.Errorf("hasQuickAction(%q) = false, want true", s)
		}
	}
	allowed := []string{
		"",
		" /close",
		"\t/close",
		"> /close",
		"/usr/bin/pr-guard",
		"See /close",
		"/",
		"/123",
		"/a:b",
	}
	for _, s := range allowed {
		if hasQuickAction(s) {
			t.Errorf("hasQuickAction(%q) = true, want false", s)
		}
	}

	var writeCalls int
	w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writeCalls++
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.EscapedPath() {
		case glProjectPath:
			fmt.Fprint(rw, glProjectJSON)
		case glMRPath:
			fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "title", `""`, nil))
		default:
			rw.WriteHeader(http.StatusNotFound)
		}
	})
	for _, body := range []string{"/close", "ok\r\n/merge", "```\n\uFEFF/label ~x\n```"} {
		if _, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "t", Body: body}); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("CreatePull(%q): got %v, want ErrRefused", body, err)
		}
		if err := w.EditPull(t.Context(), repo, 7, "t", body); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("EditPull(%q): got %v, want ErrRefused", body, err)
		}
		if err := w.Comment(t.Context(), repo, 7, body); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("Comment(%q): got %v, want ErrRefused", body, err)
		}
	}
	if writeCalls != 0 {
		t.Fatalf("quick action sent %d write requests", writeCalls)
	}
}

func TestEditPullDraftPreservation(t *testing.T) {
	t.Run("draft stays draft", func(t *testing.T) {
		for _, tc := range []struct {
			name, in, want string
			refuse         bool
		}{
			{"plain gets prefix", "feature", "Draft: feature", false},
			{"wip gets prefix", "WIP: ok", "Draft: WIP: ok", false},
			{"bracket draft kept", "[draft] feature", "[draft] feature", false},
			{"paren draft kept", "(Draft) feature", "(Draft) feature", false},
			{"colon draft kept", "DRAFT: feature", "DRAFT: feature", false},
			{"dash draft kept", "  draft - feature", "  draft - feature", false},
			{"248 chars fits", strings.Repeat("a", 248), "Draft: " + strings.Repeat("a", 248), false},
			{"250 chars overflows", strings.Repeat("a", 250), "", true},
			{"empty keeps title", "", "Draft: old", false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var writes int
				curTitle, curDesc := "Draft: old", "old"
				w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						switch r.URL.EscapedPath() {
						case glProjectPath:
							fmt.Fprint(rw, glProjectJSON)
						case glMRPath:
							d, _ := json.Marshal(curDesc)
							fmt.Fprint(rw, mrStateJSON(7, 42, 42, true, curTitle, string(d), nil))
						}
						return
					}
					writes++
					raw, _ := io.ReadAll(r.Body)
					var in map[string]string
					_ = json.Unmarshal(raw, &in)
					if tv, ok := in["title"]; ok {
						curTitle = tv
					}
					curDesc = in["description"]
					fmt.Fprint(rw, `{}`)
				})
				err := w.EditPull(t.Context(), repo, 7, tc.in, "new")
				if tc.refuse {
					if !errors.Is(err, forge.ErrRefused) || writes != 0 {
						t.Fatalf("got (err=%v, writes=%d), want (ErrRefused, 0)", err, writes)
					}
					return
				}
				if err != nil || writes != 1 || curTitle != tc.want {
					t.Fatalf("got (err=%v, writes=%d, title=%q), want (nil, 1, %q)", err, writes, curTitle, tc.want)
				}
			})
		}
	})

	t.Run("non-draft stays non-draft", func(t *testing.T) {
		for _, tc := range []struct {
			name, in string
			refuse   bool
		}{
			{"plain allowed", "feature", false},
			{"wip allowed", "WIP: ok", false},
			{"bracket draft refused", "[draft] x", true},
			{"paren draft refused", "(draft) x", true},
			{"colon draft refused", "Draft: x", true},
			{"dash draft refused", "draft - x", true},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var writes int
				curTitle, curDesc := "old", "old"
				w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						switch r.URL.EscapedPath() {
						case glProjectPath:
							fmt.Fprint(rw, glProjectJSON)
						case glMRPath:
							d, _ := json.Marshal(curDesc)
							fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, curTitle, string(d), nil))
						}
						return
					}
					writes++
					raw, _ := io.ReadAll(r.Body)
					var in map[string]string
					_ = json.Unmarshal(raw, &in)
					curTitle, curDesc = in["title"], in["description"]
					fmt.Fprint(rw, `{}`)
				})
				err := w.EditPull(t.Context(), repo, 7, tc.in, "new")
				if tc.refuse {
					if !errors.Is(err, forge.ErrRefused) || writes != 0 {
						t.Fatalf("got (err=%v, writes=%d), want (ErrRefused, 0)", err, writes)
					}
					return
				}
				if err != nil || writes != 1 || curTitle != tc.in {
					t.Fatalf("got (err=%v, writes=%d, title=%q), want (nil, 1, %q)", err, writes, curTitle, tc.in)
				}
			})
		}
	})

	t.Run("server flips draft", func(t *testing.T) {
		for _, startDraft := range []bool{false, true} {
			name := "false_to_true"
			if startDraft {
				name = "true_to_false"
			}
			t.Run(name, func(t *testing.T) {
				draft := startDraft
				title := "feature"
				if startDraft {
					title = "Draft: feature"
				}
				w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						switch r.URL.EscapedPath() {
						case glProjectPath:
							fmt.Fprint(rw, glProjectJSON)
						case glMRPath:
							fmt.Fprint(rw, mrStateJSON(7, 42, 42, draft, title, `"body"`, nil))
						}
						return
					}
					draft = !startDraft
					fmt.Fprint(rw, `{}`)
				})
				if err := w.EditPull(t.Context(), repo, 7, "feature", "body"); !errors.Is(err, forge.ErrUnknown) {
					t.Fatalf("got %v, want ErrUnknown", err)
				}
			})
		}
	})
}

func TestWriterNormalizationAndConfirmation(t *testing.T) {
	t.Run("normalized text and null body", func(t *testing.T) {
		descJSON := `null`
		noteBody := "hello\nworld"
		w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				switch r.URL.EscapedPath() {
				case glProjectPath:
					fmt.Fprint(rw, glProjectJSON)
				case glMRPath:
					fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", descJSON, nil))
				case glNotesPath + "/9":
					raw, _ := json.Marshal(noteBody)
					fmt.Fprintf(rw, `{"id":9,"body":%s,"system":false}`, raw)
				}
				return
			}
			rw.WriteHeader(http.StatusCreated)
			if r.URL.EscapedPath() == glNotesPath {
				fmt.Fprint(rw, `{"id":9}`)
			} else {
				fmt.Fprint(rw, `{"iid":7}`)
			}
		})
		if id, err := w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: ""}); err != nil || id != 7 {
			t.Fatalf("null body CreatePull: (%d, %v)", id, err)
		}
		descJSON = `"line1\nline2"`
		if err := w.Comment(t.Context(), repo, 7, "hello\r\nworld  \t\n"); err != nil {
			t.Fatalf("normalized Comment: %v", err)
		}
	})

	t.Run("silent mutations return ErrUnknown", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			mrJSON string
			op     func(*Writer) (int64, error)
			wantID int64
		}{
			{
				name:   "create source project mismatch",
				mrJSON: mrStateJSON(7, 99, 42, false, "T", `"B"`, nil),
				op: func(w *Writer) (int64, error) {
					return w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: "B"})
				},
				wantID: 7,
			},
			{
				name:   "create target project mismatch",
				mrJSON: mrStateJSON(7, 42, 99, false, "T", `"B"`, nil),
				op: func(w *Writer) (int64, error) {
					return w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: "B"})
				},
				wantID: 7,
			},
			{
				name:   "create missing source project",
				mrJSON: `{"iid":7,"draft":false,"source_branch":"topic","target_branch":"main","target_project_id":42,"title":"T","description":"B"}`,
				op: func(w *Writer) (int64, error) {
					return w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: "B"})
				},
				wantID: 7,
			},
			{
				name:   "create body mutated",
				mrJSON: mrStateJSON(7, 42, 42, false, "T", `"mutated"`, nil),
				op: func(w *Writer) (int64, error) {
					return w.CreatePull(t.Context(), repo, forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: "B"})
				},
				wantID: 7,
			},
			{
				name:   "edit body mutated",
				mrJSON: mrStateJSON(7, 42, 42, false, "T", `"mutated"`, nil),
				op:     func(w *Writer) (int64, error) { return 0, w.EditPull(t.Context(), repo, 7, "T", "B") },
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				wrote := false
				w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						switch r.URL.EscapedPath() {
						case glProjectPath:
							fmt.Fprint(rw, glProjectJSON)
						case glMRPath:
							if !wrote {
								fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "old", `"old"`, nil))
							} else {
								fmt.Fprint(rw, tc.mrJSON)
							}
						}
						return
					}
					wrote = true
					if r.Method == http.MethodPost {
						rw.WriteHeader(http.StatusCreated)
						fmt.Fprint(rw, `{"iid":7}`)
						return
					}
					fmt.Fprint(rw, `{}`)
				})
				id, err := tc.op(w)
				if id != tc.wantID || !errors.Is(err, forge.ErrUnknown) {
					t.Fatalf("got (%d, %v), want (%d, ErrUnknown)", id, err, tc.wantID)
				}
			})
		}
	})

	t.Run("comment verification rejects mutated or system note", func(t *testing.T) {
		for _, tc := range []struct {
			name, note string
		}{
			{"mutated body", `{"id":9,"body":"other","system":false}`},
			{"system true", `{"id":9,"body":"B","system":true}`},
			{"id mismatch", `{"id":10,"body":"B","system":false}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodGet {
						switch r.URL.EscapedPath() {
						case glProjectPath:
							fmt.Fprint(rw, glProjectJSON)
						case glMRPath:
							fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", `""`, nil))
						case glNotesPath + "/9":
							fmt.Fprint(rw, tc.note)
						}
						return
					}
					rw.WriteHeader(http.StatusCreated)
					fmt.Fprint(rw, `{"id":9}`)
				})
				if err := w.Comment(t.Context(), repo, 7, "B"); !errors.Is(err, forge.ErrUnknown) {
					t.Fatalf("got %v, want ErrUnknown", err)
				}
			})
		}
	})
}

func TestWriterLabelRefusals(t *testing.T) {
	var writes int
	labelsJSON := `[{"id":1,"name":"a,b"},{"id":2,"name":"scope::ready"},{"id":3,"name":"dup"},{"id":4,"name":"dup"}]`
	w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			writes++
			rw.WriteHeader(http.StatusInternalServerError)
			return
		}
		switch r.URL.EscapedPath() {
		case glProjectPath:
			fmt.Fprint(rw, glProjectJSON)
		case glMRPath:
			fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", `""`, nil))
		case glLabelsPath:
			fmt.Fprint(rw, labelsJSON)
		}
	})
	for _, name := range []string{"a,b", "scope::ready", "dup"} {
		if err := w.AddLabel(t.Context(), repo, 7, name); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("AddLabel(%q): got %v, want ErrRefused", name, err)
		}
		if err := w.RemoveLabel(t.Context(), repo, 7, name); !errors.Is(err, forge.ErrRefused) {
			t.Errorf("RemoveLabel(%q): got %v, want ErrRefused", name, err)
		}
	}
	if writes != 0 {
		t.Fatalf("refused labels sent %d writes", writes)
	}
}

func TestWriterStatusMappingAndRedaction(t *testing.T) {
	const leak = "server-secret-body"
	for _, tc := range []struct {
		name   string
		code   int
		header map[string]string
		want   error
		notErr error
	}{
		{"401", http.StatusUnauthorized, nil, forge.ErrUnauthorized, nil},
		{"403 retry-after", http.StatusForbidden, map[string]string{"Retry-After": "60"}, forge.ErrRateLimited, forge.ErrNotPermitted},
		{"403 denied", http.StatusForbidden, nil, forge.ErrNotPermitted, forge.ErrRateLimited},
		{"429", http.StatusTooManyRequests, nil, forge.ErrRateLimited, nil},
		{"404", http.StatusNotFound, nil, forge.ErrNotFound, nil},
		{"405", http.StatusMethodNotAllowed, nil, forge.ErrRefused, nil},
		{"409", http.StatusConflict, nil, forge.ErrRefused, nil},
		{"408", http.StatusRequestTimeout, nil, forge.ErrUnknown, forge.ErrRefused},
		{"500", http.StatusInternalServerError, nil, forge.ErrUnknown, nil},
		{"202 on comment", http.StatusAccepted, nil, forge.ErrUnknown, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					switch r.URL.EscapedPath() {
					case glProjectPath:
						fmt.Fprint(rw, glProjectJSON)
					case glMRPath:
						fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", `""`, nil))
					}
					return
				}
				for k, v := range tc.header {
					rw.Header().Set(k, v)
				}
				rw.WriteHeader(tc.code)
				fmt.Fprint(rw, leak)
			})
			err := w.Comment(t.Context(), repo, 7, "hello")
			if !errors.Is(err, tc.want) {
				t.Fatalf("got %v, want %v", err, tc.want)
			}
			if tc.name == "401" && !errors.Is(err, forge.ErrNotPermitted) {
				t.Errorf("401 must match ErrNotPermitted: %v", err)
			}
			if tc.notErr != nil && errors.Is(err, tc.notErr) {
				t.Errorf("unexpectedly matched %v: %v", tc.notErr, err)
			}
			assertNoLeak(t, err, leak, secret, writeSecret, "group", "127.0.0.1")
		})
	}

	t.Run("oversized success reply returns ErrUnknown", func(t *testing.T) {
		w := testWriter(t, "", func(rw http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				switch r.URL.EscapedPath() {
				case glProjectPath:
					fmt.Fprint(rw, glProjectJSON)
				case glMRPath:
					fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", `""`, nil))
				}
				return
			}
			rw.WriteHeader(http.StatusCreated)
			fmt.Fprint(rw, `{"id":9}`+strings.Repeat(" ", maxBody))
		})
		err := w.Comment(t.Context(), repo, 7, "hello")
		if !errors.Is(err, forge.ErrUnknown) {
			t.Fatalf("got %v, want ErrUnknown", err)
		}
		assertNoLeak(t, err, secret, writeSecret, "group", "127.0.0.1")
	})
}

func TestWriterUsesHTTP1WithoutKeepAlive(t *testing.T) {
	var seen []string
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			switch r.URL.EscapedPath() {
			case glProjectPath:
				fmt.Fprint(rw, glProjectJSON)
			case glMRPath:
				fmt.Fprint(rw, mrStateJSON(7, 42, 42, false, "T", `""`, nil))
			case glNotesPath + "/9":
				fmt.Fprint(rw, `{"id":9,"body":"hi","system":false}`)
			}
			return
		}
		mu.Lock()
		seen = append(seen, r.Proto)
		mu.Unlock()
		if !r.Close {
			t.Errorf("write request did not disable keep-alive (Connection: close missing)")
		}
		rw.WriteHeader(http.StatusCreated)
		fmt.Fprint(rw, `{"id":9}`)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL, secret)
	if err != nil {
		t.Fatal(err)
	}
	w, err := NewWriter(c, writeSecret)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Comment(t.Context(), repo, 7, "hi"); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(seen, []string{"HTTP/1.1"}) {
		t.Fatalf("write protocols = %v, want [HTTP/1.1]", seen)
	}
}
