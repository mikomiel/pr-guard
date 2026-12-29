//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
	f.target = f.advance(moveTheirs)
	return f, before
}

func (f *mergeFixture) moveHeld() error {
	f.t.Helper()
	return f.moveHeldCtx(f.t.Context())
}

func (f *mergeFixture) moveHeldCtx(ctx context.Context) error {
	f.t.Helper()
	p := f.begin()
	defer p.Close()
	return p.MoveHeld(ctx, f.git, f.target)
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
	t.Parallel()
	const input, edited, outside, inWay = "a file that you have edited", "have changed during the refresh", "outside the merge", "in the way"
	for name, test := range map[string]struct {
		edit    layout
		step    string // When the edit is made, or empty for before the move.
		message string
		theirs  layout              // The files of the new target if all is resolved before.
		act     func(*mergeFixture) // More than edit.
	}{
		// The edited file is in the place of a directory that gets another file.
		"directory": {layout{"placed": "mine\n"}, "", input, layout{"placed/more": "new\n"}, func(f *mergeFixture) {
			f.do(os.RemoveAll(filepath.Join(f.dir, "placed")))
		}},
		"staged": {layout{"text": "newer\n"}, "", edited, otherFiles, func(f *mergeFixture) {
			f.put(f.dir, layout{"text": "staged\n"})
			f.plain(f.dir, "add", "text")
		}},
		"too large": {nil, "", "too large", otherFiles, func(f *mergeFixture) {
			f.do(os.Truncate(filepath.Join(f.dir, "text"), MaxFile+1))
		}},
		"saved, conflict":  {layout{"text": "newer\n"}, "move-saved", edited, otherFiles, nil},
		"saved, clean":     {layout{"clean": "newer\n"}, "move-recorded", edited, otherFiles, nil},
		"saved, ignored":   {layout{"later/ign": "mine\n"}, "", inWay, layout{"later/ign": "theirs\n"}, nil},
		"saved, untracked": {layout{"later": "mine\n"}, "move-indexed", inWay, otherFiles, nil},
		"outside":          {layout{"stay": "mine\n"}, "", outside, nil, nil},
		"ignored":          {layout{"new/ign": "mine\n"}, "", inWay, nil, nil},
		"recorded":         {layout{"text": "mine\n"}, "move-recorded", edited, nil, nil},
		"indexed":          {layout{"text": "mine\n"}, "move-indexed", inWay, nil, nil},
		"no conflict":      {nil, "", "has no conflict", nil, nil},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, _ := toMove(t)
			if test.theirs != nil {
				f, _ = toCarry(t, test.theirs)
			} else if test.edit == nil {
				f.target = f.head
			}
			index, tree, files := f.output(f.dir, "ls-files", "--stage"), f.record(f.handle).Merge.Tree, layout(nil)
			stepHook := func(step string) {
				if step == test.step {
					if test.act != nil {
						test.act(f)
					}
					f.put(f.dir, test.edit)
					files = read(t, f.dir)
					if step == "" {
						index = f.output(f.dir, "ls-files", "--stage")
					}
				}
			}
			stepHook("")
			ctx := withHooks(t.Context(), hooks{mergeStep: stepHook})
			if err := f.moveHeldCtx(ctx); err == nil || !strings.Contains(err.Error(), test.message) {
				t.Errorf("error %v", err)
			}
			now, rec := f.output(f.dir, "ls-files", "--stage"), f.record(f.handle).Merge
			preSave := name != "staged" && !strings.HasPrefix(name, "saved, ")
			if now != index && name != "saved, untracked" || !maps.Equal(read(t, f.dir), files) || rec.Next != nil || !rec.Held || rec.Tree != tree ||
				preSave && len(f.resolutions()) != 0 {
				t.Errorf("not the old merge: %+v\n%s\n%s", rec, now, read(t, f.dir))
			}
		})
	}
}

// After a stop behind each step only a repeat ends the move. New work since then
// stays, also in the index, until it is undone as docs/cli.md says.
func TestMoveKilled(t *testing.T) {
	t.Parallel()
	for _, step := range []string{"move-recorded", "move-indexed", "move-indexed in part", "move-applied", "move-staged"} {
		t.Run(step, func(t *testing.T) {
			t.Parallel()
			f, before := toMove(t)
			at, inPart := strings.CutSuffix(step, " in part")
			f.killedCtx(at, func(ctx context.Context) { f.do(f.moveHeldCtx(ctx)) })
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
	t.Parallel()
	for step, later := range map[string]bool{"move-recorded": false, "move-indexed": true, "move-applied": true} {
		f, before := toMove(t)
		lock := filepath.Join(f.output(f.dir, "rev-parse", "--absolute-git-dir"), "index.lock")
		ctx := withHooks(t.Context(), hooks{mergeStep: func(now string) {
			if now == step {
				f.do(os.WriteFile(lock, nil, 0o600))
			}
		}})
		err := f.moveHeldCtx(ctx)
		f.do(os.Remove(lock))
		if err == nil || errors.Is(err, gitcmd.ErrIndexLocked) == later || (f.record(f.handle).Merge.Next != nil) != later {
			t.Error(step, err)
		}
		f.do(map[bool]func() error{false: f.moveHeld, true: f.resume}[later]())
		f.moved(before)
	}
}

func TestMoveRefusedPreservesLease(t *testing.T) {
	t.Parallel()
	f, _ := toMove(t)
	wantLease := f.setLease(time.Now().Add(time.Minute))
	ctx := withHooks(t.Context(), hooks{mergeStep: func(step string) {
		if step == "move-recorded" {
			f.put(f.dir, layout{"text": "newer\n"})
		}
	}})
	err := f.moveHeldCtx(ctx)
	if err == nil || !strings.Contains(err.Error(), "have changed during the refresh") {
		t.Fatalf("moveHeld: %v", err)
	}
	if got := f.record(f.handle).LeaseEnd; !got.Equal(wantLease) {
		t.Fatalf("LeaseEnd = %v, want %v", got, wantLease)
	}
}
