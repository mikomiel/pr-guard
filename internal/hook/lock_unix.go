//go:build unix

package hook

import (
	"os"
	"syscall"
)

// lock takes a shared lock on root for one run. If no other run holds it, sweep
// runs first: what is there then comes from a run that was killed.
func lock(root *os.Root, sweep func()) (unlock func(), err error) {
	f, err := root.Open(".")
	if err != nil {
		return nil, err
	}
	fd := int(f.Fd())
	if syscall.Flock(fd, syscall.LOCK_EX|syscall.LOCK_NB) == nil {
		sweep()
	}
	if err := syscall.Flock(fd, syscall.LOCK_SH); err != nil {
		f.Close()
		return nil, err
	}
	return func() { f.Close() }, nil
}
