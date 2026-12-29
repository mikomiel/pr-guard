//go:build unix

package hook

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
)

func TestTextCommand(t *testing.T) {
	all := []config.Check{{Name: "writer", Command: []string{"/w"}, Limit: time.Second}}
	for name, want := range map[string]struct {
		check *Check
		err   error
	}{
		"":       {},
		"writer": {check: &Check{Name: "writer", Stage: "text", Args: []string{"/w"}, Limit: time.Second}},
		"other":  {err: errText},
	} {
		got, err := TextCommand(all, config.Repository{Text: name})
		if !reflect.DeepEqual(got, want.check) || !errors.Is(err, want.err) {
			t.Errorf("%q: %+v, %v", name, got, err)
		}
	}
}

// answerWith returns a command that prints a file with these bytes.
func (f *fixture) answerWith(answer string) Check {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.out, "answer"), []byte(answer), 0o600); err != nil {
		f.t.Fatal(err)
	}
	c := script(`cat >"$OUT/stdin"; cat "$OUT/answer"`)
	c.Stage = "text"
	return c
}

func TestWrite(t *testing.T) {
	f := newFixture(t)
	base := f.ids("base")[0]
	in := TextInput{Base: base, Head: f.ids("add")[0], Title: "a title", Body: "a body",
		Inputs: map[string]any{"risk": "none"}}
	answer := func(message, title, body string) string {
		raw, err := json.Marshal(map[string]any{"version": 1, "result": "passed", "message": message, "title": title, "body": body})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}
	// The longest texts that the contract takes. json escapes each "<" to six bytes.
	long, title := strings.Repeat("<", 60000), strings.Repeat("é", 256)
	// With a head only body is used, so no other text can refuse.
	for _, raw := range []string{
		answer(long+"m", title+"t", long), answer("", "", long), `{"version":1,"result":"passed","body":"` + long + `"}`,
	} {
		got, res, err := f.Write(t.Context(), f.answerWith(raw), in)
		if err != nil || !res.Passed || got != (Texts{Body: long}) {
			t.Fatalf("with a head: %d, %+v, %v", len(got.Body), res, err)
		}
	}
	for _, raw := range []string{answer("m", "t", long+"b"), answer("m", "t", ""), `{"version":1,"result":"refused","text":"no","title":"t"}`} {
		if got, res, err := f.Write(t.Context(), f.answerWith(raw), in); err == nil || res.Passed || got != (Texts{}) {
			t.Fatalf("with a head: %d, %+v, %v", len(got.Body), res, err)
		}
	}
	if _, _, err := f.Write(t.Context(), f.answerWith(answer(long, title, long)), in); err != nil {
		t.Fatal(err)
	}
	want := `{"version":1,"check":"scan","stage":"text","repository":"` + f.Repo + `","base":"` + base +
		`","head":"` + in.Head + `","title":"a title","body":"a body","inputs":{"risk":"none"}}`
	if stdin := f.read("stdin"); stdin != want {
		t.Errorf("stdin = %s", stdin)
	}
	in.Head = ""
	got, res, err := f.Write(t.Context(), f.answerWith(answer(long, title, long)), in)
	if err != nil || !res.Passed || got != (Texts{long, title, long}) {
		t.Fatalf("%d, %+v, %v", len(got.Body), res, err)
	}
	got, res, err = f.Write(t.Context(), f.answerWith(`{"version":1,"result":"refused","text":"two\nlines"}`), in)
	if err != nil || res != (Result{Text: "two lines"}) || got != (Texts{}) || strings.Contains(f.read("stdin"), "head") {
		t.Errorf("refused: %+v, %+v, %v", got, res, err)
	}

	for name, raw := range map[string]string{
		"no message":          answer("", "t", "b"),
		"no title":            answer("m", "", "b"),
		"blank body":          answer("m", "t", " \n"),
		"long message":        answer(long+"m", "t", "b"),
		"long title":          answer("m", title+"t", "b"),
		"long body":           answer("m", "t", long+"b"),
		"two lines of title":  answer("m", "t\nu", "b"),
		"space around title":  answer("m", "t ", "b"),
		"control in message":  answer("m\x00", "t", "b"),
		"control in body":     answer("m", "t", "b\x1b[2J"),
		"invalid UTF-8":       strings.Replace(answer("m", "t", "marker"), "marker", "\xff", 1),
		"unknown field":       `{"version":1,"result":"passed","message":"m","title":"t","body":"b","x":1}`,
		"repeated name":       `{"version":1,"result":"passed","message":"m","title":"t","body":"b","body":"c"}`,
		"two answers":         answer("m", "t", "b") + answer("m", "t", "b"),
		"version":             strings.Replace(answer("m", "t", "b"), `"version":1`, `"version":2`, 1),
		"unknown result":      strings.Replace(answer("m", "t", "b"), "passed", "ok", 1),
		"passed with reason":  `{"version":1,"result":"passed","text":"no","message":"m","title":"t","body":"b"}`,
		"refused with a text": `{"version":1,"result":"refused","text":"no","body":"b"}`,
		"refused without why": `{"version":1,"result":"refused","text":" "}`,
	} {
		got, res, err := f.Write(t.Context(), f.answerWith(raw), in)
		if err == nil || err.Error() != "text command scan could not run: its answer is not valid" ||
			got != (Texts{}) || res != (Result{}) {
			t.Errorf("%s: %d, %+v, %v", name, len(got.Message), res, err)
		}
	}
	much := f.answerWith(answer("m", "t", "b") + strings.Repeat(" ", maxTextOutput))
	if _, res, err := f.Write(t.Context(), much, in); err == nil || res.Passed || !strings.Contains(err.Error(), "too much") {
		t.Errorf("much output: %+v, %v", res, err)
	}
	failed := f.answerWith(answer("m", "t", "b"))
	failed.Args[2] += "; exit 1"
	if got, res, err := f.Write(t.Context(), failed, in); err == nil || res.Passed || got != (Texts{}) {
		t.Errorf("exit status: %+v, %v", res, err)
	}
	for _, bad := range []TextInput{{Base: "main"}, {Base: base, Head: "HEAD"}, {Base: base, Parent: "bad"}, {Base: base, Tree: "bad"}, {}} {
		_, _, err := f.Write(t.Context(), f.answerWith(answer("m", "t", "b")), bad)
		if err == nil || !strings.HasSuffix(err.Error(), "not a full commit ID") {
			t.Errorf("%+v: %v", bad, err)
		}
	}
	// Optional context fields and omitted body with an existing pull request.
	ctxIn := TextInput{Base: base, Head: f.ids("add")[0], Handle: "work-1", Client: "example",
		Parent: base, Tree: strings.Repeat("a", 40), Paths: []string{"a.txt"}, Title: "t", Body: "b",
		Inputs: map[string]any{"risk": "low"}, PullRequest: &TextPull{Number: 7, Title: "PR", Body: "old"}}
	if got, res, err := f.Write(t.Context(), f.answerWith(`{"version":1,"result":"passed"}`), ctxIn); err != nil || !res.Passed || got != (Texts{}) {
		t.Fatalf("omitted body with pull_request: %+v, %+v, %v", got, res, err)
	}
	for _, want := range []string{`"handle":"work-1"`, `"client":"example"`, `"parent":"` + base + `"`,
		`"tree":"` + ctxIn.Tree + `"`, `"paths":["a.txt"]`, `"pull_request":{"number":7,"title":"PR","body":"old"}`} {
		if !strings.Contains(f.read("stdin"), want) {
			t.Errorf("stdin missing %s: %s", want, f.read("stdin"))
		}
	}
	for _, raw := range []string{
		`{"version":1,"result":"passed","body":""}`,
		`{"version":1,"result":"passed","body":null}`,
		`{"version":1,"result":"refused","text":"no","body":""}`,
		`{"version":1,"result":"refused","text":"no","body":null}`,
	} {
		if _, _, err := f.Write(t.Context(), f.answerWith(raw), ctxIn); err == nil {
			t.Errorf("with pull_request, %s must fail", raw)
		}
	}
	ctxIn.PullRequest = nil
	for _, raw := range []string{`{"version":1,"result":"passed"}`, `{"version":1,"result":"passed","body":null}`} {
		if _, _, err := f.Write(t.Context(), f.answerWith(raw), ctxIn); err == nil {
			t.Errorf("without pull_request, %s must fail", raw)
		}
	}
}

