package gitcmd

import (
	"os"
	"path/filepath"
	"testing"
)

func TestInProgress(t *testing.T) {
	t.Run("clean", func(t *testing.T) {
		dir := t.TempDir()
		got, err := InProgress(dir)
		if got || err != nil {
			t.Fatalf("InProgress(clean) = (%v, %v), want (false, nil)", got, err)
		}
	})

	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, name), []byte("0123456789abcdef0123456789abcdef01234567\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			got, err := InProgress(dir)
			if !got || err != nil {
				t.Fatalf("InProgress(%s) = (%v, %v), want (true, nil)", name, got, err)
			}
		})
	}

	for _, name := range []string{"rebase-merge", "rebase-apply", "sequencer"} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			if err := os.Mkdir(filepath.Join(dir, name), 0o700); err != nil {
				t.Fatal(err)
			}
			got, err := InProgress(dir)
			if !got || err != nil {
				t.Fatalf("InProgress(%s) = (%v, %v), want (true, nil)", name, got, err)
			}
		})
	}

	t.Run("unreadable", func(t *testing.T) {
		notDir := filepath.Join(t.TempDir(), "not-a-dir")
		if err := os.WriteFile(notDir, []byte("file"), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := InProgress(notDir)
		if got || err == nil {
			t.Fatalf("InProgress(non-dir) = (%v, %v), want (false, non-nil error)", got, err)
		}
	})
}
