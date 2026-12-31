package backend

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

func watch() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}

func TestServe(t *testing.T) {
	const refused = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}` + "\n"
	cfg := &config.Config{Repositories: []config.Repository{{Alias: "alpha"}, {Alias: "beta"}}}
	// Without a usable configuration, nothing is answered.
	for _, operation := range []string{"lanes", "status", "prepare"} {
		var out bytes.Buffer
		if err := Serve(nil, strings.NewReader(`{"version":1,"operation":"`+operation+`","arguments":{}}`), &out, watch); err != nil || out.String() != refused {
			t.Errorf("%s: %q, %v", operation, out.String(), err)
		}
	}
	for request, want := range map[string]string{
		// A later adapter can add fields.
		`{"version":1,"session":"00","operation":"lanes","arguments":{},"later":true}`: `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["alpha","beta"],"lanes":[]}}` + "\n",
		`{"version":1,"operation":"lanes","arguments":{"repository":"beta"}}`:          `{"version":1,"outcome":"ok","data":{"synthetic":false,"repositories":["beta"],"lanes":[]}}` + "\n",
		`{"version":1,"operation":"lanes","arguments":{"repository":"sample"}}`:        `{"version":1,"outcome":"refused","reason":"not_found","field":"repository"}` + "\n",
		`{"version":1,"operation":"status","arguments":{"pull_request":1}}`:            refused,
		`{"version":1,"operation":"prepare","arguments":{"repository":"sample"}}`:      refused,
		`{"version":1,"operation":"release","arguments":{}}`:                           refused,
		`{"version":1,"operation":"later","arguments":{}}`:                             refused,
		`{"version":2,"operation":"lanes","arguments":{}}`:                             strings.Replace(refused, "1", "2", 1),
	} {
		var out bytes.Buffer
		if err := Serve(cfg, strings.NewReader(request), &out, watch); err != nil || out.String() != want {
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
		if err := Serve(cfg, strings.NewReader(request), &out, watch); err != errRequest || out.Len() != 0 {
			t.Errorf("%.80s: %q, %v", request, out.String(), err)
		}
	}
}

func TestCheckConfig(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "synthetic-marker")
	// The backend process checks the content, so any content passes here.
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

func TestServeCanceledRead(t *testing.T) {
	cfg := &config.Config{Repositories: []config.Repository{{Alias: "alpha"}}}
	t.Run("canceled read returns context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"lanes","arguments":{}}`), &out,
			func() (context.Context, context.CancelFunc) { return ctx, cancel })
		if !errors.Is(err, context.Canceled) || out.Len() != 0 {
			t.Fatalf("err=%v, out=%q", err, out.String())
		}
	})
	t.Run("deadline on read returns backend_unavailable", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 0)
		defer cancel()
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"status","arguments":{"pull_request":1}}`), &out,
			func() (context.Context, context.CancelFunc) { return ctx, cancel })
		const refused = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}` + "\n"
		if err != nil || out.String() != refused {
			t.Fatalf("err=%v, out=%q", err, out.String())
		}
	})
	t.Run("canceled write still writes reply", func(t *testing.T) {
		old := workspaces[contract.OpPrepare]
		t.Cleanup(func() { workspaces[contract.OpPrepare] = old })
		workspaces[contract.OpPrepare] = func(context.Context, *config.Config, request) (contract.Response, error) {
			return contract.Response{Outcome: contract.Uncertain}, nil
		}
		writeCfg := &config.Config{Forge: &config.Forge{Kind: "forgejo"}}
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		var out bytes.Buffer
		err := Serve(writeCfg, strings.NewReader(`{"version":1,"operation":"prepare","arguments":{}}`), &out,
			func() (context.Context, context.CancelFunc) { return ctx, cancel })
		const want = `{"version":1,"outcome":"uncertain"}` + "\n"
		if err != nil || out.String() != want {
			t.Fatalf("err=%v, out=%q", err, out.String())
		}
	})
}

