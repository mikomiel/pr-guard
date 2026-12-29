package hook

import (
	"bytes"
	"context"
	"crypto/sha1"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mikomiel/pr-guard/internal/gitcmd"
)

const maxCommits = 1000

// MaxScanFiles and MaxScanBytes limit the files and bytes that a check reads.
const (
	MaxScanFiles = 10_000   // Over all commits.
	MaxScanBytes = 64 << 20 // Of all files together.
)

// Tests lower these.
var (
	maxChanges = MaxScanFiles
	maxBytes   = MaxScanBytes
)

var objectID = regexp.MustCompile(`^[0-9a-f]{40}$`)

// Runner runs checks on commits of one private clone.
type Runner struct {
	Git  *gitcmd.Runner
	Repo string // The bare clone.
	// Dir is only for the directories of checks, outside every workspace. A run
	// removes those that a killed pr-guard left.
	Dir    string
	Stderr io.Writer // For the operator only. Nil discards.
	// Keep is a lock file. A command and its children hold it, also after
	// pr-guard is killed. Nil holds none.
	Keep *os.File
	// Handle, Client and Inputs add optional context to commit check hooks.
	Handle string
	Client string
	Inputs map[string]any
}

type request struct {
	Version    int            `json:"version"`
	Check      string         `json:"check"`
	Stage      string         `json:"stage"`
	Repository string         `json:"repository"`
	Handle     string         `json:"handle,omitempty"`
	Client     string         `json:"client,omitempty"`
	Inputs     map[string]any `json:"inputs,omitempty"`
	Commits    []commit       `json:"commits"`
	Texts      []text         `json:"texts,omitempty"`
}

// Text is one text of a publication that is not in a commit yet, or never will
// be. Field is title or body.
type Text struct{ Field, Content string }

type text struct {
	Field string `json:"field"`
	File  string `json:"file"`
}

// The field gives a file name, so it is one of a closed set. No object ID is one.
var textField = regexp.MustCompile(`^(message|title|body|reason)$`)

// layout makes the directories below dir. Every run has both, so that one command
// can always search them.
func layout(dir string) error {
	return errors.Join(os.Mkdir(filepath.Join(dir, "commits"), 0700), os.Mkdir(filepath.Join(dir, "files"), 0700))
}

// writeTexts writes each text to a file below dir and lists it in req.
func writeTexts(dir string, texts []Text, req *request) error {
	if len(texts) == 0 {
		return errors.New("there are no texts")
	}
	if err := layout(dir); err != nil {
		return err
	}
	for _, t := range texts {
		if !textField.MatchString(t.Field) {
			return errors.New("not a field of a text that pr-guard writes")
		}
		if slices.ContainsFunc(req.Texts, func(o text) bool { return o.Field == t.Field }) {
			return errors.New("a field is repeated")
		}
		file := "files/" + t.Field
		if err := os.WriteFile(filepath.Join(dir, file), []byte(t.Content), 0400); err != nil {
			return err
		}
		req.Texts = append(req.Texts, text{t.Field, file})
	}
	return nil
}

// File is a file that is in no commit, such as one of an archive.
type File struct {
	Path, Mode string
	Content    []byte // Of a link, its target.
}

// noCommit is the ID of the one entry that holds such files.
const noCommit = "0000000000000000000000000000000000000000"

// writeFiles writes files to dir as the changes of one commit that is none, so
// that a command finds them where it finds the files of commits.
func writeFiles(dir string, files []File, req *request) error {
	if len(files) == 0 || len(files) > maxChanges {
		return errors.New("there are no files or too many")
	}
	if err := errors.Join(layout(dir), os.WriteFile(filepath.Join(dir, "commits", noCommit), nil, 0400)); err != nil {
		return err
	}
	next := commit{noCommit, "commits/" + noCommit, []change{}}
	total, seen := 0, map[string]bool{}
	for _, f := range files {
		if !utf8.ValidString(f.Path) {
			return errors.New("a path is not valid UTF-8")
		}
		if total += len(f.Content); total > maxBytes {
			return errors.New("the files are too large")
		}
		id := fmt.Sprintf("%x", sha1.Sum(append(fmt.Appendf(nil, "blob %d\x00", len(f.Content)), f.Content...)))
		if !seen[id] {
			seen[id] = true
			if err := os.WriteFile(filepath.Join(dir, "files", id), f.Content, 0400); err != nil {
				return err
			}
		}
		next.Changes = append(next.Changes, change{f.Path, f.Mode, id, "files/" + id})
	}
	req.Commits = append(req.Commits, next)
	return nil
}

