package adapter

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mikomiel/pr-guard/internal/backend"
	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/mikomiel/pr-guard/internal/procgroup"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Limits for one request to a backend program. docs/contract.md repeats them.
const (
	maxMessage  = 1 << 20 // Request and reply, each.
	maxStderr   = 64 << 10
	readLimit   = 5 * time.Minute
	writeLimit  = config.AdapterWriteLimit
	waitMargin  = time.Minute     // Beyond the timeout of a wait_event.
	stopGrace   = 2 * time.Second // Between SIGTERM and SIGKILL.
	replyGrace  = time.Second     // For a client that reads its last replies slowly.
	endLimit    = 5 * time.Second // For release, which delays the exit.
	maxPrograms = config.DefaultMaxPrograms
	maxWaits    = config.DefaultMaxWaits // Less than maxPrograms, so that waits never block a read.

	defaultBackendMemLimit = "256MiB"
)

// ProgramLimits overrides the adapter's default concurrency limits. A zero field
// keeps the base value (from config.toml for the built-in backend, or the default).
type ProgramLimits struct {
	MaxPrograms int
	MaxWaits    int
}

func resolveLimits(base, override ProgramLimits) (int, int, error) {
	programs, waits := config.DefaultMaxPrograms, config.DefaultMaxWaits
	if base.MaxPrograms != 0 {
		programs = base.MaxPrograms
	}
	if base.MaxWaits != 0 {
		waits = base.MaxWaits
	}
	if override.MaxPrograms != 0 {
		programs = override.MaxPrograms
	}
	if override.MaxWaits != 0 {
		waits = override.MaxWaits
	}
	if programs < 2 || programs > config.MaxProgramsLimit {
		return 0, 0, fmt.Errorf("max_programs must be a number from 2 to %d", config.MaxProgramsLimit)
	}
	if waits < 1 || waits > config.MaxWaitsLimit {
		return 0, 0, fmt.Errorf("max_waits must be a number from 1 to %d", config.MaxWaitsLimit)
	}
	if waits >= programs {
		return 0, 0, errors.New("max_waits must be less than max_programs")
	}
	return programs, waits, nil
}

// Program starts one executable, chosen by the operator, for each request.
type Program struct {
	// Stderr receives the start of the program's own diagnostics, which can hold
	// private data. By default they are discarded.
	Stderr io.Writer
	// Failures receives one line for each request that fails and the stack of a
	// panic in a tool call, with no text from the program or the client. By
	// default they are discarded.
	Failures io.Writer

	failing sync.Mutex // Keeps concurrent lines apart.
	path    string
	args    []string // Fixed at the start. Nothing from a request is added.
	builtIn bool     // True only for the built-in pr-guard backend subprocess.
	// offers limits the workspace tools. Nil offers all of them.
	offers       func(contract.Operation) bool
	stop         context.Context
	slots, waits chan struct{}
	replies      atomic.Int64 // Tool calls whose result is not written yet.
	label        func(*mcp.ServerSession) Identity
}

// NewProgram takes the absolute path of a regular file. Canceling stop ends
// running reads and refuses new requests.
func NewProgram(stop context.Context, path string) (*Program, error) {
	return NewProgramWithLimits(stop, path, ProgramLimits{})
}

// NewProgramWithLimits is like NewProgram with optional concurrency limit overrides.
func NewProgramWithLimits(stop context.Context, path string, limits ProgramLimits) (*Program, error) {
	return newProgram(stop, path, ProgramLimits{}, limits)
}

func newProgram(stop context.Context, path string, base, override ProgramLimits) (*Program, error) {
	if !programsSupported {
		return nil, errors.New("a backend program needs Linux or macOS")
	}
	if !filepath.IsAbs(path) {
		return nil, errors.New("a backend program path must be absolute")
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil, errors.New("the backend program file cannot be found or read")
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("the backend program path must be a regular file")
	}
	programs, waits, err := resolveLimits(base, override)
	if err != nil {
		return nil, err
	}
	return &Program{path: path, stop: stop, label: sessionLabels(),
		slots: make(chan struct{}, programs), waits: make(chan struct{}, waits)}, nil
}

