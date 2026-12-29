//go:build linux || darwin

package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/store"
)

// checked returns the reply of a preview as a client gets it.
func checked(t *testing.T, got, argument string) contract.Response {
	t.Helper()
	var reply struct {
		contract.Response
		Data *contract.Report `json:"data"`
	}
	if err := json.Unmarshal([]byte(got), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Data != nil {
		reply.Response.Data = *reply.Data
	}
	return contract.Preview(t.Context(), func(context.Context, contract.PreviewRequest) contract.Response {
		return reply.Response
	}, 1, json.RawMessage(argument))
}

// reported returns the report of a preview that the contract accepts.
func reported(t *testing.T, cfg *config.Config, session, argument string) contract.Report {
	t.Helper()
	got := call(t, cfg, session, "preview", argument)
	report, ok := checked(t, got, argument).Data.(contract.Report)
	if !ok {
		t.Fatal("no report:", got)
	}
	return report
}

func (f *fixture) reported(cfg *config.Config, session, argument string) contract.Report {
	f.t.Helper()
	got := f.call(cfg, session, "preview", argument)
	report, ok := checked(f.t, got, argument).Data.(contract.Report)
	if !ok {
		f.t.Fatal("no report:", got)
	}
	return report
}

// lane is a prepared workspace with the files a, b and c in its base.
func lane(t *testing.T) (f *fixture, cfg *config.Config, handle, argument, dir string) {
	t.Helper()
	return initLane(t, newFixture(t))
}

func laneParallel(t *testing.T) (f *fixture, cfg *config.Config, handle, argument, dir string) {
	t.Helper()
	return initLane(t, newParallelFixture(t))
}

func initLane(t *testing.T, f *fixture) (*fixture, *config.Config, string, string, string) {
	t.Helper()
	for _, name := range []string{"a", "b", "c"} {
		write(t, filepath.Join(f.root, "seed", name), name+"\n")
	}
	f.git("-C", "seed", "add", ".")
	f.git("-C", "seed", "commit", "--quiet", "-m", "files")
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main")
	cfg := f.config("agent", "")
	handle, argument := f.prepare(cfg, "one")
	return f, cfg, handle, argument, filepath.Join(f.root, "work", handle)
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

// everything is each file of the workspace, of the private clone with its
// worktrees and refs, and of the repository on the forge.
func (f *fixture) everything() string {
	f.t.Helper()
	var all strings.Builder
	for _, dir := range []string{"work", "state/clones", "owner"} {
		err := filepath.WalkDir(filepath.Join(f.root, dir), func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			var content []byte
			if info.Mode().IsRegular() {
				if content, err = os.ReadFile(path); err != nil {
					return err
				}
			}
			fmt.Fprintln(&all, path, info.Mode(), info.ModTime().UnixNano(), sha256.Sum256(content))
			return nil
		})
		if err != nil {
			f.t.Fatal(err)
		}
	}
	return all.String()
}

func TestPreview(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, dir := laneParallel(t)
	clean := f.reported(cfg, "one", argument)
	out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
	if err != nil {
		t.Fatal(err)
	}
	head := strings.TrimSpace(string(out))
	if clean.Repository != "sample" || clean.Handle != handle || clean.Base != head || clean.Tip != contract.TipAbsent ||
		len(clean.Changes) != 0 || len(clean.Requirements) != 0 || clean.Inputs != nil {
		t.Error(clean)
	}

	write(t, filepath.Join(dir, "a"), "unstaged\n")
	write(t, filepath.Join(dir, "b"), "staged\n")
	f.git("-C", dir, "add", "b")
	f.git("-C", dir, "mv", "c", "d")
	write(t, filepath.Join(dir, "new"), "new\n")
	before := f.everything()
	changed := f.reported(cfg, "one", argument)
	want := []contract.Change{{Status: " M", Path: "a"}, {Status: "M ", Path: "b"},
		{Status: "R ", Path: "d", From: "c"}, {Status: "??", Path: "new"}}
	if !slices.Equal(changed.Changes, want) || changed.Snapshot == clean.Snapshot {
		t.Error(changed.Changes)
	}
	if after := f.everything(); after != before {
		t.Errorf("preview changed something:\n%s\nwas:\n%s", after, before)
	}

	// The branch of the publication is on the forge.
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main:refs/heads/"+handle)
	pushed := f.reported(cfg, "one", argument)
	if pushed.Tip != head || pushed.Snapshot == changed.Snapshot || f.log.Len() != 0 {
		t.Error(pushed.Tip, f.log.String())
	}
}

// Without the remote branch there is no tip, never "absent", and still a report.
func TestPreviewWithoutTip(t *testing.T) {
	t.Parallel()
	f, cfg, _, argument, _ := laneParallel(t)
	hung := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-hung:
		}
	}))
	defer server.Close()
	defer close(hung)
	cases := map[string]struct {
		change func(*config.Config)
		line   string
	}{
		"down":  {func(c *config.Config) { c.Forge.URL = "http://127.0.0.1:1" }, "cannot read the remote branch"},
		"hangs": {func(c *config.Config) { c.Forge.URL = server.URL }, "cannot read the remote branch"},
		"token": {func(c *config.Config) { c.Forge.Token.File += "-none" }, "cannot read the token"},
		// Its own limit is longer than tipLimit.
		"slow token": {func(c *config.Config) {
			c.Forge.Token.File, c.Forge.Token.Command, c.Forge.Token.Limit = "", []string{"/bin/sleep", "60"}, time.Minute
		}, "cannot read the token"},
		"forge": {func(c *config.Config) { c.Forge = nil }, "the forge is not configured"},
	}
	var logged strings.Builder
	f.hooks = hooks{tipLimit: 2 * time.Second, diagnostics: &logged}
	for name, test := range cases {
		forge, repositories := *cfg.Forge, slices.Clone(cfg.Repositories)
		broken := *cfg
		broken.Forge, broken.Repositories = &forge, repositories
		test.change(&broken)
		logged.Reset()
		start := time.Now()
		if report := f.reported(&broken, "one", argument); report.Tip != "" || time.Since(start) > 20*time.Second {
			t.Error(name, report.Tip, time.Since(start))
		}
		if logged.String() != "pr-guard: backend: "+test.line+"\n" {
			t.Error(name, logged.String())
		}
	}
}

