package publish

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/hook"
	"github.com/mikomiel/pr-guard/internal/workspace"
)

// ErrUnknown says that a push started and the read after it did not find the
// commit on the remote branch. It is no proof that the push failed.
var ErrUnknown = errors.New("it is unknown whether the push reached the remote branch")

// ErrRefused says that the forge refused the push and that the remote branch did
// not change by it. The text never has words of the server.
const ErrRefused = workspace.Refusal("the forge refused the push, and the remote branch has not changed. " +
	"Check the branch protection and that forge.write_token may write to the repository, " +
	"then publish with empty paths")

// ErrDenied is for a forge that refused the push before anything was sent, when
// the remote branch could not be read. It says nothing about the branch.
const ErrDenied = workspace.Refusal("the forge refused the push, and nothing was sent. " +
	"Check that forge.write_token is valid and may write to the repository, then publish with empty paths")

// Refusals of Push. Nothing was sent.
const (
	ErrMoved        = workspace.Refusal("the remote branch is not at the expected commit")
	ErrNotContained = workspace.Refusal("the commit does not contain the expected tip of the remote branch")
	ErrNoTime       = workspace.Refusal("not enough time is left to push and to read the result")
	ErrShadowed     = workspace.Refusal("another ref of the remote has a name that Git can take for the branch")
)

var (
	errDelivery = errors.New("the push needs a commit, an expected tip, a target tip, a branch, a write token and checks")
	errRead     = errors.New("cannot read the remote branch before the push")
	errCommits  = errors.New("cannot read the commits of the push")
)

// noTime is ErrNoTime with the step that used the time.
func noTime(step string) error {
	return timeError{workspace.Refusal(fmt.Sprintf("%s: %s used it", ErrNoTime, step))}
}

type timeError struct{ workspace.Refusal }

// errors.As gets the whole text, and errors.Is finds ErrNoTime.
func (e timeError) Unwrap() []error { return []error{e.Refusal, ErrNoTime} }

// short reports whether less than need is left of the time of ctx.
func short(ctx context.Context, need time.Duration) bool {
	end, ok := ctx.Deadline()
	return ok && time.Until(end) < need
}

// timed runs one command until reserve before the end of ctx. Its own limit holds
// too. It refuses if the check could not run or left less than reserve.
func timed(ctx context.Context, name string, reserve time.Duration,
	run func(context.Context) (hook.Result, error)) (hook.Result, error) {
	bounded := ctx
	if end, ok := ctx.Deadline(); ok {
		var cancel context.CancelFunc
		bounded, cancel = context.WithDeadline(ctx, end.Add(-reserve))
		defer cancel()
	}
	result, err := run(bounded)
	// A refusal is more useful than the time.
	if (err != nil || result.Passed) && ctx.Err() == nil && short(ctx, reserve) {
		return hook.Result{}, noTime(name)
	}
	if err != nil {
		// The cause can name a path of the directory of the checks.
		return hook.Result{}, workspace.Hide(ctx, fmt.Errorf("%s could not run", name), err)
	}
	return result, nil
}

// Texts are what a write of pr-guard puts on the forge: the title and body of a
// publication, or the reason of a hold. An empty one is not there.
type Texts struct {
	// Message is the one of a text command. A commit has it, so the checks judge
	// it again with the commit.
	Message, Title, Body, Reason string
}

func (t Texts) list() []hook.Text {
	var texts []hook.Text
	for _, text := range []hook.Text{{Field: "message", Content: t.Message}, {Field: "title", Content: t.Title},
		{Field: "body", Content: t.Body}, {Field: "reason", Content: t.Reason}} {
		if text.Content != "" {
			texts = append(texts, text)
		}
	}
	return texts
}

// ScanTexts runs the secret scan of the repository on the texts. Call it before
// any of them is written. all and repository come from one loaded Config. A scan
// that is off runs nothing. A refusal names the fields that the scan got, never
// what the command wrote. The scan leaves the time of a push.
func ScanTexts(ctx context.Context, runner hook.Runner, all []config.Check, repository config.Repository, t Texts) error {
	return scanTexts(ctx, runner, all, repository, t, pushLimit+2*readLimit)
}