// NewBuiltIn starts this executable as the built-in backend, with the same
// rules as a program. file is the configuration that the operator selected.
func NewBuiltIn(stop context.Context, file string) (*Program, error) {
	return NewBuiltInWithLimits(stop, file, ProgramLimits{})
}

// NewBuiltInWithLimits is like NewBuiltIn with optional concurrency limit overrides
// that take precedence over values in file.
func NewBuiltInWithLimits(stop context.Context, file string, limits ProgramLimits) (*Program, error) {
	if err := backend.CheckConfig(file); err != nil {
		return nil, err
	}
	path, err := os.Executable()
	if err != nil {
		return nil, errors.New("cannot find the path of this executable")
	}
	// Once, for the list of tools and default limits. Each backend process reads
	// the file again and says why it cannot use it.
	cfg, err := config.Load(file)
	if err != nil {
		return nil, err
	}
	base := ProgramLimits{MaxPrograms: cfg.MaxPrograms, MaxWaits: cfg.MaxWaits}
	p, err := newProgram(stop, path, base, limits)
	if err != nil {
		return nil, err
	}
	p.args = []string{"backend", "--config", file}
	p.builtIn = true
	implemented := backend.Workspace(cfg)
	p.offers = func(op contract.Operation) bool { return slices.Contains(implemented, op) }
	return p, nil
}

// NewProgramServer serves the reads of NewServer and the workspace operations
// from a program.
func NewProgramServer(p *Program) *mcp.Server {
	return serve(func(id Identity) Target {
		return Target{Version: contract.Version, Backend: func(ctx context.Context, r contract.Request) contract.Response {
			return p.read(ctx, hex.EncodeToString(id[:]), r)
		}}
	}, p)
}

type prepareInput struct {
	Repository string `json:"repository" jsonschema:"One of the repositories that lanes returns."`
	Base       string `json:"base,omitempty" jsonschema:"Omit it to start from the current tip, which the result names. Otherwise a full lowercase commit ID that must be the current tip."`
}

type claimInput struct {
	Handle string `json:"handle" jsonschema:"Handle of a workspace, from lanes."`
}

type previewInput struct {
	Handle string `json:"handle" jsonschema:"Handle of a workspace, from prepare or lanes."`
}

type holdInput struct {
	Handle string `json:"handle" jsonschema:"Handle of a workspace that you hold."`
	Head   string `json:"head" jsonschema:"Full ID of the published commit, the head of the pull request in lanes."`
}

type placeHoldInput struct {
	holdInput
	Reason string `json:"reason,omitempty" jsonschema:"One-line public reason for the hold (no secrets)."`
}

type releaseHoldInput struct {
	holdInput
	Hold int64 `json:"hold" jsonschema:"ID of your hold, from hold."`
}

type refreshInput struct {
	Handle string `json:"handle" jsonschema:"Handle of a workspace that you hold."`
}

type resolveInput struct {
	refreshInput
	Step string   `json:"step" jsonschema:"complete or abort."`
	Keep []string `json:"keep,omitempty" jsonschema:"Conflict files without markers to accept as-is (complete only)."`
}

type retireInput struct {
	refreshInput
	Discard string `json:"discard,omitempty" jsonschema:"Preview snapshot ID to discard unfinished work."`
}

func (p *Program) prepare(ctx context.Context, id Identity, r contract.PrepareRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpPrepare, prepareInput{r.Repository, r.Base})
}

func (p *Program) claim(ctx context.Context, id Identity, r contract.ClaimRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpClaim, claimInput{r.Handle})
}

func (p *Program) preview(ctx context.Context, id Identity, r contract.PreviewRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpPreview, previewInput{r.Handle})
}

func (p *Program) publish(ctx context.Context, id Identity, r contract.PublishRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpPublish, r)
}

func (p *Program) hold(ctx context.Context, id Identity, r contract.HoldRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpHold, placeHoldInput{holdInput{r.Handle, r.Head}, r.Reason})
}

func (p *Program) releaseHold(ctx context.Context, id Identity, r contract.ReleaseRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpReleaseHold, releaseHoldInput{holdInput{r.Handle, r.Head}, r.Hold})
}

