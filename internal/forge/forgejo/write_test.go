package forgejo

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/forge"
)

const writeMarker = "synthetic-write-marker"

// fake holds one pull request and the labels of one repository.
type fake struct {
	mu     sync.Mutex // the handler can still run when the client has given up
	t      *testing.T
	writes []string // method, path and body of each write request
	conns  map[string]bool
	// Faults of the next write.
	loseRequest, loseReply, ignore bool
	status                         int
	reply                          string // replaces the body of a success
	stall                          func() // runs before the answer to a write

	pull, labels, set string // bodies of the reads
	after             map[string]string
}

func pullBody(title, body string) string {
	return `{"number":7,"title":"` + title + `","body":"` + body + `","head":{"ref":"topic"},"base":{"ref":"main"}}`
}

func labelRow(id, name string, exclusive bool) string {
	x := "false"
	if exclusive {
		x = "true"
	}
	return `{"id":` + id + `,"name":"` + name + `","exclusive":` + x + `}`
}

func newWriter(t *testing.T) (*Writer, *fake) {
	f := &fake{t: t, conns: map[string]bool{}, pull: pullBody("old", ""), set: "[]",
		labels: "[" + labelRow("3", "bug", false) + "," + labelRow("5", "hold", false) + "]",
		after:  map[string]string{"POST pull": pullBody("T", "B"), "PATCH": pullBody("T", "B"), "POST label": "[" + labelRow("5", "hold", false) + "]", "DELETE": "[]"}}
	c := serve(t, f.serve)
	w, err := NewWriter(c, writeMarker)
	if err != nil {
		t.Fatal(err)
	}
	return w, f
}

func (f *fake) serve(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/sub/api/v1/repos/o/r/")
	want := marker
	if r.Method != http.MethodGet {
		want = writeMarker
	}
	if r.Header.Get("Authorization") != "token "+want {
		f.t.Errorf("%s %s: wrong token", r.Method, path)
	}
	if r.Method == http.MethodGet {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch path {
		case "labels":
			w.Header().Set("X-Total-Count", "2")
			io.WriteString(w, f.labels)
		case "issues/7/labels":
			io.WriteString(w, f.set)
		default:
			io.WriteString(w, f.pull)
		}
		return
	}
	body, _ := io.ReadAll(r.Body)
	f.mu.Lock()
	f.writes = append(f.writes, strings.TrimSpace(r.Method+" "+path+" "+string(body)))
	f.conns[r.RemoteAddr] = true
	f.mu.Unlock()
	if f.stall != nil {
		f.stall()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.loseRequest {
		panic(http.ErrAbortHandler)
	}
	key, code, reply := r.Method, http.StatusCreated, pullBody("T", "B")
	switch {
	case r.Method == http.MethodPost && path == "pulls":
		key = "POST pull"
	case r.Method == http.MethodPost:
		key, code, reply = "POST label", http.StatusOK, "[]"
	case r.Method == http.MethodDelete:
		code, reply = http.StatusNoContent, ""
	}
	// Also with a bad status: only the status may decide.
	if !f.ignore {
		if strings.HasSuffix(key, "label") || key == "DELETE" {
			f.set = f.after[key]
		} else {
			f.pull = f.after[key]
		}
	}
	if f.loseReply {
		panic(http.ErrAbortHandler)
	}
	if f.status != 0 {
		code, reply = f.status, marker
		w.Header().Set("Location", "/"+marker)
	}
	if f.reply != "" {
		reply = f.reply
	}
	w.WriteHeader(code)
	io.WriteString(w, reply)
}

func (f *fake) requests() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.writes)
}

// sent reports whether request is the method, the path and the JSON of want.
// The order of the keys of a JSON object is random.
func sent(request, want string) bool {
	got, w := strings.SplitN(request, " ", 3), strings.SplitN(want, " ", 3)
	var a, b any
	if len(w) < 3 {
		return request == want
	}
	return len(got) == 3 && slices.Equal(got[:2], w[:2]) &&
		json.Unmarshal([]byte(got[2]), &a) == nil && json.Unmarshal([]byte(w[2]), &b) == nil && reflect.DeepEqual(a, b)
}