type commit struct {
	ID      string   `json:"id"`
	File    string   `json:"file"`
	Changes []change `json:"changes"`
}

type change struct {
	Path string `json:"path"`
	Mode string `json:"mode"`
	ID   string `json:"id,omitempty"`
	File string `json:"file,omitempty"`
}

// fill writes the objects of the commits to dir and lists them in req.
func (r *Runner) fill(ctx context.Context, dir string, ids []string, req *request) error {
	req.Handle, req.Client, req.Inputs = r.Handle, r.Client, r.Inputs
	// No commit would mean that a command passes without having seen anything.
	if len(ids) == 0 || len(ids) > maxCommits {
		return errors.New("there are no commits or too many")
	}
	for i, id := range ids {
		if slices.Contains(ids[:i], id) {
			return errors.New("a commit ID is repeated")
		}
		if !objectID.MatchString(id) {
			return errors.New("not a full commit ID")
		}
	}
	if err := layout(dir); err != nil {
		return err
	}
	git := func(stdin []string, limit int, args ...string) ([]byte, error) {
		return r.Git.Run(ctx, gitcmd.Command{Repo: gitcmd.Repo{Dir: r.Repo}, Args: args,
			Stdin: []byte(strings.Join(stdin, "\n") + "\n"), MaxOutput: limit})
	}
	// write copies each object, in the order of ids, to a file below sub.
	write := func(sub, kind string, limit int, ids []string) error {
		if len(ids) == 0 {
			return nil
		}
		out, err := git(ids, limit, "cat-file", "--batch")
		if err != nil {
			return err
		}
		for _, id := range ids {
			head, rest, _ := bytes.Cut(out, []byte("\n"))
			text, ok := strings.CutPrefix(string(head), id+" "+kind+" ")
			size, err := strconv.Atoi(text)
			if !ok || err != nil || size >= len(rest) {
				return fmt.Errorf("a %s is missing in the clone", kind)
			}
			if err := os.WriteFile(filepath.Join(dir, sub, id), rest[:size], 0400); err != nil {
				return err
			}
			out = rest[size+1:]
		}
		return nil
	}
	if err := write("commits", "commit", 0, ids); err != nil {
		return err
	}

	var blobs []string // Each once.
	seen, changes := map[string]bool{}, 0
	for _, id := range ids {
		out, err := git(nil, 0, "log", "-1", "--format=", "--raw", "-z", "--no-abbrev", "--no-renames",
			"--diff-merges=combined", id, "--")
		if err != nil {
			return err
		}
		next := commit{id, "commits/" + id, []change{}}
		// Pairs of ":modes ids status" and path. A merge has a colon, a mode and
		// an ID more for each parent. The last mode and ID are of the commit.
		fields := strings.Split(string(out), "\x00")
		for i := 0; i+1 < len(fields); i += 2 {
			parents := len(fields[i]) - len(strings.TrimLeft(fields[i], ":"))
			info := strings.Fields(fields[i][parents:])
			if parents == 0 || len(info) != 2*parents+3 {
				return errors.New("cannot read the changes of a commit")
			}
			// JSON would change other bytes, and a command would see another name.
			if !utf8.ValidString(fields[i+1]) {
				return errors.New("a path is not valid UTF-8")
			}
			file := change{Path: fields[i+1], Mode: info[parents]}
			if file.Mode != "000000" {
				file.ID = info[2*parents+1]
				if file.Mode != "160000" {
					file.File = "files/" + file.ID
					if !seen[file.ID] {
						seen[file.ID] = true
						blobs = append(blobs, file.ID)
					}
				}
			}
			next.Changes = append(next.Changes, file)
		}
		if changes += len(next.Changes); changes > maxChanges {
			return errors.New("the commits change too many files")
		}
		req.Commits = append(req.Commits, next)
	}

	if len(blobs) == 0 {
		return nil
	}
	// The sizes first, so that no large content is read.
	out, err := git(blobs, 0, "cat-file", "--batch-check=%(objectsize)")
	if err != nil {
		return err
	}
	total := 0
	for _, line := range strings.Fields(string(out)) {
		size, err := strconv.Atoi(line)
		if err != nil || size > maxBytes-total {
			return errors.New("a file is missing or the files are too large")
		}
		total += size
	}
	return write("files", "blob", total+100*len(blobs), blobs)
}
