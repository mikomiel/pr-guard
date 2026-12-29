//go:build linux || darwin

package backend

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// The command writes the head into its description. The file "mode" makes one
// of its two runs end in another way, and "runs" has one line for each run.
const writerScript = `in=$(cat)
head=$(printf '%s' "$in" | sed -n 's/.*"head":"\([0-9a-f]*\)".*/\1/p')
printf '%s\n' "$in" >>"$dir/runs"
mode=$(cat "$dir/mode" 2>/dev/null)
word=Head; [ "$mode" = secret ] && [ -n "$head" ] && word=secret
if [ -n "$head" ]; then
	[ "$mode" = fail ] && exit 7
	printf '{"version":1,"result":"passed","body":"%s: %s"}' "$word" "$head"
else
	case $mode in
	refuse) echo '{"version":1,"result":"refused","text":"no form"}' ;;
	long) printf '{"version":1,"result":"passed","message":"m","title":"t","body":"%060001d"}' 0 ;;
	wide) printf '{"version":1,"result":"passed","message":"m","title":"%s","body":"b"}' "$(printf 'ż%.0s' $(seq 128))" ;;
	message) echo '{"version":1,"result":"passed","message":"secret","title":"t","body":"b"}' ;;
	title) echo '{"version":1,"result":"passed","message":"m","title":"secret","body":"b"}' ;;
	draft) echo '{"version":1,"result":"passed","message":"m","title":"t","body":"secret"}' ;;
	*) printf '%s\n' '{"version":1,"result":"passed","message":"Written subject\n\nWritten message\n","title":"Written title","body":"Draft"}' ;;
	esac
fi`

func (f *publishing) withWriter() {
	f.t.Helper()
	path := f.script("writer", "dir='"+f.root+"'\n"+writerScript)
	entry := "[[repositories]]\n"
	f.configuration = strings.Replace(f.configuration, entry,
		"[[checks]]\nname = \"writer\"\ncommand = [\""+path+"\"]\ntimeout_seconds = 10\n"+entry+"text = \"writer\"\n", 1)
	for _, name := range []string{"scan", "rule"} {
		f.configuration = strings.Replace(f.configuration, "name = \""+name+"\"\n",
			"name = \""+name+"\"\ntimeout_seconds = 10\n", 1)
	}
}

func newWriting(t *testing.T) *publishing {
	t.Helper()
	f := newPublishing(t)
	f.withWriter()
	return f
}

func (f *publishing) refuseEdits(on bool) {
	f.edit = nil
	if on {
		f.edit = func(_ func(), w http.ResponseWriter) { w.WriteHeader(http.StatusForbidden) }
	}
}

func (f *publishing) mode(mode string) {
	f.t.Helper()
	f.put(filepath.Join(f.root, "mode"), mode)
}

func (f *publishing) runs() []string {
	f.t.Helper()
	data, err := os.ReadFile(filepath.Join(f.root, "runs"))
	if err != nil && !os.IsNotExist(err) {
		f.t.Fatal(err)
	}
	return strings.Split(string(data), "\n")[:strings.Count(string(data), "\n")]
}

// described expects the title of the command and its description for the tip of
// the remote branch.
func (f *publishing) described() {
	f.t.Helper()
	if p := f.pulls[0]; len(f.pulls) != 1 || p.title != "Written title" || p.body != "Head: "+f.remote() {
		f.t.Error(len(f.pulls), p.title, p.body, f.remote())
	}
}

// again changes the file and publishes it.
func (f *publishing) again(content string) string {
	f.t.Helper()
	f.put(filepath.Join(f.dir, "a.txt"), content)
	return f.publish("one", f.request())
}