// operations has each write with the request that it must send.
var operations = []struct {
	request string
	run     func(context.Context, *Writer) error
}{
	{`POST pulls {"head":"topic","base":"main","title":"T","body":"B"}`, func(ctx context.Context, w *Writer) error {
		n, err := w.CreatePull(ctx, "o/r", forge.NewPull{Head: "topic", Base: "main", Title: "T", Body: "B"})
		if err == nil && n != 7 {
			return errors.New("number and error do not agree")
		}
		return err
	}},
	{`PATCH pulls/7 {"title":"T","body":"B"}`, func(ctx context.Context, w *Writer) error { return w.EditPull(ctx, "o/r", 7, "T", "B") }},
	{`POST issues/7/labels {"labels":[5]}`, func(ctx context.Context, w *Writer) error { return w.AddLabel(ctx, "o/r", 7, "hold") }},
	{`DELETE issues/7/labels/hold`, func(ctx context.Context, w *Writer) error { return w.RemoveLabel(ctx, "o/r", 7, "hold") }},
}

// each runs every write once against its own fake server.
func each(t *testing.T, want error, fault func(*Writer, *fake)) {
	t.Helper()
	for i, op := range operations {
		w, f := newWriter(t)
		if i == 3 {
			f.set = "[" + labelRow("5", "hold", false) + "]"
		}
		fault(w, f)
		err := op.run(t.Context(), w)
		if want == nil && err != nil {
			t.Errorf("%s: %v", op.request, err)
		} else if want != nil {
			check(t, err, want)
			if strings.Contains(err.Error(), writeMarker) {
				t.Errorf("error shows the token: %v", err)
			}
		}
		if got := f.requests(); len(got) != 1 || !sent(got[0], op.request) {
			t.Errorf("%s: requests %q", op.request, got)
		}
	}
}

func TestWrites(t *testing.T) {
	each(t, nil, func(*Writer, *fake) {})
	each(t, forge.ErrUnknown, func(_ *Writer, f *fake) { f.loseRequest = true })
	each(t, forge.ErrUnknown, func(_ *Writer, f *fake) { f.loseReply = true })
	// A success status that the reads do not show.
	each(t, forge.ErrUnknown, func(_ *Writer, f *fake) { f.ignore = true })
	each(t, forge.ErrUnknown, func(w *Writer, f *fake) {
		w.http.Timeout = 500 * time.Millisecond
		f.stall = func() { time.Sleep(time.Second) }
	})
	// The read after the write fails: its class must not come through.
	each(t, forge.ErrUnknown, func(w *Writer, f *fake) {
		f.stall = func() { f.after = map[string]string{} }
	})
}

func TestWriteStatus(t *testing.T) {
	for status, want := range map[int]error{
		401: forge.ErrNotPermitted, 403: forge.ErrNotPermitted, 404: forge.ErrNotFound,
		409: forge.ErrRefused, 422: forge.ErrRefused, 423: forge.ErrRefused, 429: forge.ErrRefused,
		101: forge.ErrUnknown, 202: forge.ErrUnknown, 302: forge.ErrUnknown, 307: forge.ErrUnknown,
		500: forge.ErrUnknown, 503: forge.ErrUnknown,
	} {
		each(t, want, func(_ *Writer, f *fake) { f.status = status })
	}
	for i, want := range []error{forge.ErrRefused, forge.ErrUnknown} {
		w, f := newWriter(t)
		f.status = http.StatusBadRequest
		check(t, operations[i].run(t.Context(), w), want)
	}
	for _, ref := range []string{"topic", "main"} {
		w, f := newWriter(t)
		f.after["POST pull"] = strings.Replace(pullBody("T", "B"), ref, "other", 1)
		check(t, operations[0].run(t.Context(), w), forge.ErrUnknown)
	}
	// The number of the reply stays when only the read after it fails.
	for _, lost := range []bool{false, true} {
		w, f := newWriter(t)
		f.loseReply = lost
		f.after = map[string]string{}
		n, err := w.CreatePull(t.Context(), "o/r", forge.NewPull{Head: "topic", Base: "main", Title: "T"})
		check(t, err, forge.ErrUnknown)
		if (n == 7) == lost {
			t.Errorf("lost reply %v: number %d", lost, n)
		}
	}
	for _, reply := range []string{marker, `{}`, `{"number":0}`} {
		w, f := newWriter(t)
		f.reply = reply
		check(t, operations[0].run(t.Context(), w), forge.ErrUnknown)
	}
}

