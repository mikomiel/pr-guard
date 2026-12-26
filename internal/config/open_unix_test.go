//go:build unix

package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestOwnerAndMode(t *testing.T) {
	for _, tc := range []struct {
		owner, user uint32
		perm        fs.FileMode
		ok          bool
	}{
		{1000, 1000, 0o600, true},
		{1000, 1000, 0o644, true},
		{0, 1000, 0o644, true},
		{1000, 0, 0o600, false},
		{1001, 1000, 0o400, false},
		{1000, 1000, 0o620, false},
		{1000, 1000, 0o602, false},
		{0, 1000, 0o666, false},
	} {
		if err := trusted(tc.owner, tc.user, tc.perm); (err == nil) != tc.ok {
			t.Errorf("%+v: %v", tc, err)
		}
	}
	// Load applies the check to the file that it opens, also behind a link.
	path := write(t, "version = 1")
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for perm, ok := range map[fs.FileMode]bool{0o644: true, 0o620: false, 0o602: false} {
		if err := os.Chmod(path, perm); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(link); (err == nil) != ok {
			t.Errorf("%o: %v", perm, err)
		}
	}
	pipe := filepath.Join(t.TempDir(), "pipe")
	if err := syscall.Mkfifo(pipe, 0o600); err != nil {
		t.Fatal(err)
	}
	// This returns although nothing writes to the pipe.
	if _, err := Load(pipe); err == nil || err.Error() != "the configuration file is not a regular file" {
		t.Errorf("pipe: %v", err)
	}
}
