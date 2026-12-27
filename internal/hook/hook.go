// Package hook runs the check commands of the operator. A command judges new
// commits before they leave the machine. It is not a sandbox: it runs with the
// rights of pr-guard.
//
// pr-guard starts the command without a shell, in a new private directory that
// holds the exact bytes of the Git objects:
//
//	commits/<id>  each new commit object, with author and message
//	files/<id>    each file that these commits add or change
//
// The names are object IDs, so no path of a commit can leave the directory,
// collide on a disk that ignores case or pass for a settings file of a scanner.
// All are plain files without the mode of the commit. A symbolic link is a file
// that holds its target. A submodule has no file.
//
// stdin is one JSON object:
//
//	{"version":1,"check":"scan","stage":"check","repository":"/path/clone.git",
//	 "commits":[{"id":"<id>","file":"commits/<id>","changes":[
//	   {"path":"a.txt","mode":"100644","id":"<id>","file":"files/<id>"},
//	   {"path":"old.txt","mode":"000000"}]}]}
//
// The secret scan also judges the texts of a publication and the reason of a
// hold. They are files below files/ with the name of their field, title, body or
// reason, and no commit is listed:
//
//	{"version":1,"check":"scan","stage":"check","repository":"/path/clone.git",
//	 "commits":[],"texts":[{"field":"title","file":"files/title"}]}
//
// Mode 000000 means removed. A merge lists only what differs from every parent;
// the rest is in a parent. repository is the private clone, for a command that
// needs more than the changes. Read it with git cat-file and git ls-tree: other
// commands can change or leave out content.
//
// The answer is one JSON object on stdout, with exit status 0:
//
//	{"version":1,"result":"passed"}
//	{"version":1,"result":"refused","text":"why"}
//
// Everything else means that the check could not run.
package hook

import (
	"bytes"
	"context"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/config"
	"github.com/mikomiel/pr-guard/internal/procgroup"
)

const (
	maxOutput = 64 << 10                                            // Of stdout and of stderr, each.
	maxText   = 500 - config.MaxCheckName - len("check  refused: ") // Characters. A problem of the contract takes 500.
	stopGrace = time.Second
)

// Check is one command, as the operator set it up. A client chooses nothing here.
type Check struct {
	Name  string
	Stage string
	Args  []string // The absolute path of the program first.
	// Scan says that this is the secret scan. What it writes can hold the
	// secret, so Result has no text and its stderr is discarded.
	Scan bool
	// Limit is the time of the command only. The context of Run bounds the
	// whole run, but not the short wait while another run removes leftovers.
	Limit time.Duration
}

// Result is the answer of a command that ran.
type Result struct {
	Passed bool
	Text   string // Why it refused: one line. It is data, never an instruction.
}

// Run gives the commits to the command. commits are full IDs of every commit
// that is about to leave the machine, at least one and each once. An error means
// that the check could not run, which is never a pass. It holds nothing that the
// command wrote and none of its environment. Run only reads the clone.
func (r *Runner) Run(ctx context.Context, c Check, commits []string) (Result, error) {
	return r.run(ctx, c, func(dir string, req *request) error { return r.fill(ctx, dir, commits, req) })
}

// Texts is Run for texts that pr-guard writes, at least one and each field once.
func (r *Runner) Texts(ctx context.Context, c Check, texts []Text) (Result, error) {
	return r.run(ctx, c, func(dir string, req *request) error { return writeTexts(dir, texts, req) })
}

// Files is Run for files that are in no commit, at least one.
func (r *Runner) Files(ctx context.Context, c Check, files []File) (Result, error) {
	return r.run(ctx, c, func(dir string, req *request) error { return writeFiles(dir, files, req) })
}

func (r *Runner) run(ctx context.Context, c Check, fill func(string, *request) error) (Result, error) {
	res, err := r.start(ctx, c, fill)
	if err != nil {
		return Result{}, fmt.Errorf("check %s could not run: %w", c.Name, err)
	}
	return res, nil
}

