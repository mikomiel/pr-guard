//go:build linux || darwin

package workspace

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
)

const cleanKill = "CLEAN_TEST_KILL"

func (f *retireFixture) cleanHooks(pullsErr map[string]error, missing map[string]bool) CleanHooks {
	return CleanHooks{
		Setup: func(alias string) (Setup, bool) {
			if missing[alias] {
				return Setup{}, false
			}
			return f.setup, true
		},
		Pulls: func(_ context.Context, _, handle string) error {
			return pullsErr[handle]
		},
	}
}

func (f *retireFixture) clean(hooks CleanHooks) (CleanResult, error) {
	f.t.Helper()
	return f.cleanCtx(f.t.Context(), hooks)
}

func (f *retireFixture) cleanCtx(ctx context.Context, hooks CleanHooks) (CleanResult, error) {
	f.t.Helper()
	res, err := Clean(ctx, f.git, f.state, f.setup.WorkspaceDir, f.setup.Principal, hooks)
	for _, k := range res.Kept {
		if strings.Contains(k.Reason, filepath.Dir(f.state)) || strings.Contains(k.Reason, "127.0.0.1") || strings.Contains(k.Reason, "synthetic-token") {
			f.t.Errorf("private text in kept reason for %s: %q", k.Handle, k.Reason)
		}
	}
	return res, err
}

func (f *retireFixture) releaseLease(handle string) {
	f.t.Helper()
	f.edit(handle, func(r *record) { r.Holder, r.LeaseEnd = "", time.Time{} })
}

func (f *retireFixture) expireLease(handle string) {
	f.t.Helper()
	f.edit(handle, func(r *record) { r.LeaseEnd = time.Now().Add(-time.Minute).UTC() })
}

// landMerge commits content on a workspace and merges it into the seed main branch.
func (f *retireFixture) landMerge(dir, name, content string) string {
	f.t.Helper()
	f.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	f.plain(dir, "add", name)
	f.plain(dir, "commit", "--quiet", "-m", name)
	commit := f.output(dir, "rev-parse", "HEAD")
	f.plain(f.seed, "fetch", "--quiet", dir, commit)
	f.plain(f.seed, "merge", "--quiet", "--no-ff", "-m", "merge "+name, "FETCH_HEAD")
	f.push()
	return commit
}

// landSquash commits content on a workspace and lands the same change as a new
// commit on the seed main branch (squash merge).
func (f *retireFixture) landSquash(dir, name, content string) string {
	f.t.Helper()
	f.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	f.plain(dir, "add", name)
	f.plain(dir, "commit", "--quiet", "-m", name)
	commit := f.output(dir, "rev-parse", "HEAD")
	f.do(os.WriteFile(filepath.Join(f.seed, name), []byte(content), 0o600))
	f.plain(f.seed, "add", name)
	f.plain(f.seed, "commit", "--quiet", "-m", "squash "+name)
	f.push()
	return commit
}

func findKept(t *testing.T, res CleanResult, handle string) Kept {
	t.Helper()
	for _, k := range res.Kept {
		if k.Handle == handle {
			return k
		}
	}
	t.Fatalf("workspace %s not in kept: removed=%+v kept=%+v", handle, res.Removed, res.Kept)
	return Kept{}
}