func TestPublishText(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	f.published(f.publish("one", r))
	f.described()
	if got := f.out("-C", f.dir, "log", "-1", "--format=%B"); got != "Written subject\n\nWritten message" {
		t.Errorf("%q", got)
	}
	runs := f.runs()
	if len(runs) != 2 || f.edits != 0 || strings.Contains(runs[0], `"head"`) {
		t.Fatal(f.edits, runs)
	}
	for _, run := range runs {
		want(t, run, `"stage":"text"`, `"base":"`+f.base+`"`, `"title":"Add a file","body":"Because."`)
	}
	want(t, runs[1], `"head":"`+f.remote()+`"`)
	// A repeat writes nothing and runs nothing.
	f.published(f.publish("one", finishing(r)))
	if len(f.runs()) != 2 || f.edits != 0 {
		t.Error(len(f.runs()), f.edits)
	}

	// A new head gets a new description. It replaces what a person wrote, and
	// the title of the pull request stays.
	f.pulls[0].title, f.pulls[0].body = "Of a person", "Of a person"
	want(t, f.again("more\n"), `"outcome":"ok"`, `"pull_request":1`)
	if p := f.pulls[0]; p.title != "Of a person" || p.body != "Head: "+f.remote() || f.edits != 1 {
		t.Error(p, f.edits)
	}
}

func TestPublishTextRefused(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	for mode, reply := range map[string]string{
		"refuse":  `"requirements_not_met","problems":[{"message":"text command writer refused: no form`,
		"long":    `"backend_unavailable","problems":[{"message":"text command writer could not run`,
		"wide":    "too long for the forge",
		"message": "the secret scan, refused message, title, body",
		"title":   "the secret scan, refused message, title, body",
		"draft":   "the secret scan, refused message, title, body",
	} {
		f.mode(mode)
		f.nothing(f.publish("one", r), reply)
	}
	// The forge gets the title of the command, so only that one has a limit.
	f.mode("")
	long := r
	long.Title = strings.Repeat("ż", 128)
	f.published(f.publish("one", long))
	f.described()
}

// A description that is not written after the push makes the outcome uncertain,
// and a repeat writes it without a new commit.
func TestPublishTextMissing(t *testing.T) {
	for name, fault := range map[string]func(*publishing, bool){
		"the command fails":     func(f *publishing, on bool) { f.mode(map[bool]string{true: "fail"}[on]) },
		"the scan refuses":      func(f *publishing, on bool) { f.mode(map[bool]string{true: "secret"}[on]) },
		"the forge refuses":     func(f *publishing, on bool) { f.refuseEdits(on) },
		"the branch moves away": nil,
	} {
		for _, empty := range []bool{false, true} {
			t.Run(name+map[bool]string{true: ", empty paths"}[empty], func(t *testing.T) {
				f := newWriting(t)
				f.published(f.publish("one", f.request()))
				old := f.pulls[0].body
				f.put(filepath.Join(f.dir, "a.txt"), "more\n")
				r := f.request()
				moved := ""
				if fault != nil {
					fault(f, true)
				} else {
					publishStep = func(step string) {
						if step == "opened" && moved == "" {
							moved = f.moveBranch(f.remote())
						}
					}
				}
				got := f.publish("one", r)
				head := f.head()
				want(t, got, `"outcome":"uncertain"`, `"commit":"`+head+`"`, `"remote_tip":"`+head+`"`)
				if f.pulls[0].body != old || f.edits != 0 || f.pushes != 2 {
					t.Error(f.pulls[0].body, f.edits, f.pushes)
				}
				want(t, f.lanes(), `"unresolved":false`, `"pull_request":1,"head":"`+head+`"`)
				if fault != nil {
					fault(f, false)
				}
				publishStep = func(string) {}
				if empty {
					next := f.request()
					r = finishing(next)
				}
				want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":1`)
				if f.commits() != "2" || f.pushes != 2 || f.edits != 1 {
					t.Error(f.commits(), f.pushes, f.edits)
				}
				f.described()
				f.publish("one", r)
				if f.edits != 1 {
					t.Error("written again")
				}
			})
		}
	}
}

// A new pull request is not opened without its description. A repeat does both.
func TestPublishTextBeforeOpen(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	f.mode("fail")
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	if len(f.pulls) != 0 || f.pushes != 1 {
		t.Fatal(len(f.pulls), f.pushes)
	}
	f.mode("")
	f.published(f.publish("one", r))
	f.described()
}

