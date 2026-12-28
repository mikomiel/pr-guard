package workspace

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Remote is a repository on the forge, as the operator set it up.
type Remote struct {
	Alias  string
	URL    string // HTTPS. Plain HTTP only for this computer.
	Branch string // The target branch, without "refs/heads/".
	Token  secret.Token
}

// RewrittenError says that the target branch on the forge no longer contains
// the commit that the private clone has for it. The clone keeps that commit.
type RewrittenError struct{ Branch string }

func (e *RewrittenError) Error() string {
	return fmt.Sprintf("the target branch %.200q was rewritten", e.Branch)
}

var (
	errRemote = errors.New("the repository needs an HTTPS URL without a user or a query, a branch and a token")
	errClone  = errors.New("cannot use the private clone")
	errFetch  = errors.New("cannot fetch the target branch")
)

// The time for one fetch, below the adapter's limit for a write. A first clone
// that is stopped starts again from nothing. Tests shorten it.
var fetchLimit = 9 * time.Minute

// Git ends a fetch that gets nothing for this long, also after its parent was
// killed and fetchLimit with it. A server sends more often while it packs.
var stallLimit = 5 * time.Minute

// DefaultClonePruneInterval is the minimum time between automatic clone object
// pruning runs for one repository.
const DefaultClonePruneInterval = 24 * time.Hour

const cloneStateVersion = 1

type cloneState struct {
	PrunedAt time.Time `json:"pruned_at"`
}

// Tests override these.
var (
	pruneExpire = "24.hours.ago"
	pruneNow    = time.Now
)

func pruneDue(now time.Time, st cloneState, minInterval time.Duration) bool {
	return minInterval <= 0 || st.PrunedAt.IsZero() || st.PrunedAt.After(now) || now.Sub(st.PrunedAt) >= minInterval
}

// PruneClone packs reachable objects and prunes unreferenced objects older than
// pruneExpire in the private bare clone of alias under its clone lock. It skips
// missing clones and runs at most once per minInterval unless minInterval <= 0
// or the stored timestamp is in the future. It returns whether pruning ran.
func PruneClone(ctx context.Context, git *gitcmd.Runner, stateDir, alias string, minInterval time.Duration) (bool, error) {
	if !contract.IsAlias(alias) {
		return false, errClone
	}
	locks, err := store.OpenExisting(stateDir, "clones")
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer locks.Close()

	final := filepath.Join(stateDir, "clones", alias+".git")
	switch info, err := os.Lstat(final); {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil || !info.IsDir():
		return false, errClone
	}

	if minInterval > 0 {
		var st cloneState
		switch err := locks.Read(alias, cloneStateVersion, &st); {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return false, err
		case !pruneDue(pruneNow(), st, minInterval):
			return false, nil
		}
	}

	lock, err := waitLock(ctx, locks, alias)
	if err != nil {
		return false, err
	}
	defer lock.Close()

	switch info, err := os.Lstat(final); {
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	case err != nil || !info.IsDir():
		return false, errClone
	}

	var st cloneState
	switch err := locks.Read(alias, cloneStateVersion, &st); {
	case errors.Is(err, fs.ErrNotExist):
	case err != nil:
		return false, err
	case !pruneDue(pruneNow(), st, minInterval):
		return false, nil
	}

	repo := gitcmd.Repo{Dir: final}
	for _, args := range [][]string{
		{"repack", "-A", "-d", "-l", "-n", "-q", "--unpack-unreachable=" + pruneExpire},
		{"prune", "--expire=" + pruneExpire},
	} {
		if _, err := git.Run(ctx, gitcmd.Command{Repo: repo, Keep: lock.File(), Limit: fetchLimit, Args: args}); err != nil {
			return false, Hide(ctx, errClone, err)
		}
	}
	if err := lock.Write(cloneStateVersion, cloneState{PrunedAt: pruneNow().UTC()}); err != nil {
		return false, err
	}
	return true, nil
}

