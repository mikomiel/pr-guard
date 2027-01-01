//go:build unix

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/mikomiel/pr-guard/internal/adapter"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

func TestConfigInit(t *testing.T) {
	dir := t.TempDir()
	stateDir := filepath.Join(dir, "state")
	workDir := filepath.Join(dir, "work")
	tokenFile := filepath.Join(dir, "token")

	t.Run("forgejo minimal and full", func(t *testing.T) {
		minPath := filepath.Join(dir, "min.toml")
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", minPath, "--forge", "forgejo", "--url", "https://forge.example",
			"--alias", "sample", "--repo", "owner/repo",
		}, nil, &out, &diag, nil)
		if code != 0 || diag.Len() != 0 || !strings.Contains(out.String(), `"outcome":"ok"`) {
			t.Fatalf("min: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		info, err := os.Stat(minPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("min stat: info=%v err=%v", info, err)
		}
		if _, err := config.Load(minPath); err != nil {
			t.Fatalf("Load(min): %v", err)
		}

		fullPath := filepath.Join(dir, "full.toml")
		out.Reset()
		diag.Reset()
		code = runCLI(t.Context(), []string{
			"config", "init", "--out", fullPath, "--forge", "forgejo", "--url", "https://forge.example",
			"--alias", "sample", "--repo", "owner/repo", "--token-file", tokenFile,
			"--state-dir", stateDir, "--workspace-dir", workDir, "--principal", "agent-one",
		}, nil, &out, &diag, nil)
		if code != 0 || diag.Len() != 0 || !strings.Contains(out.String(), `"alias":"sample"`) {
			t.Fatalf("full: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		cfg, err := config.Load(fullPath)
		if err != nil || cfg.StateDir != stateDir || cfg.WorkspaceDir != workDir || cfg.Principal != "agent-one" {
			t.Fatalf("Load(full): cfg=%+v err=%v", cfg, err)
		}
	})

	t.Run("github default url", func(t *testing.T) {
		ghPath := filepath.Join(dir, "gh.toml")
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", ghPath, "--forge", "github", "--alias", "gh-app", "--repo", "owner/repo",
		}, nil, &out, &diag, nil)
		if code != 0 || diag.Len() != 0 || !strings.Contains(out.String(), `"forge":"github"`) {
			t.Fatalf("github: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		cfg, err := config.Load(ghPath)
		if err != nil || cfg.Forge == nil || cfg.Forge.URL != "https://github.com" {
			t.Fatalf("Load(gh): cfg=%+v err=%v", cfg, err)
		}
	})

	t.Run("forgejo missing url invalid without writing", func(t *testing.T) {
		noURLPath := filepath.Join(dir, "no-url.toml")
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", noURLPath, "--forge", "forgejo", "--alias", "a", "--repo", "o/r",
		}, nil, &out, &diag, nil)
		if code != 2 || !strings.Contains(out.String(), `"outcome":"invalid_request"`) || !strings.Contains(diag.String(), "--url is required for forgejo") {
			t.Fatalf("missing url: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		if _, err := os.Lstat(noURLPath); !os.IsNotExist(err) {
			t.Fatalf("file should not exist: %v", err)
		}
	})

	t.Run("gitlab minimal", func(t *testing.T) {
		glPath := filepath.Join(dir, "gl.toml")
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", glPath, "--forge", "gitlab", "--url", "https://gitlab.example",
			"--alias", "gl-app", "--repo", "group/subgroup/project",
		}, nil, &out, &diag, nil)
		if code != 0 || diag.Len() != 0 || !strings.Contains(out.String(), `"forge":"gitlab"`) {
			t.Fatalf("gitlab: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		info, err := os.Stat(glPath)
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("gitlab stat: info=%v err=%v", info, err)
		}
		cfg, err := config.Load(glPath)
		if err != nil || cfg.Forge == nil || cfg.Forge.Kind != "gitlab" || cfg.Forge.URL != "https://gitlab.example" ||
			len(cfg.Repositories) != 1 || cfg.Repositories[0].Alias != "gl-app" ||
			cfg.Repositories[0].Repository != "group/subgroup/project" {
			t.Fatalf("Load(gl): cfg=%+v err=%v", cfg, err)
		}
	})

	t.Run("gitlab missing url invalid without writing", func(t *testing.T) {
		noURLPath := filepath.Join(dir, "gl-no-url.toml")
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", noURLPath, "--forge", "gitlab", "--alias", "a", "--repo", "group/subgroup/project",
		}, nil, &out, &diag, nil)
		if code != 2 || !strings.Contains(out.String(), `"outcome":"invalid_request"`) || !strings.Contains(diag.String(), "--url is required for gitlab") {
			t.Fatalf("gitlab missing url: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		if _, err := os.Lstat(noURLPath); !os.IsNotExist(err) {
			t.Fatalf("file should not exist: %v", err)
		}
	})

	t.Run("existing file refused", func(t *testing.T) {
		existing := filepath.Join(dir, "existing.toml")
		if err := os.WriteFile(existing, []byte("keep"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{
			"config", "init", "--out", existing, "--forge", "github", "--alias", "sample", "--repo", "owner/repo",
		}, nil, &out, &diag, nil)
		if code != 3 || !strings.Contains(out.String(), `"outcome":"refused"`) {
			t.Fatalf("existing: exit %d stdout=%q stderr=%q", code, out.String(), diag.String())
		}
		if raw, err := os.ReadFile(existing); err != nil || string(raw) != "keep" {
			t.Fatalf("existing modified: %q %v", raw, err)
		}
	})

	t.Run("invalid flags value-free", func(t *testing.T) {
		const secret = "synthetic-secret-sentinel"
		cases := [][]string{
			{"config", "init"},
			{"config", "init", "--out", "rel.toml", "--forge", "github", "--alias", secret, "--repo", "owner/repo"},
			{"config", "init", "--out=" + filepath.Join(dir, "j.toml"), "--forge", "github", "--alias", secret, "--repo", "owner/repo"},
			{"config", "init", "--out", filepath.Join(dir, "d.toml"), "--forge", "github", "--forge", "github", "--alias", secret, "--repo", "owner/repo"},
			{"config", "init", "--out", filepath.Join(dir, "u.toml"), "--unknown", secret},
			{"config", "init", "--out", filepath.Join(dir, "m.toml"), "--forge", "github", "--alias", secret},
			{"config", "init", "--out", filepath.Join(dir, "v.toml"), "--forge"},
			{"config", "init", "--out", filepath.Join(dir, "p.toml"), "--forge", "github", "--alias", "sample", "--repo", "owner/repo", secret},
		}
		for _, args := range cases {
			var out, diag bytes.Buffer
			code := runCLI(t.Context(), args, nil, &out, &diag, nil)
			if code != 2 || !strings.Contains(out.String(), `"outcome":"invalid_request"`) || strings.Contains(out.String()+diag.String(), secret) {
				t.Errorf("%v: exit %d stdout=%q stderr=%q", args, code, out.String(), diag.String())
			}
		}
	})
}