func TestWriteCanceled(t *testing.T) {
	w, f := newWriter(t)
	ctx, cancel := context.WithCancel(t.Context())
	release := make(chan struct{})
	f.stall = func() { cancel(); <-release }
	err := w.EditPull(ctx, "o/r", 7, "T", "B")
	close(release)
	check(t, err, forge.ErrUnknown)
	check(t, err, context.Canceled)
	// Nothing was sent, so the result is known.
	err = w.EditPull(ctx, "o/r", 7, "T", "B")
	if got := f.requests(); !errors.Is(err, context.Canceled) || errors.Is(err, forge.ErrUnknown) || len(got) != 1 {
		t.Errorf("%v, %q", err, got)
	}
}

func TestWriteConnection(t *testing.T) {
	w, f := newWriter(t)
	if w.http.Timeout != requestLimit {
		t.Errorf("time limit %v", w.http.Timeout)
	}
	for range 2 {
		if err := w.EditPull(t.Context(), "o/r", 7, "T", "B"); err != nil {
			t.Fatal(err)
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.conns) != 2 {
		t.Errorf("connections %d, want a new one for each write", len(f.conns))
	}
	// net/http repeats some requests on HTTP/2.
	var version int
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
		version = r.ProtoMajor
		rw.WriteHeader(http.StatusForbidden)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	c, err := New(server.URL, marker)
	if err != nil {
		t.Fatal(err)
	}
	w, err = NewWriter(c, writeMarker)
	if err != nil {
		t.Fatal(err)
	}
	transport := w.http.Transport.(*http.Transport)
	transport.ForceAttemptHTTP2 = true                                // as in http.DefaultTransport
	transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} // the test certificate
	check(t, w.EditPull(t.Context(), "o/r", 7, "T", "B"), forge.ErrNotPermitted)
	if version != 1 {
		t.Errorf("HTTP/%d", version)
	}
}

// Nothing is written for a label or a text that the client refuses.
func TestWriteRefused(t *testing.T) {
	w, f := newWriter(t)
	ctx := t.Context()
	var missing forge.MissingLabel
	if err := w.AddLabel(ctx, "o/r", 7, "Hold"); !errors.As(err, &missing) || missing.Name != "Hold" {
		t.Errorf("%v", err)
	}
	for _, test := range []struct {
		labels, name string
		run          func(context.Context, string, int64, string) error
	}{
		{labelRow("3", "a", false) + "," + labelRow("5", "a", false), "a", w.AddLabel},
		{labelRow("3", "s/a", true) + "," + labelRow("5", "b", false), "s/a", w.AddLabel},
		{labelRow("3", "..", false) + "," + labelRow("5", "a", false), "..", w.RemoveLabel},
		{labelRow("3", "s/.", false) + "," + labelRow("5", "a", false), "s/.", w.RemoveLabel},
		{labelRow("3", "a%2Fb", false) + "," + labelRow("5", "a/b", false), "a%2Fb", w.RemoveLabel},
	} {
		f.labels = "[" + test.labels + "]"
		check(t, test.run(ctx, "o/r", 7, test.name), forge.ErrRefused)
	}
	f.labels = "[" + labelRow("3", "a", false) + "," + labelRow("3", "a", false) + "]"
	check(t, w.AddLabel(ctx, "o/r", 7, "a"), forge.ErrUnavailable)
	f.labels = `[{"id":3,"name":"a"}]`
	check(t, w.AddLabel(ctx, "o/r", 7, "a"), forge.ErrInvalid)
	for _, pull := range []forge.NewPull{
		{Head: "o:topic", Base: "main", Title: "T"}, {Base: "main", Title: "T"}, {Head: "topic", Title: "T"},
		{Head: "topic", Base: "main"}, {Head: "topic", Base: "main", Title: strings.Repeat("x", 256)},
		{Head: "topic", Base: "main", Title: "T", Body: "\xff"},
	} {
		if _, err := w.CreatePull(ctx, "o/r", pull); err == nil || errors.Is(err, forge.ErrUnknown) {
			t.Errorf("%+v: %v", pull, err)
		}
	}
	if err := w.EditPull(ctx, "o/r", 7, "", "B"); err == nil {
		t.Error("empty title accepted")
	}
	if got := f.requests(); len(got) != 0 {
		t.Errorf("requests %q", got)
	}
	if _, err := NewWriter(w.client, "a b"); err == nil {
		t.Error("bad token accepted")
	}
	if _, err := NewWriter(w.client, marker); err == nil {
		t.Error("read token accepted for writes")
	}
}

