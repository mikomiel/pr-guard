//go:build unix

package backend

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/secret"
	"github.com/mikomiel/pr-guard/internal/store"
)

const nextHead = "89abcdef0123456789abcdef0123456789abcdef"

// shortPolls makes a wait read again after a short time.
func shortPolls(t *testing.T, interval time.Duration) {
	t.Helper()
	old := pollInterval
	t.Cleanup(func() { pollInterval = old })
	pollInterval = interval
}

// waitForge is a Forgejo with one pull request that changes during a wait.
type waitForge struct {
	sync.Mutex
	head, state string
	// required is the state of the check test of head.
	required string
	reviews  []map[string]any
	// code is the answer to a read whose path ends with the key.
	code map[string]int
	// entries are the results that Forgejo Actions wrote for each commit, and
	// runs those runs by their number. Without entries of head there is only
	// the required check.
	entries map[string][]fakeEntry
	runs    map[int]*fakeRun
	// next runs before the answer to a read of the pull request. n counts them.
	next func(f *waitForge, n int)
	n    int
	// runReads counts the reads of runs and their jobs.
	runReads int
}

func newWaitForge(t *testing.T, next func(*waitForge, int)) (*waitForge, *config.Config) {
	t.Helper()
	f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}, next: next}
	server := httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(server.Close)
	cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
	return f, cfg
}

func (f *waitForge) serve(w http.ResponseWriter, r *http.Request) {
	f.Lock()
	defer f.Unlock()
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
	if path == "pulls/7" {
		f.n++
		if f.next != nil {
			f.next(f, f.n)
		}
	}
	if strings.HasPrefix(path, "actions/runs") {
		f.runReads++
	}
	for suffix, code := range f.code {
		if strings.HasSuffix(path, suffix) {
			w.WriteHeader(code)
			return
		}
	}
	list := func(rows ...map[string]any) {
		w.Header().Set("X-Total-Count", strconv.Itoa(len(rows)))
		json.NewEncoder(w).Encode(append([]map[string]any{}, rows...))
	}
	switch path {
	case "git/refs/pull/7/head":
		io.WriteString(w, `[{"ref":"refs/pull/7/head","object":{"sha":"`+f.head+`"}}]`)
	case "pulls/7":
		json.NewEncoder(w).Encode(map[string]any{"number": 7, "state": f.state, "merged": false, "draft": false,
			"mergeable": true, "head": map[string]any{"sha": f.head}, "base": map[string]any{"ref": "main"}})
	case "pulls/7/reviews":
		list(f.reviews...)
	case "statuses/" + f.head:
		if entries, found := f.entries[f.head]; found {
			list(f.rows(entries)...)
			return
		}
		list(map[string]any{"id": 1, "context": "test", "status": f.required, "description": "", "target_url": "", "creator": nil})
	default:
		f.serveRuns(w, r, path)
	}
}

// waited is the reply to a wait for pull request 7. more holds more arguments.
func waited(t *testing.T, cfg *config.Config, more string) string {
	t.Helper()
	return waitedCtx(t, t.Context(), cfg, more)
}

func waitedCtx(t *testing.T, ctx context.Context, cfg *config.Config, more string) string {
	t.Helper()
	return askCtx(t, ctx, cfg, "wait_event", `{"pull_request":7,`+more+`}`)
}

func eventReply(head, event string, cursor int64) string {
	return `{"version":1,"outcome":"ok","data":{"synthetic":false,"repository":"sample","pull_request":7,"head":"` + head +
		`","cursor":` + strconv.FormatInt(cursor, 10) + `,"event":"` + event + `"}}`
}

const (
	settle    = `"after":0,"timeout_ms":10000,"until":"settled"`
	shortly   = `"after":0,"timeout_ms":20,"until":"settled"`
	badCursor = `{"version":1,"outcome":"refused","reason":"unknown_cursor","field":"after"}`
	notThere  = `{"version":1,"outcome":"refused","reason":"not_found","field":"pull_request"}`
)

// answers sets the code of one read, and of no other.
func answers(suffix string, code int) func(*waitForge, int) {
	return func(f *waitForge, _ int) { f.code = map[string]int{suffix: code} }
}