// FetchTarget fetches the target branch into the private bare clone of r below
// stateDir, which it makes on the first use. tip is the commit that this fetch
// got. After an error there is no tip. It waits for the lock of the repository
// until ctx ends.
func FetchTarget(ctx context.Context, git *gitcmd.Runner, stateDir string, r Remote) (repo gitcmd.Repo, tip string, err error) {
	if !r.Valid() {
		return gitcmd.Repo{}, "", errRemote
	}
	locks, err := store.Open(stateDir, "clones")
	if err != nil {
		return gitcmd.Repo{}, "", err
	}
	defer locks.Close()
	lock, err := waitLock(ctx, locks, r.Alias)
	if err != nil {
		return gitcmd.Repo{}, "", err
	}
	defer lock.Close()

	// An alias has no dot, so these names belong to this repository only.
	parent := filepath.Join(stateDir, "clones")
	final := filepath.Join(parent, r.Alias+".git")
	// Only the holder of the lock makes these, so each is from an earlier try.
	// One that cannot be removed does no harm: a new try takes a new name.
	entries, err := os.ReadDir(parent)
	if err != nil {
		return gitcmd.Repo{}, "", errClone
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), r.Alias+".new-") {
			os.RemoveAll(filepath.Join(parent, entry.Name()))
		}
	}

	dir := final
	switch info, err := os.Lstat(final); {
	case errors.Is(err, fs.ErrNotExist):
		if dir, err = os.MkdirTemp(parent, r.Alias+".new-"); err != nil {
			return gitcmd.Repo{}, "", errClone
		}
		defer os.RemoveAll(dir) // Nothing has this name after the rename.
		if _, err := git.Run(ctx, gitcmd.Command{Keep: lock.File(), Args: []string{"init", "--quiet", "--bare", dir}}); err != nil {
			return gitcmd.Repo{}, "", Hide(ctx, errClone, err)
		}
	case err != nil || !info.IsDir():
		return gitcmd.Repo{}, "", errClone
	default:
		if err := removeRefLock(dir, r.Branch); err != nil {
			return gitcmd.Repo{}, "", err
		}
	}

	if tip, err = r.fetch(ctx, git, gitcmd.Repo{Dir: dir}, lock.File()); err != nil {
		return gitcmd.Repo{}, "", err
	}
	// Only a clone with a fetched branch gets the final name.
	if dir != final && os.Rename(dir, final) != nil {
		return gitcmd.Repo{}, "", errClone
	}
	return gitcmd.Repo{Dir: final}, tip, nil
}

// Valid reports whether Git can use the URL, the target branch and the token.
func (r Remote) Valid() bool {
	_, err := forge.ParseAddress(r.URL)
	// Git refuses other bad names. These two would change what the refspec means.
	// The branch also names a file in removeRefLock, so it must not leave it.
	return err == nil && fs.ValidPath(r.Branch) && !strings.ContainsAny(r.Branch, "*:") && r.Token.Reveal() != ""
}

func waitLock(ctx context.Context, locks *store.Dir, name string) (*store.Lock, error) {
	for {
		lock, err := locks.Lock(name)
		if !errors.Is(err, store.ErrBusy) {
			return lock, err
		}
		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("%w: %w", store.ErrBusy, ctx.Err())
		case <-time.After(50 * time.Millisecond):
		}
	}
}

// Env gives Git the token for a command with this URL. It goes through the
// environment, never through arguments. Git sends the header only to URLs below
// this one, and follows no redirect.
func (r Remote) Env() []string {
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("x-access-token:"+r.Token.Reveal()))
	return []string{"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=http." + r.URL + ".extraHeader", "GIT_CONFIG_VALUE_0=" + header,
		"GIT_CONFIG_KEY_1=http.followRedirects", "GIT_CONFIG_VALUE_1=false"}
}

// PushDenied asks the forge for the refs of a push, as "git push" does first, and
// reports whether it answers 401 or 403. It sends no object and changes nothing.
// Every other answer, and no answer within limit, is false.
func (r Remote) PushDenied(ctx context.Context, limit time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.URL+"/info/refs?service=git-receive-pack", nil)
	if err != nil {
		return false
	}
	req.SetBasicAuth("x-access-token", r.Token.Reveal()) // As Env.
	// A proxy can admit only Git, and this is the first request of a push.
	req.Header.Set("User-Agent", "git/pr-guard")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil // The token goes only to this server.
	transport.DisableKeepAlives = true
	client := &http.Client{Transport: transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := client.Do(req)
	if err != nil {
		return false
	}
	res.Body.Close()
	return res.StatusCode == http.StatusUnauthorized || res.StatusCode == http.StatusForbidden
}

