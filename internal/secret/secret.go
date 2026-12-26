// Package secret reads a token from the place that the operator set up: a
// private file or a command. Its errors hold no value, path or argument.
package secret

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/mikomiel/pr-guard/internal/procgroup"
)

const (
	maxSize   = 4 << 10 // Of the file, and of stdout.
	stopGrace = time.Second
)

// Source says where the operator keeps a token. Exactly one of File and Command
// is set.
type Source struct {
	File    string        // absolute path
	Command []string      // absolute program first, run without a shell
	Env     []string      // names of variables of pr-guard that the command also gets
	Limit   time.Duration // of the command
}

// Token never shows its value when it is printed. The value is behind a pointer:
// fmt does not call Format for %p or for a private field of another struct, and
// then it shows only the address.
type Token struct{ value *string }

// Reveal returns the value. The zero Token has none.
func (t Token) Reveal() string {
	if t.value == nil {
		return ""
	}
	return *t.value
}

// Format writes the same text for every verb.
func (t Token) Format(f fmt.State, _ rune) { io.WriteString(f, "[token]") }

// Read reads the token from s.
func Read(ctx context.Context, s Source) (Token, error) {
	var raw []byte
	var err error
	switch {
	case (s.File == "") == (len(s.Command) == 0):
		err = errors.New("a token needs a file or a command, not both")
	case s.File != "":
		raw, err = readFile(s.File)
	default:
		raw, err = runCommand(ctx, s)
	}
	if err != nil {
		return Token{}, err
	}
	value := string(raw)
	if line, found := strings.CutSuffix(value, "\n"); found {
		value = strings.TrimSuffix(line, "\r")
	}
	if value == "" || strings.ContainsFunc(value, func(c rune) bool { return c < 0x21 || c > 0x7e }) {
		return Token{}, errors.New("the token is not one line of printable ASCII without spaces")
	}
	return Token{&value}, nil
}

// readFile opens the file once and checks what it has opened, as config.Load does.
func readFile(path string) ([]byte, error) {
	if !filepath.IsAbs(path) {
		return nil, errors.New("the path of the token file is not absolute")
	}
	f, err := os.OpenFile(path, openFlags, 0)
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, errors.New("the token file does not exist")
	case err != nil: // The text of err has the path.
		return nil, errors.New("cannot open the token file")
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("the token file is not a regular file")
	}
	if err := checkPrivate(info); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, maxSize+1))
	if err != nil {
		return nil, errors.New("cannot read the token file")
	}
	if len(raw) > maxSize {
		return nil, errors.New("the token file is larger than 4 KiB")
	}
	return raw, nil
}

func runCommand(ctx context.Context, s Source) ([]byte, error) {
	if !filepath.IsAbs(s.Command[0]) || s.Limit <= 0 {
		return nil, errors.New("the token command needs an absolute program and a time limit")
	}
	ctx, cancel := context.WithTimeout(ctx, s.Limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, s.Command[0], s.Command[1:]...)
	cmd.Env = []string{"PATH=/usr/local/bin:/usr/bin:/bin"}
	for _, name := range s.Env {
		if value, ok := os.LookupEnv(name); ok {
			cmd.Env = append(cmd.Env, name+"="+value)
		}
	}
	// Without Stdin and Stderr, the command gets the null device.
	out := &capped{}
	cmd.Dir, cmd.Stdout = "/", out
	err := procgroup.Run(cmd, stopGrace)
	var exit *exec.ExitError
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded): // Also if it then ended well.
		return nil, fmt.Errorf("the token command timed out: %w", ctx.Err())
	case ctx.Err() != nil:
		return nil, fmt.Errorf("the token command was stopped: %w", ctx.Err())
	case out.cut:
		return nil, errors.New("the token command wrote more than 4 KiB")
	case errors.As(err, &exit): // Its text is only the status.
		return nil, fmt.Errorf("the token command failed: %w", exit)
	case cmd.Process == nil: // The text of err has the path.
		return nil, errors.New("cannot start the token command")
	case err != nil:
		return nil, errors.New("the token command failed")
	}
	return out.buf.Bytes(), nil
}

// capped keeps the first bytes and takes the rest, so that a command never
// blocks on its output.
type capped struct {
	buf bytes.Buffer
	cut bool
}

func (w *capped) Write(b []byte) (int, error) {
	n := min(len(b), maxSize-w.buf.Len())
	w.buf.Write(b[:n])
	w.cut = w.cut || n < len(b)
	return len(b), nil
}
