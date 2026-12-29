//go:build unix

package backend

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/secret"
)

func assertProbeRedacted(t *testing.T, report ProbeReport, secrets ...string) {
	t.Helper()
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range secrets {
		if s != "" && strings.Contains(string(raw), s) {
			t.Errorf("probe report leaks %q: %s", s, raw)
		}
	}
}

func writeProbeToken(t *testing.T, dir, name, value string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(value+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestProbe(t *testing.T) {
	const (
		readSecret  = "synthetic-read-secret"
		writeSecret = "synthetic-write-secret"
	)
	answers := map[string]reply{
		"/api/v1/repos/owner/ok":        {http.StatusOK, `{"full_name":"owner/ok"}`},
		"/api/v1/repos/owner/unauth":    {http.StatusUnauthorized, readSecret},
		"/api/v1/repos/owner/forbidden": {http.StatusForbidden, readSecret},
		"/api/v1/repos/owner/missing":   {http.StatusNotFound, readSecret},
		"/api/v1/repos/owner/limited":   {http.StatusTooManyRequests, readSecret},
		"/api/v1/repos/owner/mismatch":  {http.StatusOK, `{"full_name":"owner/wrong"}`},
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+readSecret {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		a, ok := answers[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(a.code)
		io.WriteString(w, a.body)
	}))
	t.Cleanup(server.Close)

	dir := t.TempDir()
	readPath := writeProbeToken(t, dir, "read-token", readSecret)
	writePath := writeProbeToken(t, dir, "write-token", writeSecret)
	samePath := writeProbeToken(t, dir, "same-token", readSecret)
	missingPath := filepath.Join(dir, "missing-token")

	t.Run("all repos ok", func(t *testing.T) {
		cfg := &config.Config{
			Forge:        &config.Forge{Kind: "forgejo", URL: server.URL, Token: secret.Source{File: readPath}},
			Repositories: []config.Repository{{Alias: "ok-repo", Repository: "owner/ok"}},
		}
		got := Probe(t.Context(), cfg)
		assertProbeRedacted(t, got, readSecret, writeSecret, server.URL)
		if got.Outcome != contract.OK || got.Forge != "forgejo" || got.WriteToken != "" ||
			!slices.Equal(got.Repositories, []ProbeRepo{{Alias: "ok-repo", Status: "ok"}}) {
			t.Fatalf("got %+v", got)
		}
	})

	t.Run("mixed statuses", func(t *testing.T) {
		cfg := &config.Config{
			Forge: &config.Forge{Kind: "forgejo", URL: server.URL},
			Repositories: []config.Repository{
				{Alias: "a", Repository: "owner/ok"},
				{Alias: "b", Repository: "owner/unauth"},
				{Alias: "c", Repository: "owner/forbidden"},
				{Alias: "d", Repository: "owner/missing"},
				{Alias: "e", Repository: "owner/limited"},
				{Alias: "f", Repository: "owner/mismatch"},
			},
		}
		cfg.Forge.Token.File = readPath
		got := Probe(t.Context(), cfg)
		assertProbeRedacted(t, got, readSecret, writeSecret, server.URL)
		want := []ProbeRepo{
			{Alias: "a", Status: "ok"},
			{Alias: "b", Status: "unauthorized"},
			{Alias: "c", Status: "not_permitted"},
			{Alias: "d", Status: "not_found"},
			{Alias: "e", Status: "rate_limited"},
			{Alias: "f", Status: "invalid"},
		}
		if got.Outcome != contract.Refused || !slices.Equal(got.Repositories, want) {
			t.Fatalf("got %+v, want refused with %+v", got, want)
		}
	})

	t.Run("write token checks", func(t *testing.T) {
		for name, tc := range map[string]struct {
			path string
			out  contract.Outcome
			wt   string
		}{
			"distinct":   {writePath, contract.OK, "ok"},
			"same":       {samePath, contract.Refused, "same_as_read"},
			"unreadable": {missingPath, contract.Refused, "unreadable"},
		} {
			cfg := &config.Config{
				Forge: &config.Forge{
					Kind:       "forgejo",
					URL:        server.URL,
					Token:      secret.Source{File: readPath},
					WriteToken: &secret.Source{File: tc.path},
				},
				Repositories: []config.Repository{{Alias: "ok-repo", Repository: "owner/ok"}},
			}
			got := Probe(t.Context(), cfg)
			assertProbeRedacted(t, got, readSecret, writeSecret, server.URL)
			if got.Outcome != tc.out || got.WriteToken != tc.wt {
				t.Errorf("%s: got %+v, want outcome=%s write_token=%s", name, got, tc.out, tc.wt)
			}
		}
	})

	t.Run("missing forge or repositories", func(t *testing.T) {
		if got := Probe(t.Context(), nil); got.Outcome != contract.Refused {
			t.Errorf("nil cfg: %+v", got)
		}
		if got := Probe(t.Context(), &config.Config{}); got.Outcome != contract.Refused {
			t.Errorf("no forge: %+v", got)
		}
		cfg := &config.Config{Forge: &config.Forge{Kind: "forgejo", URL: server.URL}}
		cfg.Forge.Token.File = readPath
		got := Probe(t.Context(), cfg)
		assertProbeRedacted(t, got, readSecret, writeSecret, server.URL)
		if got.Outcome != contract.Refused {
			t.Errorf("no repos: %+v", got)
		}
	})

	t.Run("canceled context stops immediately", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		cfg := &config.Config{
			Forge: &config.Forge{Kind: "forgejo", URL: server.URL},
			Repositories: []config.Repository{
				{Alias: "first", Repository: "owner/ok"},
				{Alias: "second", Repository: "owner/missing"},
			},
		}
		cfg.Forge.Token.File = readPath
		got := Probe(ctx, cfg)
		assertProbeRedacted(t, got, readSecret, writeSecret, server.URL)
		if got.Outcome != contract.Canceled || len(got.Repositories) > 1 {
			t.Fatalf("got %+v, want canceled stopping immediately", got)
		}
	})
}
