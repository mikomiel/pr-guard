package backend

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"path/filepath"
	"reflect"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/open"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/publish"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// Tests stop a publication here, as a kill would.
var publishStep = func(string) {}

// Tests shorten the time that is left after the commit.
var afterCommit = func(ctx context.Context) context.Context { return ctx }

func publication(ctx context.Context, cfg *config.Config, req request) (contract.Response, error) {
	handle := func(ctx context.Context, r contract.PublishRequest) contract.Response {
		res := publishRequest(ctx, cfg, req, r)
		res.Version = r.Version // Publish compares it with the request.
		return res
	}
	return contract.Publish(ctx, handle, req.Version, json.RawMessage(req.Arguments)), nil
}

func publishRequest(ctx context.Context, cfg *config.Config, req request, r contract.PublishRequest) contract.Response {
	if cfg.Forge != nil && cfg.Forge.WriteToken == nil {
		return refuseCtx(ctx, "publish needs forge.write_token")
	}
	return underLock(ctx, cfg, req, contract.OpPublish, r.Handle, workspace.BeginPublicationIn,
		func(p *publisher) contract.Response {
			p.req = r
			return p.run(ctx)
		})
}

// underLock runs a write on the workspace of handle under the lock of its record.
func underLock(ctx context.Context, cfg *config.Config, req request, op contract.Operation, handle string,
	begin func(string, workspace.Roots, string, string, string) (*workspace.Publication, error),
	run func(*publisher) contract.Response) contract.Response {
	if cfg.Forge == nil || cfg.StateDir == "" || !cfg.HasWorkspaceDir() || cfg.Principal == "" {
		return refuseCtx(ctx, string(op)+" needs [forge], state_dir, workspace_dir and principal")
	}
	turn, err := begin(cfg.StateDir, workspaceRoots(cfg), cfg.Principal, req.Session, handle)
	if err != nil {
		return refusedWrite(ctx, err)
	}
	defer turn.Close()
	res := run(&publisher{cfg: cfg, turn: turn, client: req.Client, req: contract.PublishRequest{Handle: handle}})
	if (res.Outcome == contract.OK || res.Outcome == contract.Uncertain) && turn.Accept() != nil {
		tellCtx(ctx, "the lease of the workspace is not renewed")
	}
	return res
}

// refusedWrite is the refusal for an error of the start of a write.
func refusedWrite(ctx context.Context, err error) contract.Response {
	switch {
	case errors.Is(err, workspace.ErrNotHolder):
		return contract.Response{Outcome: contract.Refused, Reason: contract.NotHolder}
	case errors.Is(err, workspace.ErrResolving):
		return refusal(contract.Unresolved, "", heldText)
	case errors.Is(err, workspace.ErrPending):
		return contract.Response{Outcome: contract.Refused, Reason: contract.Unresolved}
	}
	return refusedPreview(ctx, err)
}

// publisher is one publication or refresh under the lock of its workspace.
type publisher struct {
	cfg        *config.Config
	turn       *workspace.Publication
	req        contract.PublishRequest
	repository config.Repository
	worktree   gitcmd.Repo
	shadowed   bool // Another ref can take the place of the branch.
	reader     forge.Reader
	delivery   publish.Delivery // With the read token until a write is needed.
	text       *hook.Check      // Writes the texts, or nil.
	forge      forge.Writer     // Set by writer.
	client     string           // Untrusted self-reported client name.
	pull       *forge.Pull      // Open pull request seen by publishedPull.
}

// refusal is a refusal with one problem for the client.
func refusal(reason contract.Reason, field, message string) contract.Response {
	// The contract drops a longer message.
	text := []rune(message)
	return contract.Response{Outcome: contract.Refused, Reason: reason, Field: field,
		Problems: &[]contract.ProblemEntry{{Field: field, Message: string(text[:min(len(text), 500)])}}}
}