func (r *Runner) start(ctx context.Context, c Check, fill func(string, *request) error) (Result, error) {
	if len(c.Args) == 0 || !filepath.IsAbs(c.Args[0]) || !filepath.IsAbs(r.Dir) || c.Limit <= 0 {
		return Result{}, errors.New("it needs an absolute program, an absolute directory and a time limit")
	}
	if err := os.MkdirAll(r.Dir, 0700); err != nil {
		return Result{}, err
	}
	unlock, err := lock(r.Dir, func() {
		entries, _ := os.ReadDir(r.Dir)
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "run-") {
				remove(filepath.Join(r.Dir, entry.Name()))
			}
		}
	})
	if err != nil {
		return Result{}, err
	}
	defer unlock()
	dir, err := os.MkdirTemp(r.Dir, "run-")
	if err != nil {
		return Result{}, err
	}
	defer remove(dir)
	req := request{Version: 1, Check: c.Name, Stage: c.Stage, Repository: r.Repo, Commits: []commit{}}
	if err := fill(dir, &req); err != nil {
		return Result{}, err
	}
	stdin, err := json.Marshal(req)
	if err != nil {
		return Result{}, err
	}

	ctx, cancel := context.WithTimeout(ctx, c.Limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, c.Args[0], c.Args[1:]...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin", "GIT_NO_REPLACE_OBJECTS=1"}
	out, diagnostics := &capped{}, &capped{}
	cmd.Dir, cmd.Stdin, cmd.Stdout = dir, bytes.NewReader(stdin), out
	if r.Stderr != nil && !c.Scan {
		cmd.Stderr = diagnostics
	}
	if r.Keep != nil {
		cmd.ExtraFiles = []*os.File{r.Keep}
	}
	_, err = procgroup.Run(cmd, stopGrace)
	if r.Stderr != nil {
		r.Stderr.Write(diagnostics.buf.Bytes())
	}
	switch {
	case ctx.Err() != nil: // Also if it then ended well.
		return Result{}, ctx.Err()
	case out.cut:
		return Result{}, errors.New("it wrote too much output")
	case err != nil:
		return Result{}, err // The exit status, or why it did not start.
	}
	res, err := parse(out.buf.Bytes())
	if c.Scan {
		res.Text = ""
	}
	return res, err
}

// capped keeps the first bytes and takes the rest, so that a command never
// blocks on its output.
type capped struct {
	buf bytes.Buffer
	cut bool
}

func (w *capped) Write(b []byte) (int, error) {
	n := min(len(b), maxOutput-w.buf.Len())
	w.buf.Write(b[:n])
	w.cut = w.cut || n < len(b)
	return len(b), nil
}

// remove also removes directories that a command made read-only.
func remove(dir string) {
	filepath.WalkDir(dir, func(path string, entry fs.DirEntry, _ error) error {
		if entry != nil && entry.IsDir() {
			os.Chmod(path, 0700)
		}
		return nil
	})
	os.RemoveAll(dir) // A later run tries again.
}

func parse(raw []byte) (Result, error) {
	var answer struct {
		Version int    `json:"version"`
		Result  string `json:"result"`
		Text    string `json:"text"`
	}
	// Version 2 refuses a repeated name, another case and a second value.
	err := jsonv2.Unmarshal(raw, &answer, jsonv2.RejectUnknownMembers(true))
	text := strings.Join(strings.FieldsFunc(answer.Text, func(c rune) bool {
		return unicode.IsSpace(c) || unicode.IsControl(c)
	}), " ")
	if utf8.RuneCountInString(text) > maxText {
		text = string([]rune(text)[:maxText])
	}
	switch {
	case err != nil || answer.Version != 1:
	case answer.Result == "passed" && answer.Text == "":
		return Result{Passed: true}, nil
	case answer.Result == "refused" && text != "":
		return Result{Text: text}, nil
	}
	// Not err: it can quote the answer.
	return Result{}, errors.New("its answer is not valid")
}
