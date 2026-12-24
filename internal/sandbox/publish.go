package sandbox

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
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
	Lose            string            // Drop the reply after "commit", "push" or "pull".
	Titles          []string          // Of the pull requests that it opened.
	Closed          string            // Head of the last one, if it is closed or merged.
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

// contains reports whether the history of tip in this repository has the commit.
func contains(ctx context.Context, dir, tip, commit string) bool {
	return Git(ctx, dir, "merge-base", "--is-ancestor", commit, tip).Run() == nil
}

// settle compares an unresolved publication with HEAD and the remote, unless a
// write is running or the principal does not own the workspace. It changes only
// the record. It returns true if the commit exists only in the workspace.
func (p *Publisher) settle(ctx context.Context, by Caller, handle string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	lane, _ := p.findLocked(by, handle) // Empty for another principal.
	path := p.pathLocked(handle, lane)
	if path == "" || p.busy[handle] || !lane.Unresolved || lane.Request == "" {
		return false
	}
	head := revision(ctx, path, "HEAD")
	if !contains(ctx, path, head, lane.Commit) {
		if head == "" || head != lane.Parent {
			return false
		}
		// No commit was made. The publication below it can still be unfinished.
		lane.Request, lane.Commit, lane.Previous = lane.Previous, lane.Parent, ""
	}
	local := false
	if lane.Request != "" {
		tip, err := p.remoteTip(ctx)
		if err != nil {
			return false
		}
		local = !contains(ctx, p.Remote, tip, lane.Commit)
	}
	lane.Unresolved = local
	p.saveLocked(handle, lane)
	return local
}

// Claim settles an earlier publication first.
func (p *Publisher) Claim(ctx context.Context, by Caller, req contract.ClaimRequest) contract.Response {
	p.settle(ctx, by, req.Handle)
	return p.Sandbox.Claim(ctx, by, req)
}

// Preview adds the remote tip and the inputs to the report of the sandbox.
func (p *Publisher) Preview(ctx context.Context, by Caller, req contract.PreviewRequest) contract.Response {
	p.settle(ctx, by, req.Handle)
	res := p.preview(ctx, by, req, p.remoteTip)
	if r, ok := res.Data.(contract.Report); ok {
		r.Inputs = p.Inputs
		res.Data = r
	}
	return res
}

// unmet checks the rules of this backend for a new commit.
func (p *Publisher) unmet(req contract.PublishRequest, r contract.Report) (problems []contract.ProblemEntry) {
	for _, check := range r.Requirements {
		if p.Checks[check.Name] != "passed" {
			problems = append(problems, contract.ProblemEntry{Message: "Check " + check.Name + " has not passed for this snapshot."})
		}
	}
	for _, in := range p.Inputs {
		if in.Required && req.Inputs[in.Name] == nil {
			problems = append(problems, contract.ProblemEntry{Field: in.Name, Message: "This input is required."})
		}
	}
	return problems
}