func unmet(message string) contract.Response {
	return refusal(contract.RequirementsNotMet, "", message)
}

func stale(field string) contract.Response {
	return contract.Response{Outcome: contract.Refused, Reason: contract.StaleRevision, Field: field}
}

// notSent is the refusal for an error of ScanTexts, Judge or Push, whose texts
// hold nothing private.
func notSent(ctx context.Context, err error) contract.Response {
	var refused workspace.Refusal
	switch {
	case errors.Is(err, publish.ErrMoved):
		return stale("expected_tip")
	case errors.Is(err, publish.ErrNotContained):
		return unmet(err.Error() + ", save your changes outside the workspace, restore its files, call refresh " +
			"and apply them again. If refresh refuses too, prepare a new workspace and copy them into it")
	case !errors.Is(err, publish.ErrNoTime) && errors.As(err, &refused):
		return unmet(refused.Error())
	}
	tellCtx(ctx, err.Error())
	return refusal(contract.BackendUnavailable, "", err.Error())
}

// uncertain is for every end after an effect that nothing proves. tip is what
// was last seen on the remote branch, or not a commit.
func (p *publisher) uncertain(commit, tip string) contract.Response {
	data := p.evidence(commit)
	if contract.IsCommit(tip) {
		data.RemoteTip = tip
	}
	return contract.Response{Outcome: contract.Uncertain, Data: data}
}

func (p *publisher) evidence(commit string) contract.Publication {
	return contract.Publication{Handle: p.req.Handle, Base: p.req.Base, ExpectedTip: p.req.ExpectedTip,
		Snapshot: p.req.Snapshot, Commit: commit}
}

// settled is what a write rests on.
type settled struct {
	git        *gitcmd.Runner
	record     *workspace.Pending // Of the last publication, or nil.
	unfinished bool
	outcome    publish.Outcome
	tip        string // Of the remote branch.
}