func TestWaitUntilSettled(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	passed := func(f *waitForge, _ int) { f.required = "success" }
	for name, test := range map[string]struct {
		next func(*waitForge, int)
		args string
		want string
		// reads is the number of reads of the pull request; 0 is any.
		reads int
	}{
		"at once": {passed, settle, eventReply(head, "settled", 0), 1},
		"closed": {func(f *waitForge, _ int) {
			f.state = "closed"
			f.code["reviews"] = http.StatusTeapot
		}, settle, eventReply(head, "settled", 0), 1},
		"later, on a new head": {func(f *waitForge, n int) {
			switch n {
			case 2:
				f.head = nextHead
			case 3:
				f.required = "failure"
			}
		}, settle, eventReply(nextHead, "settled", 0), 3},
		"after failed reads": {func(f *waitForge, n int) {
			f.required = "success"
			failed := map[int]string{1: "pulls/7", 2: "reviews", 3: "statuses/" + head}[n]
			f.code = map[string]int{}
			if failed != "" {
				f.code[failed] = http.StatusBadGateway
			}
		}, settle, eventReply(head, "settled", 0), 4},
		"not found for a time": {func(f *waitForge, n int) {
			f.code = map[string]int{}
			switch n {
			case 2:
				f.code["pulls/7"] = http.StatusNotFound
			case 3:
				f.required = "success"
			}
		}, settle, eventReply(head, "settled", 0), 3},
		"timeout": {nil, shortly, eventReply(head, "timeout", 0), 0},
		// Passed, but no review can be read: an absent next step never settles.
		"no next step": {func(f *waitForge, n int) {
			passed(f, n)
			f.code["reviews"] = http.StatusBadGateway
		}, shortly, eventReply(head, "timeout", 0), 0},
		// Nobody knows the head at the end.
		"last reads fail": {func(f *waitForge, n int) {
			if n > 1 {
				f.code["pulls/7"] = http.StatusBadGateway
			}
		}, `"after":0,"timeout_ms":1000,"until":"settled"`, refused, 0},
		"rate limit":       {answers("pulls/7", http.StatusTooManyRequests), settle, refused, 1},
		"rate limit later": {answers("reviews", http.StatusTooManyRequests), settle, refused, 1},
		"not permitted":    {answers("reviews", http.StatusForbidden), settle, refused, 1},
		"no such pull":     {answers("pulls/7", http.StatusNotFound), settle, notThere, 1},
		"a foreign cursor": {nil, `"after":1,"timeout_ms":1,"until":"settled"`, badCursor, 0},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f, cfg := newWaitForge(t, test.next)
			if got := waitedCtx(t, ctx, cfg, test.args); got != test.want {
				t.Errorf("got %s, want %s", got, test.want)
			}
			f.Lock()
			defer f.Unlock()
			if test.reads != 0 && f.n != test.reads {
				t.Errorf("%d reads of the pull request, want %d", f.n, test.reads)
			}
		})
	}
}

// intervalReader is an in-memory Reader with one open pull request whose
// required check stays pending.
type intervalReader struct {
	forge.Reader
	start  time.Time
	reads  []time.Duration
	onPull func(n int)
}

func (r *intervalReader) Pull(context.Context, string, int64) (forge.Pull, error) {
	r.reads = append(r.reads, time.Since(r.start))
	if r.onPull != nil {
		r.onPull(len(r.reads))
	}
	return forge.Pull{Number: 7, State: contract.StateOpen, Head: head, Base: "main", Conflict: forge.ConflictNone}, nil
}

func (r *intervalReader) Reviews(context.Context, string, int64) ([]forge.Review, error) {
	return nil, nil
}

func (r *intervalReader) Statuses(context.Context, string, string) ([]forge.Status, error) {
	return []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionPending}}, nil
}

