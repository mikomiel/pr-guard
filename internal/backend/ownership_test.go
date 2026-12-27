//go:build linux || darwin

package backend

import (
	"os"
	"path/filepath"
	"testing"
)

// A claim changes only the record.
func TestClaimKeepsFiles(t *testing.T) {
	f, cfg, handle, argument, dir := lane(t)
	write(t, filepath.Join(dir, "a"), "unfinished\n")
	write(t, filepath.Join(dir, "new"), "unfinished\n")
	f.setLease(handle, -1)
	before := f.everything()
	want(t, call(t, cfg, "two", "claim", argument), `"taken_over":true`)
	if got := call(t, cfg, "three", "claim", argument); got != held {
		t.Error(got)
	}
	if after := f.everything(); after != before {
		t.Errorf("a claim changed something:\n%s\nwas:\n%s", after, before)
	}
	want(t, call(t, cfg, "two", "lanes", `{}`), `"path":"`+dir+`"`)
}

// Without a principal or a connection, there is no holder to set or to remove.
func TestLeaseNeedsPrincipalAndLabel(t *testing.T) {
	f := newFixture(t)
	cfg := f.config("agent", "")
	handle, argument := f.prepare(cfg, "one")
	record := filepath.Join(f.state, "workspaces", handle+".json")
	before, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	lost := f.config("agent", "")
	lost.Principal = ""
	for _, got := range []string{
		call(t, lost, "one", "claim", argument), call(t, lost, "one", "release", `{}`),
		call(t, cfg, "", "claim", argument), call(t, cfg, "", "release", `{}`),
	} {
		if got != refused {
			t.Error(got)
		}
	}
	if after, err := os.ReadFile(record); err != nil || string(after) != string(before) {
		t.Error("the record changed:", string(after), err)
	}
}

// A record that cannot be read refuses requests and is not replaced.
func TestDamagedRecordStays(t *testing.T) {
	f := newFixture(t)
	cfg := f.config("agent", "")
	handle, argument := f.prepare(cfg, "one")
	record := filepath.Join(f.state, "workspaces", handle+".json")
	for _, content := range []string{"", "null", "{", `{"work-1":1}`} {
		write(t, record, content)
		for operation, arguments := range map[string]string{
			"claim": argument, "preview": argument, "release": `{}`, "lanes": `{}`, "prepare": `{"repository":"sample"}`,
		} {
			if got := call(t, cfg, "one", operation, arguments); got != refused {
				t.Error(content, operation, got)
			}
		}
		if got, err := os.ReadFile(record); err != nil || string(got) != content {
			t.Errorf("record %q became %q, %v", content, got, err)
		}
	}
}