func scanTexts(ctx context.Context, runner hook.Runner, all []config.Check, repository config.Repository, t Texts,
	reserve time.Duration) error {
	checks, _, err := hook.Configured(all, repository)
	if err != nil {
		return err
	}
	at := slices.IndexFunc(checks, func(c hook.Check) bool { return c.Scan })
	if at < 0 {
		return nil
	}
	texts := t.list()
	if len(texts) == 0 {
		return nil
	}
	if short(ctx, reserve) {
		return noTime("an earlier step")
	}
	check := checks[at]
	result, err := timed(ctx, "check "+check.Name, reserve, func(ctx context.Context) (hook.Result, error) {
		return runner.Texts(ctx, check, texts)
	})
	if err == nil && !result.Passed {
		var fields []string
		for _, text := range texts {
			fields = append(fields, text.Field)
		}
		err = refuse("check %s, the secret scan, refused %s", check.Name, strings.Join(fields, ", "))
	}
	return err
}

// Tests shorten these.
var (
	pushLimit = config.PushLimit
	readLimit = config.ReadLimit // Of one read of the remote branch.
)

// Verdict proves that Judge passed every configured check on a fixed commit set
// for one Delivery. Push reuses it only when the delivery parameters, commit
// list, and checks match verbatim.
type Verdict struct {
	commit, expected, target, repo string
	noChecks                       bool
	commits                        []string
	checks                         []hook.Check
}

func cloneChecks(in []hook.Check) []hook.Check {
	if in == nil {
		return nil
	}
	out := make([]hook.Check, len(in))
	for i, c := range in {
		c.Args = slices.Clone(c.Args)
		out[i] = c
	}
	return out
}

func sameChecks(a, b []hook.Check) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Name != b[i].Name || a[i].Stage != b[i].Stage || a[i].Limit != b[i].Limit || a[i].Scan != b[i].Scan ||
			!slices.Equal(a[i].Args, b[i].Args) {
			return false
		}
	}
	return true
}

func (d Delivery) judged(commits []string) bool {
	v := d.Judged
	return v != nil && v.commit == d.Commit && v.expected == d.Expected && v.target == d.Target &&
		v.repo == d.Hooks.Repo && v.noChecks == d.NoChecks &&
		slices.Equal(v.commits, commits) && sameChecks(v.checks, d.Checks)
}

// Delivery is one commit and the branch that it is for.
type Delivery struct {
	// Git, the private clone and the directory of the checks. The checks and the
	// push hold its lock file open.
	Hooks  hook.Runner
	Remote workspace.Remote // With the write token. Its branch is the target branch.
	Branch string           // Without "refs/heads/". Never the target branch.
	Commit string           // A full commit ID.
	// Expected is the tip that the caller saw on the remote branch, or
	// contract.TipAbsent. Target is the tip of the target branch.
	Expected, Target string
	Checks           []hook.Check
	NoChecks         bool // The operator has none. It must say so.
	// Judged carries a Verdict from an earlier Judge call on the same delivery.
	// Push skips re-running checks only when it matches verbatim.
	Judged *Verdict
	// Step is what ran just before Push. A refusal for the time names it.
	Step string
	// Created, if it is not nil, is called when the server has confirmed that this
	// push created the branch. Without the call, that is not proven.
	Created func()
}

