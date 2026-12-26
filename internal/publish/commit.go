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
// Without a commit ID, an error means that Commit changed neither the index nor
// HEAD. With one, HEAD has, or may have, moved to that commit and the index was
// not updated.
//
// The index is replaced under index.lock, as Git does it. If the process is
// killed, that file stays and pr-guard does not remove it.
func Commit(ctx context.Context, git *gitcmd.Runner, repo gitcmd.Repo, req contract.PublishRequest, author, committer Identity) (string, error) {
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
	return w.record(ctx, d)
}

// record moves HEAD to the commit and updates the index of the workspace.
func (w writer) record(ctx context.Context, d draft) (string, error) {
	nextIndex := filepath.Join(w.temp, "next")
	step("lock")
	// From here, no other Git command can change the index, switch the branch or
	// start a merge.
	index := filepath.Join(w.repo.GitDir, "index")
	lock, err := os.OpenFile(index+".lock", os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if errors.Is(err, fs.ErrExist) {
		return "", gitcmd.ErrIndexLocked
	}
	if err != nil {
		return "", err
	}
	replaced := false
	defer func() {
		lock.Close()
		if !replaced {
			os.Remove(index + ".lock")
		}
	}()
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := os.Lstat(filepath.Join(w.repo.GitDir, name)); !errors.Is(err, fs.ErrNotExist) {
			return "", refuse("a merge, cherry-pick or revert is not finished")
		}
	}
	// Git refuses the index of the workspace while the lock exists, so it works
	// on a copy.
	// The copy keeps the time of the index, by which Git finds file status that is
	// too new to be trusted.
	written, err := os.Stat(index)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(index)
	if err == nil {
		err = os.WriteFile(nextIndex, data, 0o600)
	}
	if err == nil {
		err = os.Chtimes(nextIndex, written.ModTime(), written.ModTime())
	}
	if err != nil {
		return "", err
	}
	now, err := w.entries(ctx, nextIndex)
	if err != nil {
		return "", err
	}
	if !maps.Equal(d.before, now) {
		return "", ErrStale
	}
	// The compare and swap below sees only the commit, not the branch.
	branch, err := w.run(ctx, nextIndex, nil, "rev-parse", "--symbolic-full-name", "HEAD")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(branch) != d.branch {
		return "", ErrStale
	}
	// Only named paths differ from the commit. The others keep their entries.
	if _, err := w.run(ctx, nextIndex, d.info, "update-index", "-z", "--index-info"); err != nil {
		return "", err
	}
	if data, err = os.ReadFile(nextIndex); err == nil {
		_, err = lock.Write(data)
	}
	if err == nil {
		err = lock.Close()
	}
	if err != nil {
		return "", err
	}

	step("ref")
	if _, err := w.run(ctx, nextIndex, nil, "update-ref", "HEAD", d.commit, d.head); err != nil {
		// Git can fail or be stopped after the move, so look.
		tip, readErr := w.run(context.WithoutCancel(ctx), nextIndex, nil, "rev-parse", "--verify", "HEAD")
		switch {
		case readErr != nil:
			return d.commit, errors.Join(err, readErr)
		case strings.TrimSpace(tip) == d.head:
			return "", err
		case strings.TrimSpace(tip) != d.commit:
			return "", ErrStale
		}
	}
	if err := os.Rename(index+".lock", index); err != nil {
		return d.commit, err
	}
	replaced = true
	return d.commit, nil
}