// Reads are pollInterval apart and the last one is at the timeout. A wait shorter
// than the interval reads at once and at the timeout, and a slow read before the
// timeout lets the last read follow sooner.
func TestWaitInterval(t *testing.T) {
	t.Parallel()
	const interval = 200 * time.Millisecond
	repo := config.Repository{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test"}}
	want := contract.Response{
		Outcome: contract.OK,
		Data: contract.Event{
			Revision: contract.Revision{Repository: "sample", PullRequest: 7, Head: head},
			Cursor:   0,
			Event:    contract.EventTimeout,
		},
	}
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		onPull  func(n int)
		reads   []time.Duration
	}{
		{
			name:    "shorter than interval",
			timeout: interval / 2,
			reads:   []time.Duration{0, 100 * time.Millisecond},
		},
		{
			name:    "coalesces last interval",
			timeout: interval * 7 / 2,
			reads:   []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond, 700 * time.Millisecond},
		},
		{
			name:    "slow read before timeout",
			timeout: interval * 7 / 2,
			onPull: func(n int) {
				if n == 3 {
					time.Sleep(280 * time.Millisecond)
				}
			},
			reads: []time.Duration{0, 200 * time.Millisecond, 400 * time.Millisecond, 700 * time.Millisecond},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			synctest.Test(t, func(t *testing.T) {
				ctx := withHooks(t.Context(), hooks{pollInterval: interval})
				start := time.Now()
				reader := &intervalReader{start: start, onPull: tc.onPull}
				args := waitArguments{
					Repository:  "sample",
					PullRequest: 7,
					TimeoutMS:   tc.timeout.Milliseconds(),
					Until:       contract.UntilSettled,
				}
				got := await(ctx, &config.Config{Forge: &config.Forge{}}, reader, repo, secret.Token{}, args, start.Add(tc.timeout))
				if got != want {
					t.Fatalf("got %+v, want %+v", got, want)
				}
				if !slices.Equal(reader.reads, tc.reads) {
					t.Fatalf("reads at %v, want %v", reader.reads, tc.reads)
				}
			})
		})
	}
}

// A timeout comes from a read at the end: in a wait shorter than the interval,
// and after a read that itself ends too late.
func TestWaitLastRead(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Second})
	moved := eventReply(nextHead, "timeout", 0)
	for name, test := range map[string]struct {
		slow        time.Duration
		after, want string
	}{
		"short wait": {0, "0", moved},
		"slow read":  {300 * time.Millisecond, "0", moved},
		// A moved head is never a timeout for a cursor.
		"with a cursor": {0, strconv.FormatInt(cursorMark("owner/name", 7, head)|1, 10), badCursor},
	} {
		_, cfg := newWaitForge(t, func(f *waitForge, n int) {
			switch n {
			case 1:
				time.Sleep(test.slow)
			case 2:
				f.head = nextHead
			}
		})
		got := waitedCtx(t, ctx, cfg, `"after":`+test.after+`,"timeout_ms":200,"until":"settled"`)
		if got != test.want {
			t.Errorf("%s: got %s, want %s", name, got, test.want)
		}
	}
}

func TestWaitArguments(t *testing.T) {
	t.Parallel()
	_, cfg := newWaitForge(t, nil)
	for _, args := range []string{`"after":-1,"timeout_ms":1`, `"after":0,"timeout_ms":0`, `"after":0,"timeout_ms":7200001`,
		`"after":0,"timeout_ms":1,"until":"other"`} {
		request := `{"version":1,"operation":"wait_event","arguments":{"pull_request":7,` + args + `}}`
		if err := Serve(cfg, strings.NewReader(request), io.Discard, watch); err == nil {
			t.Errorf("%s: no error", args)
		}
	}
	if got := ask(t, cfg, "wait_event", `{"repository":"other","pull_request":7,`+settle+`}`); !strings.Contains(got, `"field":"repository"`) {
		t.Error(got)
	}
}

