package sandbox

import (
	"cmp"
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// Publisher adds a local bare remote. Neither the destination nor the simulated
// check results come from the client. Change the fields only between calls.
type Publisher struct {
	*Sandbox
	Remote, Ref     string            // Destination, fixed by NewPublisher.
	Checked         string            // Snapshot that Checks belongs to.
	Checks          map[string]string // Evidence by requirement name.
	Inputs          []contract.Input  // What Preview asks for.
	Lose            string            // Drop the reply after "commit" or "push".
	BeforeCommit    func()            // Runs after the checks, before the first effect.
	BeforePush      func()            // Runs after the commit, during the write.
	Commits, Pushes int               // Commits created and pushes attempted.
}

// NewPublisher clones the repository to remote.git and creates a branch named
// after the prepared workspace at its base.
func NewPublisher(ctx context.Context, s *Sandbox, handle string) (*Publisher, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, _ := s.records.load()
	lane, ok := lanes[handle]
	if !ok {
		return nil, fmt.Errorf("unknown workspace %q", handle)
	}
	p := &Publisher{Sandbox: s, Remote: filepath.Join(s.root, "remote.git"), Ref: "refs/heads/" + handle, Checks: map[string]string{}}
	if out, err := Git(ctx, s.root, "clone", "--bare", "--no-local", "sample.git", p.Remote).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("clone: %w: %s", err, out)
	}
	if out, err := Git(ctx, p.Remote, "update-ref", p.Ref, lane.Base).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("create branch: %w: %s", err, out)
	}
	return p, nil
}

func matchesScope(changes []contract.Change, intended []string) bool {
	paths := make(map[string]bool)
	for _, c := range changes {
		switch c.Status {
		case "A ", "M ", "D ", "T ", "R ":
		default:
			return false // No implicit staging or unmerged entries.
		}
		paths[c.Path] = true
		if c.From != "" {
			paths[c.From] = true
		}
	}
	for _, path := range intended {
		if !paths[path] {
			return false
		}
		delete(paths, path)
	}
	return len(paths) == 0
}

func revision(ctx context.Context, dir, ref string) string {
	out, err := Git(ctx, dir, "rev-parse", "--verify", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

// remoteTip returns the commit of the branch. An empty answer proves that there
// is no branch. A failed command does not.
func (p *Publisher) remoteTip(ctx context.Context) (string, error) {
	out, err := Git(ctx, p.Remote, "for-each-ref", "--format=%(objectname)", p.Ref).Output()
	if err != nil {
		return "", err
	}
	return cmp.Or(strings.TrimSpace(string(out)), contract.TipAbsent), nil
}

// Preview adds the remote tip and the inputs to the report of the sandbox.
func (p *Publisher) Preview(ctx context.Context, by Caller, req contract.PreviewRequest) contract.Response {
	res := p.preview(ctx, by, req, p.remoteTip)
	if r, ok := res.Data.(contract.Report); ok {
		r.Inputs = p.Inputs
		res.Data = r
	}
	return res
}

// Publish commits the staged change and pushes it once.
func (p *Publisher) Publish(ctx context.Context, by Caller, req contract.PublishRequest) contract.Response {
	end, reason := p.begin(by, req.Handle)
	if reason != "" {
		return refuse(req.Version, reason)
	}
	accepted := false
	defer func() { end(accepted) }()
	refused := contract.Response{Version: req.Version, Outcome: contract.Refused}
	observed := p.report(ctx, by, contract.PreviewRequest{Version: req.Version, Handle: req.Handle}, p.remoteTip)
	r, ok := observed.Data.(contract.Report)
	if !ok || observed.Outcome != contract.OK || r.Base != req.Base || r.Snapshot != req.Snapshot ||
		p.Checked != r.Snapshot || !matchesScope(r.Changes, req.Paths) {
		return refused
	}
	var problems []contract.ProblemEntry
	for _, check := range r.Requirements {
		if p.Checks[check.Name] != "passed" {
			problems = append(problems, contract.ProblemEntry{Message: "Check " + check.Name + " has not passed for this snapshot."})
		}
	}
	if problems != nil {
		refused.Reason, refused.Problems = contract.RequirementsNotMet, &problems
		return refused
	}
	path := filepath.Join(p.root, req.Handle)
	// This sandbox publishes a single detached change onto a pre-seeded branch.
	if p.Ref != "refs/heads/"+req.Handle || req.ExpectedTip != req.Base ||
		revision(ctx, path, "refs/heads/main") != req.Base || revision(ctx, p.Remote, "refs/heads/main") != req.Base ||
		revision(ctx, p.Remote, p.Ref) != req.ExpectedTip {
		return refused
	}
	// Only exit 1 means detached. A failed probe is not evidence.
	exit, ok := Git(ctx, path, "symbolic-ref", "-q", "HEAD").Run().(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || ctx.Err() != nil {
		return refused
	}
	if p.BeforeCommit != nil {
		p.BeforeCommit()
	}
	// Commit exactly what the checks have seen, not a later edit.
	tree, err := Git(ctx, path, "write-tree").Output()
	r, ok = p.report(ctx, by, contract.PreviewRequest{Version: req.Version, Handle: req.Handle}, p.remoteTip).Data.(contract.Report)
	if err != nil || !ok {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	if r.Snapshot != req.Snapshot {
		refused.Reason, refused.Field = contract.StaleRevision, "snapshot"
		return refused
	}
	if !p.mark(req.Handle, true) {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	accepted = true
	unknown := contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	// Import a synthetic object without depending on the contributor's identity.
	const who = "Example <example@example.com> 1000000002 +0000"
	cmd := Git(ctx, path, "hash-object", "-w", "-t", "commit", "--stdin")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("tree %sparent %s\nauthor %s\ncommitter %s\n\nExample change\n", tree, req.Base, who, who))
	out, err := cmd.Output()
	if err != nil {
		return unknown
	}
	commit := strings.TrimSpace(string(out))
	p.Commits++
	if Git(ctx, path, "update-ref", "--no-deref", "HEAD", commit, req.Base).Run() != nil || revision(ctx, path, "HEAD") != commit {
		return unknown
	}
	evidence := contract.Publication{Handle: req.Handle, Base: req.Base, ExpectedTip: req.ExpectedTip, Snapshot: req.Snapshot, Commit: commit}
	unknown.Data = evidence
	if p.Lose == "commit" {
		return unknown
	}
	if p.BeforePush != nil {
		p.BeforePush()
	}
	p.Pushes++
	err = Git(ctx, path, "push", p.Remote, commit+":"+p.Ref).Run()
	if revision(ctx, p.Remote, p.Ref) != commit {
		return unknown
	}
	evidence.RemoteTip = commit
	if err != nil || p.Lose == "push" {
		unknown.Data = evidence
		return unknown
	}
	p.mark(req.Handle, false) // If this fails, the publication is still confirmed.
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: evidence}
}