func TestPublishTextStopped(t *testing.T) {
	for _, at := range []string{"committed", "pushed", "opened", "described"} {
		t.Run(at, func(t *testing.T) {
			f := newWriting(t)
			f.published(f.publish("one", f.request()))
			f.put(filepath.Join(f.dir, "a.txt"), "more\n")
			r := f.request()
			f.stop(at, r)
			publishStep = func(string) {}
			want(t, f.publish("one", r), `"outcome":"ok"`)
			if f.commits() != "2" || f.pushes != 2 || f.edits != 1 {
				t.Error(f.commits(), f.pushes, f.edits)
			}
			f.described()
		})
	}
}

// A repeat scans what the forge would get, not the texts of the request.
func TestPublishTextScannedAgain(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	f.refusePush = false
	f.script("scan", `if grep -q "Written title" files/title 2>/dev/null; then echo '{"version":1,"result":"refused","text":"x"}'
else echo '{"version":1,"result":"passed"}'; fi`)
	want(t, f.publish("one", r), "the secret scan, refused title, body")
	if f.pushes != 0 || len(f.pulls) != 0 {
		t.Error(f.pushes, len(f.pulls))
	}
}

// A repeat that only has to write the description needs the write token.
func TestRefreshTextWithoutWriteToken(t *testing.T) {
	f := newWriting(t)
	f.published(f.publish("one", f.request()))
	f.advance("n.txt", "new\n")
	f.refuseEdits(true)
	f.refresh(`"outcome":"uncertain"`)
	f.refuseEdits(false)
	f.configuration = strings.Replace(f.configuration, "write_token = ", "# ", 1)
	f.refresh(`"outcome":"uncertain"`)
	if f.edits != 0 {
		t.Error(f.edits)
	}
}

// A commit from before the operator added the command is described when its pull
// request is opened, also if it was pushed already.
func TestPublishTextAddedLater(t *testing.T) {
	for name, stop := range map[string]func(*publishing, contract.PublishRequest){
		"not pushed": func(f *publishing, r contract.PublishRequest) {
			f.refusePush = true
			want(f.t, f.publish("one", r), `"outcome":"uncertain"`)
			f.refusePush = false
		},
		"pushed": func(f *publishing, r contract.PublishRequest) { f.stop("pushed", r) },
	} {
		t.Run(name, func(t *testing.T) {
			f := newPublishing(t)
			r := f.request()
			stop(f, r)
			publishStep = func(string) {}
			f.withWriter()
			f.published(f.publish("one", r))
			if p := f.pulls[0]; p.title != "Add a file" || p.body != "Head: "+f.remote() {
				t.Error(p)
			}
		})
	}
}

// A new pull request is named by lanes even if the step after its creation fails.
func TestPublishTextMovedAfterOpen(t *testing.T) {
	f := newWriting(t)
	publishStep = func(step string) {
		if step == "opened" {
			f.moveBranch(f.remote())
		}
	}
	r := f.request()
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	// The head is the pushed commit, not the one that others added.
	want(t, f.lanes(), `"pull_request":1,"head":"`+f.head()+`"`)
}

// The command does not run where no pull request can be opened.
func TestPublishTextInTarget(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	f.stop("pushed", r)
	publishStep = func(string) {}
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", f.remote())
	f.mode("fail")
	want(t, f.publish("one", r), `"requirements_not_met"`, "The target branch has the commit already")
}

// A pull request that is opened in such a moment has no description yet.
func TestPublishTextInTargetOpened(t *testing.T) {
	f := newWriting(t)
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	f.refusePush = false
	f.git("-C", "owner/name.git", "fetch", "--quiet", f.dir, "HEAD")
	f.git("-C", "owner/name.git", "update-ref", "refs/heads/main", "FETCH_HEAD")
	publishStep = func(step string) {
		if step == "pushed" {
			f.pulls = append(f.pulls, fakePull{branch: f.handle, head: f.remote()})
		}
	}
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	publishStep = func(string) {}
	want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":1`)
	if p := f.pulls[0]; p.body != "Head: "+f.remote() {
		t.Error(p)
	}
}

// A conflict is ok only after the description that an earlier refresh has left
// behind is written.
func TestRefreshTextConflict(t *testing.T) {
	f := newWriting(t)
	f.published(f.publish("one", f.request()))
	f.advance("n.txt", "new\n")
	f.refuseEdits(true)
	f.refresh(`"outcome":"uncertain"`)
	base := f.out("-C", "seed", "rev-parse", "HEAD")
	f.advance("a.txt", "theirs\n")
	f.refresh(`"outcome":"uncertain"`, `"state":"resolving"`)
	f.refuseEdits(false)
	f.refresh(`"outcome":"ok"`, `"state":"resolving"`)
	f.described()
	runs := f.runs()
	want(t, runs[len(runs)-1], `"base":"`+base+`"`)
}