// If isSettled aborts on context deadline or cancellation during the final poll,
// await must not report a timeout.
func TestWaitSettledFinalPollContextDone(t *testing.T) {
	t.Parallel()
	for name, kind := range map[string]string{
		"deadline": "deadline",
		"canceled": "canceled",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx, cancel := context.WithCancel(withHooks(t.Context(), hooks{pollInterval: time.Millisecond}))
			defer cancel()
			f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/reviews") {
					if kind == "canceled" {
						cancel()
					}
					<-r.Context().Done()
					return
				}
				f.serve(w, r)
			}))
			t.Cleanup(server.Close)
			cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
			if kind == "deadline" {
				var stop context.CancelFunc
				ctx, stop = context.WithTimeout(ctx, 50*time.Millisecond)
				defer stop()
			}
			reader, token, err := connect(ctx, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got := await(ctx, cfg, reader, cfg.Repositories[0], token,
				waitArguments{PullRequest: 7, Until: contract.UntilSettled}, time.Now().Add(-time.Millisecond))
			if got != unavailable {
				t.Errorf("got %+v, want unavailable", got)
			}
		})
	}
}

// Oversized reviews or history replies fail fast in wait_event instead of
// retrying every poll until timeout.
func TestWaitOversizedReplyFailsFast(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	for _, path := range []string{"reviews", "timeline"} {
		t.Run(path, func(t *testing.T) {
			t.Parallel()
			f := &waitForge{head: head, state: "open", required: "success", code: map[string]int{}}
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if path == "reviews" && strings.HasSuffix(r.URL.Path, "/reviews") {
					w.Header().Set("X-Total-Count", "1")
					io.WriteString(w, "[]"+strings.Repeat(" ", 4<<20))
					return
				}
				if path == "timeline" && strings.HasSuffix(r.URL.Path, "/labels") && !strings.Contains(r.URL.Path, "/issues/") {
					w.Header().Set("X-Total-Count", "1")
					io.WriteString(w, `[{"id":5,"name":"hold","exclusive":false}]`)
					return
				}
				if path == "timeline" && strings.HasSuffix(r.URL.Path, "/issues/7/labels") {
					io.WriteString(w, "[]")
					return
				}
				if path == "timeline" && strings.HasSuffix(r.URL.Path, "/issues/7/timeline") {
					w.Header().Set("X-Total-Count", "1")
					io.WriteString(w, "[]"+strings.Repeat(" ", 4<<20))
					return
				}
				f.serve(w, r)
			}))
			t.Cleanup(server.Close)
			cfgText := strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1)
			if path == "timeline" {
				stateDir := t.TempDir()
				records, err := store.Open(stateDir, "holds")
				if err != nil {
					t.Fatal(err)
				}
				sum := sha256.Sum256([]byte("owner/name#7"))
				lock := mustLock(t, records, fmt.Sprintf("p-%x", sum[:16]))
				err = lock.Write(1, map[string]any{
					"actor": 0, "asked": 1, "since": nil, "until": nil,
					"holds": []map[string]any{{"id": 1, "owner": "bot", "mark": 0, "confirmed": true}},
				})
				lock.Close()
				records.Close()
				if err != nil {
					t.Fatal(err)
				}
				cfgText = "state_dir = " + strconv.Quote(stateDir) + "\nprincipal = \"bot\"\n" +
					strings.Replace(cfgText, "[forge]\n", "[forge]\nhold_label = \"hold\"\n", 1)
			}
			cfg, _ := load(t, cfgText)
			if got := waitedCtx(t, ctx, cfg, settle); got != refused {
				t.Errorf("got %s, want %s", got, refused)
			}
			f.Lock()
			defer f.Unlock()
			if f.n != 1 {
				t.Errorf("%d polls, want 1", f.n)
			}
		})
	}
}

func tokenCommand(t *testing.T, tokens ...string) (string, func() int) {
	t.Helper()
	dir := t.TempDir()
	countFile := filepath.Join(dir, "count")
	script := filepath.Join(dir, "token.sh")
	var body strings.Builder
	body.WriteString("#!/bin/sh\n")
	body.WriteString("n=$(cat '" + countFile + "' 2>/dev/null || echo 0)\n")
	body.WriteString("n=$((n+1))\n")
	body.WriteString("echo \"$n\" > '" + countFile + "'\n")
	body.WriteString("case \"$n\" in\n")
	for i, tok := range tokens {
		fmt.Fprintf(&body, "  %d) echo '%s' ;;\n", i+1, tok)
	}
	fmt.Fprintf(&body, "  *) echo '%s' ;;\n", tokens[len(tokens)-1])
	body.WriteString("esac\n")
	if err := os.WriteFile(script, []byte(body.String()), 0o700); err != nil {
		t.Fatal(err)
	}
	calls := func() int {
		raw, err := os.ReadFile(countFile)
		if err != nil {
			return 0
		}
		n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		return n
	}
	return fmt.Sprintf("{ command = [%q], timeout_seconds = 5 }", script), calls
}

