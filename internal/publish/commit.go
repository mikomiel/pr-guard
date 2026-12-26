package publish

import (
	"context"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// Commit commits the named files of a workspace on top of its current commit,
// moves HEAD to the new commit and records the files in the index. req is a
// request that contract.Publish accepted. req.Paths must be exactly the changed
// paths. The commit takes each file as it is on disk, also if the index has
// another content.
//
// built stores these three values in the record. It is called before HEAD can
// name the commit, with the index entries of the paths that had one. After its
// error, HEAD does not move. It is called again with empty values if HEAD did not
// move, and without the entries when the index has the commit. keep is the lock
// file of the record. Git holds it open while it moves HEAD, also if this process
// is killed.
//
// Without a commit ID, an error means that Commit changed neither the index nor
// HEAD. With one, HEAD has, or may have, moved to that commit, and the index or
// the record can be behind.
//
// The index is replaced under index.lock, as Git does it. If the process is
// killed, that file stays and pr-guard does not remove it.
func Commit(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, req contract.PublishRequest, author, committer Identity,
	keep *os.File, built func(parent, commit string, before map[string]string) error) (string, error) {
	temp, err := os.MkdirTemp("", "pr-guard-index-")
	if err != nil {
		return "", err
	}
	defer os.RemoveAll(temp)
	w := writer{git, repo, temp, []string{"GIT_AUTHOR_NAME=" + author.Name, "GIT_AUTHOR_EMAIL=" + author.Email,
		"GIT_COMMITTER_NAME=" + committer.Name, "GIT_COMMITTER_EMAIL=" + committer.Email}}
	d, err := w.build(ctx, req)
	if err != nil {
		return "", err
	}
	before := map[string]string{}
	for _, name := range req.Paths {
		if entry := d.before[name]; entry != "" {
			before[name] = entry
		}
	}
	step("built")
	if err := built(d.head, d.commit, before); err != nil {
		return "", err
	}
	commit, err := w.record(ctx, d, keep)
	switch {
	case commit == "":
		// The record must not name a commit that HEAD never had.
		if stored := built("", "", nil); stored != nil {
			err = errors.Join(err, stored)
		}
	case err == nil:
		step("indexed")
		// Else Settle would take a later change of the index for the old one.
		err = built(d.head, commit, nil)
	}
	return commit, err
}

// record moves HEAD to the commit and updates the index of the workspace.
func (w writer) record(ctx context.Context, d draft, keep *os.File) (string, error) {
	step("lock")
	lock, err := w.lockIndex()
	if err != nil {
		return "", err
	}
	defer lock.close()
	now, err := w.entries(ctx, lock.next)
	if err != nil {
		return "", err
	}
	if !maps.Equal(d.before, now) {
		return "", ErrStale
	}
	// The compare and swap below sees only the commit, not the branch.
	branch, err := w.run(ctx, lock.next, nil, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(branch) != d.branch {
		return "", ErrStale
	}
	// Only named paths differ from the commit. The others keep their entries.
	if _, err := w.run(ctx, lock.next, d.info, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	if err := lock.fill(); err != nil {
		return "", err
	}

	step("ref")
	if _, err := w.git.Run(ctx, gitcmd.Command{Repo: w.repo, Index: lock.next, Keep: keep,
		Args: []string{"update-ref", "HEAD", d.commit, d.head}}); err != nil {
		// Git can fail or be stopped after the move, so look.
		tip, readErr := w.run(context.WithoutCancel(ctx), lock.next, nil, "rev-parse", "--verify", "HEAD")
		switch {
		case readErr != nil:
			return d.commit, errors.Join(err, readErr)
		case strings.TrimSpace(tip) == d.head:
			return "", err
		case strings.TrimSpace(tip) != d.commit:
			return "", ErrStale
		}
	}
	step("moved")
	if err := lock.replace(); err != nil {
		return d.commit, err
	}
	return d.commit, nil
}

// indexLock is index.lock of the workspace with a copy of the index. From
// lockIndex to close, no other Git command can change the index, switch the
// branch or start a merge.
type indexLock struct {
	index, next string // The index and the copy that Git can change.
	file        *os.File
	replaced    bool
}

func (w writer) lockIndex() (_ *indexLock, err error) {
	l := &indexLock{index: filepath.Join(w.repo.GitDir, "index"), next: filepath.Join(w.temp, "next")}
	l.file, err = os.OpenFile(l.index+".lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if errors.Is(err, fs.ErrExist) {
		return nil, gitcmd.ErrIndexLocked
	}
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			l.close()
		}
	}()
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := os.Lstat(filepath.Join(w.repo.GitDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return nil, refuse("a merge, cherry-pick or revert is not finished")
		}
	}
	// Git refuses the index of the workspace while the lock exists, so it works
	// on a copy.
	// The copy keeps the time of the index, by which Git finds file status that is
	// too new to be trusted.
	written, err := os.Stat(l.index)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(l.index)
	if err == nil {
		err = os.WriteFile(l.next, data, 0o600)
	}
	if err == nil {
		err = os.Chtimes(l.next, written.ModTime(), written.ModTime())
	}
	if err != nil {
		return nil, err
	}
	return l, nil
}

// fill writes the copy into the lock file.
func (l *indexLock) fill() error {
	data, err := os.ReadFile(l.next)
	if err == nil {
		_, err = l.file.Write(data)
	}
	if err == nil {
		err = l.file.Close()
	}
	return err
}

// replace makes the filled lock file the index.
func (l *indexLock) replace() error {
	err := os.Rename(l.index+".lock", l.index)
	l.replaced = err == nil
	return err
}

func (l *indexLock) close() {
	l.file.Close()
	if !l.replaced {
		os.Remove(l.index + ".lock")
	}
}