func TestServeClient(t *testing.T) {
	old := reads[contract.Lanes]
	t.Cleanup(func() { reads[contract.Lanes] = old })
	var got string
	reads[contract.Lanes] = func(_ context.Context, _ *config.Config, req request) (contract.Response, error) {
		got = req.Client
		return contract.Response{Outcome: contract.OK, Data: contract.LaneList{Repositories: []string{}, Lanes: []contract.Lane{}}}, nil
	}
	cfg := &config.Config{Repositories: []config.Repository{{Alias: "alpha"}}}
	maxValid := strings.Repeat("~", 100)
	for _, tc := range []struct{ raw, want string }{
		{`,"client":"example-agent"`, "example-agent"}, {`,"client":"` + maxValid + `"`, maxValid},
		{"", ""}, {`,"client":null`, ""}, {`,"client":"bad\nname"`, ""}, {`,"client":"bad\tname"`, ""},
		{`,"client":"bad\u007fname"`, ""}, {`,"client":"café"`, ""}, {`,"client":"` + strings.Repeat("a", 101) + `"`, ""},
	} {
		got = "sentinel"
		var out bytes.Buffer
		if err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"lanes","arguments":{}`+tc.raw+`}`), &out, watch); err != nil || got != tc.want {
			t.Errorf("%q: got=%q want=%q err=%v", tc.raw, got, tc.want, err)
		}
	}
	for _, body := range []string{
		`{"version":1,"client":123,"operation":"lanes","arguments":{}}`,
		`{"version":1,"client":true,"operation":"lanes","arguments":{}}`,
		`{"version":1,"client":[],"operation":"lanes","arguments":{}}`,
		`{"version":1,"client":"a","client":"b","operation":"lanes","arguments":{}}`,
	} {
		var out bytes.Buffer
		if err := Serve(cfg, strings.NewReader(body), &out, watch); err != errRequest || out.Len() != 0 {
			t.Errorf("%s: out=%q err=%v", body, out.String(), err)
		}
	}
	reads[contract.Lanes] = old
	const req = `{"version":1,"client":"example-agent","operation":"lanes","arguments":{}}`
	for name, tc := range map[string]struct {
		cfg  *config.Config
		want string
	}{
		"nil cfg":           {nil, `"reason":"backend_unavailable"`},
		"missing principal": {&config.Config{StateDir: t.TempDir(), Repositories: cfg.Repositories}, `"outcome":"refused"`},
	} {
		var out bytes.Buffer
		if err := Serve(tc.cfg, strings.NewReader(req), &out, watch); err != nil || !strings.Contains(out.String(), tc.want) {
			t.Errorf("%s: out=%q err=%v", name, out.String(), err)
		}
	}
}

func TestWorkspaceOperations(t *testing.T) {
	base := []contract.Operation{contract.OpClaim, contract.OpPrepare, contract.OpPreview, contract.OpRelease, contract.OpRetire}
	withHold := []contract.Operation{contract.OpClaim, contract.OpHold, contract.OpPrepare, contract.OpPreview, contract.OpRelease, contract.OpReleaseHold, contract.OpRetire}
	withPush := []contract.Operation{contract.OpClaim, contract.OpPrepare, contract.OpPreview, contract.OpPublish, contract.OpRefresh, contract.OpRelease, contract.OpResolve, contract.OpRetire}
	all := []contract.Operation{contract.OpClaim, contract.OpHold, contract.OpPrepare, contract.OpPreview, contract.OpPublish, contract.OpRefresh, contract.OpRelease, contract.OpReleaseHold, contract.OpResolve, contract.OpRetire}
	for name, tc := range map[string]struct {
		cfg  *config.Config
		want []contract.Operation
	}{
		"nil":             {nil, nil},
		"unsupported":     {&config.Config{Forge: &config.Forge{Kind: "other", HoldLabel: "hold"}, Repositories: []config.Repository{{SecretScan: "off"}}}, nil},
		"github":          {&config.Config{Forge: &config.Forge{Kind: "github", HoldLabel: "hold"}, Repositories: []config.Repository{{SecretScan: "off"}}}, all},
		"github no hold":  {&config.Config{Forge: &config.Forge{Kind: "github"}, Repositories: []config.Repository{{SecretScan: "off"}}}, withPush},
		"no scan or hold": {&config.Config{Forge: &config.Forge{Kind: "forgejo"}}, base},
		"hold only":       {&config.Config{Forge: &config.Forge{Kind: "forgejo", HoldLabel: "hold"}}, withHold},
		"scan only":       {&config.Config{Forge: &config.Forge{Kind: "forgejo"}, Repositories: []config.Repository{{SecretScan: "off"}}}, withPush},
		"scan and hold":   {&config.Config{Forge: &config.Forge{Kind: "forgejo", HoldLabel: "hold"}, Repositories: []config.Repository{{SecretScan: "off"}}}, all},
	} {
		got := Workspace(tc.cfg)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: got %v, want %v", name, got, tc.want)
		}
	}
}