func TestWaitRefreshesCommandTokenOn401(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	t.Run("pulls_three_refreshes_then_settles", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		accepted := "tok-1"
		expired := 0
		f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if r.Header.Get("Authorization") != "token "+accepted {
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/pulls/7") {
				expired++
				switch expired {
				case 2:
					accepted = "tok-2"
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 4:
					accepted = "tok-3"
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 6:
					accepted = "tok-4"
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 7:
					f.Lock()
					f.required = "success"
					f.Unlock()
				}
			}
			mu.Unlock()
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		tok, calls := tokenCommand(t, "tok-1", "tok-2", "tok-3", "tok-4", "tok-5")
		cfg, _ := load(t, strings.Replace(forgeFile(server.URL, tok), `"test", "build"`, `"test"`, 1))
		if got := waitedCtx(t, ctx, cfg, settle); !strings.Contains(got, `"event":"settled"`) {
			t.Fatalf("got %s, want settled", got)
		}
		if got := calls(); got != 4 {
			t.Fatalf("token command called %d times, want 4", got)
		}
	})
	t.Run("pulls_fourth_expiry_refused", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		accepted := "tok-1"
		polls := 0
		f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if r.Header.Get("Authorization") != "token "+accepted {
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/pulls/7") {
				polls++
				switch polls {
				case 2, 4, 6, 8:
					accepted = "tok-" + strconv.Itoa(polls/2+1)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}
			mu.Unlock()
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		tok, calls := tokenCommand(t, "tok-1", "tok-2", "tok-3", "tok-4", "tok-5")
		cfg, _ := load(t, strings.Replace(forgeFile(server.URL, tok), `"test", "build"`, `"test"`, 1))
		if got := waitedCtx(t, ctx, cfg, settle); got != refused {
			t.Fatalf("got %s, want %s", got, refused)
		}
		if got := calls(); got != 4 {
			t.Fatalf("token command called %d times, want 4", got)
		}
	})
	t.Run("reviews_401_refreshes_and_settles", func(t *testing.T) {
		t.Parallel()
		f := &waitForge{head: head, state: "open", required: "success", code: map[string]int{}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/reviews") && r.Header.Get("Authorization") != "token tok-2" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		tok, calls := tokenCommand(t, "tok-1", "tok-2")
		cfg, _ := load(t, strings.Replace(forgeFile(server.URL, tok), `"test", "build"`, `"test"`, 1))
		if got := waitedCtx(t, ctx, cfg, settle); !strings.Contains(got, `"event":"settled"`) {
			t.Fatalf("got %s, want settled", got)
		}
		if got := calls(); got != 2 {
			t.Fatalf("token command called %d times, want 2", got)
		}
	})
}

func writeTokenFileAtomic(t *testing.T, path, token string) {
	t.Helper()
	tmp, err := os.CreateTemp(filepath.Dir(path), "token-*")
	if err != nil {
		t.Errorf("create temp token file: %v", err)
		return
	}
	tmpPath := tmp.Name()
	if _, err := io.WriteString(tmp, token+"\n"); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		t.Errorf("write temp token file: %v", err)
		return
	}
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		os.Remove(tmpPath)
		t.Errorf("chmod temp token file: %v", err)
		return
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpPath)
		t.Errorf("close temp token file: %v", err)
		return
	}
	if err := os.Rename(tmpPath, path); err != nil {
		os.Remove(tmpPath)
		t.Errorf("rename temp token file: %v", err)
		return
	}
}