// Push runs the checks on every commit that is new and pushes the commit, once
// and without force. It is the only function of the program that pushes a commit.
//
// Without an error, the returned tip of the remote branch contains the commit.
// With ErrUnknown, it is what the read after the push saw: a commit,
// contract.TipAbsent or "" if the read failed. With ErrRefused, the forge did not
// take the push. After any other error, nothing was sent.
func Push(ctx context.Context, d Delivery) (string, error) {
	// Forgejo can store its branches on a disk that ignores case.
	if strings.EqualFold(d.Branch, d.Remote.Branch) {
		return "", refuse("pr-guard never pushes to the target branch")
	}
	absent := d.Expected == contract.TipAbsent
	if !d.Remote.Valid() || !config.IsBranch(d.Branch) || !fullID(d.Commit) || !fullID(d.Target) ||
		!absent && !fullID(d.Expected) || (len(d.Checks) == 0) != d.NoChecks {
		return "", errDelivery
	}
	step := cmp.Or(d.Step, "an earlier step")
	// Nothing is read for a push that can no longer start.
	if d.Commit != d.Expected && short(ctx, pushLimit+readLimit) {
		return "", noTime(step)
	}
	// A token that may not write gets this answer before anything is sent. The
	// read still decides what to say about the branch: it can have the commit of
	// an earlier push. A token that the forge does not know fails the read too.
	// What ran before Push used the time only if it left too little already.
	reserve := pushLimit + 2*readLimit // A read before the push and one after it.
	spent := short(ctx, reserve)
	denied := d.Commit != d.Expected && d.Remote.PushDenied(ctx, readLimit)
	switch err := d.unmoved(ctx); {
	case denied && errors.Is(err, errRead):
		return "", ErrDenied
	case err != nil:
		return "", err
	case denied:
		return "", ErrRefused
	}
	// A push of the commit that is there already would send nothing.
	if d.Commit == d.Expected {
		return d.Commit, nil
	}
	if !spent {
		step = "the read of the remote branch"
	}
	commits, err := d.newCommits(ctx)
	if err != nil {
		return "", err
	}
	// Without a new commit, every one is on the server already.
	if len(commits) > 0 && !d.judged(commits) {
		if short(ctx, reserve) {
			return "", noTime(step)
		}
		if err := d.judge(ctx, commits, reserve); err != nil {
			return "", err
		}
		// The checks take time, and the branch can move or go while they run.
		if err := d.unmoved(ctx); err != nil {
			return "", err
		}
		step = "the read of the remote branch"
	}
	if short(ctx, pushLimit+readLimit) {
		return "", noTime(step)
	}
	// The exit status of Git proves nothing in either direction, so the read
	// decides whether the commit arrived. If it did not, only a status of the
	// server for this branch proves a refusal, see rejected. Without "+" and
	// without an option to force, the server takes only a fast-forward.
	out, err := d.git(ctx, gitcmd.Command{Env: d.once(), Limit: pushLimit, Keep: d.Hooks.Keep,
		// Git takes a local ref that is named like the ID before the commit. No
		// ref name has a "^".
		Args: []string{"push", "--porcelain", d.Remote.URL, d.Commit + "^{commit}:" + d.ref()}})
	if err == nil && d.Created != nil && d.Expected == contract.TipAbsent && d.created(out) {
		d.Created()
	}
	tip, confirmed := d.confirm(ctx)
	// tip is d.Expected only if the read worked and found the branch unchanged.
	if err != nil && confirmed != nil && tip == d.Expected && d.rejected(out) {
		return "", ErrRefused
	}
	return tip, confirmed
}

// once is the environment of a push that is sent at most one time. libcurl sends a
// request again if a connection that it reused closes without a reply. With this
// header no connection is used twice. HTTP/2 ignores the header, so the push uses
// HTTP/1.1.
func (d Delivery) once() []string {
	return append(d.Remote.Env(), "GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_2=http."+d.Remote.URL+".extraHeader", "GIT_CONFIG_VALUE_2=Connection: close",
		"GIT_CONFIG_KEY_3=http.version", "GIT_CONFIG_VALUE_3=HTTP/1.1")
}

// rejected reports whether out, of "git push --porcelain", says that the server
// refused to update the branch of d. Git writes "[remote rejected]" only for the
// status "ng" that the server sends for a ref. It does not translate the line,
// and the server cannot add one: its messages go to stderr.
func (d Delivery) rejected(out string) bool {
	flag, summary := d.status(out)
	return flag == "!" && strings.HasPrefix(summary, "[remote rejected] ")
}

