// Package sandbox prepares, previews and publishes changes in disposable local
// Git repositories. It is for tests and examples, never the production adapter.
package sandbox

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// Sandbox owns an entire disposable directory, including the repository. Only its
// caller may also write there. Calls can overlap, except two writes to the same
// workspace.
type Sandbox struct {
	Lease time.Duration    // Whole seconds. Change it only between calls.
	Now   func() time.Time // The clock. Change it only between calls.
	// NewHandle names a workspace. By default the name is random, because a number
	// would reveal the workspaces of others. Change it only between calls.
	NewHandle func() string

	mu      sync.Mutex
	root    string
	parent  os.FileInfo
	source  os.FileInfo
	allowed map[string]bool // By principal.
	records *Records
	dirs    map[string]os.FileInfo // Workspace directories as this Sandbox first verified them.
	busy    map[string]bool        // Workspaces with a running write.
}

// Git builds a command that ignores the user's and the system's configuration.
func Git(ctx context.Context, dir string, args ...string) *exec.Cmd {
	// The repositories are disposable: do not wait for the disk, and start no
	// maintenance that still writes while the directory is removed.
	cmd := exec.CommandContext(ctx, "git", append([]string{"-c", "core.fsync=none", "-c", "maintenance.auto=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=" + os.DevNull}
	return cmd
}

// New creates the bare repository sample.git with two commits on main in dir,
// an empty directory with an absolute path. Only the given principals can
// use it.
func New(ctx context.Context, dir string, principals ...string) (*Sandbox, error) {
	if !filepath.IsAbs(dir) { // Git would use the caller's current directory.
		return nil, fmt.Errorf("directory %q is not an absolute path", dir)
	}
	if out, err := Git(ctx, dir, "init", "--bare", "--template=", "--initial-branch=main", "sample.git").CombinedOutput(); err != nil {
		return nil, fmt.Errorf("init: %w: %s", err, out)
	}
	repo := filepath.Join(dir, "sample.git")
	cmd := Git(ctx, repo, "fast-import", "--quiet")
	cmd.Stdin = strings.NewReader(`commit refs/heads/main
committer Example <example@example.com> 1000000000 +0000
data 4
base
M 100644 inline note
data 4
seed

commit refs/heads/main
committer Example <example@example.com> 1000000001 +0000
data 3
tip
M 100644 inline note
data 5
hello
M 100644 inline remove
data 3
old
M 100644 inline docs/guide
data 4
read

done
`)
	if out, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("import: %w: %s", err, out)
	}
	return Open(dir, &Records{JSON: []byte("{}")}, principals...)
}

func randomHandle() string { return "work-" + strings.ToLower(rand.Text()) }

// Open continues with the directory and records of an earlier Sandbox, as a
// restarted backend would. Do not use the earlier one again.
func Open(dir string, records *Records, principals ...string) (*Sandbox, error) {
	parent, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	source, err := os.Lstat(filepath.Join(dir, "sample.git"))
	if err != nil {
		return nil, err
	}
	s := &Sandbox{Lease: DefaultLease, Now: time.Now, NewHandle: randomHandle, root: dir, parent: parent, source: source,
		allowed: map[string]bool{}, records: records, dirs: map[string]os.FileInfo{}, busy: map[string]bool{}}
	for _, principal := range principals {
		s.allowed[principal] = true
	}
	return s, nil
}

// Records returns what Open needs to continue.
func (s *Sandbox) Records() *Records { return s.records }

// Workspaces counts the registered workspaces.
func (s *Sandbox) Workspaces() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, _ := s.records.load()
	return len(lanes)
}

func sameDir(path string, want os.FileInfo) bool {
	info, err := os.Lstat(path)
	return err == nil && info.IsDir() && os.SameFile(info, want)
}

// Prepare adds a detached worktree at the current tip of main. It records the
// workspace as unresolved before the first effect.
func (s *Sandbox) Prepare(ctx context.Context, by Caller, req contract.PrepareRequest) contract.Response {
	s.mu.Lock()
	defer s.mu.Unlock()
	lanes, ok := s.lanesLocked(by)
	if !ok || by.Label == (Label{}) {
		return refuse(req.Version, contract.BackendUnavailable)
	}
	refused := contract.Response{Version: req.Version, Outcome: contract.Refused}
	if req.Repository != "sample" || !sameDir(s.root, s.parent) {
		return refused
	}
	repo := filepath.Join(s.root, "sample.git")
	if !sameDir(repo, s.source) {
		return refused
	}
	tip, err := Git(ctx, repo, "rev-parse", "--verify", "refs/heads/main^{commit}").Output()
	if err != nil || (req.Base != "" && strings.TrimSpace(string(tip)) != req.Base) {
		return refused
	}
	req.Base = strings.TrimSpace(string(tip))
	handle := s.NewHandle()
	for lanes[handle] != (record{}) {
		handle = s.NewHandle() // Never reuse a handle that has a record.
	}
	path := filepath.Join(s.root, handle)
	now := s.Now()
	lane := record{Principal: by.Principal, Base: req.Base, Created: now, Holder: by.label(), LeaseEnd: now.Add(s.Lease), Unresolved: true}
	s.saveLocked(handle, lane)
	// Git accepts an existing empty directory. Reserve the name first.
	if os.Mkdir(path, 0700) != nil {
		delete(lanes, handle)
		s.records.save(lanes)
		return refused
	}
	unknown := contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	dir, err := os.Lstat(path)
	if err != nil || !dir.IsDir() || Git(ctx, repo, "worktree", "add", "--detach", path, req.Base).Run() != nil {
		return unknown
	}
	link, err := os.ReadFile(filepath.Join(path, ".git"))
	if err != nil || !sameDir(path, dir) {
		return unknown
	}
	s.dirs[handle] = dir
	lane.Link, lane.Unresolved, lane.LeaseEnd = string(link), false, s.Now().Add(s.Lease)
	s.saveLocked(handle, lane)
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: contract.Prepared{
		Workspace: contract.Workspace{Repository: req.Repository, Base: req.Base, Handle: handle},
	}}
}

// Resolve returns the directory of an unchanged workspace of the principal, or "".
func (s *Sandbox) Resolve(by Caller, handle string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	lane, reason := s.findLocked(by, handle)
	if reason != "" {
		return ""
	}
	return s.pathLocked(handle, lane)
}

func (s *Sandbox) pathLocked(handle string, lane record) string {
	if !sameDir(s.root, s.parent) || !sameDir(filepath.Join(s.root, "sample.git"), s.source) {
		return ""
	}
	path := filepath.Join(s.root, handle)
	dir := s.dirs[handle]
	if dir == nil { // Only after a restart.
		dir, _ = os.Lstat(path)
	}
	if dir == nil || !sameDir(path, dir) {
		return ""
	}
	file := filepath.Join(path, ".git")
	info, err := os.Lstat(file)
	if err != nil || !info.Mode().IsRegular() {
		return ""
	}
	if link, err := os.ReadFile(file); err != nil || string(link) != lane.Link {
		return ""
	}
	s.dirs[handle] = dir
	return path
}
