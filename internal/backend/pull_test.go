//go:build unix

package backend

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
)

const (
	marker = "synthetic-marker"
	head   = "0123456789abcdef0123456789abcdef01234567"
	pull   = `{"number":7,"state":"open","merged":false,"draft":true,"head":{"sha":"` + head + `"},"base":{"ref":"main"}}`
	rows   = `[{"id":1,"context":"test","status":"success","description":"","target_url":"","creator":null},` +
		`{"id":2,"context":"other","status":"failure","description":"","target_url":"","creator":null}]`

	refused  = `{"version":1,"outcome":"refused","reason":"backend_unavailable"}`
	revision = `{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"` + head + `",`
)

var pullOperations = []string{"workflow_status", "publish_requirements", "status", "ci_status"}

type reply struct {
	code int
	body string
}

// fakeForge answers only the two reads of one pull request, with the token.
func fakeForge(t *testing.T, pulls, statuses reply) (address string, requests *int) {
	t.Helper()
	requests = new(int)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*requests++
		var answer reply
		switch {
		case r.Method != http.MethodGet || r.Header.Get("Authorization") != "token "+marker:
			answer = reply{http.StatusUnauthorized, marker}
		case r.URL.Path == "/api/v1/repos/owner/name/pulls/7":
			answer = pulls
		case r.URL.Path == "/api/v1/repos/owner/name/statuses/"+head:
			w.Header().Set("X-Total-Count", "2")
			answer = statuses
		default:
			answer = reply{http.StatusTeapot, marker}
		}
		if answer.code == 0 { // No answer until the client gives up.
			<-r.Context().Done()
			return
		}
		w.WriteHeader(answer.code)
		io.WriteString(w, answer.body)
	}))
	t.Cleanup(server.Close)
	return server.URL, requests
}

