package backend

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestServe(t *testing.T) {
	const refused = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}` + "\n"
	for request, want := range map[string]string{
		// A later adapter can add fields.
		`{"version":1,"session":"00","operation":"lanes","arguments":{},"later":true}`: `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":[],"lanes":[]}}` + "\n",
		`{"version":1,"operation":"lanes","arguments":{"repository":"sample"}}`:        `{"version":1,"outcome":"refused","reason":"not_found","field":"repository"}` + "\n",
		`{"version":1,"operation":"status","arguments":{"pull_request":1}}`:            refused,
		`{"version":1,"operation":"prepare","arguments":{"repository":"sample"}}`:      refused,
		`{"version":1,"operation":"release","arguments":{}}`:                           refused,
		`{"version":1,"operation":"later","arguments":{}}`:                             refused,
		`{"version":2,"operation":"lanes","arguments":{}}`:                             strings.Replace(refused, "1", "2", 1),
	} {
		var out bytes.Buffer
		if err := Serve(strings.NewReader(request), &out); err != nil || out.String() != want {
			t.Errorf("%s: %q, %v", request, out.String(), err)
		}
	}
	for _, request := range []string{
		``,
		`synthetic-marker`,
		`{"version":1,"operation":"lanes","arguments":"synthetic-marker"}`,
		`{"version":1,"operation":"status","operation":"lanes","arguments":{}}`,
		`{"version":1,"operation":"lanes","arguments":{}}` + strings.Repeat(" ", maxRequest),
	} {
		var out bytes.Buffer
		if err := Serve(strings.NewReader(request), &out); err != errRequest || out.Len() != 0 {
			t.Errorf("%.80s: %q, %v", request, out.String(), err)
		}
	}
}

func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "synthetic-marker")
	// The content is not read yet, so any content passes.
	if err := os.WriteFile(path, []byte("not TOML ["), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	for path, want := range map[string]bool{path: true, "synthetic-marker": false, "": false, dir: false, path + "x": false} {
		err := CheckConfig(path)
		if (err == nil) != want || err != nil && strings.Contains(err.Error(), "synthetic-marker") {
			t.Errorf("%q: %v", path, err)
		}
	}
}