// settle reads everything that a write rests on and settles an unfinished
// publication. A response ends the request.
func (p *publisher) settle(ctx context.Context) (settled, *contract.Response) {
	stop := func(res contract.Response) (settled, *contract.Response) { return settled{}, &res }
	view := p.turn.View
	repository, missing := find(p.cfg, view.Repository)
	if missing != nil {
		return stop(refuseCtx(ctx, "the repository of the workspace is not configured"))
	}
	p.repository = repository
	checks, none, err := hook.Configured(p.cfg.Checks, repository)
	switch {
	case errors.Is(err, hook.ErrNoScanChoice):
		tellCtx(ctx, err.Error())
		return stop(refusal(contract.BackendUnavailable, "",
			"The repository "+repository.Alias+" has no secret_scan. Ask the operator."))
	case err != nil:
		return stop(refuseCtx(ctx, err.Error()))
	}
	if p.text, err = hook.TextCommand(p.cfg.Checks, repository); err != nil {
		return stop(refuseCtx(ctx, err.Error()))
	}
	git, err := newGit()
	if err != nil {
		return stop(refuseCtx(ctx, err.Error()))
	}
	token, err := secret.Read(ctx, p.cfg.Forge.Token)
	if err != nil {
		return stop(refuseCtx(ctx, "cannot read the token"))
	}
	p.reader, err = open.Reader(p.cfg.Forge.Kind, p.cfg.Forge.URL, token.Reveal())
	if err != nil {
		return stop(refuseCtx(ctx, "cannot use the forge"))
	}
	remote := workspace.Remote{Alias: repository.Alias, URL: workspace.CloneURL(p.cfg.Forge.URL, repository.Repository),
		Branch: repository.TargetBranch, Token: token}
	_, target, err := workspace.FetchTarget(ctx, git, p.cfg.StateDir, remote)
	if err != nil {
		return stop(answerCtx(ctx, nil, err))
	}
	p.delivery = publish.Delivery{
		Hooks: hook.Runner{Git: git, Repo: view.Clone.Dir, Dir: filepath.Join(p.cfg.StateDir, "checks"),
			Stderr: getDiagnostics(ctx), Keep: p.turn.Lock()},
		Remote: remote, Branch: workspace.Branch(view.Handle), Expected: p.req.ExpectedTip, Target: target,
		Checks: checks, NoChecks: none,
	}
	if p.worktree, err = view.Worktree(); err != nil {
		return stop(refusedPreview(ctx, err))
	}
	record, unfinished := p.turn.Record()
	tip, shadowed, err := remote.Tip(ctx, git, view.Clone, p.delivery.Branch, config.ReadLimit)
	p.shadowed = shadowed
	switch {
	case err != nil && unfinished:
		tellCtx(ctx, "cannot read the remote branch")
		return stop(contract.Response{Outcome: contract.Refused, Reason: contract.Unresolved})
	case err != nil:
		return stop(refuseCtx(ctx, "cannot read the remote branch"))
	}

	// The push of a refresh is confirmed as soon as the branch has its commit.
	if commit := p.turn.Unpushed(); commit != "" && tip != contract.TipAbsent {
		found, err := p.delivery.Below(ctx, commit, tip)
		if err == nil && found && p.turn.ClearUnpushed() != nil {
			return stop(refuseCtx(ctx, "cannot store the record of the publication"))
		}
	}

	// A closed record is only compared, never changed.
	var outcome publish.Outcome
	if record != nil {
		outcome, record, unfinished, err = settleRecord(ctx, p.turn, p.worktree, p.delivery, tip, false)
		switch {
		case errors.Is(err, gitcmd.ErrIndexLocked):
			return stop(refusedPreview(ctx, err))
		case errors.Is(err, errStore):
			return stop(refuseCtx(ctx, err.Error()))
		case err != nil:
			tellCtx(ctx, "cannot settle the publication")
			return stop(contract.Response{Outcome: contract.Refused, Reason: contract.Unresolved})
		case unfinished && outcome != publish.Unpushed:
			return stop(contract.Response{Outcome: contract.Refused, Reason: contract.Unresolved})
		}
	}

	return settled{git, record, unfinished, outcome, tip}, nil
}

// run settles an unfinished publication and compares the request with the
// result.
func (p *publisher) run(ctx context.Context) contract.Response {
	s, stopped := p.settle(ctx)
	if stopped != nil {
		return *stopped
	}
	view, git, record, unfinished, outcome, tip := p.turn.View, s.git, s.record, s.unfinished, s.outcome, s.tip

	state, err := view.State(ctx, git, p.req.ExpectedTip)
	if err != nil {
		return refusedPreview(ctx, err)
	}
	if p.req.Base != view.Base {
		return stale("base")
	}
	committed := record != nil && state.Head == record.Commit
	finish := len(p.req.Paths) == 0
	// The commit changed the snapshot, so a repeat of it has an old one.
	if state.Snapshot != p.req.Snapshot {
		if len(state.Changes) > 0 || !committed || !finish && !sameRequest(p.req, record.Request) {
			return stale("snapshot")
		}
		finish = true
	}
	pushed := outcome == publish.Pushed
	// A failed read proves neither a moved branch nor a lost commit.
	if finish && outcome == publish.Unreadable {
		return refuseCtx(ctx, "cannot read the remote branch")
	}
	if tip != p.req.ExpectedTip && !(finish && pushed) {
		return stale("expected_tip")
	}
	// Only a HEAD at the recorded commit can be reset without a loss.
	undo := ""
	if unfinished && committed {
		undo = view.Undo(record.Parent)
	}
	switch {
	case !committed && (finish || unfinished) && state.Head == p.turn.Unpushed():
		return unmet("A refresh has not pushed the commit of the workspace. Call refresh.")
	case !finish && unfinished:
		return withUndo(unmet("An earlier commit is not on the remote branch. Publish it first, with empty paths."), undo)
	case !finish && state.Head != view.Base && state.Head != view.Refreshed() && !committed:
		return refusedPreview(ctx, workspace.ErrOtherHead)
	case !finish:
		return p.publishNew(ctx)
	case record == nil:
		return unmet("There is no record of a publication to finish.")
	case !committed && !unfinished:
		return unmet("The commit of the workspace is not the recorded one.")
	}
	return p.finish(ctx, record, tip, pushed, unfinished, undo)
}