// load writes a configuration file and loads it. %TOKEN% stands for a private
// file with the token.
func load(t *testing.T, content string) (*config.Config, string) {
	t.Helper()
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	path := filepath.Join(dir, "config.toml")
	content = strings.ReplaceAll(content, "%TOKEN%", `{ file = "`+token+`" }`)
	if err := os.WriteFile(token, []byte(marker+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatal(err)
	}
	return cfg, token
}

func forgeFile(address, token string) string {
	return "version = 1\n[forge]\nkind = \"forgejo\"\nurl = \"" + address + "\"\ntoken = " + token + "\n" +
		"[[repositories]]\nalias = \"sample\"\nrepository = \"owner/name\"\nrequired_checks = [\"test\", \"build\"]\n"
}

// ask also makes sure that the reply shows no token, address or server text.
func ask(t *testing.T, cfg *config.Config, operation, arguments string) string {
	t.Helper()
	var out bytes.Buffer
	request := `{"version":1,"operation":"` + operation + `","arguments":` + arguments + `}`
	if err := Serve(cfg, strings.NewReader(request), &out, watch); err != nil {
		t.Fatalf("%s %s: %v", operation, arguments, err)
	}
	if strings.Contains(out.String(), marker) || strings.Contains(out.String(), "127.0.0.1") {
		t.Errorf("%s: the reply shows too much: %s", operation, out.String())
	}
	return strings.TrimSuffix(out.String(), "\n")
}

func TestPullReads(t *testing.T) {
	address, _ := fakeForge(t, reply{200, pull}, reply{200, rows})
	cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
	for operation, want := range map[string]string{
		"workflow_status":      `"state":"open","draft":true}}`,
		"publish_requirements": `"required_checks":[{"name":"test"},{"name":"build"}]}}`,
		"status":               `"conclusion":"pending"}}`,
		"ci_status":            `"checks":[{"name":"build","conclusion":"pending"},{"name":"other","conclusion":"failure"},{"name":"test","conclusion":"success"}]}}`,
	} {
		for _, arguments := range []string{`{"pull_request":7}`, `{"repository":"sample","pull_request":7}`} {
			if got := ask(t, cfg, operation, arguments); got != revision+want {
				t.Errorf("%s %s: %s", operation, arguments, got)
			}
		}
	}
	for want, required := range map[string][]string{"success": {"test"}, "failure": {"test", "other"}} {
		cfg.Repositories[0].RequiredChecks = required
		if got := ask(t, cfg, "status", `{"pull_request":7}`); got != revision+`"conclusion":"`+want+`"}}` {
			t.Errorf("%v: %s", required, got)
		}
	}
	// Without a required check, nothing passes, and the list of them is empty.
	cfg.Repositories[0].RequiredChecks = nil
	for operation, want := range map[string]string{"status": `"conclusion":"pending"}}`, "publish_requirements": `"required_checks":[]}}`} {
		if got := ask(t, cfg, operation, `{"pull_request":7}`); got != revision+want {
			t.Errorf("%s: %s", operation, got)
		}
	}
	for _, arguments := range []string{`{}`, `{"pull_request":0}`, `{"pull_request":"7"}`} {
		var out bytes.Buffer
		err := Serve(cfg, strings.NewReader(`{"version":1,"operation":"status","arguments":`+arguments+`}`), &out, watch)
		if err != errRequest || out.Len() != 0 {
			t.Errorf("%s: %q, %v", arguments, out.String(), err)
		}
	}
}

func TestMerged(t *testing.T) {
	merged := strings.NewReplacer(`"open"`, `"closed"`, `"merged":false`, `"merged":true`).Replace(pull)
	address, _ := fakeForge(t, reply{200, merged}, reply{})
	cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != revision+`"state":"merged","draft":true}}` {
		t.Error(got)
	}
}

func TestForgeFailures(t *testing.T) {
	const noPull = `{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}`
	ok, checks := reply{200, pull}, reply{200, rows}
	lists := []string{"status", "ci_status"}
	for name, tc := range map[string]struct {
		pulls, statuses reply
		operations      []string
		want            string
	}{
		"no pull request": {reply{404, marker}, checks, pullOperations, noPull},
		"rejected token":  {reply{401, marker}, checks, pullOperations, refused},
		"forbidden":       {reply{403, marker}, checks, pullOperations, refused},
		"server error":    {reply{500, marker}, checks, pullOperations, refused},
		"invalid answer":  {reply{200, marker}, checks, pullOperations, refused},
		"unknown state":   {reply{200, strings.Replace(pull, `"open"`, `"`+marker+`"`, 1)}, checks, pullOperations, refused},
		"no statuses":     {ok, reply{404, marker}, lists, refused},
		"bad statuses":    {ok, reply{200, marker}, lists, refused},
		"part of a list":  {ok, reply{200, "[]"}, lists, refused},
	} {
		address, _ := fakeForge(t, tc.pulls, tc.statuses)
		cfg, _ := load(t, forgeFile(address, "%TOKEN%"))
		for _, operation := range tc.operations {
			if got := ask(t, cfg, operation, `{"pull_request":7}`); got != tc.want {
				t.Errorf("%s: %s: %s", name, operation, got)
			}
		}
	}
	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()
	cfg, _ := load(t, forgeFile(closed.URL, "%TOKEN%"))
	if got := ask(t, cfg, "workflow_status", `{"pull_request":7}`); got != refused {
		t.Errorf("unreachable: %s", got)
	}
}

func TestRepositoryEntry(t *testing.T) {
	const (
		missing = `{"version":1,"outcome":"invalid_request","reason":"missing_field","field":"repository"}`
		unknown = `{"version":1,"outcome":"refused","reason":"not_found","field":"repository"}`
	)
	address, requests := fakeForge(t, reply{200, pull}, reply{200, rows})
	// The command leaves a file behind when it runs.
	ran := filepath.Join(t.TempDir(), "ran")
	command := `{ command = ["/bin/sh", "-c", "touch ` + ran + `; echo ` + marker + `"] }`
	cfg, _ := load(t, forgeFile(address, command)+"[[repositories]]\nalias = \"second\"\nrepository = \"owner/second\"\n")
	none, _ := load(t, strings.Split(forgeFile(address, command), "[[repositories]]")[0])
	for _, operation := range pullOperations {
		for _, tc := range []struct {
			cfg             *config.Config
			arguments, want string
		}{
			{cfg, `{"pull_request":7}`, missing},
			{none, `{"pull_request":7}`, missing},
			{cfg, `{"repository":"other","pull_request":7}`, unknown},
		} {
			if got := ask(t, tc.cfg, operation, tc.arguments); got != tc.want {
				t.Errorf("%s %s: %s", operation, tc.arguments, got)
			}
		}
	}
	ask(t, cfg, "lanes", `{}`)
	if _, err := os.Stat(ran); err == nil || *requests != 0 {
		t.Errorf("the token was read or the forge was asked without need: %d requests", *requests)
	}
	if got := ask(t, cfg, "workflow_status", `{"repository":"sample","pull_request":7}`); !strings.HasPrefix(got, revision) {
		t.Error(got)
	}
}

func TestNoTokenNoForge(t *testing.T) {
	address, requests := fakeForge(t, reply{200, pull}, reply{200, rows})
	cfg, token := load(t, forgeFile(address, "%TOKEN%"))
	if err := os.Chmod(token, 0o644); err != nil {
		t.Fatal(err)
	}
	plain, _ := load(t, "version = 1\n[[repositories]]\nalias = \"sample\"\n")
	for _, operation := range pullOperations {
		for _, c := range []*config.Config{cfg, plain} {
			if got := ask(t, c, operation, `{"pull_request":7}`); got != refused {
				t.Errorf("%s: %s", operation, got)
			}
		}
	}
	if *requests != 0 {
		t.Errorf("%d requests", *requests)
	}
}

// One limit covers the token and all requests.
func TestReadLimit(t *testing.T) {
	if readLimit >= 5*time.Minute {
		t.Errorf("the limit %v is not below the limit of the adapter", readLimit)
	}
	old := readLimit
	readLimit = 200 * time.Millisecond
	t.Cleanup(func() { readLimit = old })
	for name, tc := range map[string]struct {
		token    string
		statuses reply
	}{
		"slow token":    {`{ command = ["/bin/sh", "-c", "sleep 5; echo ` + marker + `"] }`, reply{200, rows}},
		"slow statuses": {"%TOKEN%", reply{}},
	} {
		address, _ := fakeForge(t, reply{200, pull}, tc.statuses)
		cfg, _ := load(t, forgeFile(address, tc.token))
		start := time.Now()
		if got := ask(t, cfg, "status", `{"pull_request":7}`); got != refused || time.Since(start) > 4*time.Second {
			t.Errorf("%s: after %v: %s", name, time.Since(start), got)
		}
	}
}