func TestRunContext(t *testing.T) {
	f := newFixture(t)
	c := script(`cat >"$OUT/stdin"; echo '{"version":1,"result":"passed"}'`)
	if _, err := f.Run(t.Context(), c, f.ids("add")); err != nil {
		t.Fatal(err)
	}
	if got := f.read("stdin"); strings.Contains(got, `"handle"`) || strings.Contains(got, `"client"`) || strings.Contains(got, `"inputs"`) {
		t.Errorf("unexpected context fields: %s", got)
	}
	f.Handle, f.Client, f.Inputs = "work-1", "example", map[string]any{"risk": "low"}
	if _, err := f.Run(t.Context(), c, f.ids("add")); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"handle":"work-1"`, `"client":"example"`, `"inputs":{"risk":"low"}`} {
		if !strings.Contains(f.read("stdin"), want) {
			t.Errorf("stdin missing %s: %s", want, f.read("stdin"))
		}
	}
}

// The example text command of docs/configuration.md works as the page says.
func TestDocumentedTextCommand(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Skip("no python3")
	}
	page, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, block, found := strings.Cut(string(page), "```python\n#!/usr/bin/python3\n")
	block, _, closed := strings.Cut(block, "```")
	if !found || !closed {
		t.Fatal("no example")
	}
	program := filepath.Join(t.TempDir(), "writer")
	if err := os.WriteFile(program, []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	f := newFixture(t)
	c := Check{Name: "writer", Stage: "text", Args: []string{python, "-I", program}, Limit: time.Minute}
	base, head := f.ids("base")[0], f.ids("add")[0]
	// The longest body that still fits with the line of the head.
	longest := strings.Repeat("é", (60000-len("\n\nHead: "+head))/2)
	for _, body := range []string{"It failed on an empty line.", "", longest} {
		in := TextInput{Base: base, Title: "Fix the parser", Body: body}
		if body == "" {
			body = in.Title
		}
		message := in.Title + "\n\n" + body
		for id, want := range map[string]Texts{"": {message, in.Title, body}, head: {Body: body + "\n\nHead: " + head}} {
			in.Head = id
			got, res, err := f.Write(t.Context(), c, in)
			if err != nil || !res.Passed || got != want {
				t.Errorf("%q, %d: %d, %+v, %v", id, len(body), len(got.Body), res, err)
			}
		}
	}
	// The message has the title twice, so it can be the longer one.
	_, res, err := f.Write(t.Context(), c, TextInput{Base: base, Title: strings.Repeat("t", 200), Body: longest[:59900]})
	if err != nil || res != (Result{Text: "the body is too long"}) {
		t.Errorf("long message: %+v, %v", res, err)
	}
	// What would not fit with the head is refused before the commit too.
	for _, id := range []string{"", head} {
		_, res, err := f.Write(t.Context(), c, TextInput{Base: base, Head: id, Title: "t", Body: longest + "x"})
		if err != nil || res != (Result{Text: "the body is too long"}) {
			t.Errorf("%q: %+v, %v", id, res, err)
		}
	}
}

// The configuration example of the same section loads, with its time limits.
func TestDocumentedTextConfiguration(t *testing.T) {
	page, err := os.ReadFile("../../docs/configuration.md")
	if err != nil {
		t.Fatal(err)
	}
	_, section, _ := strings.Cut(string(page), "### Text command")
	_, block, _ := strings.Cut(section, "```toml\n")
	block, _, _ = strings.Cut(block, "```")
	file := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(file, []byte(block), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(file)
	if err != nil {
		t.Fatal(err)
	}
	c, err := TextCommand(cfg.Checks, cfg.Repositories[0])
	if err != nil || c == nil || cfg.Repositories[0].SecretScan == config.SecretScanOff {
		t.Errorf("%+v, %v", c, err)
	}
}