func (p *Program) refresh(ctx context.Context, id Identity, r contract.RefreshRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpRefresh, refreshInput{r.Handle})
}

func (p *Program) resolve(ctx context.Context, id Identity, r contract.ResolveRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpResolve, resolveInput{refreshInput{r.Handle}, r.Step, r.Keep})
}

func (p *Program) retire(ctx context.Context, id Identity, r contract.RetireRequest) contract.Response {
	return p.workspace(ctx, id, r.Version, contract.OpRetire, retireInput{refreshInput{r.Handle}, r.Discard})
}

func (p *Program) workspace(ctx context.Context, id Identity, version int, op contract.Operation, args any) contract.Response {
	return p.call(ctx, newRequest(ctx, version, hex.EncodeToString(id[:]), op, args), timeLimit(op, 0))
}

// Read is a backend for a caller without a connection. The program gets no
// session label, so it cannot treat this caller as the holder of a workspace.
func (p *Program) Read(ctx context.Context, r contract.Request) contract.Response {
	return p.read(ctx, "", r)
}

// Drain waits until all running programs have ended and refuses new requests.
// It then gives their results on Transport a moment to be written, because the
// SDK drops them when the session closes. Cancel the stop context first.
func (p *Program) Drain() {
	for range cap(p.slots) {
		p.slots <- struct{}{}
	}
	if p.stop.Err() == nil {
		return // The client has gone.
	}
	for end := time.Now().Add(replyGrace); p.replies.Load() > 0 && time.Now().Before(end); {
		time.Sleep(5 * time.Millisecond)
	}
}

// End calls Drain and then tells the program once that the connection has ended.
// The leases end by themselves, so a failure changes nothing.
func (p *Program) End(ss *mcp.ServerSession) {
	p.Drain()
	ctx, cancel := context.WithTimeout(context.Background(), timeLimit(contract.OpRelease, 0))
	defer cancel()
	id := p.label(ss)
	contract.ReleaseLeases(ctx, func(ctx context.Context, r contract.ReleaseLeasesRequest) contract.Response {
		return p.run(ctx, newRequest(ctx, r.Version, hex.EncodeToString(id[:]), contract.OpRelease, struct{}{}))
	}, contract.Version)
}

// Transport is the SDK's stdio transport, but it notes which results are
// written. It wraps the stream and not the connection, because the SDK tells
// only its own connection type which protocol version applies.
func (p *Program) Transport() mcp.Transport {
	return &mcp.IOTransport{Reader: os.Stdin, Writer: replyWriter{p}}
}

type replyWriter struct{ p *Program }

// Write gets whole messages. Quotes inside a JSON string are escaped, so only
// the metadata of a result can match.
func (w replyWriter) Write(b []byte) (int, error) {
	n, err := os.Stdout.Write(b)
	w.p.replies.Add(-int64(bytes.Count(b, []byte(`"`+outcomeKey+`":`))))
	return n, err
}

func (replyWriter) Close() error { return nil }

// countReplies counts a call from its start. The SDK writes no result for some
// canceled calls. These stay in the count and cost Drain its full grace.
func (p *Program) countReplies(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if method != "tools/call" {
			return next(ctx, method, req)
		}
		p.replies.Add(1)
		result, err := next(ctx, method, req)
		if r, ok := result.(*mcp.CallToolResult); !ok || err != nil || r == nil || r.Meta[outcomeKey] == nil {
			p.replies.Add(-1)
		}
		return result, err
	}
}

type programRequest struct {
	Version   int                `json:"version"`
	Session   string             `json:"session,omitempty"`
	Client    string             `json:"client,omitempty"`
	Operation contract.Operation `json:"operation"`
	Arguments any                `json:"arguments"`
}

type clientKey struct{}

// nameClient keeps the name that the client gives for itself, for the program.
func nameClient(next mcp.MethodHandler) mcp.MethodHandler {
	return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
		if call, ok := req.(*mcp.CallToolRequest); ok {
			if info := call.ClientInfo(); info != nil && contract.IsClientName(info.Name) {
				ctx = context.WithValue(ctx, clientKey{}, info.Name)
			}
		}
		return next(ctx, method, req)
	}
}

