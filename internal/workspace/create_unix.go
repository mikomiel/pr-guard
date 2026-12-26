//go:build unix

package workspace

import (
	"io/fs"
	"syscall"
)

// restrictUmask keeps the files of this process and of Git to this user.
func restrictUmask() { syscall.Umask(0o077) }

func inode(info fs.FileInfo) uint64 {
	if stat, ok := info.Sys().(*syscall.Stat_t); ok {
		return uint64(stat.Ino)
	}
	return 0
}
