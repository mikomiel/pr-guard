//go:build unix

package adapter

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mikomiel/pr-guard/internal/contract"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const heldTarget = `{"handle":"work-1","head":"` + exampleHead + `","repository":"alpha","pull_request":7,`

const merged = `{"repository":"alpha","handle":"work-1","base":"` + exampleHead + `","head":"` + exampleHead + `",`

const exampleSnapshot = "00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff"

const revisions = `"handle":"work-1","base":"` + exampleHead + `","expected_tip":"absent","snapshot":"` + exampleSnapshot + `"`

// writeTools are the tools that change a pull request or a published workspace.
// The data fits an ok and an uncertain result.
var writeTools = []struct {
	name, args, data, uncertain string
	destructive, idempotent     bool
}{
	{"hold", `{"handle":"work-1","head":"` + exampleHead + `"}`, heldTarget + `"hold":3}`, uncertainHold, false, true},
	{"release_hold", `{"handle":"work-1","head":"` + exampleHead + `","hold":3}`, heldTarget + `"hold":3,"remaining":"other"}`, uncertainRelease, true, true},
	{"publish", `{` + revisions + `,"paths":["main.go"],"title":"Fix it","body":"One line.\nAnother.","inputs":{"areas":["docs"],"risk":"None."}}`,
		`{` + revisions + `,"commit":"` + otherHead[:40] + `","remote_tip":"` + otherHead[:40] + `","repository":"alpha","pull_request":7}`, uncertainPublish, false, true},
	{"refresh", `{"handle":"work-1"}`, merged + `"state":"resolving","paths":["main.go"]}`, uncertainRefresh, false, true},
	{"resolve", `{"handle":"work-1","step":"abort"}`, merged + `"state":"aborted"}`, uncertainResolve, true, false},
	{"resolve", `{"handle":"work-1","step":"complete","keep":["logo.png"]}`, merged + `"state":"updated"}`, uncertainResolve, true, false},
	{"retire", `{"handle":"work-1","discard":"` + exampleSnapshot + `"}`, `{"repository":"alpha","handle":"work-1","kept":[{"kind":"branch","name":"task/one"}]}`, uncertainRetire, true, true},
}

func TestWriteTools(t *testing.T) {
	p, dir := testProgram(t, `cat > "$d/request"; . "$d/answer"`)
	ctx, cs := connect(t, NewProgramServer(p))
	list, err := cs.ListTools(ctx, nil)
	must(t, err)
	hints := map[string]*mcp.ToolAnnotations{}
	for _, tool := range list.Tools {
		hints[tool.Name] = tool.Annotations
		schema, _ := json.Marshal(tool.InputSchema)
		if strings.Contains(string(schema), `"null"`) || !strings.Contains(string(schema), `"additionalProperties":false`) {
			t.Errorf("%s allows null or unknown arguments: %s", tool.Name, schema)
		}
	}
	for _, tc := range writeTools {
		if h := hints[tc.name]; h == nil || h.ReadOnlyHint || h.IdempotentHint != tc.idempotent || h.DestructiveHint == nil || *h.DestructiveHint != tc.destructive || !*h.OpenWorldHint {
			t.Errorf("%s: hints %+v", tc.name, h)
		}
		call := func(ctx context.Context, answer string) (*mcp.CallToolResult, error) {
			must(t, os.WriteFile(filepath.Join(dir, "answer"), []byte(answer), 0o600))
			return cs.CallTool(ctx, &mcp.CallToolParams{Name: tc.name, Arguments: json.RawMessage(tc.args)})
		}
		var data any
		must(t, json.Unmarshal([]byte(tc.data), &data))

		r, err := call(ctx, `echo '{"version":1,"outcome":"ok","data":`+tc.data+`}'`)
		must(t, err)
		if r.IsError || !equalJSON(r.StructuredContent, data) {
			t.Errorf("%s: got %+v, want %s", tc.name, r, tc.data)
		}
		raw, err := os.ReadFile(filepath.Join(dir, "request"))
		must(t, err)
		var request struct {
			Session, Operation string
			Arguments          json.RawMessage
		}
		must(t, json.Unmarshal(raw, &request))
		if len(request.Session) != 64 || request.Operation != tc.name || string(request.Arguments) != tc.args {
			t.Errorf("%s: got request %s", tc.name, raw)
		}

		for name, answer := range map[string]struct {
			script, text string
			data         any
		}{
			"lost reply":     {`kill -9 $$`, tc.uncertain, nil},
			"uncertain":      {`echo '{"version":1,"outcome":"uncertain","data":` + tc.data + `}'`, tc.uncertain, data},
			"other handle":   {`echo '{"version":1,"outcome":"ok","data":` + tc.data + `}' | sed s/work-1/work-2/`, tc.uncertain, nil},
			"another holder": {`echo '{"version":1,"outcome":"refused","reason":"not_holder"}'`, "refused: not_holder. " + refusedHints[contract.NotHolder], nil},
			"unresolved":     {`echo '{"version":1,"outcome":"refused","reason":"unresolved"}'`, "refused: unresolved. " + refusedHints[contract.Unresolved], nil},
		} {
			r, err := call(ctx, answer.script)
			must(t, err)
			if text := r.Content[0].(*mcp.TextContent).Text; !r.IsError || text != answer.text || !equalJSON(r.Meta[dataKey], answer.data) {
				t.Errorf("%s, %s: got %q, %v, want %q, %v", tc.name, name, text, r.Meta, answer.text, answer.data)
			}
		}

		canceled, cancel := context.WithCancel(ctx)
		done, started := filepath.Join(dir, tc.name+".done"), filepath.Join(dir, tc.name+".started")
		result := make(chan error, 1)
		go func() {
			_, err := call(canceled, `touch "`+started+`"; sleep 0.3; touch "`+done+`"`)
			result <- err
		}()
		eventually(t, tc.name+" did not start", func() bool { return exists(started) })
		cancel()
		if err := <-result; err == nil {
			t.Errorf("%s: the canceled call has a result", tc.name)
		}
		eventually(t, tc.name+" did not run to its end after a cancellation", func() bool { return exists(done) && len(p.slots) == 0 })
	}
}