// withUndo adds the way out of an unfinished commit that a check or the forge can
// refuse each time. undo is empty if there is none.
func withUndo(res contract.Response, undo string) contract.Response {
	if undo != "" && res.Reason == contract.RequirementsNotMet {
		*res.Problems = append(*res.Problems, contract.ProblemEntry{
			Message: "To give up the recorded commit, " + undo + "."})
	}
	return res
}

func sameRequest(a, b contract.PublishRequest) bool {
	a.Version, b.Version = 0, 0
	return reflect.DeepEqual(a, b)
}

func validateInputs(declared []config.Input, supplied map[string]any) contract.Response {
	byName := make(map[string]config.Input, len(declared))
	for _, in := range declared {
		byName[in.Name] = in
	}
	for _, name := range slices.Sorted(maps.Keys(supplied)) {
		in, ok := byName[name]
		if !ok {
			res := refusal(contract.InvalidValue, "inputs", "The preview has no input with one of these names.")
			res.Outcome = contract.Invalid
			return res
		}
		v, msg := supplied[name], ""
		_, isAny := v.([]any)
		_, isStr := v.([]string)
		_, isOne := v.(string)
		if in.Many && !isAny && !isStr {
			msg = "Input " + name + " expects a list of strings."
		} else if !in.Many && !isOne {
			msg = "Input " + name + " expects one string."
		}
		if msg != "" {
			return contract.Response{Outcome: contract.Invalid, Reason: contract.InvalidValue, Field: "inputs",
				Problems: &[]contract.ProblemEntry{{Field: name, Message: msg}}}
		}
	}
	var missing []contract.ProblemEntry
	for _, in := range declared {
		if in.Required && supplied[in.Name] == nil {
			missing = append(missing, contract.ProblemEntry{Field: in.Name, Message: "Input " + in.Name + " is required."})
		}
	}
	if len(missing) > 0 {
		return contract.Response{Outcome: contract.Refused, Reason: contract.RequirementsNotMet, Problems: &missing}
	}
	return contract.Response{}
}

// pulls returns the pull requests of the branch of the workspace.
func (p *publisher) pulls(ctx context.Context) ([]forge.Pull, error) {
	return p.reader.Pulls(ctx, p.repository.Repository, p.delivery.Branch, p.repository.TargetBranch)
}

func ambiguous() contract.Response {
	return contract.Response{Outcome: contract.Refused, Reason: contract.AmbiguousMatch, Field: "handle"}
}

func closedPull() contract.Response {
	return contract.Response{Outcome: contract.Refused, Reason: contract.PullRequestClosed, Field: "handle"}
}

func (p *publisher) scan(ctx context.Context, texts publish.Texts) error {
	return publish.ScanTexts(ctx, p.delivery.Hooks, p.cfg.Checks, p.repository, texts)
}

// textInput is what the text command gets about the request of a publication.
func textInput(r contract.PublishRequest, base, head string) hook.TextInput {
	return hook.TextInput{Base: base, Head: head, Title: r.Title, Body: r.Body, Inputs: r.Inputs}
}

// undescribed reports whether the text command still has to describe the pull
// request for the head that a push of record has made.
func (p *publisher) undescribed(record *workspace.Pending) bool {
	return p.text != nil && record != nil && record.Undescribed
}

func (p *publisher) clientFor(record *workspace.Pending) string {
	if p.client != "" {
		return p.client
	}
	if record != nil {
		return record.Client
	}
	return ""
}