func TestDoctorProbe(t *testing.T) {
	const readSecret = "synthetic-probe-token"
	var hits atomic.Int64
	var statusCode atomic.Int64
	statusCode.Store(http.StatusOK)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+readSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		code := int(statusCode.Load())
		w.WriteHeader(code)
		if code == http.StatusOK {
			io.WriteString(w, `{"full_name":"owner/repo"}`)
		} else {
			io.WriteString(w, readSecret)
		}
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	tokenFile := filepath.Join(dir, "token")
	if err := os.WriteFile(tokenFile, []byte(readSecret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(dir, "config.toml")
	var initOut, initDiag bytes.Buffer
	if code := runCLI(t.Context(), []string{
		"config", "init", "--out", cfgPath, "--forge", "forgejo", "--url", server.URL,
		"--alias", "sample", "--repo", "owner/repo", "--token-file", tokenFile,
	}, nil, &initOut, &initDiag, nil); code != 0 {
		t.Fatalf("config init: exit %d stdout=%q stderr=%q", code, initOut.String(), initDiag.String())
	}

	t.Run("doctor without probe makes zero forge requests", func(t *testing.T) {
		hits.Store(0)
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"doctor", "--config", cfgPath}, nil, &out, &diag, adapter.Example)
		if code != 0 || hits.Load() != 0 || strings.Contains(out.String(), "forge_probe") {
			t.Fatalf("exit %d hits=%d stdout=%q stderr=%q", code, hits.Load(), out.String(), diag.String())
		}
	})

	t.Run("probe ok", func(t *testing.T) {
		hits.Store(0)
		statusCode.Store(http.StatusOK)
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"doctor", "--probe", "--config", cfgPath}, nil, &out, &diag, adapter.Example)
		var got struct {
			Checks map[string]string `json:"checks"`
			Probe  struct {
				Repositories []struct {
					Alias  string `json:"alias"`
					Status string `json:"status"`
				} `json:"repositories"`
			} `json:"probe"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 0 || hits.Load() != 1 ||
			got.Checks["forge_probe"] != "ok" || len(got.Probe.Repositories) != 1 || got.Probe.Repositories[0].Status != "ok" {
			t.Fatalf("exit %d hits=%d err=%v stdout=%q stderr=%q", code, hits.Load(), err, out.String(), diag.String())
		}
	})

	for name, codeWant := range map[string]int{"unauthorized": http.StatusUnauthorized, "not found": http.StatusNotFound} {
		t.Run("probe "+name, func(t *testing.T) {
			statusCode.Store(int64(codeWant))
			var out, diag bytes.Buffer
			code := runCLI(t.Context(), []string{"doctor", "--probe", "--config", cfgPath}, nil, &out, &diag, adapter.Example)
			var got struct {
				Checks map[string]string `json:"checks"`
				Data   json.RawMessage   `json:"data"`
			}
			if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 3 || got.Checks["forge_probe"] != "refused" || len(got.Data) != 0 {
				t.Fatalf("exit %d err=%v stdout=%q stderr=%q", code, err, out.String(), diag.String())
			}
			combined := out.String() + diag.String()
			if strings.Contains(combined, readSecret) || strings.Contains(combined, server.URL) {
				t.Fatalf("leaked secret or url: %q", combined)
			}
		})
	}

	t.Run("probe bad config", func(t *testing.T) {
		badPath := filepath.Join(dir, "bad.toml")
		if err := os.WriteFile(badPath, []byte("version = 1\nunknown_key = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		var out, diag bytes.Buffer
		code := runCLI(t.Context(), []string{"doctor", "--probe", "--config", badPath}, nil, &out, &diag, adapter.Example)
		var got struct {
			Checks map[string]string `json:"checks"`
			Data   json.RawMessage   `json:"data"`
		}
		if err := json.Unmarshal(out.Bytes(), &got); err != nil || code != 3 || got.Checks["forge_probe"] != "refused" || len(got.Data) != 0 {
			t.Fatalf("exit %d err=%v stdout=%q stderr=%q", code, err, out.String(), diag.String())
		}
	})

	t.Run("doctorWithProbe load error clears data", func(t *testing.T) {
		badPath := filepath.Join(dir, "bad.toml")
		if err := os.WriteFile(badPath, []byte("version = 1\nunknown_key = 1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		d := doctorWithProbe(t.Context(), adapter.NewServer(), adapter.Example, badPath)
		if d.Outcome != contract.Refused || d.Checks["forge_probe"] != contract.Refused || d.Data != nil {
			t.Fatalf("unexpected diagnosis: outcome=%v checks=%v data=%#v", d.Outcome, d.Checks, d.Data)
		}
	})
}