// created reports whether out, of "git push --porcelain", says that the push made
// the branch of d. Git writes "*" only if the server listed no such branch and then
// accepted the update. The update says that the branch must not exist, so the
// server refuses it if another client was faster.
func (d Delivery) created(out string) bool {
	flag, _ := d.status(out)
	return flag == "*"
}

// status returns the flag and the summary of the branch of d in out, or "".
func (d Delivery) status(out string) (flag, summary string) {
	for line := range strings.Lines(out) {
		f := strings.Split(line, "\t") // Flag, "from:to" and summary.
		if len(f) == 3 && strings.HasSuffix(f[1], ":"+d.ref()) {
			return f[0], f[2]
		}
	}
	return "", ""
}

func fullID(id string) bool {
	return len(id) == 40 && strings.Trim(id, "0123456789abcdef") == "" && id != zeroID
}

// Judge runs the checks of Push on the commits that a push of d would add, so
// that a refusal can come before HEAD names the commit. It sends nothing.
// The returned Verdict lets Push skip re-running identical checks when the
// delivery parameters, commit list, and checks match verbatim.
func Judge(ctx context.Context, d Delivery) (*Verdict, error) {
	// The clone may not have the tip, and newCommits must compare with it.
	if d.Expected != contract.TipAbsent {
		if _, err := d.Below(ctx, d.Commit, d.Expected); err != nil {
			return nil, workspace.Hide(ctx, errRead, err)
		}
	}
	commits, err := d.newCommits(ctx)
	if err != nil {
		return nil, err
	}
	verdict := &Verdict{
		commit: d.Commit, expected: d.Expected, target: d.Target,
		repo: d.Hooks.Repo, noChecks: d.NoChecks,
		commits: slices.Clone(commits), checks: cloneChecks(d.Checks),
	}
	if len(commits) == 0 {
		return verdict, nil
	}
	reserve := pushLimit + 2*readLimit
	if short(ctx, reserve) {
		return nil, noTime("an earlier step")
	}
	if err := d.judge(ctx, commits, reserve); err != nil {
		return nil, err
	}
	return verdict, nil
}

// judge runs each check once on the commits, and leaves reserve of ctx.
func (d Delivery) judge(ctx context.Context, commits []string, reserve time.Duration) error {
	for _, check := range d.Checks {
		result, err := timed(ctx, "check "+check.Name, reserve, func(ctx context.Context) (hook.Result, error) {
			return d.Hooks.Run(ctx, check, commits)
		})
		switch {
		case err != nil:
			return err
		case result.Passed:
		case check.Scan:
			return refuse("check %s, the secret scan, refused a new commit or a file of one", check.Name)
		default:
			return refuse("check %s refused: %s", check.Name, result.Text)
		}
	}
	return nil
}

func (d Delivery) ref() string { return "refs/heads/" + d.Branch }

func (d Delivery) git(ctx context.Context, c gitcmd.Command) (string, error) {
	c.Repo = gitcmd.Repo{Dir: d.Hooks.Repo}
	out, err := d.Hooks.Git.Run(ctx, c)
	return string(out), err
}

// remote runs a command that reads from the forge.
func (d Delivery) remote(ctx context.Context, args ...string) (string, error) {
	return d.git(ctx, gitcmd.Command{Args: args, Env: d.Remote.Env(), Limit: readLimit})
}

// read returns the tip of the branch of d, see workspace.Remote.Tip.
func (d Delivery) read(ctx context.Context) (string, bool, error) {
	return d.Remote.Tip(ctx, d.Hooks.Git, gitcmd.Repo{Dir: d.Hooks.Repo}, d.Branch, readLimit)
}