// A commit that only the workspace has stays unfinished after a conflict.
func TestRefreshTextConflictUnfinished(t *testing.T) {
	f := newWriting(t)
	f.published(f.publish("one", f.request()))
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	r := f.request()
	f.refusePush = true
	want(t, f.publish("one", r), `"outcome":"uncertain"`)
	f.refusePush = false
	f.advance("a.txt", "theirs\n")
	f.refresh(`"state":"resolving"`)
	want(t, f.publish("one", r), `"reason":"unresolved"`)
	f.resolve("abort", `"state":"aborted"`)
	want(t, f.publish("one", r), `"outcome":"ok"`, `"pull_request":1`)
	f.described()
}

// With two open pull requests no refresh could write the description.
func TestRefreshTextAmbiguous(t *testing.T) {
	f := newWriting(t)
	f.published(f.publish("one", f.request()))
	f.pulls = append(f.pulls, f.pulls[0])
	f.advance("n.txt", "new\n")
	f.unmoved(func() { f.refresh(`"reason":"ambiguous_match"`) })
}

func TestRefreshTextMissing(t *testing.T) {
	for name, fault := range map[string]func(*publishing, bool){
		"the command fails": func(f *publishing, on bool) { f.mode(map[bool]string{true: "fail"}[on]) },
		"the forge refuses": func(f *publishing, on bool) { f.refuseEdits(on) },
		"the push is lost":  func(f *publishing, on bool) { f.refusePush = on },
		"stopped":           nil,
	} {
		t.Run(name, func(t *testing.T) {
			f := newWriting(t)
			f.published(f.publish("one", f.request()))
			f.advance("n.txt", "new\n")
			if fault != nil {
				fault(f, true)
				f.refresh(`"outcome":"uncertain"`)
				fault(f, false)
			} else {
				f.interrupt("pushed", func() { f.refresh() })
				publishStep = func(string) {}
			}
			f.refresh(`"outcome":"ok"`)
			if f.pushes != 2 || f.edits != 1 {
				t.Error(f.pushes, f.edits)
			}
			f.described()
			f.refresh(`"state":"current"`)
			if f.edits != 1 {
				t.Error("written again")
			}
		})
	}
}

// A completed merge has a new description, as a clean one.
func TestResolveText(t *testing.T) {
	f := newWriting(t)
	f.published(f.publish("one", f.request()))
	f.advance("a.txt", "theirs\n")
	f.refresh(`"state":"resolving"`)
	before := len(f.runs())
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.complete(nil, `"outcome":"ok"`, `"state":"updated"`)
	if len(f.runs()) == before {
		t.Error("the command did not run")
	}
	f.described()
}

func (f *publishing) callAs(client, op string, args any) string {
	f.t.Helper()
	raw, err := json.Marshal(args)
	if err != nil {
		f.t.Fatal(err)
	}
	req := `{"version":1,"session":"one","client":"` + client + `","operation":"` + op + `","arguments":` + string(raw) + `}`
	var out bytes.Buffer
	if err := Serve(f.loaded(), strings.NewReader(req), &out, watch); err != nil {
		f.t.Fatal(err)
	}
	return out.String()
}