func TestCleanRemovesLanded(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	f.setup.Recreatable = []string{"cache"}

	merged, mergedDir := f.lane()
	f.landMerge(mergedDir, "m.txt", "merged\n")
	mergedCommit := f.landMerge(mergedDir, ".gitignore", "*.log\ncache/\n")
	f.do(os.Mkdir(filepath.Join(mergedDir, "cache"), 0o700))
	f.do(os.WriteFile(filepath.Join(mergedDir, "cache", "tmp"), []byte("x"), 0o600))
	serverRepo := filepath.Join(filepath.Dir(f.repo.Dir), "repo.git")
	f.plain(mergedDir, "push", "--quiet", serverRepo, mergedCommit+":refs/heads/"+Branch(merged))
	f.edit(merged, func(r *record) { r.BranchCreated = true })
	f.releaseLease(merged)

	squashed, squashedDir := f.lane()
	squashCommit := f.landSquash(squashedDir, "s.txt", "squashed\n")
	f.plain(squashedDir, "push", "--quiet", serverRepo, squashCommit+":refs/heads/"+Branch(squashed))
	f.expireLease(squashed)

	// Workspace with recreatable disabled is blocked by an ignored file; keep it
	// out of the remove batch by giving it a different non-recreatable ignored file.
	ignored, ignoredDir := f.lane()
	f.landMerge(ignoredDir, "i.txt", "ignored-case\n")
	f.do(os.WriteFile(filepath.Join(ignoredDir, "keep.log"), []byte("x"), 0o600))
	f.releaseLease(ignored)

	// Fast-forward of published work (record names PullRequest and Head).
	ff, ffDir := f.lane()
	ffCommit := f.commit(ffDir, "fast-forward")
	f.plain(ffDir, "push", "--quiet", serverRepo, "HEAD:refs/heads/main")
	f.edit(ff, func(r *record) { r.PullRequest, r.Head = 1, ffCommit })
	f.expireLease(ff)

	res, err := f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 3 {
		t.Fatalf("removed %+v, kept %+v", res.Removed, res.Kept)
	}
	for _, h := range []string{merged, squashed, ff} {
		idx := slices.IndexFunc(res.Removed, func(r contract.Retired) bool { return r.Handle == h })
		if idx < 0 {
			t.Errorf("%s not removed: %+v", h, res.Removed)
			continue
		}
		f.gone(h, res.Removed[idx], nil)
		if _, err := os.Stat(filepath.Join(f.state, "retired", h+".json")); err != nil {
			t.Errorf("retired note missing for %s: %v", h, err)
		}
	}
	// Remote branches of landed workspaces (ancestor and squashed) were not deleted.
	for _, tc := range []struct{ handle, want string }{{merged, mergedCommit}, {squashed, squashCommit}} {
		if tip, _, err := f.remote.Tip(t.Context(), f.git, gitcmd.Repo{Dir: filepath.Join(f.state, "clones", "sample.git")}, Branch(tc.handle), 0); err != nil || tip != tc.want {
			t.Errorf("remote branch for %s changed: tip=%q want=%q err=%v", tc.handle, tip, tc.want, err)
		}
	}
	// Handle cannot be reused after cleanup.
	ctx := withHooks(t.Context(), hooks{newHandle: func() string { return merged }})
	f.refused(ctx, "", store.ErrTaken)

	k := findKept(t, res, ignored)
	if k.Failed || !strings.Contains(k.Reason, "ignored files") {
		t.Errorf("ignored: %+v", k)
	}
}

func TestCleanKeepsNoOwnCommitsAndUnlanded(t *testing.T) {
	t.Parallel()
	f := newRetire(t)

	fresh, _ := f.lane()
	f.releaseLease(fresh)

	newerTarget, newerTargetDir := f.lane()
	f.do(os.WriteFile(filepath.Join(f.seed, "upstream.txt"), []byte("u\n"), 0o600))
	f.plain(f.seed, "add", "upstream.txt")
	f.plain(f.seed, "commit", "--quiet", "-m", "upstream")
	f.push()
	serverRepo := filepath.Join(filepath.Dir(f.repo.Dir), "repo.git")
	f.plain(newerTargetDir, "fetch", "--quiet", serverRepo, "main")
	f.plain(newerTargetDir, "reset", "--quiet", "--hard", "FETCH_HEAD")
	f.expireLease(newerTarget)

	unlanded, unlandedDir := f.lane()
	f.commit(unlandedDir, "not landed yet")
	f.releaseLease(unlanded)

	// Workspace whose HEAD landed, while its remote branch has an unlanded commit.
	remoteAhead, remoteAheadDir := f.lane()
	head := f.landMerge(remoteAheadDir, "ra.txt", "ra\n")
	extra := f.output(remoteAheadDir, "commit-tree", "-p", head, "-m", "extra", head+"^{tree}")
	f.plain(remoteAheadDir, "push", "--quiet", serverRepo, extra+":refs/heads/"+Branch(remoteAhead))
	f.releaseLease(remoteAhead)

	res, err := f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("unexpected removals: %+v", res.Removed)
	}
	for handle, want := range map[string]string{
		fresh:       ErrNoOwnCommits.Error(),
		newerTarget: ErrNoOwnCommits.Error(),
		unlanded:    ErrNotLanded.Error(),
		remoteAhead: ErrNotLanded.Error(),
	} {
		k := findKept(t, res, handle)
		if k.Failed || k.Reason != want {
			t.Errorf("%s: got %+v, want %q", handle, k, want)
		}
	}
}

