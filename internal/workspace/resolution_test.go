//go:build linux || darwin

package workspace

import (
	"errors"
	"maps"
	"os"
	"path/filepath"
	"slices"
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

// An input that changes under another name returns that file to conflict while
// another edited file is carried, and keeps the earlier edit under a private ref.
func TestCarryOtherName(t *testing.T) {
	const rest = "2\n3\n4\n5\n"
	for name, test := range map[string][5]layout{ // Base, both sides, edit and next target.
		"new": {{"old": "1\n" + rest, "keep": "1\n"}, {"old": "", "new": "ours\n" + rest, "keep": "ours\n"},
			{"old": "theirs\n" + rest, "keep": "theirs\n"}, {"new": "mine\n", "keep": "kept\n"},
			{"old": "theirs 2\n" + rest}},
		"x/below": {{"text": "1\n", "keep": "1\n"}, {"text": "ours\n", "x/below": "ours\n", "keep": "ours\n"},
			{"text": "theirs\n", "x": "file\n", "keep": "theirs\n"}, {"x/below": "mine\n", "keep": "kept\n"},
			{"x": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newMerge(t, test[0], test[1], test[2])
			f.held()
			f.put(f.dir, test[3])
			f.target = f.advance(test[4])
			f.do(f.moveHeld())
			rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
			if !slices.Contains(rec.Conflicts, name) || files["keep"] != "kept\n" || files[name] == "mine\n" ||
				len(refs) != 1 || f.output(f.dir, "show", refs[0]+":"+name) != "mine" {
				t.Errorf("%s: conflicts=%v keep=%q file=%q refs=%v", name, rec.Conflicts, files["keep"], files[name], refs)
			}
		})
	}
}

// When the new target changes the inputs of an edited file, that file gets the
// new merge result and returns to Conflicts while unchanged edits stay.
func TestReturnChangedInput(t *testing.T) {
	t.Run("changed conflict", func(t *testing.T) {
		f, _ := toCarry(t, layout{"both": "theirs 2\n"})
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Contains(rec.Conflicts, "both") || files["text"] != "<<<<<<< a\nhalf\n" ||
			!strings.Contains(files["both"], "theirs 2\n") || len(refs) != 1 ||
			f.output(f.dir, "show", refs[0]+":both") != "both" {
			t.Errorf("conflicts=%v text=%q both=%q refs=%v", rec.Conflicts, files["text"], files["both"], refs)
		}
	})
	t.Run("changed clean", func(t *testing.T) {
		f, _ := toCarry(t, layout{"clean": "3\n"})
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Contains(rec.Conflicts, "clean") || files["text"] != "<<<<<<< a\nhalf\n" ||
			files["clean"] != "3\n" || len(refs) != 1 || f.output(f.dir, "show", refs[0]+":clean") != "mine" {
			t.Errorf("conflicts=%v text=%q clean=%q refs=%v", rec.Conflicts, files["text"], files["clean"], refs)
		}
	})
	t.Run("made name", func(t *testing.T) {
		f, _ := toCarry(t, otherFiles)
		made := "placed~" + f.head
		f.do(os.Remove(filepath.Join(f.dir, made)))
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Contains(rec.Conflicts, made) || files["text"] != "<<<<<<< a\nhalf\n" || files[made] == "" ||
			len(refs) != 1 || strings.Contains(f.output(f.dir, "ls-tree", "-r", refs[0]), "\t"+made) {
			t.Errorf("conflicts=%v made=%q refs=%v", rec.Conflicts, files[made], refs)
		}
	})
	t.Run("base", func(t *testing.T) {
		f := newMerge(t, layout{"text": "1\n", "both": "1\n"}, layout{"text": "ours\n"},
			layout{"text": "theirs\n", "both": "theirs\n"})
		own := f.head
		f.commitIn(f.dir, layout{"text": "ours 2\n", "both": "ours\n"})
		f.head = f.output(f.dir, "rev-parse", "HEAD")
		f.held()
		f.put(f.dir, layout{"text": "mine\n", "both": "kept\n"})
		f.plain(f.seed, "fetch", "--quiet", f.dir, own)
		f.plain(f.seed, "merge", "--quiet", "--strategy=ours", "-m", "base", own)
		f.target = f.advance(nil)
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Contains(rec.Conflicts, "text") || files["both"] != "kept\n" || files["text"] == "mine\n" ||
			len(refs) != 1 || f.output(f.dir, "show", refs[0]+":text") != "mine" {
			t.Errorf("conflicts=%v text=%q both=%q refs=%v", rec.Conflicts, files["text"], files["both"], refs)
		}
	})
	t.Run("target rename", func(t *testing.T) {
		const rest = "2\n3\n4\n5\n"
		f := newMerge(t, layout{"old": "1\n" + rest, "both": "1\n"}, layout{"old": "ours\n" + rest, "both": "ours\n"},
			layout{"old": "theirs\n" + rest, "both": "theirs\n"})
		f.held()
		f.put(f.dir, layout{"old": "mine\n", "both": "kept\n"})
		f.target = f.advance(layout{"old": "", "renamed": "theirs\n" + rest})
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		_, hasOld := files["old"]
		if !slices.Contains(rec.Conflicts, "old") || !slices.Contains(rec.Conflicts, "renamed") ||
			hasOld || files["both"] != "kept\n" || len(refs) != 1 || f.output(f.dir, "show", refs[0]+":old") != "mine" {
			t.Errorf("conflicts=%v hasOld=%v both=%q refs=%v", rec.Conflicts, hasOld, files["both"], refs)
		}
	})
	t.Run("now clean", func(t *testing.T) {
		f := newMerge(t, layout{"text": "1\n"}, layout{"text": "ours\n"}, layout{"text": "theirs\n"})
		f.held()
		f.put(f.dir, layout{"text": "mine\n"})
		f.target = f.advance(layout{"text": "ours\n"})
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Equal(rec.Conflicts, []string{"text"}) || files["text"] != "ours\n" ||
			len(refs) != 1 || f.output(f.dir, "show", refs[0]+":text") != "mine" {
			t.Errorf("conflicts=%v text=%q refs=%v", rec.Conflicts, files["text"], refs)
		}
	})
	t.Run("two moves", func(t *testing.T) {
		f, _ := toCarry(t, layout{"both": "theirs 2\n"})
		f.do(f.moveHeld())
		f.put(f.dir, layout{"both": "mine 2\n"})
		f.target = f.advance(layout{"both": "theirs 3\n"})
		f.do(f.moveHeld())
		files, refs := read(t, f.dir), f.resolutions()
		saved := map[string]bool{}
		for _, ref := range refs {
			saved[f.output(f.dir, "show", ref+":both")] = true
		}
		if len(refs) != 2 || !saved["both"] || !saved["mine 2"] || files["text"] != "<<<<<<< a\nhalf\n" ||
			!strings.Contains(files["both"], "theirs 3\n") {
			t.Errorf("refs=%v saved=%v text=%q both=%q", refs, saved, files["text"], files["both"])
		}
	})
	t.Run("clean returned stays on next move", func(t *testing.T) {
		f := newMerge(t, layout{"text": "1\n"}, layout{"text": "ours\n"}, layout{"text": "theirs\n"})
		f.held()
		f.put(f.dir, layout{"text": "mine\n"})
		f.target = f.advance(layout{"text": "ours\n"})
		f.do(f.moveHeld())
		rec, files := f.record(f.handle).Merge, read(t, f.dir)
		if !slices.Equal(rec.Conflicts, []string{"text"}) || !slices.Equal(rec.Returned, []string{"text"}) ||
			files["text"] != "ours\n" {
			t.Fatalf("first move: conflicts=%v returned=%v text=%q", rec.Conflicts, rec.Returned, files["text"])
		}
		f.target = f.advance(layout{"other": "new\n"})
		f.do(f.moveHeld())
		rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
		if !slices.Equal(rec.Conflicts, []string{"text"}) || !slices.Equal(rec.Returned, []string{"text"}) ||
			files["other"] != "new\n" || files["text"] != "ours\n" || len(refs) != 1 {
			t.Errorf("second move: conflicts=%v returned=%v other=%q text=%q refs=%v",
				rec.Conflicts, rec.Returned, files["other"], files["text"], refs)
		}
	})
	t.Run("clean returned edit carried on next move", func(t *testing.T) {
		f := newMerge(t, layout{"text": "1\n", "both": "1\n"}, layout{"text": "ours\n", "both": "ours\n"},
			layout{"text": "theirs\n", "both": "theirs\n"})
		before := f.all()
		f.held()
		f.put(f.dir, layout{"text": "mine\n", "both": "b mine\n"})
		f.target = f.advance(layout{"text": "ours\n"})
		f.do(f.moveHeld())
		rec, files := f.record(f.handle).Merge, read(t, f.dir)
		if !slices.Equal(rec.Conflicts, []string{"both", "text"}) || !slices.Equal(rec.Returned, []string{"text"}) ||
			files["text"] != "ours\n" || files["both"] != "b mine\n" {
			t.Fatalf("first move: conflicts=%v returned=%v text=%q both=%q",
				rec.Conflicts, rec.Returned, files["text"], files["both"])
		}
		f.put(f.dir, layout{"text": "mine 2\n"})
		f.target = f.advance(layout{"other": "new\n"})
		f.do(f.moveHeld())
		rec, files = f.record(f.handle).Merge, read(t, f.dir)
		if !slices.Equal(rec.Conflicts, []string{"both", "text"}) || !slices.Equal(rec.Returned, []string{"text"}) ||
			files["text"] != "mine 2\n" || files["both"] != "b mine\n" || files["other"] != "new\n" {
			t.Errorf("second move: conflicts=%v returned=%v text=%q both=%q other=%q",
				rec.Conflicts, rec.Returned, files["text"], files["both"], files["other"])
		}
		p := f.begin()
		_, same, err := p.Held(t.Context(), f.git)
		p.Close()
		if err != nil || slices.Contains(same, "text") {
			t.Errorf("Held: err=%v same=%v", err, same)
		}
		f.do(f.abort())
		if now := f.all(); now != before || f.ref() != "" {
			t.Errorf("after abort: ref=%q\n%s\nwant:\n%s", f.ref(), now, before)
		}
		f.open(false)
	})
}

// After a stop behind each step of a mixed move (one carried and one returned
// file), a repeat finishes cleanly and preserves edits made after the stop.
func TestReturnKilled(t *testing.T) {
	for _, step := range []string{"move-saved", "move-recorded", "move-indexed", "move-applied", "move-staged"} {
		t.Run(step, func(t *testing.T) {
			f, before := toCarry(t, layout{"both": "theirs 2\n"})
			f.killed(step, func() { f.do(f.moveHeld()) })
			f.plain(f.dir, "gc", "--quiet", "--prune=now")
			end, names := f.resume, []string{"text", "both"}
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
			rec, files, refs := f.record(f.handle).Merge, read(t, f.dir), f.resolutions()
			if rec.Next != nil || rec.Saved != "" || rec.Carried != "" || rec.Base != f.target ||
				!slices.Contains(rec.Conflicts, "both") || files["text"] != "<<<<<<< a\nhalf\n" ||
				!strings.Contains(files["both"], "theirs 2\n") || len(refs) != 1 ||
				f.output(f.dir, "show", refs[0]+":both") != "both" {
				t.Errorf("rec=%+v text=%q both=%q refs=%v", rec, files["text"], files["both"], refs)
			}
			f.do(os.Remove(filepath.Join(f.dir, "gone")))
			f.do(f.abort())
			f.aborted(before)
		})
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