func TestWaitRefreshesFileTokenOn401(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	t.Run("rotates_three_times_then_settles", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		accepted := "tok-1"
		expired := 0
		var tokenFile string
		f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if r.Header.Get("Authorization") != "token "+accepted {
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/pulls/7") {
				expired++
				switch expired {
				case 2:
					accepted = "tok-2"
					writeTokenFileAtomic(t, tokenFile, accepted)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 4:
					accepted = "tok-3"
					writeTokenFileAtomic(t, tokenFile, accepted)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 6:
					accepted = "tok-4"
					writeTokenFileAtomic(t, tokenFile, accepted)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				case 7:
					f.Lock()
					f.required = "success"
					f.Unlock()
				}
			}
			mu.Unlock()
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		var cfg *config.Config
		cfg, tokenFile = load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
		writeTokenFileAtomic(t, tokenFile, "tok-1")
		if got := waitedCtx(t, ctx, cfg, settle); !strings.Contains(got, `"event":"settled"`) {
			t.Fatalf("got %s, want settled", got)
		}
		mu.Lock()
		gotAccepted, gotExpired := accepted, expired
		mu.Unlock()
		if gotAccepted != "tok-4" || gotExpired != 7 {
			t.Fatalf("accepted=%s expired=%d, want tok-4 and 7", gotAccepted, gotExpired)
		}
	})
	t.Run("fourth_expiry_refused", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		accepted := "tok-1"
		polls := 0
		var seenTok5 bool
		var tokenFile string
		f := &waitForge{head: head, state: "open", required: "pending", code: map[string]int{}}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			if r.Header.Get("Authorization") == "token tok-5" {
				seenTok5 = true
			}
			if r.Header.Get("Authorization") != "token "+accepted {
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/pulls/7") {
				polls++
				switch polls {
				case 2, 4, 6, 8:
					accepted = "tok-" + strconv.Itoa(polls/2+1)
					writeTokenFileAtomic(t, tokenFile, accepted)
					mu.Unlock()
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
			}
			mu.Unlock()
			f.serve(w, r)
		}))
		t.Cleanup(server.Close)
		var cfg *config.Config
		cfg, tokenFile = load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
		writeTokenFileAtomic(t, tokenFile, "tok-1")
		if got := waitedCtx(t, ctx, cfg, settle); got != refused {
			t.Fatalf("got %s, want %s", got, refused)
		}
		mu.Lock()
		gotPolls, gotSeenTok5 := polls, seenTok5
		mu.Unlock()
		if gotPolls != 8 || gotSeenTok5 {
			t.Fatalf("polls=%d seenTok5=%v, want 8 and false", gotPolls, gotSeenTok5)
		}
	})
	t.Run("unchanged_refused_single_poll", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		polls := 0
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			polls++
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(server.Close)
		cfg, tokenFile := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
		writeTokenFileAtomic(t, tokenFile, "tok-1")
		if got := waitedCtx(t, ctx, cfg, settle); got != refused {
			t.Fatalf("got %s, want %s", got, refused)
		}
		mu.Lock()
		gotPolls := polls
		mu.Unlock()
		if gotPolls != 1 {
			t.Fatalf("polls=%d, want 1", gotPolls)
		}
	})
	t.Run("consecutive_401_refused", func(t *testing.T) {
		t.Parallel()
		var mu sync.Mutex
		polls := 0
		var tokenFile string
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			polls++
			next := "tok-" + strconv.Itoa(polls+1)
			writeTokenFileAtomic(t, tokenFile, next)
			mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
		}))
		t.Cleanup(server.Close)
		var cfg *config.Config
		cfg, tokenFile = load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
		writeTokenFileAtomic(t, tokenFile, "tok-1")
		if got := waitedCtx(t, ctx, cfg, settle); got != refused {
			t.Fatalf("got %s, want %s", got, refused)
		}
		mu.Lock()
		gotPolls := polls
		mu.Unlock()
		if gotPolls != 2 {
			t.Fatalf("polls=%d, want 2", gotPolls)
		}
	})
	for name, breakFile := range map[string]func(*testing.T, string){
		"deleted": func(t *testing.T, path string) {
			if err := os.Remove(path); err != nil {
				t.Errorf("remove token file: %v", err)
				return
			}
		},
		"world_readable": func(t *testing.T, path string) {
			if err := os.Chmod(path, 0o644); err != nil {
				t.Errorf("chmod token file: %v", err)
				return
			}
		},
	} {
		t.Run("unreadable_or_world_readable_refused/"+name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			polls := 0
			var tokenFile string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				polls++
				breakFile(t, tokenFile)
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(server.Close)
			var cfg *config.Config
			cfg, tokenFile = load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"test"`, 1))
			writeTokenFileAtomic(t, tokenFile, "tok-1")
			if got := waitedCtx(t, ctx, cfg, settle); got != refused {
				t.Fatalf("got %s, want %s", got, refused)
			}
			mu.Lock()
			gotPolls := polls
			mu.Unlock()
			if gotPolls != 1 {
				t.Fatalf("polls=%d, want 1", gotPolls)
			}
		})
	}
}

func TestWaitTokenRefreshSkipsForbiddenRateLimitAndStatic(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	for name, tc := range map[string]struct {
		code       int
		retryAfter string
		static     bool
		rotateFile bool
	}{
		"403_plain":       {code: http.StatusForbidden},
		"403_retry_after": {code: http.StatusForbidden, retryAfter: "60"},
		"429":             {code: http.StatusTooManyRequests},
		"401_static":      {code: http.StatusUnauthorized, static: true},
		"403_file":        {code: http.StatusForbidden, static: true, rotateFile: true},
		"429_file":        {code: http.StatusTooManyRequests, static: true, rotateFile: true},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			polls := 0
			var tokenFile string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				polls++
				if tc.rotateFile && tokenFile != "" {
					writeTokenFileAtomic(t, tokenFile, "tok-2")
				}
				mu.Unlock()
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.code)
			}))
			t.Cleanup(server.Close)
			tok := "%TOKEN%"
			var calls func() int
			if !tc.static {
				tok, calls = tokenCommand(t, "tok-1", "tok-2")
			}
			var cfg *config.Config
			cfg, tokenFile = load(t, strings.Replace(forgeFile(server.URL, tok), `"test", "build"`, `"test"`, 1))
			if tc.rotateFile {
				writeTokenFileAtomic(t, tokenFile, "tok-1")
			}
			if got := waitedCtx(t, ctx, cfg, settle); got != refused {
				t.Fatalf("got %s, want %s", got, refused)
			}
			mu.Lock()
			gotPolls := polls
			mu.Unlock()
			if gotPolls != 1 {
				t.Fatalf("polls=%d, want 1", gotPolls)
			}
			if calls != nil && calls() != 1 {
				t.Fatalf("token calls=%d, want 1", calls())
			}
		})
	}
}

func TestWaitTokenRefreshStopsOnUnchangedOrConsecutive401(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	for name, tc := range map[string]struct {
		tokens    []string
		wantPolls int
	}{
		"unchanged":       {tokens: []string{"tok-1", "tok-1"}, wantPolls: 1},
		"consecutive_401": {tokens: []string{"tok-1", "tok-2", "tok-3"}, wantPolls: 2},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var mu sync.Mutex
			polls := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				mu.Lock()
				polls++
				mu.Unlock()
				w.WriteHeader(http.StatusUnauthorized)
			}))
			t.Cleanup(server.Close)
			tok, calls := tokenCommand(t, tc.tokens...)
			cfg, _ := load(t, strings.Replace(forgeFile(server.URL, tok), `"test", "build"`, `"test"`, 1))
			if got := waitedCtx(t, ctx, cfg, settle); got != refused {
				t.Fatalf("got %s, want %s", got, refused)
			}
			mu.Lock()
			gotPolls := polls
			mu.Unlock()
			if gotPolls != tc.wantPolls {
				t.Fatalf("polls=%d, want %d", gotPolls, tc.wantPolls)
			}
			if got := calls(); got != 2 {
				t.Fatalf("token calls=%d, want 2", got)
			}
		})
	}
}

func TestWaitCompletedMatchesAttempt1CanceledJob(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	for _, attempt := range []int{1, 2} {
		t.Run("attempt-"+strconv.Itoa(attempt), func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				path := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/owner/name/")
				switch path {
				case "pulls/7":
					io.WriteString(w, pull)
				case "statuses/" + head:
					w.Header().Set("X-Total-Count", "1")
					json.NewEncoder(w).Encode([]map[string]any{{
						"id": 1, "context": "CI / check (pull_request)", "status": "failure",
						"description": "Cancelled", "creator": nil, "target_url": "/owner/name/actions/runs/3/jobs/0",
					}})
				case "actions/runs":
					fmt.Fprintf(w, `{"workflow_runs":[{"id":41,"index_in_repo":3,"commit_sha":%q,"prettyref":"#7"}]}`, head)
				case "actions/runs/41/jobs":
					json.NewEncoder(w).Encode([]map[string]any{{
						"id": 1, "run_id": 41, "attempt": attempt, "name": "check", "task_id": 1, "status": "cancelled",
					}})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			cfg, _ := load(t, strings.Replace(forgeFile(server.URL, "%TOKEN%"), `"test", "build"`, `"CI / check (pull_request)"`, 1))
			raw := waitedCtx(t, ctx, cfg, `"after":0,"timeout_ms":20`)
			var res struct {
				Outcome string         `json:"outcome"`
				Data    contract.Event `json:"data"`
			}
			if err := json.Unmarshal([]byte(raw), &res); err != nil || res.Outcome != string(contract.OK) {
				t.Fatalf("raw=%s err=%v", raw, err)
			}
			if attempt == 1 {
				if res.Data.Event != contract.EventCompleted || res.Data.RunID != 41 || res.Data.Attempt != 1 {
					t.Fatalf("attempt 1: got %+v", res.Data)
				}
			} else if res.Data.Event != contract.EventTimeout {
				t.Fatalf("attempt 2: got %+v, want timeout", res.Data)
			}
		})
	}
}

type conflictUnknownReader struct {
	mu       sync.Mutex
	pulls    int
	conflict string
	statuses []forge.Status
	reviews  []forge.Review
}

func (r *conflictUnknownReader) Pull(context.Context, string, int64) (forge.Pull, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pulls++
	c := forge.ConflictUnknown
	if r.pulls >= 2 {
		c = r.conflict
	}
	return forge.Pull{Number: 7, Head: head, Base: "main", State: contract.StateOpen, Conflict: c}, nil
}
func (r *conflictUnknownReader) Pulls(context.Context, string, string, string) ([]forge.Pull, error) {
	return nil, nil
}
func (r *conflictUnknownReader) Statuses(context.Context, string, string) ([]forge.Status, error) {
	return r.statuses, nil
}
func (r *conflictUnknownReader) Reviews(context.Context, string, int64) ([]forge.Review, error) {
	return r.reviews, nil
}

func TestWaitConflictUnknownSettles(t *testing.T) {
	t.Parallel()
	ctx := withHooks(t.Context(), hooks{pollInterval: time.Millisecond})
	cfg := &config.Config{Forge: &config.Forge{}, Repositories: []config.Repository{{Alias: "sample", Repository: "owner/name", RequiredChecks: []string{"test"}}}}
	for name, tc := range map[string]*conflictUnknownReader{
		"null_to_mergeable": {conflict: forge.ConflictNone, statuses: []forge.Status{{ID: 1, Name: "test", Conclusion: contract.ConclusionSuccess}}, reviews: []forge.Review{{ID: 1, State: forge.ReviewApproved, Commit: head, Author: 1}}},
		"null_to_conflict":  {conflict: forge.ConflictFound},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			got := await(ctx, cfg, tc, cfg.Repositories[0], secret.Token{}, waitArguments{PullRequest: 7, Until: contract.UntilSettled}, time.Now().Add(time.Second))
			ev, ok := got.Data.(contract.Event)
			if got.Outcome != contract.OK || !ok || ev.Event != contract.EventSettled {
				t.Fatalf("got %+v, want settled", got)
			}
			tc.mu.Lock()
			pulls := tc.pulls
			tc.mu.Unlock()
			if pulls != 2 {
				t.Fatalf("pulls=%d, want 2", pulls)
			}
		})
	}
}