// Empty paths finish a publication, so they must reach the program as they are.
// A problem can name an input, which is not an argument.
func TestPublishWithoutPaths(t *testing.T) {
	p, dir := testProgram(t, `cat > "$d/request"; echo '{"version":1,"outcome":"refused","reason":"requirements_not_met","problems":[{"field":"risk","message":"Say it."}]}'`)
	ctx, cs := connect(t, NewProgramServer(p))
	for paths, want := range map[string]string{
		`[]`:   `[{"field":"risk","message":"Say it."}]`,
		`null`: "", // Never reaches the program.
	} {
		os.Remove(filepath.Join(dir, "request"))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "publish", Arguments: json.RawMessage(`{` + revisions + `,"paths":` + paths + `}`)})
		must(t, err)
		raw, _ := os.ReadFile(filepath.Join(dir, "request"))
		if strings.Contains(string(raw), `"paths":[]`) != (want != "") || (len(raw) > 0) != (want != "") {
			t.Errorf("paths %s: got request %q", paths, raw)
		}
		var problems any
		if want != "" {
			must(t, json.Unmarshal([]byte(want), &problems))
		}
		if !r.IsError || !equalJSON(r.Meta[problemsKey], problems) {
			t.Errorf("paths %s: got %v, want problems %s", paths, r.Meta, want)
		}
	}
}

// A hold without a reason is the same request as before the argument existed. A
// backend can require one and says so in a problem.
func TestHoldReason(t *testing.T) {
	p, dir := testProgram(t, `cat > "$d/request"; echo '{"version":1,"outcome":"refused","reason":"requirements_not_met","problems":[{"field":"reason","message":"Say why."}]}'`)
	ctx, cs := connect(t, NewProgramServer(p))
	const target = `"handle":"work-1","head":"` + exampleHead + `"`
	for reason, want := range map[string]string{
		"":                       `"arguments":{` + target + `}`,
		`,"reason":"Wait."`:      `"arguments":{` + target + `,"reason":"Wait."}`,
		`,"reason":null`:         "", // Never reaches the program.
		`,"reason":"two\nlines"`: "",
	} {
		os.Remove(filepath.Join(dir, "request"))
		r, err := cs.CallTool(ctx, &mcp.CallToolParams{Name: "hold", Arguments: json.RawMessage(`{` + target + reason + `}`)})
		must(t, err)
		raw, _ := os.ReadFile(filepath.Join(dir, "request"))
		if (want == "" && len(raw) > 0) || !strings.Contains(string(raw), want) {
			t.Errorf("hold%s: got request %q", reason, raw)
		}
		var problems any
		if want != "" {
			must(t, json.Unmarshal([]byte(`[{"field":"reason","message":"Say why."}]`), &problems))
		}
		if !r.IsError || !equalJSON(r.Meta[problemsKey], problems) {
			t.Errorf("hold%s: got %v", reason, r.Meta)
		}
	}
}