func newRequest(ctx context.Context, version int, session string, op contract.Operation, args any) programRequest {
	client, _ := ctx.Value(clientKey{}).(string)
	return programRequest{version, session, client, op, args}
}

func (p *Program) read(ctx context.Context, session string, r contract.Request) contract.Response {
	pull := pullInput{Repository: r.Repository, PullRequest: r.PullRequest}
	req := newRequest(ctx, r.Version, session, r.Operation, pull)
	switch r.Operation {
	case contract.Lanes:
		req.Arguments = lanesInput{Repository: r.Repository, Holder: r.Holder, Compact: r.Compact}
	case contract.CIStatus:
		req.Arguments = ciInput{pullInput: pull, Compact: r.Compact, IncludeExcerpts: r.IncludeExcerpts}
	case contract.WaitEvent:
		req.Arguments = waitInput{pullInput: pull, After: r.After, TimeoutMS: r.TimeoutMS, Until: r.Until}
	}
	return p.call(ctx, req, timeLimit(r.Operation, time.Duration(r.TimeoutMS)*time.Millisecond))
}

// timeLimit is the time for one request. wait is the timeout of a wait_event.
func timeLimit(op contract.Operation, wait time.Duration) time.Duration {
	switch {
	case op == contract.WaitEvent:
		return wait + waitMargin
	case op == contract.OpRelease:
		return endLimit
	case slices.Contains(stoppable, op):
		return readLimit
	}
	return writeLimit
}

// The adapter can stop these at any time. Any other operation is a write.
var stoppable = []contract.Operation{
	contract.Status, contract.Lanes, contract.PublishRequirements, contract.WorkflowStatus,
	contract.CIStatus, contract.WaitEvent, contract.OpPreview,
}