func (p *publisher) setHookContext(client string, inputs map[string]any) {
	p.delivery.Hooks.Handle, p.delivery.Hooks.Client, p.delivery.Hooks.Inputs = p.turn.View.Handle, client, inputs
}

func recordInputs(record *workspace.Pending) map[string]any {
	if record == nil {
		return nil
	}
	return record.Request.Inputs
}

func singlePull(pulls []forge.Pull) *forge.Pull {
	if len(pulls) != 1 {
		return nil
	}
	return &pulls[0]
}

func pullMeta(pull *forge.Pull) *hook.TextPull {
	if pull == nil {
		return nil
	}
	return &hook.TextPull{Number: pull.Number, Title: pull.Title, Body: pull.Body}
}

// description runs the text command and the secret scan for head.
func (p *publisher) description(ctx context.Context, record *workspace.Pending, base, head string, pull *forge.Pull) (string, error) {
	src := record.Request
	if record.Pull != nil {
		src = *record.Pull
	}
	client := p.clientFor(record)
	p.setHookContext(client, src.Inputs)
	in := textInput(src, base, head)
	in.Handle, in.Client, in.PullRequest = p.turn.View.Handle, client, pullMeta(pull)
	return publish.Description(ctx, p.delivery.Hooks, *p.text, p.cfg.Checks, p.repository, in)
}

// describe writes body to pull request number, which must show head, and closes
// the note of record.
func (p *publisher) describe(ctx context.Context, record *workspace.Pending, number int64, head, body string) error {
	writer, err := p.writer(ctx)
	if err != nil {
		return err
	}
	err = publish.Describe(ctx, p.reader, writer, publish.PullWant{Repository: p.repository.Repository,
		Branch: p.delivery.Branch, Target: p.repository.TargetBranch, Head: head, Body: body}, number)
	if err != nil {
		return err
	}
	callPublishStep(ctx, "described")
	record.Undescribed = false
	return p.turn.Store(record, false)
}

// writer reads the write token once. The push uses it from now on.
func (p *publisher) writer(ctx context.Context) (forge.Writer, error) {
	switch {
	case p.forge != nil:
		return p.forge, nil
	case p.cfg.Forge.WriteToken == nil:
		return nil, errors.New("there is no forge.write_token")
	}
	writer, token, err := openWriter(ctx, p.cfg, p.delivery.Remote.Token)
	if err == nil {
		p.delivery.Remote.Token, p.forge = token, writer
	}
	return writer, err
}

// openWriter reads the write token and makes the writer of the forge. read is
// the read token. Its errors hold nothing private.
func openWriter(ctx context.Context, cfg *config.Config, read secret.Token) (forge.Writer, secret.Token, error) {
	token, err := secret.Read(ctx, *cfg.Forge.WriteToken)
	if err != nil {
		return nil, token, errors.New("cannot read the write token")
	}
	writer, err := open.Writer(cfg.Forge.Kind, cfg.Forge.URL, read.Reveal(), token.Reveal())
	if err != nil {
		return nil, token, errors.New("cannot use the write token")
	}
	return writer, token, nil
}

// identity is from the configuration, never from the workspace.
func (p *publisher) identity() publish.Identity {
	return publish.Identity{Name: p.cfg.Principal, Email: p.cfg.Principal + "@pr-guard.invalid"}
}

