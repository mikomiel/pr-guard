package sandbox

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
)

func (p *publisher) finished(got contract.Response, commit string) {
	p.t.Helper()
	e, ok := got.Data.(contract.Publication)
	if !ok || got.Outcome != contract.OK || e.Commit != commit || e.RemoteTip != commit || p.tip() != commit || e.PullRequest != 1 {
		p.t.Fatalf("got %+v, want commit %s", got, commit)
	}
}

func (p *publisher) git(dir string, args ...string) string {
	p.t.Helper()
	out, err := Git(p.t.Context(), dir, args...).CombinedOutput()
	if err != nil {
		p.t.Fatalf("%v: %s", err, out)
	}
	return strings.TrimSpace(string(out))
}

// edit stages new content and asks for its publication.
func (p *publisher) edit(content string) {
	p.t.Helper()
	dir := p.ownership.Resolve(alice, "work-1")
	if err := os.WriteFile(filepath.Join(dir, "note"), []byte(content), 0600); err != nil {
		p.t.Fatal(err)
	}
	p.git(dir, "add", "note")
}

func (p *publisher) seen() {
	p.t.Helper()
	r, ok := p.preview(alice, "work-1").Data.(contract.Report)
	if !ok {
		p.t.Fatal("no preview")
	}
	p.Checked, p.req.Snapshot, p.req.ExpectedTip = r.Snapshot, r.Snapshot, r.Tip
}

func TestPublishRepeat(t *testing.T) {
	for _, lose := range []string{"commit", "push", "pull"} {
		p := newPublisher(t)
		p.Lose = lose
		p.publish(alice)
		p.Lose = ""
		dir := p.ownership.Resolve(alice, "work-1")
		commit := revision(t.Context(), dir, "HEAD")

		// The same request must not publish a later edit.
		p.edit("later")
		if got := p.publish(alice); got.Outcome != contract.Refused || got.Reason != contract.StaleRevision || got.Field != "snapshot" {
			t.Fatalf("%s: got %+v", lose, got)
		}
		p.edit("updated")
		first := p.req
		p.req.Title = "Another request"
		if got := p.publish(alice); got.Reason != contract.StaleRevision {
			t.Fatalf("%s: got %+v", lose, got)
		}
		p.req = first
		p.finished(p.publish(alice), commit)
		if p.Commits != 1 || p.Pushes != 1 || len(p.Titles) != 1 {
			t.Fatalf("%s: %d commits, %d pushes, %d pull requests", lose, p.Commits, p.Pushes, len(p.Titles))
		}
	}
}

func TestPublishOnLocalCommit(t *testing.T) {
	p := newPublisher(t)
	p.git(p.Remote, "update-ref", "-d", p.Ref)
	p.seen()
	p.Lose = "commit"
	p.publish(alice)
	p.Lose = ""

	// Without the remote, nobody knows where the commit is.
	if err := os.Rename(p.Remote, p.Remote+"-moved"); err != nil {
		t.Fatal(err)
	}
	p.refused(p.publish(alice), "unresolved")
	if err := os.Rename(p.Remote+"-moved", p.Remote); err != nil {
		t.Fatal(err)
	}

	p.edit("more")
	p.seen()
	if p.req.ExpectedTip != "absent" {
		t.Fatal(p.req)
	}
	got := p.publish(alice)
	p.finished(got, p.tip())
	if p.Commits != 2 || p.Pushes != 1 {
		t.Fatalf("%d commits, %d pushes", p.Commits, p.Pushes)
	}
}

// The second commit fails while the first one is only in the workspace.
func TestPublishFailedCommitOnLocalCommit(t *testing.T) {
	p := newPublisher(t)
	p.Lose, p.req.Title = "commit", "First"
	p.publish(alice)
	first, commit := p.req, revision(t.Context(), p.ownership.Resolve(alice, "work-1"), "HEAD")

	lock := filepath.Join(p.ownership.root, "sample.git", "worktrees", "work-1", "HEAD.lock")
	if err := os.WriteFile(lock, nil, 0600); err != nil {
		t.Fatal(err)
	}
	p.edit("more")
	p.seen()
	p.Lose, p.req.Title = "", "Second"
	if got := p.publish(alice); got.Outcome != contract.Uncertain || p.Pushes != 0 {
		t.Fatalf("got %+v", got)
	}
	if err := os.Remove(lock); err != nil {
		t.Fatal(err)
	}
	p.claimed(p.claim(alice, "work-1"), true, false)

	p.edit("updated")
	p.req = first
	p.finished(p.publish(alice), commit)
	if p.Commits != 1 || p.Pushes != 1 || p.Titles[0] != "First" {
		t.Fatalf("%d commits, %d pushes, pull requests %q", p.Commits, p.Pushes, p.Titles)
	}
}

// Someone else commits on top of the recorded commit.
func TestPublishBelowNewerCommit(t *testing.T) {
	for _, lose := range []string{"commit", "push"} {
		p := newPublisher(t)
		p.Lose = lose
		p.publish(alice)
		p.git(p.ownership.Resolve(alice, "work-1"), "-c", "user.name=Example", "-c", "user.email=example@example.com",
			"commit", "--allow-empty", "-m", "Newer")
		p.claimed(p.claim(alice, "work-1"), lose == "commit", false)
	}
}