func TestPreviewHolder(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, _ := laneParallel(t)
	for _, session := range []string{"two", ""} {
		f.setLease(handle, time.Minute)
		f.reported(cfg, session, argument)
		if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
			t.Error("renewed by", session)
		}
	}
	// An ended lease is renewed too.
	f.setLease(handle, -time.Minute)
	f.reported(cfg, "one", argument)
	if f.leaseEnd(handle).Before(time.Now().Add(29 * time.Minute)) {
		t.Error("not renewed")
	}
	f.setLease(handle, 2*time.Hour)
	f.reported(cfg, "two", argument)
	if f.leaseEnd(handle).After(time.Now().Add(30 * time.Minute)) {
		t.Error("not cut")
	}
	for _, got := range []string{
		f.call(f.config("second", ""), "one", "preview", argument),
		f.call(cfg, "one", "preview", `{"handle":"work-none"}`),
	} {
		if got != unknown {
			t.Error(got)
		}
	}
	lost := f.config("agent", "")
	lost.Principal = ""
	if got := f.call(lost, "one", "preview", argument); got != refused {
		t.Error(got)
	}

	// A running write holds the record: the report comes, the lease stays.
	f.log.Reset()
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	f.setLease(handle, time.Minute)
	lock := mustLock(t, records, handle)
	f.reported(cfg, "one", argument)
	if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) || f.log.Len() != 0 {
		t.Error("renewed beside a write, or told as a failure:", f.log.String())
	}
	lock.Close()

	// A call without a label is not the holder of a released workspace.
	f.edit(handle, func(r map[string]any) { r["holder"] = "" })
	f.setLease(handle, time.Minute)
	f.reported(cfg, "", argument)
	if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
		t.Error("renewed without a label")
	}
}

