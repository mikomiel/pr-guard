//go:build linux || darwin

package workspace

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// carryEdits resolves a conflict of each kind, one of them only in part, and
// edits files without a conflict.
var carryEdits = layout{"text": "<<<<<<< a\nhalf\n", "binary": "\x00mine", "theyRemove": "", "weRemove": "",
	"both": "both\n", "clean": "mine\n", "gone": "back\n", "added": "", "placed/below": "mine\n"}

// toCarry holds a merge with edits and then moves the target in other files.
func toCarry(t *testing.T, theirs layout) (f *mergeFixture, before string) {
	t.Helper()
	base := maps.Clone(holdBase)
	base["stay"] = "1\n"
	f = newMerge(t, base, holdOurs, holdTheirs)
	f.put(f.dir, layout{"ign": "local\n"})
	before = f.all()
	f.held()
	f.put(f.dir, carryEdits)
	f.do(os.Chmod(filepath.Join(f.dir, "both"), 0o700))
	f.do(os.Remove(filepath.Join(f.dir, "typed")))
	f.do(os.Symlink("text", filepath.Join(f.dir, "typed")))
	f.plain(f.dir, "add", "text", "clean", "theyRemove")
	f.target = f.advance(theirs)
	return f, before
}

func (f *mergeFixture) advance(theirs layout) string {
	f.t.Helper()
	f.commitIn(f.seed, theirs)
	f.push()
	_, target, err := FetchTarget(f.t.Context(), f.git, f.state, f.remote)
	f.do(err)
	return target
}

func (f *mergeFixture) resolutions() []string {
	f.t.Helper()
	return strings.Fields(f.output(f.dir, "for-each-ref", "--format=%(refname)", "refs/pr-guard/resolution"))
}

// carried checks that the files are as files with the change of the target, and
// that the rest is as after a new hold, so that each edit still counts as one.
func (f *mergeFixture) carried(files layout, before string) {
	f.t.Helper()
	files = maps.Clone(files)
	files["stay"], files["later"] = "2\n", "new\n"
	if now := read(f.t, f.dir); !maps.Equal(now, files) {
		f.t.Errorf("files %q\nwant %q", now, files)
	}
	if info, err := os.Stat(filepath.Join(f.dir, "both")); err != nil || info.Mode()&0o100 == 0 {
		f.t.Error("mode:", err)
	}
	refs := f.resolutions()
	saved := f.output(f.dir, "ls-tree", "-r", refs[0])
	if len(refs) != 1 || f.output(f.dir, "show", refs[0]+":text") != "<<<<<<< a\nhalf" || strings.Contains(saved, "\tweRemove") ||
		!strings.Contains(saved, "100755 blob") || !strings.Contains(saved, "120000 blob") {
		f.t.Error("saved:", saved)
	}
	index, rec := f.output(f.dir, "ls-files", "--stage"), *f.record(f.handle).Merge
	f.do(os.Remove(filepath.Join(f.dir, "gone"))) // Git does not track it, so abort would refuse.
	f.do(f.abort())
	f.aborted(before)
	want := f.held()
	if rec.Next != nil || rec.Saved != "" || rec.Base != f.target || rec.Tree != want.Tree || f.output(f.dir, "ls-files", "--stage") != index {
		f.t.Errorf("%+v\n%s", rec, index)
	}
}

var otherFiles = layout{"stay": "2\n", "later": "new\n"}

// After a stop behind each step, a repeat ends the move with all edits. An edit
// since then stays until it is undone as docs/cli.md says.
func TestCarry(t *testing.T) {
	for _, step := range []string{"", "move-saved", "move-recorded", "move-indexed", "move-applied", "move-staged"} {
		t.Run(step, func(t *testing.T) {
			f, before := toCarry(t, otherFiles)
			files := read(t, f.dir)
			if step != "" {
				f.killed(step, func() { f.do(f.moveHeld()) })
				f.plain(f.dir, "gc", "--quiet", "--prune=now")
			}
			end, names := f.resume, []string{"text", "clean", "both"}
			if f.record(f.handle).Merge.Next == nil {
				end, names = f.moveHeld, nil
			}
			for _, name := range names {
				f.put(f.dir, layout{name: "newer\n"})
				now := f.all()
				var edited EditedError
				if err := f.resume(); !errors.As(err, &edited) || string(edited) != name || f.all() != now {
					t.Error("resume:", name, err)
				}
				f.plain(f.dir, "restore", "--source=refs/pr-guard/merge/"+f.handle+":old", "--staged", "--worktree", "--", name)
			}
			f.do(end())
			f.carried(files, before)
		})
	}
}

// With several merge bases, Git makes the common version itself.
func TestCarrySeveralBases(t *testing.T) {
	f := newMerge(t, layout{"text": "1\n", "stay": "1\n"}, layout{"text": "ours\n"}, layout{"stay": "2\n"})
	own := f.head
	f.plain(f.dir, "merge", "--quiet", "-m", "both", f.target)
	f.commitIn(f.dir, layout{"text": "ours 2\n"})
	f.head = f.output(f.dir, "rev-parse", "HEAD")
	f.target = f.advance(layout{"text": "theirs\n"})
	f.held()
	f.put(f.dir, layout{"text": "mine\n"})
	f.plain(f.seed, "fetch", "--quiet", f.dir, "HEAD")
	f.plain(f.seed, "merge", "--quiet", "--strategy=ours", "-m", "both", own)
	f.target = f.advance(nil)
	before := f.all()
	if err := f.moveHeld(); err == nil || !strings.Contains(err.Error(), "several merge bases") || f.all() != before {
		t.Error(err)
	}
}

// An input can change under another name, and the new merge can lack an edited file.
func TestCarryOtherName(t *testing.T) {
	const rest = "2\n3\n4\n5\n"
	for name, test := range map[string][5]layout{ // Base, both sides, edit and next target.
		"new": {{"old": "1\n" + rest}, {"old": "", "new": "ours\n" + rest}, {"old": "theirs\n" + rest}, {"new": "mine\n"},
			{"old": "theirs 2\n" + rest}},
		"x/below": {{"text": "1\n"}, {"text": "ours\n", "x/below": "ours\n"}, {"text": "theirs\n", "x": "file\n"},
			{"x/below": "mine\n"}, {"x": ""}},
	} {
		f := newMerge(t, test[0], test[1], test[2])
		f.held()
		f.put(f.dir, test[3])
		f.target = f.advance(test[4])
		if err := f.moveHeld(); err == nil || !strings.Contains(err.Error(), "that you have edited: \""+name) {
			t.Error(name, err)
		}
	}
}

// The saved edits stay after the end of the merge, and retire removes only those
// of its workspace.
func TestRetireResolutions(t *testing.T) {
	f := newRetire(t)
	handle, dir := f.lane()
	f.commit(dir, "work") // Retire looks for refs that have it.
	f.plain(dir, "branch", "saved")
	tree := f.output(dir, "rev-parse", "HEAD^{tree}")
	for _, name := range []string{handle, handle + "0"} {
		f.plain(dir, "update-ref", resolutionRefs(name)+"/"+tree, tree)
	}
	got, err := f.retire(handle, nil)
	f.gone(handle, got, err, "saved")
	clone := filepath.Join(f.state, "clones", "sample.git")
	if refs := f.output(clone, "for-each-ref", "--format=%(refname)", "refs/pr-guard/resolution"); refs != resolutionRefs(handle+"0")+"/"+tree {
		t.Error("refs", refs)
	}
}