// The forge deleted the branch after the merge, so the commit looks unpublished.
func TestPublishAfterClosedPullRequest(t *testing.T) {
	for _, change := range []bool{false, true} {
		p := newPublisher(t)
		p.Lose = "pull"
		p.publish(alice)
		p.Lose, p.Closed = "", p.tip()
		p.git(p.Remote, "update-ref", "-d", p.Ref)
		if change {
			p.edit("more")
		} else {
			p.req.Paths = []string{}
		}
		p.seen()
		if got := p.publish(alice); got.Reason != contract.PullRequestClosed || got.Field != "handle" || p.Commits != 1 || p.Pushes != 1 || p.tip() != "" {
			t.Fatalf("got %+v, %d commits, %d pushes", got, p.Commits, p.Pushes)
		}
		p.claimed(p.claim(alice, "work-1"), false, false)
		if !change {
			continue
		}
		// The record is closed, so the new change can have its own pull request.
		if got, ok := p.publish(alice).Data.(contract.Publication); !ok || got.PullRequest != 2 || len(p.Titles) != 2 {
			t.Fatalf("got %+v, pull requests %q", got, p.Titles)
		}
	}
}

func TestPublishOnDivergedBranch(t *testing.T) {
	p := newPublisher(t)
	p.Lose = "commit"
	p.publish(alice)
	p.Lose = ""
	other := p.git(p.Remote, "-c", "user.name=Example", "-c", "user.email=example@example.com",
		"commit-tree", p.base+"^{tree}", "-p", p.base, "-m", "Other")
	p.git(p.Remote, "update-ref", p.Ref, other)
	p.seen()
	p.req.Paths = []string{}
	if got := p.publish(alice); got.Reason != contract.RequirementsNotMet || got.Problems == nil || p.Pushes != 0 || p.tip() != other {
		t.Fatalf("got %+v, %d pushes", got, p.Pushes)
	}
}

// Only the owner can make the backend look at the record.
func TestPublishRecordOfAnotherPrincipal(t *testing.T) {
	p := newPublisher(t)
	p.Lose = "push"
	p.publish(alice)
	before := string(p.ownership.records.JSON)
	p.refused(p.claim(copied, "work-1"), "unknown_workspace")
	p.refused(p.claim(Caller{Principal: "carol", Label: second.Label}, "work-1"), "backend_unavailable")
	if got := string(p.ownership.records.JSON); got != before {
		t.Fatalf("the records changed to %s", got)
	}
}

func TestPublishWithoutPaths(t *testing.T) {
	p := newPublisher(t)
	dir := p.ownership.Resolve(alice, "work-1")
	paths := p.req.Paths
	p.req.Paths = []string{}
	refused := func() {
		t.Helper()
		if got := p.publish(alice); got.Reason != contract.RequirementsNotMet || got.Problems == nil || p.Pushes > 1 {
			t.Fatalf("got %+v", got)
		}
	}
	refused() // Nothing is committed.
	p.req.Paths = paths
	p.Lose = "push"
	p.publish(alice)
	p.Lose, p.req.Paths = "", []string{}

	// Someone merged main into the remote branch. It still has the commit.
	commit := p.tip()
	merge := p.git(p.Remote, "-c", "user.name=Example", "-c", "user.email=example@example.com",
		"commit-tree", commit+"^{tree}", "-p", commit, "-p", p.base, "-m", "Merge")
	p.git(p.Remote, "update-ref", p.Ref, merge)
	p.seen()

	// Without a record, the backend can only confirm a pull request that exists.
	lanes, _ := p.ownership.records.load()
	recorded, lost := lanes["work-1"], lanes["work-1"]
	lost.Request = ""
	p.Publisher.saveLocked("work-1", lost) // Nothing else runs now.
	refused()
	p.Publisher.saveLocked("work-1", recorded)
	p.finished(p.publish(alice), merge)
	p.Publisher.saveLocked("work-1", lost)
	p.finished(p.publish(alice), merge)
	if p.Commits != 1 || p.Pushes != 1 || len(p.Titles) != 1 || revision(t.Context(), dir, "HEAD") != commit {
		t.Fatalf("%d commits, %d pushes, %d pull requests", p.Commits, p.Pushes, len(p.Titles))
	}
}

func TestPublishText(t *testing.T) {
	p := newPublisher(t)
	p.Inputs = []contract.Input{{Name: "risk", Description: "What can go wrong.", Required: true}}
	p.req.Title, p.req.Body = "Fix the parser", "It failed."
	if got := p.publish(alice); got.Reason != contract.RequirementsNotMet || got.Problems == nil || (*got.Problems)[0].Field != "risk" {
		t.Fatalf("got %+v", got)
	}
	p.req.Inputs = map[string]any{"risk": "None.", "unknown": "a"}
	if got := p.publish(alice); got.Outcome != contract.Invalid || got.Field != "inputs" || got.Problems == nil {
		t.Fatalf("got %+v", got)
	}
	if p.Commits != 0 {
		t.Fatal("a refused write had an effect")
	}
	delete(p.req.Inputs, "unknown")
	p.finished(p.publish(alice), p.tip())
	if got := p.git(p.Remote, "log", "-1", "--format=%B", p.Ref); got != "Fix the parser\n\nIt failed." {
		t.Fatalf("got message %q", got)
	}
}
