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

// fake holds one pull request.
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

	pull  string // body of the reads
	after map[string]string
}

func pullBody(title, body string) string {
	return `{"number":7,"title":"` + title + `","body":"` + body + `","head":{"ref":"topic"},"base":{"ref":"main"}}`
}

func newWriter(t *testing.T) (*Writer, *fake) {
	f := &fake{t: t, conns: map[string]bool{}, pull: pullBody("old", ""),
		after: map[string]string{http.MethodPost: pullBody("T", "B"), http.MethodPatch: pullBody("T", "B")}}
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
		io.WriteString(w, f.pull)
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
	code, reply := http.StatusCreated, pullBody("T", "B")
	// Also with a bad status: only the status may decide.
	if !f.ignore {
		f.pull = f.after[r.Method]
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
}

// each runs every write once against its own fake server.
func each(t *testing.T, want error, fault func(*Writer, *fake)) {
	t.Helper()
	for _, op := range operations {
		w, f := newWriter(t)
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
		f.after[http.MethodPost] = strings.Replace(pullBody("T", "B"), ref, "other", 1)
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

// Nothing is written for a text that the client refuses.
func TestWriteRefused(t *testing.T) {
	w, f := newWriter(t)
	ctx := t.Context()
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
