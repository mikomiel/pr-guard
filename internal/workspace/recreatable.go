package workspace

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"
	"syscall"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

// ignored returns an error unless each file that Git ignores in the workspace at
// name can be created again.
func (j *retiring) ignored(ctx context.Context, repo gitcmd.Repo, name string) error {
	out, err := j.git.Run(ctx, gitcmd.Command{Repo: repo,
		Args: []string{"ls-files", "--others", "--ignored", "--exclude-standard", "--directory", "-z"}})
	if err != nil || len(out) == 0 {
		return err
	}
	others := strings.Split(strings.TrimSuffix(string(out), "\x00"), "\x00")
	if len(j.setup.Recreatable) > 0 {
		root, err := j.work.OpenRoot(name)
		if err != nil {
			return errMoved
		}
		defer root.Close()
		if others, err = uncovered(ctx, root, j.setup.Recreatable, others); err != nil {
			return err
		}
	}
	if len(others) > 0 {
		return blocked("the workspace has ignored files, move or delete them", others) +
			", or ask the operator to list them in recreatable"
	}
	return nil
}

// uncovered returns some of the ignored entries that list does not cover, or none.
// A directory in ignored ends with "/". Git can name one that has only ignored
// files and also each file in it, so uncovered looks into every directory. A nested
// repository and a directory that cannot be read or emptied are an error, also if
// list covers them. So is a file with the name of a credential file, at any depth.
func uncovered(ctx context.Context, root *os.Root, list, ignored []string) ([]string, error) {
	type place struct {
		name    string
		covered bool
	}
	var dirs []place
	var found []string
	see := func(name string, dir, covered bool) error {
		switch {
		case isGit(path.Base(name)):
			return blocked("an ignored directory has a nested repository, move or delete it", []string{name})
		case len(name) > maxPath:
			return Refusal(fmt.Sprintf("a path is too long: %.200q", name))
		case dir:
			dirs = append(dirs, place{name, covered})
		case !covered:
			found = append(found, name)
		case credential(name):
			return blocked("an ignored file has the name of a credential file, move or delete it", []string{name})
		}
		return nil
	}
	checked := map[string]bool{}
	walked := "/" // No name starts with this.
	for _, name := range ignored {
		if strings.HasPrefix(name, walked) {
			continue
		}
		name, dir := strings.CutSuffix(name, "/")
		if dir {
			walked = name + "/"
		}
		covered := covers(list, name)
		if err := see(name, dir, covered); err != nil {
			return nil, err
		}
		// Git does not name a directory that also has a tracked file.
		for above := path.Dir(name); covered && above != "." && !checked[above]; above = path.Dir(above) {
			checked[above] = true
			if _, err := removable(root, above); err != nil {
				return nil, err
			}
			git := above + "/.git"
			if _, err := root.Lstat(git); err == nil {
				return nil, blocked("an ignored directory has a nested repository, move or delete it", []string{git})
			} else if !errors.Is(err, fs.ErrNotExist) {
				return nil, errChanged
			}
		}
		for len(dirs) > 0 && len(found) < maxBlocked {
			at := dirs[len(dirs)-1]
			dirs = dirs[:len(dirs)-1]
			empty := true
			err := eachEntry(ctx, root, at.name, func(entry os.DirEntry) error {
				empty = false
				name := path.Join(at.name, entry.Name())
				return see(name, entry.IsDir(), at.covered || covers(list, name))
			})
			if err != nil {
				return nil, err
			}
			if empty && !at.covered {
				found = append(found, at.name+"/")
			}
		}
		if len(found) >= maxBlocked {
			break
		}
	}
	return found, nil
}

// covers reports whether name is, or is below, an entry of list. An entry without
// "/" is a name at any depth, another one a path from the root of the workspace.
func covers(list []string, name string) bool {
	parts := strings.Split(name, "/")
	return slices.ContainsFunc(list, func(entry string) bool {
		if strings.Contains(entry, "/") {
			return name == entry || strings.HasPrefix(name, entry+"/")
		}
		return slices.Contains(parts, entry)
	})
}

// removable returns an error if the removal would stop at the directory, with a
// part of the workspace gone.
func removable(root *os.Root, dir string) (os.FileInfo, error) {
	info, err := root.Lstat(dir)
	if err != nil {
		return nil, errChanged
	}
	if info.Mode()&0o300 != 0o300 {
		return nil, blocked("a directory is read-only, make it writable or delete it", []string{dir})
	}
	return info, nil
}

// eachEntry calls see for each entry of a directory. It does not follow a link
// that replaced the directory.
func eachEntry(ctx context.Context, root *os.Root, dir string, see func(os.DirEntry) error) error {
	unreadable := Refusal(fmt.Sprintf("cannot read the directory %.200q", dir))
	info, err := removable(root, dir)
	if err != nil {
		return err
	}
	// Without O_NONBLOCK, a pipe that replaced the directory would block.
	d, err := root.OpenFile(dir, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return unreadable
	}
	defer d.Close()
	if now, err := d.Stat(); err != nil || !os.SameFile(info, now) {
		return errChanged
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		entries, err := d.ReadDir(1024)
		for _, entry := range entries {
			if err := see(entry); err != nil {
				return err
			}
		}
		switch {
		case err == io.EOF:
			return nil
		case err != nil:
			return unreadable
		}
	}
}
