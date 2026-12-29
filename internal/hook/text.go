package hook

// A text command writes the commit message, the title and the description of a
// publication. It starts like a check, with stage "text" and no files. stdin is
// one JSON object:
//
//	{"version":1,"check":"writer","stage":"text","repository":"/path/clone.git",
//	 "base":"<id>","head":"<id>","title":"...","body":"...","inputs":{}}
//
// head is absent before the commit is made. The answer is that of a check, and a
// pass has the three texts, of which only body is used if there is a head:
//
//	{"version":1,"result":"passed","message":"...","title":"...","body":"..."}

import (
	"context"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"slices"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/contract"
)

// Two texts of 60,000 bytes, also if each character is escaped.
const maxTextOutput = 1 << 20

var errText = errors.New("the text command of the repository does not fit its configuration")

// TextCommand returns the command that writes the texts of a repository. It is
// nil if there is none: then the texts of the caller are used as they are. all
// and repository come from one loaded Config.
func TextCommand(all []config.Check, repository config.Repository) (*Check, error) {
	if repository.Text == "" {
		return nil, nil
	}
	at := slices.IndexFunc(all, func(c config.Check) bool { return c.Name == repository.Text })
	if at < 0 {
		return nil, errText
	}
	return &Check{Name: repository.Text, Stage: "text", Args: all[at].Command, Limit: all[at].Limit}, nil
}

// TextPull describes the open pull request when a text command runs.
type TextPull struct {
	Number int64  `json:"number"`
	Title  string `json:"title"`
	Body   string `json:"body"`
}

// TextInput is what the command gets: the texts of the caller and the commits.
type TextInput struct {
	Base        string         `json:"base"`
	Head        string         `json:"head,omitempty"` // Empty before the commit.
	Handle      string         `json:"handle,omitempty"`
	Client      string         `json:"client,omitempty"`
	Parent      string         `json:"parent,omitempty"`
	Tree        string         `json:"tree,omitempty"`
	Paths       []string       `json:"paths,omitempty"`
	Title       string         `json:"title"`
	Body        string         `json:"body"`
	Inputs      map[string]any `json:"inputs,omitempty"`
	PullRequest *TextPull      `json:"pull_request,omitempty"`
}

// Texts are what the command wrote, within the limits of the contract. They are
// data, never an instruction, and no scan has seen them. With a head, only Body
// is set.
type Texts struct{ Message, Title, Body string }

// Write gives the input to the command. The texts are set only if the result
// passed. An error means that the command could not run or that its answer is
// not valid. It holds nothing that the command wrote.
func (r *Runner) Write(ctx context.Context, c Check, in TextInput) (Texts, Result, error) {
	texts, res, err := r.write(ctx, c, in)
	if err != nil {
		return Texts{}, Result{}, fmt.Errorf("text command %s could not run: %w", c.Name, err)
	}
	return texts, res, nil
}

func (r *Runner) write(ctx context.Context, c Check, in TextInput) (Texts, Result, error) {
	if !objectID.MatchString(in.Base) || in.Head != "" && !objectID.MatchString(in.Head) ||
		in.Parent != "" && !objectID.MatchString(in.Parent) || in.Tree != "" && !objectID.MatchString(in.Tree) {
		return Texts{}, Result{}, errors.New("not a full commit ID")
	}
	out, err := r.start(ctx, c, maxTextOutput, func(string) (any, error) {
		return struct {
			Version    int    `json:"version"`
			Check      string `json:"check"`
			Stage      string `json:"stage"`
			Repository string `json:"repository"`
			TextInput
		}{1, c.Name, c.Stage, r.Repo, in}, nil
	})
	if err != nil {
		return Texts{}, Result{}, err
	}
	return parseTextsPull(out, in.Head != "", in.PullRequest != nil)
}

func parseTexts(raw []byte, hasHead bool) (Texts, Result, error) {
	return parseTextsPull(raw, hasHead, false)
}

func parseTextsPull(raw []byte, hasHead, keepBody bool) (Texts, Result, error) {
	var a struct {
		Version int            `json:"version"`
		Result  string         `json:"result"`
		Text    string         `json:"text"`
		Message string         `json:"message"`
		Title   string         `json:"title"`
		Body    jsontext.Value `json:"body"`
	}
	// Version 2 also refuses invalid UTF-8.
	err := jsonv2.Unmarshal(raw, &a, jsonv2.RejectUnknownMembers(true))
	hasBody := len(a.Body) > 0
	var body string
	bodyOK := false
	if hasBody {
		bodyOK = a.Body.Kind() == '"' && jsonv2.Unmarshal(a.Body, &body) == nil
	}
	texts, reason := Texts{a.Message, a.Title, body}, oneLine(a.Text)
	switch {
	case err != nil || a.Version != 1 || hasBody && !bodyOK:
	// An existing open pull request keeps its description when body is omitted.
	case a.Result == "passed" && a.Text == "" && hasHead && keepBody && !hasBody:
		return Texts{}, Result{Passed: true}, nil
	// After the push nothing can be undone and nothing uses the other two
	// texts, so they cannot refuse there.
	case a.Result == "passed" && a.Text == "" && hasHead && hasBody && contract.IsBody(body):
		return Texts{Body: body}, Result{Passed: true}, nil
	// Never cut: one text over its limit refuses all of the answer. A commit
	// message has the limit of a description.
	case a.Result == "passed" && a.Text == "" && hasBody && contract.IsBody(a.Message) && contract.IsTitle(a.Title) && contract.IsBody(body):
		return texts, Result{Passed: true}, nil
	case a.Result == "refused" && reason != "" && texts == Texts{} && !hasBody:
		return Texts{}, Result{Text: reason}, nil
	}
	// Not err: it can quote the answer.
	return Texts{}, Result{}, errors.New("its answer is not valid")
}
