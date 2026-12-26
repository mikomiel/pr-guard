//go:build unix

package secret

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// Without O_NONBLOCK, opening a named pipe waits for a writer.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK

func checkPrivate(info fs.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read the owner of the token file")
	}
	return private(stat.Uid, uint32(os.Geteuid()), info.Mode().Perm())
}

// private refuses a file of another account than user or root, and a file with a
// permission for group or others. Access control lists are not read.
func private(owner, user uint32, perm fs.FileMode) error {
	if owner != user && owner != 0 {
		return errors.New("the token file belongs to another user")
	}
	if perm&0o077 != 0 {
		return errors.New("other users have access to the token file")
	}
	return nil
}