func TestPreviewRefused(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, dir := laneParallel(t)
	// refusal previews and expects the reply, and no renewal.
	refusal := func(parts ...string) {
		t.Helper()
		f.setLease(handle, time.Minute)
		want(t, f.call(cfg, "one", "preview", argument), append(parts, `"outcome":"refused"`)...)
		if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
			t.Error("renewed by a refused preview")
		}
	}
	write(t, filepath.Join(dir, "p"), "version https://git-lfs.github.com/spec/v1\n")
	refusal(`"reason":"requirements_not_met"`, "Git LFS content is not supported")
	if err := os.Remove(filepath.Join(dir, "p")); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(f.state, "clones", "sample.git", "worktrees", handle, "index.lock")
	write(t, index, "")
	refusal(`"reason":"busy"`)
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}

	// The reason is the one of prepare, and the problem names the key.
	f.git("-C", dir, "config", "user.name", "x")
	f.setLease(handle, time.Minute)
	unsafe := checked(t, f.call(cfg, "one", "preview", argument), argument)
	if unsafe.Reason != contract.BackendUnavailable || unsafe.Problems == nil || !strings.HasSuffix((*unsafe.Problems)[0].Message, ": user.name") {
		t.Error(unsafe.Reason, unsafe.Problems)
	}
	f.git("-C", dir, "config", "--unset", "user.name")

	// An unfinished publication can be previewed, an unfinished preparation not.
	f.edit(handle, func(r map[string]any) {
		r["unresolved"], r["publication"] = true, map[string]any{"request": map[string]any{"snapshot": "s", "expected_tip": "absent"}}
	})
	f.reported(cfg, "one", argument)
	var inode any
	// The preview has closed the record: it has no commit.
	f.edit(handle, func(r map[string]any) { inode, r["inode"], r["unresolved"] = r["inode"], 0, true })
	refusal(`"reason":"unresolved"`)
	records, err := store.Open(f.state, "workspaces")
	if err != nil {
		t.Fatal(err)
	}
	defer records.Close()
	lock := mustLock(t, records, handle)
	if got := f.call(cfg, "one", "preview", argument); got != busy {
		t.Error(got)
	}
	lock.Close()
	f.edit(handle, func(r map[string]any) { r["inode"], r["unresolved"] = inode, false })

	// A directory with the same .git content is not the worktree. Git does not
	// run in it: it would report its file.
	link, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, dir+"-old"); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(dir, ".git"), string(link))
	write(t, filepath.Join(dir, "foreign"), "x")
	refusal(`"reason":"requirements_not_met"`, "no longer the worktree")
	if strings.Contains(f.log.String(), f.root) {
		t.Error("the operator line has a path:", f.log.String())
	}
}

// The directory is swapped after its proof, while the remote branch is read.
func TestPreviewMovedDuringTip(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, dir := laneParallel(t)
	link, err := os.ReadFile(filepath.Join(dir, ".git"))
	if err != nil {
		t.Fatal(err)
	}
	var swap sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		swap.Do(func() {
			if err := os.Rename(dir, dir+"-old"); err != nil {
				t.Error(err)
			}
			write(t, filepath.Join(dir, ".git"), string(link))
			write(t, filepath.Join(dir, "foreign"), "x")
		})
		http.NotFound(w, r)
	}))
	defer server.Close()
	cfg.Forge.URL = server.URL
	f.setLease(handle, time.Minute)
	want(t, f.call(cfg, "one", "preview", argument), `"reason":"requirements_not_met"`, "no longer the worktree")
	if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
		t.Error("renewed by a refused preview")
	}
}

