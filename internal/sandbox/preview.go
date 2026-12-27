package sandbox

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/mikomiel/pr-guard/internal/contract"
)

// Porcelain v1 -z lists the destination first; never split paths on whitespace.
func changes(raw []byte) ([]contract.Change, bool) {
	out := []contract.Change{}
	for rest := string(raw); rest != ""; {
		line, tail, ok := strings.Cut(rest, "\x00")
		if !ok || len(line) < 4 || line[2] != ' ' {
			return nil, false
		}
		c := contract.Change{Status: line[:2], Path: line[3:]}
		rest = tail
		if strings.ContainsAny(c.Status, "RC") {
			c.From, rest, ok = strings.Cut(rest, "\x00")
			if !ok || c.From == "" {
				return nil, false
			}
		}
		out = append(out, c)
	}
	return out, true
}

// Hash the logical index and actual working files separately. The sandbox
// owns the entire tree. Do not follow links or include Git administrative data.
func fingerprint(path, head, tip string, index, status []byte) (string, error) {
	h := sha256.New()
	fmt.Fprintf(h, "%s %s %x %x\n", head, tip, sha256.Sum256(index), sha256.Sum256(status))
	err := filepath.WalkDir(path, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || name == filepath.Join(path, ".git") {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		var content []byte
		switch {
		case info.Mode().IsRegular():
			content, err = os.ReadFile(name)
		case info.Mode()&os.ModeSymlink != 0:
			var target string
			target, err = os.Readlink(name)
			content = []byte(target)
		default:
			return fs.ErrInvalid
		}
		fmt.Fprintf(h, "%q %o %x\n", strings.TrimPrefix(name, path), info.Mode(), sha256.Sum256(content))
		return err
	})
	return fmt.Sprintf("%x", h.Sum(nil)), err
}

// Preview reports the changes and the checks they need, always as missing.
func (s *Sandbox) Preview(ctx context.Context, by Caller, req contract.PreviewRequest) contract.Response {
	return s.preview(ctx, by, req, nil)
}

func (s *Sandbox) preview(ctx context.Context, by Caller, req contract.PreviewRequest, remote func(context.Context) (string, error)) contract.Response {
	res := s.report(ctx, by, req, remote)
	if res.Outcome == contract.OK {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.renewLocked(by, req.Handle)
	}
	return res
}

// report asks remote for the tip only after it has authorized the caller.
func (s *Sandbox) report(ctx context.Context, by Caller, req contract.PreviewRequest, remote func(context.Context) (string, error)) contract.Response {
	s.mu.Lock()
	lane, reason := s.findLocked(by, req.Handle)
	path, base := "", lane.Base
	if reason == "" {
		path = s.pathLocked(req.Handle, lane)
	}
	s.mu.Unlock()
	refused := refuse(req.Version, reason)
	if path == "" {
		return refused
	}
	head := revision(ctx, path, "HEAD")
	if head == "" || (head != base && head != lane.Commit) {
		return refused
	}
	raw, err := Git(ctx, path, "--no-optional-locks", "status", "--porcelain=v1", "-z", "--untracked-files=all", "--find-renames").Output()
	list, ok := changes(raw)
	if err != nil || !ok {
		return refused
	}
	for _, c := range list {
		// The contract cannot name a nested repository or a path that is not UTF-8.
		if !fs.ValidPath(c.Path) || (c.From != "" && !fs.ValidPath(c.From)) {
			return refused
		}
	}
	index, err := Git(ctx, path, "ls-files", "--stage", "-z").Output()
	if err != nil {
		return refused
	}
	tip, expected := "", base // Without a remote, expect the branch that NewPublisher creates.
	if remote != nil {
		if tip, err = remote(ctx); err != nil {
			return refused
		}
		expected = tip
	}
	snapshot, err := fingerprint(path, head, expected, index, raw)
	if err != nil {
		return refused
	}
	required := []contract.Requirement{{Name: "test", Evidence: "missing"}}
	for _, c := range list {
		if strings.HasPrefix(c.Path, "docs/") || strings.HasPrefix(c.From, "docs/") {
			required = append(required, contract.Requirement{Name: "docs", Evidence: "missing"})
			break
		}
	}
	return contract.Response{Version: req.Version, Outcome: contract.OK, Data: contract.Report{
		Workspace: contract.Workspace{Handle: req.Handle, Repository: "sample", Base: base},
		Tip:       tip, Snapshot: snapshot, Changes: list, Requirements: required,
	}}
}

func revision(ctx context.Context, dir, ref string) string {
	out, err := Git(ctx, dir, "rev-parse", "--verify", ref).Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
