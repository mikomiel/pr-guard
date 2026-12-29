package workspace

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
	"github.com/mikomiel/pr-guard/internal/store"
)

// Why Create made no workspace. A rewritten target branch is a *RewrittenError.
// Only after ErrUnresolved can something of the request be left.
var (
	ErrUnavailable = errors.New("cannot use the workspaces")
	ErrStaleBase   = errors.New("the base is not the tip of the target branch")
	ErrLimit       = errors.New("the repository has as many workspaces as it may have")
	ErrUnresolved  = errors.New("the new workspace is unresolved and needs the operator")
)

const (
	recordKind    = "workspaces" // Records by handle.
	recordVersion = 1
	leaseTime     = 30 * time.Minute
)

// Tests replace these.
var (
	// Below the adapter's limit for a write, so that the cleanup has time.
	createLimit  = 9 * time.Minute
	removeRecord = (*store.Lock).Remove
	newHandle    = func() string { return "work-" + strings.ToLower(rand.Text()) }
)

// Setup is what the operator configured for one repository.
type Setup struct {
	StateDir, WorkspaceDir string
	Principal              string
	Remote                 Remote
	MaxWorkspaces          int
	ArchiveLimit           int64 // Bytes. Only Retire writes archives.
	// Recreatable are names and paths of ignored files that Retire may delete.
	Recreatable []string
}

// record is one workspace. It is written before the first effect with
// Unresolved, and Link and Inode are set when the worktree is complete.
type record struct {
	Principal  string    `json:"principal"`
	Holder     string    `json:"holder"` // A connection label.
	LeaseEnd   time.Time `json:"lease_end"`
	TakenOver  bool      `json:"taken_over"`
	Repository string    `json:"repository"` // The alias.
	Base       string    `json:"base"`
	Created    time.Time `json:"created"`
	Unresolved bool      `json:"unresolved"`
	// The proof that the directory is still this worktree: the content of its
	// .git file and its inode. Both stay the same after a restart. The number of
	// the device can change then, so it is not kept.
	Link        string   `json:"link"`
	Inode       uint64   `json:"inode"`
	Publication *Pending `json:"publication,omitzero"` // The last one.
	// A move of HEAD without a confirmed end. The workspace is then unresolved.
	Merge *Merging `json:"merge,omitzero"`
	// Publication.Unpushed. The workspace is then unresolved.
	Unpushed string `json:"unpushed,omitzero"`
	// The commit that the last refresh left HEAD at, if it is not Base.
	Refreshed string `json:"refreshed,omitzero"`
	// The pull request and its head that the last publish with the outcome ok
	// proved. Both are set or both are not.
	PullRequest int64    `json:"pull_request,omitzero"`
	Head        string   `json:"head,omitzero"`
	Removal     *removal `json:"removal,omitzero"` // Unresolved is set with it.
	// The server confirmed that a publication created the remote branch. False
	// means that it is not proven, as in an older record. It does not say that the
	// branch is still the same one.
	BranchCreated bool `json:"branch_created,omitzero"`
}

// Pending is the record of a publication. It is stored before the first effect,
// and internal/publish settles it from Git evidence.
type Pending struct {
	Request contract.PublishRequest `json:"request"`
	// Parent, Commit and Before are stored together before HEAD can move. So
	// without Commit, HEAD was not moved.
	Parent string `json:"parent,omitzero"`
	Commit string `json:"commit,omitzero"`
	// Before has the index entries of the paths until the index has the commit.
	Before map[string]string `json:"before,omitzero"`
	// Title and Body are what the text command wrote before the commit. Both are
	// empty without one.
	Title string `json:"title,omitzero"`
	Body  string `json:"body,omitzero"`
	// Undescribed: a push moves the head, and nothing proves yet that the text
	// command has described the pull request for it.
	Undescribed bool `json:"undescribed,omitzero"`
	// Client is the self-reported client name of this request (untrusted).
	Client string `json:"client,omitzero"`
	// Pull holds the PR-opening request so later commits keep its texts and inputs.
	Pull *contract.PublishRequest `json:"pull,omitzero"`
	// Previous is the closed publication below this one. It has none itself.
	Previous *Pending `json:"previous,omitzero"`
}

// Texts are the title and the description that the publication was made with.
func (p *Pending) Texts() (title, body string) {
	if p.Title != "" {
		return p.Title, p.Body
	}
	return p.Request.Title, p.Request.Body
}

// CloneURL returns where Git fetches the repository of this name on a forge.
func CloneURL(forgeURL, repository string) string {
	return strings.TrimSuffix(forgeURL, "/") + "/" + repository + ".git"
}