// The changes do not show a commit by hand, so the report names it. It gives no
// command: the clone cannot tell a commit of the workspace from a newer one of the
// target branch, and a reset would give the files of that one to the workspace.
func TestPreviewOtherHead(t *testing.T) {
	t.Parallel()
	f, cfg, _, argument, dir := laneParallel(t)
	cfg.Repositories[0].Checks = []string{"secrets"}
	base := f.reported(cfg, "one", argument)
	seen := map[string]bool{base.Snapshot: true}
	other := func(name string) {
		t.Helper()
		out, err := exec.Command("git", "-C", dir, "rev-parse", "HEAD").Output()
		if err != nil {
			t.Fatal(err)
		}
		got := f.reported(cfg, "one", argument)
		if len(got.Changes) != 0 || len(got.Requirements) != 2 || got.Requirements[1] != base.Requirements[0] {
			t.Fatal(name, got.Changes, got.Requirements)
		}
		if seen[got.Snapshot] {
			t.Error(name, "the snapshot is not new")
		}
		seen[got.Snapshot] = true
		first := got.Requirements[0]
		// A check with the same name would make the report invalid.
		if first.Evidence != "failed" || !strings.Contains(first.Name, strings.TrimSpace(string(out))) ||
			strings.Contains(first.Name, "git ") || len(first.Name) <= config.MaxCheckName {
			t.Error(name, first)
		}
	}
	f.git("-C", dir, "checkout", "--quiet", "--detach", "HEAD~1")
	other("older:")
	// The clone does not know that this commit is from the target branch.
	write(t, filepath.Join(f.root, "seed", "a"), "upstream\n")
	f.git("-C", "seed", "commit", "--quiet", "-am", "upstream")
	f.git("-C", "seed", "push", "--quiet", "../owner/name.git", "main")
	f.git("-C", dir, "fetch", "--quiet", filepath.Join(f.root, "owner", "name.git"), "main")
	f.git("-C", dir, "checkout", "--quiet", "--detach", "FETCH_HEAD")
	other("upstream:")
	f.git("-C", dir, "checkout", "--quiet", "--detach", base.Base)
	write(t, filepath.Join(dir, "a"), "committed\n")
	f.git("-C", dir, "commit", "--quiet", "-am", "by hand")
	other("by hand:")
	f.git("-C", dir, "checkout", "--quiet", "--orphan", "new")
	want(t, f.call(cfg, "one", "preview", argument), `"reason":"requirements_not_met"`, "HEAD is not a commit")
}

// The adapter drops a reply over its limit.
func TestPreviewTooLarge(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, dir := laneParallel(t)
	// Short enough for the path limit of macOS.
	deep := filepath.Join(dir, strings.Repeat("d", 200), strings.Repeat("e", 200))
	for i := range 2400 {
		write(t, filepath.Join(deep, fmt.Sprintf("%0100d", i)), "")
	}
	f.setLease(handle, time.Minute)
	got := f.call(cfg, "one", "preview", argument)
	if len(got) > maxRequest {
		t.Fatal("reply of", len(got))
	}
	want(t, got, `"reason":"requirements_not_met"`, "too many changes")
	if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
		t.Error("renewed by a refused preview")
	}
}

// Each configured check is a gap until something runs it.
func TestPreviewConfiguredChecks(t *testing.T) {
	t.Parallel()
	f, cfg, handle, argument, _ := laneParallel(t)
	cfg.Repositories[0].Checks = []string{"secrets", "test"}
	want := []contract.Requirement{{Name: "secrets", Evidence: "missing"}, {Name: "test", Evidence: "missing"}}
	if got := f.reported(cfg, "one", argument).Requirements; !slices.Equal(got, want) {
		t.Error(got)
	}
	// Without the entry, an empty list would hide the checks.
	cfg.Repositories[0].Alias = "renamed"
	f.log.Reset()
	f.setLease(handle, time.Minute)
	if got := f.call(cfg, "one", "preview", argument); got != refused {
		t.Error(got)
	}
	if f.log.String() != "pr-guard: backend: the repository of the workspace is not configured\n" {
		t.Error(f.log.String())
	}
	if f.leaseEnd(handle).After(time.Now().Add(time.Minute)) {
		t.Error("renewed by a refused preview")
	}
}

// The contract drops a problem whose line is too long.
func TestPreviewLongProblem(t *testing.T) {
	t.Parallel()
	f, cfg, _, argument, dir := laneParallel(t)
	write(t, filepath.Join(dir, strings.Repeat("\x01", 200)), "version https://git-lfs.github.com/spec/v1\n")
	got := checked(t, f.call(cfg, "one", "preview", argument), argument)
	if got.Reason != contract.RequirementsNotMet || got.Problems == nil ||
		!strings.HasPrefix((*got.Problems)[0].Message, "Git LFS content is not supported") {
		t.Error(got.Reason, got.Problems)
	}
}