// A number that is no pull request gets no label write.
func TestLabelNotAPull(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method != http.MethodGet:
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		case strings.HasSuffix(r.URL.Path, "/pulls/7"):
			w.WriteHeader(http.StatusNotFound)
		default:
			w.Header().Set("X-Total-Count", "1")
			io.WriteString(w, "["+labelRow("5", "hold", false)+"]")
		}
	})
	w, err := NewWriter(c, writeMarker)
	if err != nil {
		t.Fatal(err)
	}
	check(t, w.AddLabel(t.Context(), "o/r", 7, "hold"), forge.ErrNotFound)
	check(t, w.RemoveLabel(t.Context(), "o/r", 7, "hold"), forge.ErrNotFound)
}

// The labels of the repository come in pages, in the order of the names.
func TestLabelPages(t *testing.T) {
	var sent string
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			sent = string(body)
		case strings.HasSuffix(r.URL.Path, "/issues/7/labels"):
			io.WriteString(w, "["+labelRow("2", "z", false)+"]")
		case strings.HasSuffix(r.URL.Path, "/pulls/7"):
			io.WriteString(w, "{}")
		default:
			w.Header().Set("X-Total-Count", "2")
			if r.URL.Query().Get("page") == "1" {
				io.WriteString(w, "["+labelRow("9", "a", false)+"]")
			} else {
				io.WriteString(w, "["+labelRow("2", "z", false)+"]")
			}
		}
	})
	w, err := NewWriter(c, writeMarker)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.AddLabel(t.Context(), "o/r", 7, "z"); err != nil || strings.TrimSpace(sent) != `{"labels":[2]}` {
		t.Errorf("%v, %s", err, sent)
	}
}

// Forgejo takes an ID in the path as the name of another label first, also of
// one of the organization, which the list does not show.
func TestRemoveLabelByName(t *testing.T) {
	for name, want := range map[string]string{"hold": "hold", "7": "7", "s/a b": "s%2Fa%20b"} {
		var sent string
		c := serve(t, func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodDelete:
				sent = r.URL.EscapedPath()
				w.WriteHeader(http.StatusNoContent)
			case strings.HasSuffix(r.URL.Path, "/issues/7/labels"):
				io.WriteString(w, "[]")
			case strings.HasSuffix(r.URL.Path, "/pulls/7"):
				io.WriteString(w, "{}")
			default:
				w.Header().Set("X-Total-Count", "1")
				io.WriteString(w, "["+labelRow("5", name, false)+"]")
			}
		})
		w, err := NewWriter(c, writeMarker)
		if err != nil {
			t.Fatal(err)
		}
		if err := w.RemoveLabel(t.Context(), "o/r", 7, name); err != nil || !strings.HasSuffix(sent, "/issues/7/labels/"+want) {
			t.Errorf("%s: %v, %s", name, err, sent)
		}
	}
}