// Create adds a detached worktree at the tip of the target branch and makes the
// connection label its holder. An empty base means the tip. The caller has found
// the repository of setup and cancels ctx on SIGTERM.
func Create(ctx context.Context, git *gitcmd.Runner, setup Setup, label, base string) (contract.Prepared, error) {
	var none contract.Prepared
	if label == "" || !contract.IsAlias(setup.Principal) {
		return none, ErrUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, getCreateLimit(ctx))
	defer cancel()
	restrictUmask()
	records, err := store.Open(setup.StateDir, recordKind)
	if err != nil {
		return none, unavailable(err)
	}
	defer records.Close()
	// One request at a time for a repository: none can pass the limit, and no two
	// "git worktree add" run in one clone. The tip is fetched after the wait.
	repositories, err := store.Open(setup.StateDir, "repositories")
	if err != nil {
		return none, unavailable(err)
	}
	defer repositories.Close()
	turn, err := waitLock(ctx, repositories, setup.Remote.Alias)
	if err != nil {
		return none, unavailable(err)
	}
	defer turn.Close()
	work, err := store.OpenRoot(setup.WorkspaceDir)
	if err != nil {
		return none, unavailable(errWorkspaceDir)
	}
	defer work.Close()

	count, err := countRecords(records, setup.Remote.Alias)
	switch {
	case err != nil:
		return none, unavailable(err)
	case count >= setup.MaxWorkspaces:
		return none, ErrLimit
	}
	repo, tip, err := FetchTarget(ctx, git, setup.StateDir, setup.Remote)
	var rewritten *RewrittenError
	switch {
	case errors.As(err, &rewritten):
		return none, err
	case err != nil:
		return none, unavailable(err)
	case base != "" && base != tip:
		return none, ErrStaleBase
	}
	handle := genHandle(ctx)
	path, admin := filepath.Join(setup.WorkspaceDir, handle), filepath.Join(repo.Dir, "worktrees", handle)
	// Git would give the worktree another name, and undo would remove this entry.
	if _, err := os.Lstat(admin); !errors.Is(err, fs.ErrNotExist) {
		return none, unavailable(errWorktree)
	}
	lock, err := records.Reserve(handle)
	if err != nil {
		return none, unavailable(err)
	}
	defer lock.Close()

	now := time.Now().UTC()
	entry := record{Principal: setup.Principal, Holder: label, LeaseEnd: now.Add(leaseTime),
		Repository: setup.Remote.Alias, Base: tip, Created: now, Unresolved: true}
	// kept leaves the record for the operator. A write or a removal that failed
	// can have left a complete record, or none.
	kept := func(cause error) (contract.Prepared, error) {
		lock.Write(recordVersion, entry)
		return none, fmt.Errorf("%w: %w", ErrUnresolved, cause)
	}
	// failed ends a request that has left nothing in the workspace directory.
	failed := func(cause error) (contract.Prepared, error) {
		if dropRecord(ctx, lock) != nil {
			return kept(cause)
		}
		return none, unavailable(cause)
	}
	if err := lock.Write(recordVersion, entry); err != nil {
		return failed(err)
	}
	// Git accepts an empty directory. Mkdir fails if anything has the name.
	if work.Mkdir(handle, 0o700) != nil {
		return failed(errDirectory)
	}
	made, err := work.Lstat(handle)
	if err != nil {
		return kept(errDirectory)
	}
	_, err = git.Run(ctx, gitcmd.Command{Repo: repo, Keep: lock.File(), Limit: getCreateLimit(ctx),
		Args: []string{"worktree", "add", "--quiet", "--detach", path, tip}})
	switch {
	case err != nil:
		err = Hide(ctx, errWorktree, err)
	case ctx.Err() != nil:
		err = ctx.Err()
	default:
		entry.Link, err = link(work, handle, made, admin)
	}
	if err == nil {
		done := entry // entry stays unresolved for kept.
		done.Inode, done.Unresolved, done.LeaseEnd = inode(made), false, time.Now().UTC().Add(leaseTime)
		err = lock.Write(recordVersion, done)
	}
	if err != nil {
		if !undo(work, handle, made, admin) {
			return kept(err)
		}
		return failed(err)
	}
	return contract.Prepared{
		Workspace: contract.Workspace{Repository: setup.Remote.Alias, Base: tip, Handle: handle},
		Path:      path,
	}, nil
}

var (
	errWorkspaceDir = errors.New("cannot use workspace_dir")
	errDirectory    = errors.New("cannot make the directory of the workspace")
	errWorktree     = errors.New("cannot make the worktree")
)

// unavailable keeps the cause, which must hold nothing private.
func unavailable(cause error) error { return fmt.Errorf("%w: %w", ErrUnavailable, cause) }

// countRecords counts the workspaces of a repository, unresolved ones too. A
// record that cannot be read can be one of them.
func countRecords(records *store.Dir, alias string) (int, error) {
	names, err := records.Names()
	if err != nil {
		return 0, err
	}
	count := 0
	for _, name := range names {
		var entry record
		switch err := records.Read(name, recordVersion, &entry); {
		case errors.Is(err, fs.ErrNotExist): // Removed since Names.
		case err != nil:
			return 0, err
		case entry.Repository == "":
			return 0, errors.New("a record has no repository")
		case entry.Repository == alias:
			count++
		}
	}
	return count, nil
}

// link returns the content of the .git file of the new worktree, after a check
// that the directory is still the one that was made and points to admin.
func link(work *os.Root, handle string, made fs.FileInfo, admin string) (string, error) {
	dir, err := work.Lstat(handle)
	if err != nil || !os.SameFile(dir, made) {
		return "", errWorktree
	}
	file := filepath.Join(handle, ".git")
	if info, err := work.Lstat(file); err != nil || !info.Mode().IsRegular() {
		return "", errWorktree
	}
	content, err := work.ReadFile(file)
	target, ok := strings.CutPrefix(strings.TrimSuffix(string(content), "\n"), "gitdir: ")
	if err != nil || !ok {
		return "", errWorktree
	}
	named, err1 := os.Stat(target)
	own, err2 := os.Stat(admin)
	if err1 != nil || err2 != nil || !os.SameFile(named, own) {
		return "", errWorktree
	}
	return string(content), nil
}

// undo removes the directory and the entry of Git that this request made, and
// reports whether both are gone. It removes links, never what they point to. It
// runs no Git and takes no context, so the end of the request does not stop it.
func undo(work *os.Root, handle string, made fs.FileInfo, admin string) bool {
	switch dir, err := work.Lstat(handle); {
	case err == nil && !os.SameFile(dir, made): // Someone else's.
		return false
	case err != nil && !errors.Is(err, fs.ErrNotExist):
		return false
	}
	return work.RemoveAll(handle) == nil && os.RemoveAll(admin) == nil
}
