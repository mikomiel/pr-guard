// Package open makes the reader and the writer of a configured forge. No other
// package imports a driver.
package open

import (
	"errors"
	"fmt"

	"github.com/mikomiel/pr-guard/internal/forge"
	"github.com/mikomiel/pr-guard/internal/forge/forgejo"
	"github.com/mikomiel/pr-guard/internal/forge/github"
)

// Reader checks its arguments. It sends no request.
func Reader(kind, address, token string) (forge.Reader, error) {
	if kind == forge.GitHub {
		client, err := github.New(address, token)
		if err != nil {
			return nil, err // Not client: a nil pointer is not a nil Reader.
		}
		return client, nil
	}
	client, err := newClient(kind, address, token)
	if err != nil {
		return nil, err // Not client: a nil pointer is not a nil Reader.
	}
	return client, nil
}

// CheckRepository returns nil if name has the form of a repository name on a
// forge of this kind. Each driver has its own rule. Its error completes a
// sentence, and does not repeat name. It needs no connection.
func CheckRepository(kind, name string) error {
	switch kind {
	case forge.Forgejo:
		return forgejo.CheckRepository(name)
	case forge.GitHub:
		return github.CheckRepository(name)
	}
	return errors.New("of an unknown forge kind")
}

// LoopbackReader creates a reader targeting a loopback HTTP address for local
// tests. It sends no request.
func LoopbackReader(kind, address, token string) (forge.Reader, error) {
	switch kind {
	case forge.GitHub:
		client, err := github.NewLoopback(address, token)
		if err != nil {
			return nil, err
		}
		return client, nil
	case forge.Forgejo:
		client, err := newClient(kind, address, token)
		if err != nil {
			return nil, err
		}
		return client, nil
	default:
		return nil, fmt.Errorf("the forge kind %w", forge.CheckKind(kind))
	}
}

// WriterFrom builds a writer sharing reader's client and cache. It sends no
// request.
func WriterFrom(reader forge.Reader, writeToken string) (forge.Writer, error) {
	switch c := reader.(type) {
	case *forgejo.Client:
		if c == nil {
			return nil, errors.New("unknown forge reader")
		}
		writer, err := forgejo.NewWriter(c, writeToken)
		if err != nil {
			return nil, err
		}
		return writer, nil
	case *github.Client:
		writer, err := github.NewWriter(c, writeToken)
		if err != nil {
			return nil, err
		}
		return writer, nil
	default:
		return nil, errors.New("unknown forge reader")
	}
}

// Writer also needs the write token, which must not be the read token. It sends
// no request.
func Writer(kind, address, token, writeToken string) (forge.Writer, error) {
	reader, err := Reader(kind, address, token)
	if err != nil {
		return nil, err
	}
	return WriterFrom(reader, writeToken)
}

func newClient(kind, address, token string) (*forgejo.Client, error) {
	if err := forge.CheckKind(kind); err != nil {
		return nil, fmt.Errorf("the forge kind %w", err)
	}
	return forgejo.New(address, token)
}