// Publish commits the staged change, pushes it once and opens a pull request if
// there is none. It can also finish an earlier publication without a new commit.
func (p *Publisher) Publish(ctx context.Context, by Caller, req contract.PublishRequest) contract.Response {
	end, reason := p.begin(by, req.Handle, p.settle(ctx, by, req.Handle))
	if reason != "" {
		return refuse(req.Version, reason)
	}
	accepted := false
	defer func() { end(accepted) }()
	reject := func(outcome contract.Outcome, reason contract.Reason, field string, problems ...contract.ProblemEntry) contract.Response {
		return contract.Response{Version: req.Version, Outcome: outcome, Reason: reason, Field: field, Problems: &problems}
	}
	for name := range req.Inputs {
		if !slices.ContainsFunc(p.Inputs, func(in contract.Input) bool { return in.Name == name }) {
			return reject(contract.Invalid, contract.InvalidValue, "inputs",
				contract.ProblemEntry{Field: "inputs", Message: "The preview has no input with one of these names."})
		}
	}
	r, ok := p.report(ctx, by, contract.PreviewRequest{Version: req.Version, Handle: req.Handle}, p.remoteTip).Data.(contract.Report)
	private, err := json.Marshal(req)
	if !ok || r.Base != req.Base || err != nil {
		return reject(contract.Refused, "", "")
	}
	p.mu.Lock()
	lane, _ := p.findLocked(by, req.Handle)
	p.mu.Unlock()
	path := filepath.Join(p.root, req.Handle)
	head := revision(ctx, path, "HEAD")
	evidence := contract.Publication{Handle: req.Handle, Base: req.Base, ExpectedTip: req.ExpectedTip, Snapshot: req.Snapshot, Commit: head}

	// The commit changed the snapshot. A repeat can finish it if nothing else did.
	finish := len(req.Paths) == 0
	if r.Snapshot != req.Snapshot {
		if len(r.Changes) > 0 || head != lane.Commit || (!finish && string(private) != lane.Request) {
			return reject(contract.Refused, contract.StaleRevision, "snapshot")
		}
		finish = true
	}
	if head == p.Closed && (finish || lane.Unresolved) {
		if !p.mark(req.Handle, func(l *record) { l.Unresolved, l.Request = false, "" }) {
			return refuse(req.Version, contract.BackendUnavailable)
		}
		return reject(contract.Refused, contract.PullRequestClosed, "handle")
	}
	if finish {
		pushed := contains(ctx, p.Remote, r.Tip, head)
		switch {
		case head == req.Base:
			return reject(contract.Refused, contract.RequirementsNotMet, "", contract.ProblemEntry{Message: "The workspace has no commit to publish."})
		case lane.Request == "" && !(pushed && len(p.Titles) > 0):
			return reject(contract.Refused, contract.RequirementsNotMet, "", contract.ProblemEntry{Message: "There is no record of a publication to finish."})
		case pushed:
			evidence.Commit, evidence.RemoteTip = r.Tip, r.Tip
		case r.Tip != req.ExpectedTip:
			return reject(contract.Refused, contract.StaleRevision, "expected_tip")
		case r.Tip != contract.TipAbsent && !contains(ctx, path, head, r.Tip):
			return reject(contract.Refused, contract.RequirementsNotMet, "", contract.ProblemEntry{Message: "The remote branch has commits that the workspace does not have."})
		}
		if !p.mark(req.Handle, func(l *record) { l.Unresolved = l.Request != "" }) {
			return refuse(req.Version, contract.BackendUnavailable)
		}
		accepted = true
		return p.deliver(ctx, req.Version, path, lane.Request, evidence)
	}

	if p.Checked != r.Snapshot || !matchesScope(r.Changes, req.Paths) {
		return reject(contract.Refused, "", "")
	}
	if problems := p.unmet(req, r); problems != nil {
		return reject(contract.Refused, contract.RequirementsNotMet, "", problems...)
	}
	if r.Tip != req.ExpectedTip {
		return reject(contract.Refused, contract.StaleRevision, "expected_tip")
	}
	// This sandbox publishes a detached change onto a tip that it already has.
	if p.Ref != "refs/heads/"+req.Handle || revision(ctx, path, "refs/heads/main") != req.Base ||
		revision(ctx, p.Remote, "refs/heads/main") != req.Base ||
		(r.Tip != contract.TipAbsent && !contains(ctx, path, head, r.Tip)) {
		return reject(contract.Refused, "", "")
	}
	// Only exit 1 means detached. A failed probe is not evidence.
	exit, ok := Git(ctx, path, "symbolic-ref", "-q", "HEAD").Run().(*exec.ExitError)
	if !ok || exit.ExitCode() != 1 || ctx.Err() != nil {
		return reject(contract.Refused, "", "")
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
		return reject(contract.Refused, contract.StaleRevision, "snapshot")
	}
	if !p.mark(req.Handle, func(l *record) {
		l.Previous = ""
		if l.Unresolved {
			l.Previous = l.Request
		}
		l.Unresolved, l.Request, l.Parent, l.Commit = true, string(private), head, ""
	}) {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	accepted = true
	unknown := contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	// Import a synthetic object without depending on the contributor's identity.
	const who = "Example <example@example.com> 1000000002 +0000"
	cmd := Git(ctx, path, "hash-object", "-w", "-t", "commit", "--stdin")
	cmd.Stdin = strings.NewReader(fmt.Sprintf("tree %sparent %s\nauthor %s\ncommitter %s\n\n%s\n\n%s\n", tree, head, who, who,
		cmp.Or(req.Title, "Example change"), req.Body))
	out, err := cmd.Output()
	if err != nil {
		return unknown
	}
	evidence.Commit = strings.TrimSpace(string(out))
	if !p.mark(req.Handle, func(l *record) { l.Commit = evidence.Commit }) ||
		Git(ctx, path, "update-ref", "--no-deref", "HEAD", evidence.Commit, head).Run() != nil || revision(ctx, path, "HEAD") != evidence.Commit {
		return unknown
	}
	p.Commits++
	if p.Lose == "commit" {
		unknown.Data = evidence
		return unknown
	}
	return p.deliver(ctx, req.Version, path, string(private), evidence)
}

// deliver pushes the commit, unless the remote has it, and opens a missing pull
// request with the title of the recorded request.
func (p *Publisher) deliver(ctx context.Context, version int, path, private string, evidence contract.Publication) contract.Response {
	uncertain := func() contract.Response {
		return contract.Response{Version: version, Outcome: contract.Uncertain, Data: evidence}
	}
	if evidence.RemoteTip == "" {
		if p.BeforePush != nil {
			p.BeforePush()
		}
		p.Pushes++
		err := Git(ctx, path, "push", p.Remote, evidence.Commit+":"+p.Ref).Run()
		if revision(ctx, p.Remote, p.Ref) != evidence.Commit {
			return uncertain()
		}
		evidence.RemoteTip = evidence.Commit
		if err != nil || p.Lose == "push" {
			return uncertain()
		}
	}
	if len(p.Titles) == 0 || p.Closed != "" {
		var recorded contract.PublishRequest
		if json.Unmarshal([]byte(private), &recorded) != nil {
			return uncertain()
		}
		p.Titles, p.Closed = append(p.Titles, recorded.Title), ""
		if p.Lose == "pull" {
			return uncertain()
		}
	}
	evidence.Repository, evidence.PullRequest = "sample", int64(len(p.Titles))
	p.mark(evidence.Handle, func(l *record) { l.Unresolved = false }) // If this fails, the publication is still confirmed.
	return contract.Response{Version: version, Outcome: contract.OK, Data: evidence}
}
