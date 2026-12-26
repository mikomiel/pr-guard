package publish

import (
	"context"
	"errors"
	"fmt"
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

// Tests shorten these.
var (
	pushLimit = 5 * time.Minute
	readLimit = 30 * time.Second // Of one read of the remote branch.
)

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
}

// Push runs the checks on every commit that is new and pushes the commit, once
// and without force. It is the only function of the program that pushes.
//
// Without an error, the returned tip of the remote branch contains the commit.
// With ErrUnknown, it is what the read after the push saw: a commit,
// contract.TipAbsent or "" if the read failed. After any other error, nothing
// was sent.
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
	if err := d.unmoved(ctx); err != nil {
		return "", err
	}
	// A push of the commit that is there already would send nothing.
	if d.Commit == d.Expected {
		return d.Commit, nil
	}
	commits, err := d.newCommits(ctx)
	if err != nil {
		return "", err
	}
	// Without a new commit, every one is on the server already.
	if len(commits) > 0 {
		for _, check := range d.Checks {
			result, err := d.Hooks.Run(ctx, check, commits)
			if err != nil {
				// The cause can name a path of the directory of the checks.
				return "", workspace.Hide(ctx, fmt.Errorf("check %s could not run", check.Name), err)
			}
			if !result.Passed {
				return "", refuse("check %s refused: %s", check.Name, result.Text)
			}
		}
		// The checks take time, and the branch can move or go while they run.
		if err := d.unmoved(ctx); err != nil {
			return "", err
		}
	}
	if end, ok := ctx.Deadline(); ok && time.Until(end) < pushLimit+readLimit {
		return "", ErrNoTime
	}
	// The exit status of Git proves nothing in either direction, so only the
	// read decides. Without "+" and without an option to force, the server takes
	// only a fast-forward.
	// libcurl sends a request again if a connection that it reused closes without
	// a reply. With this header no connection is used twice. HTTP/2 ignores the
	// header, so the push uses HTTP/1.1.
	env := append(d.Remote.Env(), "GIT_CONFIG_COUNT=4",
		"GIT_CONFIG_KEY_2=http."+d.Remote.URL+".extraHeader", "GIT_CONFIG_VALUE_2=Connection: close",
		"GIT_CONFIG_KEY_3=http.version", "GIT_CONFIG_VALUE_3=HTTP/1.1")
	d.git(ctx, gitcmd.Command{Env: env, Limit: pushLimit, Keep: d.Hooks.Keep,
		// Git takes a local ref that is named like the ID before the commit. No
		// ref name has a "^".
		Args: []string{"push", "--quiet", d.Remote.URL, d.Commit + "^{commit}:" + d.ref()}})
	return d.confirm(ctx)
}

func fullID(id string) bool {
	return len(id) == 40 && strings.Trim(id, "0123456789abcdef") == "" && id != zeroID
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

// read returns the commit of the remote branch, or contract.TipAbsent. shadowed
// says that another ref is one that Git can update when it gets the branch name.
func (d Delivery) read(ctx context.Context) (tip string, shadowed bool, err error) {
	ref := d.ref()
	// Git lists every ref that ends with a pattern.
	out, err := d.remote(ctx, "ls-remote", "--refs", d.Remote.URL, ref, "refs/remotes/"+ref+"/HEAD")
	if err != nil {
		return "", false, err
	}
	tip = contract.TipAbsent
	for line := range strings.Lines(out) {
		switch id, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "\t"); name {
		case ref:
			if !fullID(id) {
				return "", false, errRead
			}
			tip = id
		case "refs/" + ref, "refs/tags/" + ref, "refs/heads/" + ref, "refs/remotes/" + ref, "refs/remotes/" + ref + "/HEAD":
			shadowed = true
		}
	}
	return tip, shadowed, nil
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

// confirm reads the remote branch after a push, also if ctx has ended.
func (d Delivery) confirm(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), readLimit)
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
	if found, err := d.below(ctx, d.Commit, tip); err != nil || !found {
		return tip, ErrUnknown
	}
	return tip, nil
}

// below reports whether the history of tip, a commit of the remote branch, has
// the commit. It can be below newer ones. The fetch gets the objects and writes
// no ref.
func (d Delivery) below(ctx context.Context, commit, tip string) (bool, error) {
	if _, err := d.remote(ctx, "fetch", "--quiet", "--no-tags", "--no-write-fetch-head",
		d.Remote.URL, d.ref()); err != nil {
		return false, err
	}
	return d.contains(ctx, commit, tip)
}

// contains reports whether the history of tip has the commit. It reads only the
// clone.
func (d Delivery) contains(ctx context.Context, commit, tip string) (bool, error) {
	return workspace.IsAncestor(ctx, d.Hooks.Git, d.Hooks.Repo, commit, tip)
}