func TestCleanKeepsProtectedStates(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	write := func(dir, name, content string) {
		f.do(os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600))
	}
	admin := func(dir, name string) {
		write(f.output(dir, "rev-parse", "--absolute-git-dir"), name, f.output(dir, "rev-parse", "HEAD")+"\n")
	}
	landed := func() (string, string) {
		h, d := f.lane()
		f.landMerge(d, h+".txt", h+"\n")
		f.releaseLease(h)
		return h, d
	}

	dirty, dirtyDir := landed()
	write(dirtyDir, "untracked", "x")

	hidden, hiddenDir := landed()
	f.plain(hiddenDir, "update-index", "--assume-unchanged", "note")
	write(hiddenDir, "note", "hidden")

	skipWT, skipWTDir := landed()
	f.plain(skipWTDir, "update-index", "--skip-worktree", "note")
	write(skipWTDir, "note", "skip")

	merging, mergingDir := landed()
	admin(mergingDir, "MERGE_HEAD")

	localCommit, localCommitDir := landed()
	f.commit(localCommitDir, "reset away")
	f.plain(localCommitDir, "reset", "--quiet", "--hard", "HEAD^")

	live, _ := landed()
	f.edit(live, func(r *record) { r.Holder, r.LeaseEnd = "live", time.Now().Add(10*time.Minute).UTC() })

	clockBack, _ := landed()
	f.edit(clockBack, func(r *record) { r.Holder, r.LeaseEnd = "live", time.Now().Add(24*time.Hour).UTC() })

	locked, _ := landed()
	records, err := store.Open(f.state, recordKind)
	f.do(err)
	defer records.Close()
	heldLock := mustLock(t, records, locked)
	defer heldLock.Close()

	badPrepare, _ := f.lane()
	f.edit(badPrepare, func(r *record) { r.Unresolved, r.Holder, r.LeaseEnd = true, "", time.Time{} })

	badPublish, _ := landed()
	f.edit(badPublish, func(r *record) {
		r.Unresolved = true
		r.Publication = &Pending{Request: contract.PublishRequest{Snapshot: "snap", ExpectedTip: contract.TipAbsent}}
	})

	refreshMerge, _ := landed()
	f.edit(refreshMerge, func(r *record) {
		r.Merge = &Merging{Head: r.Base, Base: r.Base, Commit: r.Base}
	})

	unpushed, _ := landed()
	f.edit(unpushed, func(r *record) { r.Unpushed = r.Base })

	heldMerge, _ := landed()
	f.edit(heldMerge, func(r *record) {
		r.Merge = &Merging{Head: r.Base, Base: r.Base, Tree: r.Base, Conflicts: []string{"note"}, Held: true}
	})

	badRetire, _ := landed()
	f.edit(badRetire, func(r *record) {
		r.Unresolved = true
		r.Removal = &removal{Kept: []contract.Kept{}, Root: 1}
	})

	openPR, _ := landed()

	foreign, _ := landed()
	f.edit(foreign, func(r *record) { r.Principal = "other" })
	foreignPath := filepath.Join(f.state, "workspaces", foreign+".json")
	foreignBefore, err := os.ReadFile(foreignPath)
	f.do(err)

	inUseH, inUseDir := landed()
	_, endProc := useStart(t, "wait", inUseDir, "")

	res, err := f.clean(f.cleanHooks(map[string]error{openPR: ErrPullOpen}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("unexpected removals: %+v", res.Removed)
	}
	for handle, want := range map[string]string{
		dirty:        "uncommitted changes",
		hidden:       "uncommitted changes",
		skipWT:       "uncommitted changes",
		merging:      "merge, rebase or pick",
		localCommit:  "exists only in this workspace",
		live:         "live lease",
		clockBack:    "live lease",
		locked:       "holds the lock",
		badPrepare:   "prepare is unresolved",
		badPublish:   "publish is unresolved",
		refreshMerge: "refresh was interrupted",
		unpushed:     "not confirmed",
		heldMerge:    "conflicts is held",
		badRetire:    "retire is unresolved",
		openPR:       ErrPullOpen.Error(),
		foreign:      "another principal",
		inUseH:       ErrInUse.Error(),
	} {
		k := findKept(t, res, handle)
		if k.Failed || !strings.Contains(k.Reason, want) {
			t.Errorf("%s: got %+v, want %q", handle, k, want)
		}
	}
	if after, err := os.ReadFile(foreignPath); err != nil || string(after) != string(foreignBefore) {
		t.Errorf("foreign record changed: %v", err)
	}
	if rec := f.record(clockBack); rec.LeaseEnd.After(time.Now().Add(leaseTime + time.Minute)) {
		t.Errorf("clock-backwards lease was not cut: %v", rec.LeaseEnd)
	}
	endProc()
	heldLock.Close()

	// Once the program and lock end, only those two are removed.
	res, err = f.clean(f.cleanHooks(map[string]error{openPR: ErrPullOpen}, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 2 {
		t.Fatalf("got removed %+v, want %s and %s", res.Removed, locked, inUseH)
	}
	for _, h := range []string{locked, inUseH} {
		if !slices.ContainsFunc(res.Removed, func(r contract.Retired) bool { return r.Handle == h }) {
			t.Errorf("%s not removed after lock/program ended", h)
		}
	}
}

func TestCleanFailureIsolation(t *testing.T) {
	t.Parallel()
	f := newRetire(t)

	good, goodDir := f.lane()
	f.landMerge(goodDir, "good.txt", "good\n")
	f.releaseLease(good)

	pullErr, pullErrDir := f.lane()
	f.landMerge(pullErrDir, "pullerr.txt", "pullerr\n")
	f.releaseLease(pullErr)

	unconfigured, unconfiguredDir := f.lane()
	f.landMerge(unconfiguredDir, "uncfg.txt", "uncfg\n")
	f.edit(unconfigured, func(r *record) { r.Repository, r.Holder, r.LeaseEnd = "gone", "", time.Time{} })

	corrupt := "work-corrupt"
	f.do(os.WriteFile(filepath.Join(f.state, "workspaces", corrupt+".json"), []byte("{not json"), 0o600))

	res, err := f.clean(f.cleanHooks(map[string]error{pullErr: errors.New("forge unavailable")}, map[string]bool{"gone": true}))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Handle != good {
		t.Fatalf("removed %+v, want only %s", res.Removed, good)
	}
	for handle, want := range map[string]string{
		pullErr:      "forge unavailable",
		unconfigured: "not configured",
		corrupt:      "cannot read",
	} {
		k := findKept(t, res, handle)
		if !k.Failed || !strings.Contains(k.Reason, want) {
			t.Errorf("%s: got %+v, want failed %q", handle, k, want)
		}
	}
}

func TestCleanRechecksUnderLock(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	for _, tc := range []struct {
		name string
		act  func(dir string) func()
		want string
	}{
		{
			name: "late edit",
			act: func(dir string) func() {
				f.do(os.WriteFile(filepath.Join(dir, "late.txt"), []byte("late\n"), 0o600))
				return func() {}
			},
			want: "uncommitted changes",
		},
		{
			name: "late unlanded commit",
			act: func(dir string) func() {
				f.commit(dir, "late commit")
				return func() {}
			},
			want: ErrNotLanded.Error(),
		},
		{
			name: "late process",
			act: func(dir string) func() {
				_, end := useStart(t, "wait", dir, "")
				return end
			},
			want: ErrInUse.Error(),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, dir := f.lane()
			f.landMerge(dir, strings.ReplaceAll(tc.name, " ", "_")+".txt", tc.name+"\n")
			f.releaseLease(h)
			before := f.record(h)
			cleanup := func() {}
			ctx := withHooks(t.Context(), hooks{step: func(now string) {
				if now == "recorded" {
					cleanup = tc.act(dir)
				}
			}})
			res, err := f.cleanCtx(ctx, f.cleanHooks(nil, nil))
			defer cleanup()
			if err != nil {
				t.Fatal(err)
			}
			if len(res.Removed) != 0 {
				t.Fatalf("unexpected removal: %+v", res.Removed)
			}
			k := findKept(t, res, h)
			if k.Failed || !strings.Contains(k.Reason, tc.want) {
				t.Errorf("got %+v, want %q", k, tc.want)
			}
			after := f.record(h)
			if after.Removal != nil || after.Unresolved || f.hidden() != nil || location(f.setup.WorkspaceDir, h, after) == "" {
				t.Errorf("workspace not restored whole: %+v hidden=%v", after, f.hidden())
			}
			if after.Created != before.Created {
				t.Errorf("record corrupted: %+v", after)
			}
		})
	}
}

func TestCleanKilled(t *testing.T) {
	at := os.Getenv(cleanKill)
	if at == "" {
		t.Skip("helper of TestCleanAfterKill")
	}
	bin, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	git, err := gitcmd.New(bin)
	if err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tokenFile, []byte(testToken), 0o600); err != nil {
		t.Fatal(err)
	}
	token, err := secret.Read(t.Context(), secret.Source{File: tokenFile})
	if err != nil {
		t.Fatal(err)
	}
	setup := Setup{
		StateDir:     os.Getenv("CLEAN_TEST_STATE"),
		WorkspaceDir: os.Getenv("CLEAN_TEST_DIR"),
		Principal:    "agent",
		Remote:       Remote{Alias: "sample", URL: os.Getenv("CLEAN_TEST_URL"), Branch: "main", Token: token},
	}
	step = func(now string) {
		if now == at {
			syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	hooks := CleanHooks{
		Setup: func(string) (Setup, bool) { return setup, true },
		Pulls: func(context.Context, string, string) error { return nil },
	}
	if os.Getenv("CLEAN_TEST_DELETE") == "1" {
		hooks.Used = func(context.Context, string, string) (bool, error) { return false, nil }
		hooks.Delete = func(context.Context, string, string, string, *os.File) (string, error) {
			return "", errors.New("unexpected delete before proven")
		}
	}
	res, err := Clean(t.Context(), git, setup.StateDir, setup.WorkspaceDir, setup.Principal, hooks)
	t.Fatalf("the process was not killed: %+v, %v", res, err)
}

func TestCleanPrechecksSharedFetchDeleteAndUnstarted(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	serverRepo, cloneDir := filepath.Join(filepath.Dir(f.repo.Dir), "repo.git"), filepath.Join(f.state, "clones", "sample.git")
	countLog := func() (porcelain, quiet int) {
		raw, _ := os.ReadFile(f.log)
		return strings.Count(string(raw), " fetch --porcelain "), strings.Count(string(raw), " fetch --quiet ")
	}
	var pulled, deleted []string
	hooks := func(used map[string]bool, canDel func(string) bool, maxAge time.Duration) CleanHooks {
		return CleanHooks{
			Setup:     func(string) (Setup, bool) { return f.setup, true },
			Pulls:     func(_ context.Context, _, h string) error { pulled = append(pulled, h); return nil },
			Used:      func(_ context.Context, _, h string) (bool, error) { return used[h], nil },
			CanDelete: canDel,
			Delete: func(_ context.Context, _, h, tip string, _ *os.File) (string, error) {
				deleted = append(deleted, h)
				f.plain(serverRepo, "update-ref", "-d", "refs/heads/"+Branch(h), tip)
				return contract.TipAbsent, nil
			},
			UnstartedMaxAge: maxAge,
		}
	}
	// Sweep 1: all workspaces fail local pre-checks -> 0 fetches, 0 Pulls.
	dirty, dirtyDir := f.lane()
	f.do(os.WriteFile(filepath.Join(dirtyDir, "d.txt"), []byte("d"), 0o600))
	f.releaseLease(dirty)
	young, _ := f.lane()
	f.releaseLease(young)
	f.do(os.WriteFile(f.log, nil, 0o600))
	if res, err := f.clean(hooks(nil, nil, 0)); err != nil || len(res.Removed) != 0 || len(pulled) != 0 {
		t.Fatalf("sweep1: %+v pulled=%v err=%v", res, pulled, err)
	} else if p, q := countLog(); p != 0 || q != 0 {
		t.Fatalf("sweep1 fetches: porcelain=%d quiet=%d", p, q)
	}
	// Sweep 2: unlanded + newerTarget share 1 FetchTarget; 0 Pulls, 0 fetchBranch.
	unlanded, unlandedDir := f.lane()
	f.commit(unlandedDir, "unlanded")
	f.releaseLease(unlanded)
	newerTarget, newerDir := f.lane()
	f.do(os.WriteFile(filepath.Join(f.seed, "u.txt"), []byte("u\n"), 0o600))
	f.plain(f.seed, "add", "u.txt")
	f.plain(f.seed, "commit", "--quiet", "-m", "u")
	f.push()
	f.plain(newerDir, "fetch", "--quiet", serverRepo, "main")
	f.plain(newerDir, "reset", "--quiet", "--hard", "FETCH_HEAD")
	f.releaseLease(newerTarget)
	f.do(os.WriteFile(f.log, nil, 0o600))
	if res, err := f.clean(hooks(nil, nil, 0)); err != nil || len(res.Removed) != 0 || len(pulled) != 0 {
		t.Fatalf("sweep2: %+v pulled=%v err=%v", res, pulled, err)
	} else if p, q := countLog(); p != 1 || q != 0 {
		t.Fatalf("sweep2 fetches: porcelain=%d quiet=%d", p, q)
	}
	// Sweep 3: delete_landed_branch (crash recovery, deleted, Used, CanDelete=false).
	makeLanded := func(name string) (string, string) {
		h, d := f.lane()
		c := f.landMerge(d, name+".txt", name+"\n")
		f.plain(d, "push", "--quiet", serverRepo, c+":refs/heads/"+Branch(h))
		f.edit(h, func(r *record) { r.BranchCreated = true })
		f.releaseLease(h)
		return h, c
	}
	branchTip := func(h string) string {
		tip, _, _ := f.remote.Tip(t.Context(), f.git, gitcmd.Repo{Dir: cloneDir}, Branch(h), 0)
		return tip
	}
	recH, recTip := makeLanded("rec")
	f.killCleanEnv("proven", "CLEAN_TEST_DELETE=1")
	if got := f.record(recH); got.Removal == nil || got.Removal.Branch != recTip {
		t.Fatalf("crashed cleanup did not persist Removal.Branch: %+v want %s", got.Removal, recTip)
	}
	delH, _ := makeLanded("del")
	usedH, usedTip := makeLanded("used")
	res, err := f.clean(hooks(map[string]bool{usedH: true}, func(string) bool { return true }, 0))
	if err != nil || len(res.Removed) != 3 || !slices.Contains(deleted, delH) || !slices.Contains(deleted, recH) || slices.Contains(deleted, usedH) || branchTip(delH) != contract.TipAbsent || branchTip(recH) != contract.TipAbsent || branchTip(usedH) != usedTip {
		t.Fatalf("sweep3: removed=%+v deleted=%v tips=(%s,%s,%s) err=%v", res.Removed, deleted, branchTip(delH), branchTip(recH), branchTip(usedH), err)
	}
	skipH, skipTip := makeLanded("skip")
	skip2H, _ := makeLanded("skip2")
	wantP := 2
	if min(unlanded, newerTarget) < min(skipH, skip2H) {
		wantP = 3
	}
	f.do(os.WriteFile(f.log, nil, 0o600))
	if res, err = f.clean(hooks(nil, func(string) bool { return false }, 0)); err != nil || len(res.Removed) != 2 || slices.Contains(deleted, skipH) || len(res.Removed[0].Kept) != 0 || branchTip(skipH) != skipTip {
		t.Fatalf("skip delete: removed=%+v deleted=%v tip=%s err=%v", res.Removed, deleted, branchTip(skipH), err)
	} else if p, _ := countLog(); p != wantP {
		t.Fatalf("skip delete fetches: porcelain=%d want %d", p, wantP)
	}
	// Sweep 4: UnstartedMaxAge prunes old clean unstarted only (never calls Delete).
	age := func(h string) {
		f.edit(h, func(r *record) { r.Created, r.Holder, r.LeaseEnd = time.Now().Add(-2*time.Hour).UTC(), "", time.Time{} })
	}
	oldOK, _ := f.lane()
	age(oldOK)
	oldRemote, oldRemoteDir := f.lane()
	f.plain(oldRemoteDir, "push", "--quiet", serverRepo, "HEAD:refs/heads/"+Branch(oldRemote))
	age(oldRemote)
	oldLog, oldLogDir := f.lane()
	f.commit(oldLogDir, "extra")
	f.plain(oldLogDir, "reset", "--quiet", "--hard", "HEAD^")
	age(oldLog)
	deleted = nil
	res, err = f.clean(hooks(nil, nil, time.Hour))
	if err != nil || len(res.Removed) != 1 || res.Removed[0].Handle != oldOK || len(deleted) != 0 ||
		findKept(t, res, young).Reason != ErrNoOwnCommits.Error() || findKept(t, res, oldRemote).Reason != ErrNotLanded.Error() || !strings.Contains(findKept(t, res, oldLog).Reason, "exists only in this workspace") {
		t.Fatalf("sweep4: removed=%+v kept=%+v deleted=%v err=%v", res.Removed, res.Kept, deleted, err)
	}
}

func (f *retireFixture) killClean(at string) { f.killCleanEnv(at) }

func (f *retireFixture) killCleanEnv(at string, extra ...string) {
	f.t.Helper()
	helper := exec.Command(os.Args[0], "-test.run=^TestCleanKilled$", "-test.v")
	helper.Env = append(append(os.Environ(), cleanKill+"="+at, "CLEAN_TEST_STATE="+f.state,
		"CLEAN_TEST_DIR="+f.setup.WorkspaceDir, "CLEAN_TEST_URL="+f.remote.URL), extra...)
	out, err := helper.CombinedOutput()
	if status, ok := helper.ProcessState.Sys().(syscall.WaitStatus); !ok || status.Signal() != syscall.SIGKILL {
		f.t.Fatalf("not killed at %s: %v %s", at, err, out)
	}
}

func TestCleanAfterKill(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	for _, at := range []string{"recorded", "moved", "detached", "looked", "proven", "emptying", "emptied", "removed", "pruned", "gone"} {
		h, dir := f.lane()
		f.landMerge(dir, at+".txt", at+"\n")
		f.releaseLease(h)
		f.killClean(at)
		res, err := f.clean(f.cleanHooks(nil, nil))
		if err != nil {
			t.Fatal(at, err)
		}
		if at == "gone" {
			if len(res.Removed) != 0 || len(res.Kept) != 0 {
				t.Errorf("%s: got %+v", at, res)
			}
			continue
		}
		if len(res.Removed) != 1 || res.Removed[0].Handle != h {
			t.Errorf("%s: got removed=%+v kept=%+v", at, res.Removed, res.Kept)
			continue
		}
		f.gone(h, res.Removed[0], nil)
	}

	// Killed before Delete is set, then edited: repeat restores and keeps it.
	edited, editedDir := f.lane()
	f.landMerge(editedDir, "ed.txt", "ed\n")
	f.releaseLease(edited)
	f.killClean("detached")
	moved := filepath.Join(f.setup.WorkspaceDir, "."+edited+".removing")
	f.do(os.WriteFile(filepath.Join(moved, "late.txt"), []byte("late\n"), 0o600))
	res, err := f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("edited after kill removed: %+v", res.Removed)
	}
	k := findKept(t, res, edited)
	if k.Failed || !strings.Contains(k.Reason, "uncommitted changes") {
		t.Errorf("edited after kill: %+v", k)
	}

	// Killed before Delete is set, then claimed: repeat keeps it with its record unchanged.
	claimed, claimedDir := f.lane()
	f.landMerge(claimedDir, "cl.txt", "cl\n")
	f.releaseLease(claimed)
	f.killClean("detached")
	if got, err := Claim(f.state, "agent", "new-holder", claimed); err != nil || !got.Unresolved {
		t.Fatalf("claim after kill: %+v %v", got, err)
	}
	claimedBefore := f.record(claimed)
	res, err = f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("claimed after kill removed: %+v", res.Removed)
	}
	k = findKept(t, res, claimed)
	if k.Failed || k.Reason != "a connection holds a live lease" {
		t.Errorf("claimed after kill: %+v", k)
	}
	if !reflect.DeepEqual(f.record(claimed), claimedBefore) {
		t.Errorf("claimed record changed: got %+v, want %+v", f.record(claimed), claimedBefore)
	}

	// Killed after Delete is set while a process uses the moved directory.
	busy, busyDir := f.lane()
	f.landMerge(busyDir, "bz.txt", "bz\n")
	f.releaseLease(busy)
	f.killClean("proven")
	busyMoved := filepath.Join(f.setup.WorkspaceDir, "."+busy+".removing")
	_, end := useStart(t, "wait", busyMoved, "")
	res, err = f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("busy after kill removed: %+v", res.Removed)
	}
	k = findKept(t, res, busy)
	if !k.Failed || !strings.Contains(k.Reason, "a program uses the files") {
		t.Errorf("busy after kill: %+v", k)
	}
	end()
	res, err = f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Handle != busy {
		t.Fatalf("repeat after busy ended: removed=%+v kept=%+v", res.Removed, res.Kept)
	}
	f.gone(busy, res.Removed[0], nil)

	// Killed after Delete is set, then claimed: deletion is already committed
	// and the directory is moved away, so cleanup finishes removing it.
	claimedProven, claimedProvenDir := f.lane()
	f.landMerge(claimedProvenDir, "clp.txt", "clp\n")
	f.releaseLease(claimedProven)
	f.killClean("proven")
	if got, err := Claim(f.state, "agent", "new-holder", claimedProven); err != nil || !got.Unresolved {
		t.Fatalf("claim after proven kill: %+v %v", got, err)
	}
	res, err = f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 1 || res.Removed[0].Handle != claimedProven {
		t.Fatalf("claimed after proven kill not removed: removed=%+v kept=%+v", res.Removed, res.Kept)
	}
	f.gone(claimedProven, res.Removed[0], nil)

	// Killed after Delete is set with the directory still in place (lost rename),
	// then claimed: cleanup keeps it because of the live lease.
	lostRename, lostRenameDir := f.lane()
	f.landMerge(lostRenameDir, "lr.txt", "lr\n")
	f.releaseLease(lostRename)
	f.killClean("proven")
	f.do(os.Rename(filepath.Join(f.setup.WorkspaceDir, "."+lostRename+".removing"), lostRenameDir))
	if got, err := Claim(f.state, "agent", "new-holder", lostRename); err != nil || !got.Unresolved {
		t.Fatalf("claim after lost rename kill: %+v %v", got, err)
	}
	lostBefore := f.record(lostRename)
	res, err = f.clean(f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Removed) != 0 {
		t.Fatalf("lost rename claimed after proven kill removed: %+v", res.Removed)
	}
	k = findKept(t, res, lostRename)
	if k.Failed || k.Reason != "a connection holds a live lease" {
		t.Errorf("lost rename claimed after proven kill: %+v", k)
	}
	if !reflect.DeepEqual(f.record(lostRename), lostBefore) {
		t.Errorf("lost rename record changed: got %+v, want %+v", f.record(lostRename), lostBefore)
	}
}

func TestCleanUsesCreateLimitHook(t *testing.T) {
	t.Parallel()
	f := newRetire(t)
	h, dir := f.lane()
	f.landMerge(dir, "merged.txt", "merged\n")
	f.releaseLease(h)
	ctx := withHooks(t.Context(), hooks{createLimit: time.Nanosecond})
	res, err := f.cleanCtx(ctx, f.cleanHooks(nil, nil))
	if err != nil {
		t.Fatalf("Clean: %v", err)
	}
	if len(res.Removed) != 0 || len(res.Kept) != 1 || !res.Kept[0].Failed {
		t.Fatalf("expected cleanup to fail under 1ns createLimit hook, got removed=%+v kept=%+v", res.Removed, res.Kept)
	}
}