// publishNew makes the commit of the named files and delivers it.
func (p *publisher) publishNew(ctx context.Context) contract.Response {
	if p.shadowed {
		return notSent(ctx, publish.ErrShadowed)
	}
	if res := validateInputs(p.repository.Inputs, p.req.Inputs); res.Outcome != "" {
		return res
	}
	switch {
	case p.req.Title == "":
		return refusal(contract.RequirementsNotMet, "title", "A new commit needs a title.")
	// A text command writes the title, and Write refuses a long one.
	case p.text == nil && len(p.req.Title) > forge.MaxTitle:
		return refusal(contract.RequirementsNotMet, "title", "The title is too long for the forge: at most 255 bytes.")
	}
	pulls, err := p.pulls(ctx)
	if err != nil {
		return refuseCtx(ctx, "cannot read from the forge")
	}
	found, _ := publish.Matching(pulls, "", "", 0)
	switch {
	case len(found) > 1:
		return ambiguous()
	// A new pull request of this branch would have the old commits again.
	case len(found) == 0 && len(pulls) > 0:
		return refusal(contract.PullRequestClosed, "handle", "The pull request of this workspace is closed or merged, "+
			"and none is open. Nothing was published. Prepare a new workspace and copy the changes into it.")
	}
	existing := singlePull(found)
	// The record of an earlier publication stays until HEAD can move.
	before, _ := p.turn.Record()
	// A kill before HEAD moves leaves the earlier one.
	record := publish.Start(p.req, before)
	record.Client = p.client
	if existing != nil && before != nil {
		if before.Pull != nil {
			record.Pull = before.Pull
		} else {
			prev := before.Request
			record.Pull = &prev
		}
	}
	p.setHookContext(p.client, p.req.Inputs)
	var refused, writerErr error
	var verdict *publish.Verdict
	var writer forge.Writer
	var commit string
	who := p.identity()
	built := func(parent, commit string, entries map[string]string) error {
		if commit == "" { // HEAD did not move.
			return p.turn.Store(before, false)
		}
		if verdict == nil {
			d := p.delivery
			d.Commit = commit
			if verdict, refused = publish.Judge(ctx, d); refused != nil {
				return refused
			}
		}
		record.Parent, record.Commit, record.Before = parent, commit, entries
		return p.turn.Store(record, true)
	}
	if p.text == nil {
		if err := p.scan(ctx, publish.Texts{Title: p.req.Title, Body: p.req.Body}); err != nil {
			return notSent(ctx, err)
		}
		if writer, err = p.writer(ctx); err != nil {
			return refuseCtx(ctx, err.Error())
		}
		commit, err = publish.Commit(ctx, p.delivery.Hooks.Git, p.worktree, p.req, who, who, p.turn.Lock(), built)
	} else {
		writeMsg := func(parent, tree string) (string, error) {
			in := textInput(p.req, p.req.Base, "")
			in.Handle, in.Client, in.Parent, in.Tree = p.turn.View.Handle, p.client, parent, tree
			in.Paths, in.PullRequest = slices.Sorted(slices.Values(p.req.Paths)), pullMeta(existing)
			written, err := publish.Write(ctx, p.delivery.Hooks, *p.text, in)
			if err == nil {
				err = p.scan(ctx, publish.Texts{Message: written.Message, Title: written.Title, Body: written.Body})
			}
			if err != nil {
				refused = err
				return "", err
			}
			record.Title, record.Body, record.Undescribed = written.Title, written.Body, true
			if writer, err = p.writer(ctx); err != nil {
				writerErr = err
				return "", err
			}
			return written.Message, nil
		}
		commit, err = publish.CommitText(ctx, p.delivery.Hooks.Git, p.worktree, p.req, who, who, p.turn.Lock(), writeMsg, built)
	}
	var state workspace.Refusal
	switch {
	case commit != "" && err != nil:
		tellCtx(ctx, "the commit has no confirmed end")
		return p.uncertain(commit, "")
	case writerErr != nil:
		return refuseCtx(ctx, writerErr.Error())
	case refused != nil:
		return notSent(ctx, refused)
	case errors.Is(err, publish.ErrStale):
		return stale("snapshot")
	case errors.As(err, &state), errors.Is(err, gitcmd.ErrIndexLocked):
		return refusedPreview(ctx, err)
	case err != nil: // It can name a path.
		return refuseCtx(ctx, "cannot make the commit")
	}
	callPublishStep(ctx, "committed")

	d := p.delivery
	d.Commit, d.Judged, d.Step, d.Created = commit, verdict, "the commit", p.turn.BranchCreated
	tip, err := publish.Push(callAfterCommit(ctx), d)
	callPublishStep(ctx, "pushed")
	if err != nil {
		tellCtx(ctx, err.Error())
	}
	if errors.Is(err, publish.ErrRefused) || errors.Is(err, publish.ErrDenied) {
		return withUndo(notSent(ctx, err), p.turn.View.Undo(record.Parent))
	}
	// Nothing was sent, so this is no uncertain end. The commit stays.
	if errors.Is(err, publish.ErrNoTime) {
		res := notSent(ctx, err)
		*res.Problems = append(*res.Problems, contract.ProblemEntry{
			Message: "The commit is in the workspace. Publish it with empty paths."})
		return res
	}
	// An unconfirmed push leaves the record unresolved.
	if tip != commit || p.turn.Store(record, false) != nil {
		return p.uncertain(commit, tip)
	}
	return p.openPull(ctx, writer, record, tip, existing, true)
}