func (d Delivery) unmoved(ctx context.Context) error {
	switch tip, shadowed, err := d.read(ctx); {
	case err != nil:
		return workspace.Hide(ctx, errRead, err)
	case shadowed:
		return ErrShadowed
	case tip != d.Expected:
		return ErrMoved
	}
	return nil
}

// newCommits returns every commit that the push can add to the server: reachable
// from the commit, and neither from the remote tip nor from the target tip.
// Parents come first.
func (d Delivery) newCommits(ctx context.Context) ([]string, error) {
	// A tag would be followed to its commit, and then sent as it is.
	kind, err := d.git(ctx, gitcmd.Command{Args: []string{"cat-file", "--batch-check=%(objecttype)"},
		Stdin: []byte(d.Commit + "\n")})
	if err != nil || kind != "commit\n" {
		return nil, workspace.Hide(ctx, errCommits, err)
	}
	args := []string{"rev-list", "--reverse", "--topo-order", d.Commit, "^" + d.Target}
	if d.Expected != contract.TipAbsent {
		if found, err := d.contains(ctx, d.Expected, d.Commit); err != nil {
			return nil, workspace.Hide(ctx, errCommits, err)
		} else if !found {
			return nil, ErrNotContained
		}
		args = append(args, "^"+d.Expected)
	}
	out, err := d.git(ctx, gitcmd.Command{Args: args})
	if err != nil {
		return nil, workspace.Hide(ctx, errCommits, err)
	}
	return strings.Fields(out), nil
}

// confirm reads the remote branch after a push. After a stop of ctx it reads
// nothing: a stopped process has to end at once. A push starts only if ctx
// leaves the time of this read.
func (d Delivery) confirm(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, readLimit)
	defer cancel()
	tip, _, err := d.read(ctx)
	switch {
	case err != nil:
		return "", ErrUnknown
	case tip == d.Commit:
		return tip, nil
	case tip == contract.TipAbsent:
		return tip, ErrUnknown
	}
	if found, err := d.Below(ctx, d.Commit, tip); err != nil || !found {
		return tip, ErrUnknown
	}
	return tip, nil
}

// Fetch gets the history of commit, a commit of the remote branch, into the
// clone. It fetches only if the clone does not already have all of its history.
// The fetch gets the objects and writes no ref. After it, Settle with this tip
// asks the server for nothing, so the caller can read before it takes a lock.
func (d Delivery) Fetch(ctx context.Context, commit string) error {
	return d.FetchRef(ctx, d.ref(), commit)
}

// FetchRef gets the history of commit from ref into the clone. It fetches only
// if the clone does not already have all of its history. The fetch gets the
// objects and writes no ref.
func (d Delivery) FetchRef(ctx context.Context, ref, commit string) error {
	if !strings.HasPrefix(ref, "refs/") {
		return errors.New("invalid fetch ref")
	}
	// A fetch that was cut off can leave commit without its parents or files.
	// Like the check of fetch itself, this walks to the refs of the clone.
	whole := gitcmd.Command{Args: []string{"rev-list", "--quiet", "--objects", commit, "--not", "--all"}}
	if _, err := d.git(ctx, whole); err != nil {
		if _, err := d.remote(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
			d.Remote.URL, ref); err != nil {
			return err
		}
		if _, err := d.git(ctx, whole); err != nil {
			return err
		}
	}
	return nil
}

// Below reports whether the history of tip, a commit of the remote branch, has
// the commit. It can be below newer ones. It fetches only if the clone does not
// have all of the history of tip. The fetch gets the objects and writes no ref.
func (d Delivery) Below(ctx context.Context, commit, tip string) (bool, error) {
	if err := d.Fetch(ctx, tip); err != nil {
		return false, err
	}
	return d.contains(ctx, commit, tip)
}

// contains reports whether the history of tip has the commit. It reads only the
// clone.
func (d Delivery) contains(ctx context.Context, commit, tip string) (bool, error) {
	return workspace.IsAncestor(ctx, d.Hooks.Git, d.Hooks.Repo, commit, tip)
}