func TestPreviewDeclaredInputs(t *testing.T) {
	t.Parallel()
	f, cfg, _, argument, _ := laneParallel(t)
	if raw := f.call(cfg, "one", "preview", argument); strings.Contains(raw, `"inputs"`) {
		t.Fatalf("unexpected inputs key: %s", raw)
	}
	cfg.Repositories[0].Inputs = []config.Input{
		{Name: "risk", Description: "What can go wrong.", Required: true, Value: "low"},
		{Name: "areas", Description: "Affected areas.", Many: true, Value: []string{"core", "docs"}},
		{Name: "note", Description: "Optional note."},
	}
	report := f.reported(cfg, "one", argument)
	want := []contract.Input{
		{Name: "risk", Description: "What can go wrong.", Required: true, Value: "low"},
		{Name: "areas", Description: "Affected areas.", Value: []any{"core", "docs"}},
		{Name: "note", Description: "Optional note."},
	}
	if !reflect.DeepEqual(report.Inputs, want) {
		t.Fatalf("inputs=%+v, want %+v", report.Inputs, want)
	}
	clonedList, ok := reportInputs(cfg.Repositories[0].Inputs)[1].Value.([]string)
	if !ok {
		t.Fatal("cloned value is not []string")
	}
	clonedList[0] = "changed"
	if origList, ok := cfg.Repositories[0].Inputs[1].Value.([]string); !ok || origList[0] != "core" {
		t.Fatalf("config slice mutated: %+v", cfg.Repositories[0].Inputs[1].Value)
	}
}

func TestPreviewToPublishInputs(t *testing.T) {
	t.Parallel()
	f := newParallelPublishing(t)
	f.configuration += "\n[[repositories.inputs]]\nname=\"risk\"\ndescription=\"What can go wrong.\"\nrequired=true\n" +
		"[[repositories.inputs]]\nname=\"areas\"\ndescription=\"Affected areas.\"\nmany=true\n"
	rep := f.reported(f.loaded(), "one", `{"handle":"`+f.handle+`"}`)
	if want := []contract.Input{{Name: "risk", Description: "What can go wrong.", Required: true}, {Name: "areas", Description: "Affected areas."}}; !reflect.DeepEqual(rep.Inputs, want) {
		t.Fatalf("preview inputs=%+v, want %+v", rep.Inputs, want)
	}
	base := contract.PublishRequest{Handle: f.handle, Base: rep.Base, ExpectedTip: rep.Tip, Snapshot: rep.Snapshot,
		Paths: []string{"a.txt"}, Title: "Add a file", Body: "Because."}
	with := func(inputs map[string]any) contract.PublishRequest { r := base; r.Inputs = inputs; return r }
	for _, tc := range []struct {
		inputs map[string]any
		want   []string
	}{
		{map[string]any{"other": "x"}, []string{`"invalid_value","field":"inputs"`, "no input with one of these names"}},
		{map[string]any{"risk": "low", "areas": "core"}, []string{`"invalid_value","field":"inputs"`, `"field":"areas"`, "expects a list of strings"}},
		{map[string]any{"risk": []any{"low"}}, []string{`"invalid_value","field":"inputs"`, `"field":"risk"`, "expects one string"}},
		{nil, []string{`"requirements_not_met"`, `"field":"risk"`, "Input risk is required."}},
		{map[string]any{"areas": []any{"core"}}, []string{`"requirements_not_met"`, `"field":"risk"`, "Input risk is required."}},
	} {
		f.nothing(f.publish("one", with(tc.inputs)), tc.want...)
	}
	valid := with(map[string]any{"risk": "low", "areas": []any{"core", "docs"}})
	f.stop("committed", valid)
	done := finishing(valid)
	done.Inputs = nil
	f.published(f.publish("one", done))
}
