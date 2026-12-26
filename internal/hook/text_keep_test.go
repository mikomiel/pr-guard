//go:build unix

package hook

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTextCommandHoldsKeep(t *testing.T) {
	f := newFixture(t)
	keep, err := os.Create(filepath.Join(f.out, "keep"))
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()
	f.Keep = keep
	c := f.answerWith(`{"version":1,"result":"refused","text":"no"}`)
	c.Args[2] = `echo held >&3; ` + c.Args[2]
	if _, _, err := f.Write(t.Context(), c, TextInput{Base: f.ids("base")[0]}); err != nil || f.read("keep") != "held\n" {
		t.Errorf("%q, %v", f.read("keep"), err)
	}
}