func (p *Program) call(ctx context.Context, req programRequest, limit time.Duration) contract.Response {
	unavailable := contract.Response{Version: req.Version, Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	// A stopping adapter refuses all requests, also through full slots.
	full := func(cause string) contract.Response {
		if p.stop.Err() == nil {
			p.failed(req.Operation, cause, 0)
		}
		return unavailable
	}
	if req.Operation == contract.WaitEvent {
		if !acquire(p.waits) {
			return full("wait_limit")
		}
		defer release(p.waits)
	}
	if !acquire(p.slots) {
		return full("program_limit")
	}
	defer release(p.slots)

	// Only its time limit ends a write. Its caller may be gone by then.
	write := !slices.Contains(stoppable, req.Operation)
	if write {
		ctx = context.WithoutCancel(ctx)
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	if !write {
		defer context.AfterFunc(p.stop, cancel)()
	}
	if p.stop.Err() != nil {
		return unavailable
	}
	return p.run(ctx, req)
}

func acquire(slots chan struct{}) bool {
	select {
	case slots <- struct{}{}:
		return true
	default:
		return false
	}
}

func release(slots chan struct{}) { <-slots }

// failed writes why a request failed. Every argument comes from the adapter.
func (p *Program) failed(op contract.Operation, cause string, took time.Duration) {
	if p.Failures == nil {
		return
	}
	p.failing.Lock()
	defer p.failing.Unlock()
	fmt.Fprintf(p.Failures, "pr-guard: backend failed: operation=%s cause=%s duration_ms=%d\n", op, cause, took.Milliseconds())
}

// panicked writes the stack of a panic in a tool call to Failures.
func (p *Program) panicked(tool string) {
	if p.Failures == nil {
		return
	}
	p.failing.Lock()
	defer p.failing.Unlock()
	writeStack(p.Failures, tool)
}

// run starts the program once. After a start it may have acted, so from then on
// only its own valid reply can say that it did not. The contract checks what a
// decoded reply claims.
func (p *Program) run(ctx context.Context, req programRequest) contract.Response {
	res := contract.Response{Version: req.Version, Outcome: contract.Refused, Reason: contract.BackendUnavailable}
	body, err := json.Marshal(req)
	if err != nil {
		return res
	}
	if len(body) > maxMessage {
		res.Outcome, res.Reason = contract.Invalid, contract.ArgumentsTooLarge
		return res
	}

	start, midLine := time.Now(), false
	failed := func(cause string) {
		if midLine && p.Failures != nil { // The program's diagnostics, copied by doctor.
			io.WriteString(p.Failures, "\n")
		}
		p.failed(req.Operation, cause, time.Since(start))
	}

	cmd := exec.CommandContext(ctx, p.path, p.args...)
	// The adapter's own environment and directory come from the client.
	cmd.Env, cmd.Dir = childEnv(p.builtIn, os.LookupEnv), "/"

	// Wait must end with the main process. It would also wait for a leftover
	// child if it copied the streams itself.
	stdout, err := newStream(maxMessage)
	if err != nil {
		failed("start_failed")
		return res
	}
	cmd.Stdout = stdout.w
	var stderr *stream
	if p.Stderr != nil {
		if stderr, err = newStream(maxStderr); err != nil {
			stdout.finish()
			failed("start_failed")
			return res
		}
		cmd.Stderr = stderr.w
	}
	stdin, err := cmd.StdinPipe()
	stopped := false // By the adapter, at its time limit or for a cancel.
	if err == nil {
		// A program can answer without reading everything, so a failed write is
		// no failure. Wait closes the pipe, and so does a failed start.
		go func() {
			stdin.Write(body)
			stdin.Close()
		}()
		stopped, err = procgroup.Run(cmd, stopGrace)
	}
	started := cmd.Process != nil
	reply, whole := stdout.finish()
	if stderr != nil {
		text, _ := stderr.finish()
		p.Stderr.Write(text)
		midLine = len(text) > 0 && text[len(text)-1] != '\n'
	}
	switch {
	case err != nil && errors.Is(ctx.Err(), context.Canceled):
		return contract.Response{Version: req.Version, Outcome: contract.Canceled}
	case !started:
		failed("start_failed")
		return res
	case err != nil || !whole:
		switch {
		case stopped: // The adapter stopped it, however it then ended.
			failed("time_limit")
		case err != nil:
			failed("exit_status " + exitStatus(cmd.ProcessState))
		default:
			failed("reply_too_large")
		}
		return contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	}
	return decodeReply(req, reply, failed)
}

// stream keeps the first bytes of an output and drains the rest, so that a
// program never blocks on its output.
type stream struct {
	r, w *os.File
	max  int64
	done chan []byte
}

func newStream(max int64) (*stream, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	c := &stream{r, w, max, make(chan []byte, 1)}
	go func() {
		b, _ := io.ReadAll(io.LimitReader(r, max+1))
		io.Copy(io.Discard, r)
		c.done <- b
	}()
	return c, nil
}

// finish returns the kept bytes and whether they are the whole stream. The main
// process has ended, so its output is already in the pipe. Only a child that
// left the group can still hold the other end, and the deadline cuts it off.
func (c *stream) finish() ([]byte, bool) {
	c.w.Close()
	c.r.SetReadDeadline(time.Now().Add(stopGrace))
	b := <-c.done
	c.r.Close()
	if int64(len(b)) > c.max {
		return b[:c.max], false
	}
	return b, true
}

// decodeReply uses version 2 of encoding/json. Version 1 accepts a repeated name
// and ignores its case, so the schema could check one value and the client get
// another.
func decodeReply(req programRequest, raw []byte, failed func(cause string)) contract.Response {
	res, err := parseReply(req.Operation, raw)
	if err != nil {
		failed("reply_invalid")
		return contract.Response{Version: req.Version, Outcome: contract.Uncertain}
	}
	res.OnMismatch(func() { failed("reply_mismatch") })
	return res
}

// parseReply says why it rejects a reply. A client must not see that, because
// the reply can hold private data. TestConformance shows it to the author.
func parseReply(op contract.Operation, raw []byte) (contract.Response, error) {
	var reply struct {
		contract.Response
		Data *json.RawMessage `json:"data"`
	}
	err := jsonv2.Unmarshal(raw, &reply)
	if err == nil && reply.Outcome == contract.Canceled {
		err = errors.New("only the adapter knows whether the client canceled")
	}
	if err == nil && reply.Data != nil {
		reply.Response.Data, err = decodePayload(op, *reply.Data)
	}
	return reply.Response, err
}

func decodePayload(op contract.Operation, raw json.RawMessage) (contract.Payload, error) {
	switch op {
	case contract.Status:
		return decode[contract.CheckSummary](raw)
	case contract.Lanes:
		return decode[contract.LaneList](raw)
	case contract.PublishRequirements:
		return decode[contract.RequiredChecks](raw)
	case contract.WorkflowStatus:
		return decode[contract.PullState](raw)
	case contract.CIStatus:
		return decode[contract.CheckList](raw)
	case contract.WaitEvent:
		return decode[contract.Event](raw)
	case contract.OpPrepare:
		return decode[contract.Prepared](raw)
	case contract.OpClaim:
		return decode[contract.Claimed](raw)
	case contract.OpPreview:
		return decode[contract.Report](raw)
	case contract.OpPublish:
		return decode[contract.Publication](raw)
	case contract.OpHold:
		return decode[contract.PlacedHold](raw)
	case contract.OpReleaseHold:
		return decode[contract.ReleasedHold](raw)
	case contract.OpRefresh, contract.OpResolve:
		return decode[contract.Refreshed](raw)
	case contract.OpRetire:
		return decode[contract.Retired](raw)
	}
	return nil, errors.New("no result type")
}

// decode checks the published schema first. A missing field would otherwise
// become a zero value, such as a pull request that is not a draft.
func decode[Out contract.Payload](raw json.RawMessage) (contract.Payload, error) {
	schema, err := outputSchema[Out]().Resolve(nil)
	if err != nil {
		return nil, err
	}
	var value any
	if err := jsonv2.Unmarshal(raw, &value); err != nil {
		return nil, err
	}
	if err := schema.Validate(value); err != nil {
		return nil, err
	}
	var out Out
	err = jsonv2.Unmarshal(raw, &out)
	return out, err
}

func validGoMemLimit(v string) bool {
	if v == "off" {
		return true
	}
	var mult uint64 = 1
	digits := v
	for _, u := range []struct {
		suffix string
		factor uint64
	}{
		{"TiB", 1 << 40},
		{"GiB", 1 << 30},
		{"MiB", 1 << 20},
		{"KiB", 1 << 10},
		{"B", 1},
	} {
		if trimmed, ok := strings.CutSuffix(v, u.suffix); ok {
			digits, mult = trimmed, u.factor
			break
		}
	}
	if len(digits) == 0 {
		return false
	}
	for i := range len(digits) {
		if digits[i] < '0' || digits[i] > '9' {
			return false
		}
	}
	n, err := strconv.ParseUint(digits, 10, 64)
	return err == nil && n > 0 && n <= math.MaxInt64/mult
}

func hasControl(v string) bool {
	for _, r := range v {
		if r < 0x20 || r == 0x7f {
			return true
		}
	}
	return false
}

func validAbsPath(v string) bool {
	return v != "" && filepath.IsAbs(v) && !hasControl(v)
}

func validAbsPathList(v string) bool {
	if v == "" || hasControl(v) {
		return false
	}
	for part := range strings.SplitSeq(v, string(os.PathListSeparator)) {
		if !filepath.IsAbs(part) {
			return false
		}
	}
	return true
}

func childEnv(builtIn bool, lookup func(string) (string, bool)) []string {
	env := []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	if !builtIn {
		return env
	}
	limit := defaultBackendMemLimit
	if v, ok := lookup("GOMEMLIMIT"); ok && validGoMemLimit(v) {
		limit = v
	}
	env = append(env, "GOMEMLIMIT="+limit)
	for _, spec := range []struct {
		name  string
		valid func(string) bool
	}{
		{"SSL_CERT_FILE", validAbsPath},
		{"SSL_CERT_DIR", validAbsPathList},
		{"GIT_SSL_CAINFO", validAbsPath},
		{"GIT_SSL_CAPATH", validAbsPath},
	} {
		if v, ok := lookup(spec.name); ok && spec.valid(v) {
			env = append(env, spec.name+"="+v)
		}
	}
	return env
}