// removeRefLock removes the lock of the ref that a fetch writes, which a killed
// one can leave in the clone at dir. Only a fetch writes this ref, and the caller
// holds the lock of the clone. Temporary files of packs stay: Git in a worktree
// writes some too. It never goes through a link.
func removeRefLock(dir, branch string) error {
	ref := filepath.Join(targetRefs, branch) + ".lock"
	if found, err := realDir(dir, filepath.Dir(ref)); !found {
		return err
	}
	return removeFile(filepath.Join(dir, ref))
}

// realDir reports whether name below dir is a directory. A link on the way is an
// error.
func realDir(dir, name string) (bool, error) {
	for part := range strings.SplitSeq(filepath.ToSlash(name), "/") {
		dir = filepath.Join(dir, part)
		info, err := os.Lstat(dir)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return false, nil
		case err != nil || info.Mode()&fs.ModeSymlink != 0:
			return false, errClone
		case !info.IsDir():
			return false, nil // Git says what is wrong.
		}
	}
	return true, nil
}

// removeFile removes a regular file and leaves anything else.
func removeFile(name string) error {
	info, err := os.Lstat(name)
	switch {
	case errors.Is(err, fs.ErrNotExist) || err == nil && !info.Mode().IsRegular():
		return nil
	case err != nil || os.Remove(name) != nil:
		return errClone
	}
	return nil
}

// The refs of the clone for the fetched target branches.
const targetRefs = "refs/pr-guard/target"

// fetch updates the private copy of the branch without force and returns its new
// commit. The copy is not below refs/heads, which worktrees of the clone use.
func (r Remote) fetch(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, lock *os.File) (string, error) {
	ref := targetRefs + "/" + r.Branch
	// Git keeps the lock of the clone, also if this process is killed.
	out, err := git.Run(ctx, gitcmd.Command{Repo: repo, Keep: lock,
		Args:  []string{"fetch", "--porcelain", "--verbose", "--no-tags", "--no-write-fetch-head", r.URL, "refs/heads/" + r.Branch + ":" + ref},
		Limit: fetchLimit,
		Config: []string{"http.lowSpeedLimit=1",
			"http.lowSpeedTime=" + strconv.Itoa(int(stallLimit/time.Second))},
		Env: r.Env(),
	})
	// One line for the one ref: a flag, the old commit, the new one and the ref.
	var flag, old, tip string
	for line := range strings.Lines(string(out)) {
		// A branch name can hold a Unicode space, so cut the ref off first.
		head, ok := strings.CutSuffix(strings.TrimSuffix(line, "\n"), " "+ref)
		if f := strings.Fields(head); ok && len(f) >= 2 {
			flag, old, tip = head[:1], f[len(f)-2], f[len(f)-1]
		}
	}
	if err == nil && tip != "" {
		return tip, nil
	}
	// Git also marks a ref that it could not write, so ask about the history.
	if flag == "!" && ctx.Err() == nil {
		_, ancestry := git.Run(ctx, gitcmd.Command{Repo: repo, Args: []string{"merge-base", "--is-ancestor", old, tip}})
		var exit *gitcmd.ExitError
		if errors.As(ancestry, &exit) && exit.Code == 1 {
			return "", &RewrittenError{r.Branch}
		}
	}
	return "", Hide(ctx, errFetch, err)
}

// Hide keeps only those causes whose text cannot hold a path or a URL.
func Hide(ctx context.Context, what, err error) error {
	var exit *gitcmd.ExitError
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("%w: %w", what, ctx.Err())
	case errors.Is(err, context.DeadlineExceeded): // The limit of the call.
		return fmt.Errorf("%w: %w", what, context.DeadlineExceeded)
	case errors.Is(err, gitcmd.ErrUnsafe):
		return fmt.Errorf("%w: %w", what, gitcmd.ErrUnsafe)
	case errors.As(err, &exit):
		return fmt.Errorf("%w: %w", what, exit)
	}
	return what
}