// finish pushes a recorded commit that is only in the workspace, and opens a
// missing pull request. It makes no commit. undo is for withUndo.
func (p *publisher) finish(ctx context.Context, record *workspace.Pending, tip string, pushed, unfinished bool,
	undo string) contract.Response {
	pulls, err := p.pulls(ctx)
	if err != nil {
		return refuseCtx(ctx, "cannot read from the forge")
	}
	// Before the push, tip can be the commit of an earlier, closed pull request.
	head := record.Commit
	if pushed {
		head = tip
	}
	found, closed := publish.Matching(pulls, record.Commit, head, 0)
	switch {
	case len(found) > 1:
		return ambiguous()
	case closed:
		if p.turn.Store(record, false) != nil {
			return refuseCtx(ctx, "cannot store the record of the publication")
		}
		return closedPull()
	// A new pull request of this branch would have the old commits again.
	// Leave the record open when unpushed so an abandoned commit still settles
	// back to its parent and a manually reopened pull request can receive it.
	case len(found) == 0 && len(pulls) > 0:
		if pushed {
			return refusal(contract.PullRequestClosed, "handle", "The pull request of this workspace is closed or merged, "+
				"and none is open. No pull request was opened. Prepare a new workspace and copy the changes into it.")
		}
		return refusal(contract.PullRequestClosed, "handle", "The pull request of this workspace is closed or merged, "+
			"and none is open. Nothing was published. Prepare a new workspace and copy the changes into it.")
	}
	open := pushed && len(found) == 1 && found[0].Head == tip
	switch {
	case open && !p.undescribed(record):
		return p.published(tip, found[0].Number)
	// A closed record was pushed once. A branch that lost it stays without it.
	case !pushed && !unfinished:
		return unmet("The remote branch no longer has the commit.")
	}
	// The record can be older than the configuration of the scan.
	p.setHookContext(p.clientFor(record), recordInputs(record))
	title, body := record.Texts()
	if err := p.scan(ctx, publish.Texts{Title: title, Body: body}); err != nil {
		return withUndo(notSent(ctx, err), undo)
	}
	writer, err := p.writer(ctx)
	if err != nil {
		return refuseCtx(ctx, err.Error())
	}
	// The command also describes a pull request that is still to open, for a
	// commit from before the operator added it.
	if p.text != nil && (!pushed || len(found) == 0) {
		record.Undescribed = true
		if p.turn.Store(record, unfinished) != nil {
			return refuseCtx(ctx, "cannot store the record of the publication")
		}
	}
	wrote := !pushed
	if !pushed {
		d := p.delivery
		d.Commit, d.Created = record.Commit, p.turn.BranchCreated
		tip, err = publish.Push(ctx, d)
		callPublishStep(ctx, "pushed")
		switch {
		case errors.Is(err, publish.ErrUnknown):
			return p.uncertain(record.Commit, tip)
		// A new commit does not help against these.
		case errors.Is(err, publish.ErrNotContained), errors.Is(err, publish.ErrShadowed):
			return notSent(ctx, err)
		case err != nil:
			return withUndo(notSent(ctx, err), undo)
		case p.turn.Store(record, false) != nil || tip != record.Commit:
			return p.uncertain(record.Commit, tip)
		}
	}
	return p.openPull(ctx, writer, record, tip, singlePull(found), wrote)
}

