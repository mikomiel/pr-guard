//go:build unix

package config

import (
	"errors"
	"io/fs"
	"os"
	"syscall"
)

// Without O_NONBLOCK, opening a named pipe waits for a writer.
const openFlags = os.O_RDONLY | syscall.O_NONBLOCK

func checkOwner(info fs.FileInfo) error {
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return errors.New("cannot read the owner of the configuration file")
	}
	return trusted(stat.Uid, uint32(os.Geteuid()), info.Mode().Perm())
}

// trusted refuses a file that another account than user or root can change.
// Access control lists are not read.
func trusted(owner, user uint32, perm fs.FileMode) error {
	if owner != user && owner != 0 {
		return errors.New("the configuration file belongs to another user")
	}
	if perm&0o022 != 0 {
		return errors.New("other users can write the configuration file")
	}
	return nil
}
