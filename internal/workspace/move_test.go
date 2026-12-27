//go:build linux || darwin

package workspace

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// moveTheirs changes files in and outside the held merge, removes and adds
// some, and puts a directory in the place of a file.
var moveTheirs = layout{"text": "theirs 2\n", "clean": "3\n", "added": "", "added/below": "new\n", "gone": "again\n",
	"stay": "2\n", "new/ign": "theirs\n"}

// toMove holds a merge and then moves the target branch.
func toMove(t *testing.T) (f *mergeFixture, before string) {
	t.Helper()
	base := maps.Clone(holdBase)
	base["stay"] = "1\n"
	f = newMerge(t, base, holdOurs, holdTheirs)
	f.put(f.dir, layout{"ign": "local\n"})
	before = f.all()
	f.held()
	f.commitIn(f.seed, moveTheirs)
	f.push()
	var err error
	_, f.target, err = FetchTarget(t.Context(), f.git, f.state, f.remote)
	f.do(err)
	return f, before
}

func (f *mergeFixture) moveHeld() error {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	return p.MoveHeld(f.t.Context(), f.git, f.target)
}

// moved checks that the workspace is as after a new hold of the target, and that
// an abort still brings back what was there before the first one.
func (f *mergeFixture) moved(before string) {
	f.t.Helper()
	now, rec := f.all(), *f.record(f.handle).Merge
	f.plain(f.dir, "gc", "--quiet", "--prune=now")
	f.do(f.abort())
	f.aborted(before)
	want := f.held()
	if rec.Next != nil || rec.Base != f.target || rec.Tree != want.Tree || f.all() != now {
		f.t.Errorf("%+v\n%s\nwant:\n%s", rec, now, f.all())
	}
}

// A refusal changes nothing, also for an edit that is made at a step of the move.
func TestMoveRefused(t *testing.T) {
	const edited, outside, inWay = "files of the held merge have changed", "outside the merge", "in the way"
	for name, test := range map[string]struct {
		edit    layout
		step    string // When the edit is made, or empty for before the move.
		message string
	}{
		"conflict":    {layout{"text": "mine\n"}, "", edited},
		"not moved":   {layout{"placed/below": "mine\n"}, "", edited},
		"outside":     {layout{"stay": "mine\n"}, "", outside},
		"ignored":     {layout{"new/ign": "mine\n"}, "", inWay},
		"recorded":    {layout{"text": "mine\n"}, "move-recorded", edited},
		"indexed":     {layout{"text": "mine\n"}, "move-indexed", inWay},
		"no conflict": {nil, "", "has no conflict"},
	} {
		t.Run(name, func(t *testing.T) {
			f, _ := toMove(t)
			if test.edit == nil {
				f.target = f.head
			}
			index, tree, files := f.output(f.dir, "ls-files", "--stage"), f.record(f.handle).Merge.Tree, layout(nil)
			defer func(old func(string)) { mergeStep = old }(mergeStep)
			mergeStep = func(step string) {
				if step == test.step {
					f.put(f.dir, test.edit)
					files = read(t, f.dir)
				}
			}
			mergeStep("")
			if err := f.moveHeld(); err == nil || !strings.Contains(err.Error(), test.message) {
				t.Errorf("error %v", err)
			}
			now, rec := f.output(f.dir, "ls-files", "--stage"), f.record(f.handle).Merge
			if now != index || !maps.Equal(read(t, f.dir), files) || rec.Next != nil || !rec.Held || rec.Tree != tree {
				t.Errorf("not the old merge: %+v\n%s\n%s", rec, now, read(t, f.dir))
			}
		})
	}
}

// After a stop behind each step only a repeat ends the move. New work since then
// stays, also in the index, until it is undone as docs/cli.md says.
func TestMoveKilled(t *testing.T) {
	for _, step := range []string{"move-recorded", "move-indexed", "move-indexed in part", "move-applied", "move-staged"} {
		t.Run(step, func(t *testing.T) {
			f, before := toMove(t)
			at, inPart := strings.CutSuffix(step, " in part")
			f.killed(at, func() { f.do(f.moveHeld()) })
			if inPart { // Git has written some files.
				f.put(f.dir, layout{"clean": "3\n", "stay": "2\n", "added": "", "added/below": "new\n"})
			}
			for _, err := range []error{f.abort(), f.moveHeld()} { // moveHeld asks Held.
				if !errors.Is(err, ErrInterrupted) {
					t.Error("not interrupted:", err)
				}
			}
			for _, name := range []string{"text", "stay"} {
				old := read(t, f.dir)[name]
				for _, stage := range []bool{false, true} {
					f.put(f.dir, layout{name: "new work\n"})
					if stage {
						f.plain(f.dir, "add", name)
						f.put(f.dir, layout{name: old})
					}
					now := f.all()
					var edited EditedError
					if err := f.resume(); !errors.As(err, &edited) || string(edited) != name || f.all() != now {
						t.Error("resume:", name, stage, err)
					}
				}
				f.plain(f.dir, "restore", "--source=refs/pr-guard/merge/"+f.handle+":old", "--staged", "--worktree", "--", name)
			}
			f.do(f.resume())
			f.moved(before)
		})
	}
}

// A lock before the first write leaves the old merge. After it, Git can have
// written files, so the record stays for a repeat.
func TestMoveIndexLocked(t *testing.T) {
	for step, later := range map[string]bool{"move-recorded": false, "move-indexed": true, "move-applied": true} {
		f, before := toMove(t)
		lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
		old := mergeStep
		mergeStep = func(now string) {
			if now == step {
				f.do(os.WriteFile(lock, nil, 0o600))
			}
		}
		err := f.moveHeld()
		mergeStep = old
		f.do(os.Remove(lock))
		if err == nil || errors.Is(err, gitcmd.ErrIndexLocked) == later || (f.record(f.handle).Merge.Next != nil) != later {
			t.Error(step, err)
		}
		f.do(map[bool]func() error{false: f.moveHeld, true: f.resume}[later]())
		f.moved(before)
	}
}