// openPull ends a publication whose commit the remote branch has. open is the
// pull request that was open before, or nil. wrote says that this call has pushed.
func (p *publisher) openPull(ctx context.Context, writer forge.Writer, record *workspace.Pending, tip string,
	open *forge.Pull, wrote bool) contract.Response {
	// The push has moved its head, also if a later step fails.
	if open != nil {
		p.turn.Pull(open.Number, tip)
	}
	// A commit on top of a refresh has pushed its merge too.
	if commit := p.turn.Unpushed(); commit != "" {
		found, err := p.delivery.Below(ctx, commit, tip)
		if err != nil || found && p.turn.ClearUnpushed() != nil {
			return p.uncertain(record.Commit, tip)
		}
	}
	inTarget, err := workspace.IsAncestor(ctx, p.delivery.Hooks.Git, p.delivery.Hooks.Repo, record.Commit, p.delivery.Target)
	if err != nil {
		tellCtx(ctx, "cannot compare the commit with the target branch")
		return p.uncertain(record.Commit, tip)
	}
	title, body := record.Texts()
	// With the commit in the target and no open one, none is opened, and the
	// command must not hide that.
	undescribed := p.undescribed(record) && (open != nil || !inTarget)
	if undescribed {
		if body, err = p.description(ctx, record, p.req.Base, tip, open); err != nil {
			tellCtx(ctx, err.Error())
			return p.uncertain(record.Commit, tip)
		}
	}
	result, err := publish.OpenPull(ctx, p.reader, writer, publish.PullWant{
		Repository: p.repository.Repository, Branch: p.delivery.Branch, Target: p.repository.TargetBranch,
		Commit: record.Commit, Head: tip, InTarget: inTarget,
		Title: title, Body: body,
	})
	callPublishStep(ctx, "opened")
	if err == nil && result.Outcome == publish.PullOpen {
		p.turn.Pull(result.Number, tip)
		// It was opened since, so the command has not run for it.
		if !undescribed && p.undescribed(record) {
			tellCtx(ctx, "the description is not written")
			return p.uncertain(record.Commit, tip)
		}
		if undescribed {
			if body == "" {
				record.Undescribed = false
				err = p.turn.Store(record, false)
			} else {
				err = p.describe(ctx, record, result.Number, tip, body)
			}
			if err != nil {
				tellCtx(ctx, err.Error())
				return p.uncertain(record.Commit, tip)
			}
		}
		return p.published(tip, result.Number)
	}
	tellCtx(ctx, "the pull request is not confirmed")
	switch {
	case err != nil || wrote || result.Created != 0:
	case result.Outcome == publish.PullAmbiguous:
		return ambiguous()
	case result.Outcome == publish.PullClosed:
		return closedPull()
	case result.Outcome == publish.PullInTarget:
		return unmet("The target branch has the commit already, so there is no pull request to open.")
	}
	return p.uncertain(record.Commit, tip)
}

// published names the tip of the remote branch as the commit. It is the recorded
// one if this call has pushed, because its caller refuses any other tip then.
func (p *publisher) published(tip string, number int64) contract.Response {
	p.turn.Pull(number, tip)
	data := p.evidence(tip)
	data.RemoteTip, data.Repository, data.PullRequest = tip, p.repository.Alias, number
	return contract.Response{Outcome: contract.OK, Data: data}
}