func TestPublishTextContextAndKeepBody(t *testing.T) {
	f := newWriting(t)
	f.configuration += "\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"Risk.\"\nrequired=true\n"
	writer := `in=$(cat); printf '%s\n' "$in" >>"$dir/runs"
head=$(printf '%s' "$in" | sed -n 's/.*"head":"\([0-9a-f]*\)".*/\1/p')
repo=$(printf '%s' "$in" | sed -n 's/.*"repository":"\([^"]*\)".*/\1/p')
tree=$(printf '%s' "$in" | sed -n 's/.*"tree":"\([0-9a-f]*\)".*/\1/p')
if [ -n "$head" ]; then
	if [ -f "$dir/keep" ]; then echo '{"version":1,"result":"passed"}'; else printf '{"version":1,"result":"passed","body":"Head: %s"}' "$head"; fi
else
	[ "$(git --git-dir "$repo" cat-file -t "$tree")" = tree ] || exit 9
	printf '%s\n' '{"version":1,"result":"passed","message":"Sub\n\nMsg\n","title":"PR Title","body":"Draft"}'
fi`
	f.script("writer", "dir='"+f.root+"'\n"+writer)
	f.script("rule", "dir='"+f.root+"'\ncat >>\"$dir/checks\"; echo '{\"version\":1,\"result\":\"passed\"}'")

	r1 := f.request()
	r1.Title, r1.Body, r1.Inputs = "First", "First body", map[string]any{"risk": "low"}
	f.published(f.callAs("agent-1", "publish", r1))
	runs := f.runs()
	for _, s := range []string{`"handle":"` + f.handle + `"`, `"client":"agent-1"`, `"inputs":{"risk":"low"}`,
		`"parent":"` + f.base + `"`, `"paths":["a.txt"]`, `"tree":"`} {
		want(t, runs[0], s)
	}
	checksRaw, err := os.ReadFile(filepath.Join(f.root, "checks"))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"handle":"` + f.handle + `"`, `"client":"agent-1"`, `"inputs":{"risk":"low"}`} {
		want(t, string(checksRaw), s)
	}

	// Commit 2 passes live PR metadata and preserves Commit 1's texts/inputs for Run 2.
	f.pulls[0].title, f.pulls[0].body = "Human Title", "Human Body"
	f.put(filepath.Join(f.dir, "a.txt"), "more\n")
	r2 := f.request()
	r2.Title, r2.Body, r2.Inputs = "Second", "Second body", map[string]any{"risk": "high"}
	want(t, f.callAs("agent-2", "publish", r2), `"outcome":"ok"`, `"pull_request":1`)
	runs = f.runs()
	want(t, runs[2], `"client":"agent-2"`, `"title":"Second"`, `"body":"Second body"`,
		`"inputs":{"risk":"high"}`, `"pull_request":{"number":1,"title":"Human Title","body":"Human Body"}`)
	want(t, runs[3], `"client":"agent-2"`, `"title":"First"`, `"body":"First body"`,
		`"inputs":{"risk":"low"}`, `"pull_request":{"number":1,"title":"Human Title","body":"Human Body"}`)

	// Refresh falls back to record.Client; resolve by a distinct client uses the caller's name.
	f.pulls[0].body = "Edited"
	f.advance("n.txt", "new\n")
	f.refresh(`"outcome":"ok"`)
	want(t, f.runs()[4], `"client":"agent-2"`, `"title":"First"`, `"body":"First body"`, `"inputs":{"risk":"low"}`,
		`"pull_request":{"number":1,"title":"Human Title","body":"Edited"}`)
	f.advance("a.txt", "theirs\n")
	f.refresh(`"state":"resolving"`)
	f.put(filepath.Join(f.dir, "a.txt"), "both\n")
	f.pulls[0].body = "Edited"
	f.put(filepath.Join(f.root, "keep"), "1")
	if err := os.WriteFile(filepath.Join(f.root, "checks"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	edits := f.edits
	want(t, f.callAs("agent-3", "resolve", map[string]any{"handle": f.handle, "step": contract.StepComplete}), `"outcome":"ok"`, `"state":"updated"`)
	want(t, f.runs()[5], `"client":"agent-3"`, `"title":"First"`, `"body":"First body"`, `"inputs":{"risk":"low"}`,
		`"pull_request":{"number":1,"title":"Human Title","body":"Edited"}`)
	resolveChecks, err := os.ReadFile(filepath.Join(f.root, "checks"))
	if err != nil {
		t.Fatal(err)
	}
	want(t, string(resolveChecks), `"handle":"`+f.handle+`"`, `"client":"agent-3"`, `"inputs":{"risk":"high"}`)
	if f.edits != edits || f.pulls[0].body != "Edited" {
		t.Errorf("omitted body edited PR: edits %d->%d, body=%q", edits, f.edits, f.pulls[0].body)
	}
}
